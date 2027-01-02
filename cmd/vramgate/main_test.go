package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/adapter/docling"
	"github.com/Cl3mi/vramgate/internal/adapter/llamacpp"
	"github.com/Cl3mi/vramgate/internal/adapter/speaches"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/doctor"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/scheduler"
	"github.com/Cl3mi/vramgate/internal/state"
	"github.com/Cl3mi/vramgate/internal/store"
)

const testCatalog = `
version: 1
models:
  - id: qwen-chat
    modality: chat
    runtime: llamacpp
    image: ghcr.io/ggml-org/llama.cpp:server-cuda@sha256:bd2da299042a1d169a7ca237a2a87b99473ee18829c44900518c62cdcde19772
    source:
      repo: Qwen/Qwen2.5-0.5B-Instruct-GGUF
      revision: 9217f5db79a29953eb74d5343926648285ec7e67
      include: [qwen2.5-0.5b-instruct-q4_k_m.gguf]
    vram_estimate_mib: 1024
`

var discard = slog.New(slog.DiscardHandler)

func writeCatalog(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "catalog.yaml")
	if err := os.WriteFile(p, []byte(testCatalog), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestShippedCatalogs parses the catalogs in catalog/ and dry-runs every
// model through its adapter, as serve does at startup. prod.yaml is never
// pulled in tests; this is its only check.
// prodTotalMiB is the RTX PRO 6000 Blackwell as NVIDIA reports it.
const prodTotalMiB = 97887

func TestShippedCatalogs(t *testing.T) {
	for file, totalMiB := range map[string]int{"dev.yaml": 6144, "prod.yaml": prodTotalMiB} {
		cat, err := catalog.Load(filepath.Join("..", "..", "catalog", file))
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if err := validateCatalog(cat, runtimeAdapters(), adapter.Params{TotalMiB: totalMiB, TotalMeasured: true}); err != nil {
			t.Errorf("%s: %v", file, err)
		}
		if file != "prod.yaml" {
			continue
		}
		var sum int
		for _, m := range cat.Models {
			sum += m.VRAMEstimateMiB
		}
		if budget := prodTotalMiB - defaultMarginMiB(t); sum > budget {
			t.Errorf("prod.yaml: vram_estimate_mib sums to %d, above the budget of %d MiB", sum, budget)
		}
		for _, alias := range []string{"chat", "embed", "rerank", "asr", "ocr"} {
			m, ok := cat.Get(cat.Aliases[alias])
			if !ok || string(m.Modality) != alias {
				t.Errorf("prod.yaml: alias %s -> %q (%s)", alias, cat.Aliases[alias], m.Modality)
			}
		}
	}
}

// TestShippedCatalogsDeclareHardware: each shipped catalog names its GPU
// and every entry its compute range, and passes catalog check's rules
// against that GPU without a warning (what make catalog-check runs in CI).
func TestShippedCatalogsDeclareHardware(t *testing.T) {
	for file, want := range map[string]catalog.GPU{"dev.yaml": {Compute: "7.5", VRAMMiB: 6144}, "prod.yaml": {Compute: "12.0", VRAMMiB: prodTotalMiB}} {
		cat, err := catalog.Load(filepath.Join("..", "..", "catalog", file))
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if cat.GPU == nil || cat.GPU.Compute != want.Compute || cat.GPU.VRAMMiB != want.VRAMMiB || cat.GPU.Name == "" {
			t.Errorf("%s: gpu %+v, want compute %s, vram_mib %d and a name", file, cat.GPU, want.Compute, want.VRAMMiB)
			continue
		}
		for _, m := range cat.Models {
			if _, ok := m.ComputeRange(); !ok {
				t.Errorf("%s: %s has no compute range", file, m.ID)
			}
		}
		cc, _ := catalog.ParseComputeCap(cat.GPU.Compute)
		target := doctor.Target{Name: cat.GPU.Name, Compute: cc, ComputeKnown: true, VRAMMiB: cat.GPU.VRAMMiB, BudgetMiB: cat.GPU.VRAMMiB - defaultMarginMiB(t)}
		for _, r := range doctor.CatalogChecks(context.Background(), cat, target, state.File{}, dryRunCatalog) {
			if r.Status != doctor.OK {
				t.Errorf("%s: %s %s: %s", file, r.Status, r.Check, r.Message)
			}
		}
	}
}

func TestServeWithoutGPURefusesVLLM(t *testing.T) {
	// With --gpu none the total is the budget, which vLLM's utilization
	// fraction cannot use: serve fails at startup, before it binds.
	err := run(context.Background(), func() {}, []string{
		"serve", "--catalog", filepath.Join("..", "..", "catalog", "prod.yaml"), "--store", t.TempDir(),
		"--gpu", "none", "--vram-budget-mib", "61440", "--docker-host", "unix://" + filepath.Join(t.TempDir(), "no.sock"),
		"--listen", "127.0.0.1:0", "--admin-socket", filepath.Join(t.TempDir(), "admin.sock"),
	}, &bytes.Buffer{}, discard)
	if err == nil || !strings.Contains(err.Error(), "vLLM needs the GPU's real memory total; it cannot run with --gpu none") {
		t.Fatalf("serve --gpu none with vLLM models: %v", err)
	}
	// Catalogs without vLLM still run without a GPU reader.
	cat, err := catalog.Load(filepath.Join("..", "..", "catalog", "dev.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := scheduler.NodeParams(context.Background(), nil, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateCatalog(cat, runtimeAdapters(), p); err != nil {
		t.Fatalf("dev.yaml with --gpu none: %v", err)
	}
}

// defaultMarginMiB is the default of serve's --vram-margin-mib.
func defaultMarginMiB(t *testing.T) int {
	t.Helper()
	f := flag.NewFlagSet("serve", flag.ContinueOnError)
	var cfg serveFlags
	cfg.register(f)
	v, err := strconv.Atoi(f.Lookup("vram-margin-mib").DefValue)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestRunUsageAndVersion(t *testing.T) {
	for _, args := range [][]string{nil, {"bogus"}, {"models"}, {"models", "bogus"}} {
		if err := run(context.Background(), func() {}, args, &bytes.Buffer{}, discard); !errors.Is(err, errUsage) {
			t.Errorf("run(%v) = %v, want errUsage", args, err)
		}
	}
	var out bytes.Buffer
	if err := run(context.Background(), func() {}, []string{"version"}, &out, discard); err != nil || out.String() != version+"\n" {
		t.Fatalf("version: %q, %v", out.String(), err)
	}
}

func TestModelsListShowsPullStatus(t *testing.T) {
	var out bytes.Buffer
	args := []string{"models", "list", "--catalog", writeCatalog(t), "--store", t.TempDir()}
	if err := run(context.Background(), func() {}, args, &out, discard); err != nil {
		t.Fatalf("models list: %v", err)
	}
	if !strings.Contains(out.String(), "qwen-chat") || !strings.Contains(out.String(), "not pulled") {
		t.Fatalf("output:\n%s", out.String())
	}
}

func TestModelsPullNeedsTargets(t *testing.T) {
	args := []string{"models", "pull", "--catalog", writeCatalog(t), "--store", t.TempDir()}
	if err := run(context.Background(), func() {}, args, &bytes.Buffer{}, discard); err == nil {
		t.Fatal("models pull without ids or --all succeeded")
	}
}

func TestModelsHandlerListsPulledModels(t *testing.T) {
	cat, err := catalog.Load(writeCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(t.TempDir())
	get := func() []string {
		rec := httptest.NewRecorder()
		modelsHandler(cat, st, func() map[string]string { return map[string]string{"chat": "qwen-chat"} })(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		var resp struct {
			Object string `json:"object"`
			Data   []struct {
				ID      string `json:"id"`
				Created int64  `json:"created"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Object != "list" {
			t.Fatalf("body %q: %v", rec.Body.String(), err)
		}
		var ids []string
		for _, d := range resp.Data {
			if d.Created != 1700000000 {
				t.Errorf("created = %d, want 1700000000", d.Created)
			}
			ids = append(ids, d.ID)
		}
		return ids
	}
	if ids := get(); len(ids) != 0 {
		t.Fatalf("unpulled model listed: %v", ids)
	}
	m, _ := cat.Get("qwen-chat")
	if err := os.MkdirAll(st.Dir(m), 0o755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(store.Manifest{ModelID: m.ID, Repo: m.Source.Repo, Revision: m.Source.Revision, PulledAt: time.Unix(1700000000, 0)})
	if err := os.WriteFile(filepath.Join(st.Dir(m), "manifest.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if ids := get(); len(ids) != 2 || ids[0] != "qwen-chat" || ids[1] != "chat" {
		t.Fatalf("ids = %v, want [qwen-chat chat]", ids)
	}
}

func TestModelsHandlerListsImageModels(t *testing.T) {
	cat, err := catalog.Parse([]byte(imageCatalog))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	modelsHandler(cat, store.New(t.TempDir()), func() map[string]string { return map[string]string{"document": "doc"} })(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if !strings.Contains(rec.Body.String(), `"id":"doc"`) || !strings.Contains(rec.Body.String(), `"id":"document"`) {
		t.Fatalf("body %s: want doc and its alias listed", rec.Body.String())
	}
}

func TestValidateCatalogRejectsAdapterErrors(t *testing.T) {
	reg := adapter.Registry{"llamacpp": llamacpp.Adapter{}}
	cat, err := catalog.Load(writeCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateCatalog(cat, reg, adapter.Params{TotalMiB: 6144}); err != nil {
		t.Fatalf("valid catalog: %v", err)
	}
	// Two include entries: catalog validation accepts it, the adapter does not.
	cat.Models[0].Source.Include = []string{"a.gguf", "b.gguf"}
	if err := validateCatalog(cat, reg, adapter.Params{TotalMiB: 6144}); err == nil || !strings.Contains(err.Error(), "qwen-chat") {
		t.Fatalf("err = %v, want one naming qwen-chat", err)
	}
	cat.Models[0].Source.Include = []string{"a.gguf"}
	if err := validateCatalog(cat, adapter.Registry{}, adapter.Params{TotalMiB: 6144}); err == nil {
		t.Fatal("missing adapter accepted")
	}
	// The dry run has no store: a speaches model is checked, but its missing
	// cache view is not an error.
	asr := catalog.Model{ID: "whisper", Modality: catalog.ModalityASR, Runtime: "speaches",
		Source: catalog.Source{Repo: "Systran/faster-whisper-small", Include: []string{"README.md"}}}
	withASR := &catalog.Catalog{Version: 1, Models: []catalog.Model{asr}}
	sreg := adapter.Registry{"speaches": speaches.Adapter{}}
	if err := validateCatalog(withASR, sreg, adapter.Params{TotalMiB: 6144}); err != nil {
		t.Fatalf("speaches model: %v", err)
	}
	withASR.Models[0].Args = []string{"--port=1"}
	if err := validateCatalog(withASR, sreg, adapter.Params{TotalMiB: 6144}); err == nil || !strings.Contains(err.Error(), "whisper") {
		t.Fatalf("speaches with a bad arg: %v, want an error naming the model", err)
	}
	// standby_mib needs an adapter that can put its runtime to sleep.
	cat.Models[0].StandbyMiB = 100
	if err := validateCatalog(cat, reg, adapter.Params{TotalMiB: 6144}); err == nil || !strings.Contains(err.Error(), "standby") {
		t.Fatalf("err = %v, want a standby error", err)
	}
}

func TestRunRejectsBadArguments(t *testing.T) {
	cat := writeCatalog(t)
	cases := [][]string{
		{"serve", "extra", "--catalog", "x"},
		{"models", "list", "--store", t.TempDir(), "extra"},
		{"models", "pull", "qwen-chat", "--all"},
		{"models", "pull", "--all", "qwen-chat"},
		{"models", "pull", "--catalog", cat, "--store", t.TempDir(), "qwen-chat", "--all"},
		{"models", "swap", "chat", "a"},
		{"models", "activate"},
		{"models", "activate", "a", "--on-demand"},
		{"models", "deactivate"},
		{"models", "deactivate", "--all", "a"},
		{"models", "status", "extra"},
		{"serve", "--instance", "Bad_Name", "--catalog", cat},
	}
	for _, args := range cases {
		err := run(context.Background(), func() {}, args, &bytes.Buffer{}, discard)
		if !errors.Is(err, errUsage) {
			t.Errorf("run(%v) = %v, want errUsage", args, err)
		}
	}
}

func TestHelpPrintsUsage(t *testing.T) {
	for _, a := range []string{"-h", "--help", "help"} {
		var out bytes.Buffer
		if err := run(context.Background(), func() {}, []string{a}, &out, discard); err != nil || out.String() != usage {
			t.Errorf("%s: %q, %v", a, out.String(), err)
		}
	}
}

func TestStoreDirIsAbsolute(t *testing.T) {
	sf := storeFlags{store: ".data/models"}
	dir, err := sf.storeDir()
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(dir) || !strings.HasSuffix(dir, filepath.Join(".data", "models")) {
		t.Fatalf("storeDir = %q, want absolute path ending in .data/models", dir)
	}
}

func TestNewMux(t *testing.T) {
	chat := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	models := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}
	h := newMux(chat, models, nil, true)
	do := func(method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(`{"model":"x"}`)))
		return rec
	}
	if rec := do("GET", "/healthz"); rec.Code != 200 {
		t.Errorf("healthz = %d", rec.Code)
	}
	// With mTLS the health endpoints live on the plain health listener only.
	rec := httptest.NewRecorder()
	newMux(chat, models, nil, false).ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != 404 {
		t.Errorf("healthz with mTLS = %d, want 404", rec.Code)
	}
	if rec := do("GET", "/v1/models"); rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "json") {
		t.Errorf("models = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	for _, rt := range proxy.Routes {
		if rec := do("POST", rt.Path); rec.Code != http.StatusTeapot {
			t.Errorf("POST %s = %d, want the API handler", rt.Path, rec.Code)
		}
	}
	for _, c := range [][2]string{{"GET", "/nope"}, {"GET", "/v1/chat/completions"}, {"POST", "/v1/foo"}, {"POST", "/v1/models/x"},
		{"POST", "/sleep"}, {"POST", "/collective_rpc"}, {"POST", "/v1/chat/completions/"}} {
		rec := do(c[0], c[1])
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if rec.Code != 404 || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Error.Code != "not_found" {
			t.Errorf("%s %s = %d %s", c[0], c[1], rec.Code, rec.Body)
		}
	}
}

// TestServeAdaptersCarryTheDocumentLimits: serve's docling adapter has the
// limits of its flags.
func TestServeAdaptersCarryTheDocumentLimits(t *testing.T) {
	f := serveFlags{maxDocumentMiB: 7, maxDocumentPages: 9}
	if got, want := f.adapters()["docling"], (docling.Adapter{MaxPages: 9, MaxBytes: 7 << 20}); got != want {
		t.Fatalf("docling adapter %+v, want %+v", got, want)
	}
}

// TestBenchTablesInSync keeps the generated benchmark tables in the docs
// equal to what `vramgate bench report --update` renders from the
// committed dev-GPU report.
func TestBenchTablesInSync(t *testing.T) {
	rep, err := readBenchReport("../../docs/benchmarks/dev-gtx1660s.json")
	if err != nil {
		t.Fatal(err)
	}
	for file, sections := range map[string][]string{
		"../../README.md":         {"summary"},
		"../../docs/reference.md": {"summary", "models"},
	} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range sections {
			if !strings.Contains(string(data), "<!-- bench:"+s+":begin -->") {
				t.Errorf("%s has no bench:%s section", file, s)
			}
		}
		got, err := updateSections(string(data), rep)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if got != string(data) {
			t.Errorf("%s: the generated tables differ from docs/benchmarks/dev-gtx1660s.json; run `vramgate bench report --update %s docs/benchmarks/dev-gtx1660s.json`", file, filepath.Base(file))
		}
	}
}
