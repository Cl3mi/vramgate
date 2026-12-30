package vllm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
)

func model() catalog.Model {
	return catalog.Model{
		ID:              "qwen3-30b",
		Modality:        catalog.ModalityChat,
		Image:           "vllm/vllm-openai@sha256:abc",
		VRAMEstimateMiB: 20000,
	}
}

var env = []string{
	"HOME=/tmp", "XDG_CACHE_HOME=/cache", "HF_HOME=/cache/hf", "HF_HUB_OFFLINE=1", "TRANSFORMERS_OFFLINE=1",
	"HF_HUB_DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1", "VLLM_NO_USAGE_STATS=1",
	"VLLM_CACHE_ROOT=/cache/vllm", "VLLM_CONFIG_ROOT=/cache/vllm-config",
	"TRITON_CACHE_DIR=/cache/triton", "TORCHINDUCTOR_CACHE_DIR=/cache/inductor",
}

func TestContainerSpec(t *testing.T) {
	m := model()
	m.Args = []string{"--max-model-len", "32768"}
	spec, err := Adapter{}.ContainerSpec(m, "/store/qwen3-30b@x", adapter.Params{TotalMiB: 81920, TotalMeasured: true})
	if err != nil {
		t.Fatalf("ContainerSpec: %v", err)
	}
	want := backend.Spec{
		Image: "vllm/vllm-openai@sha256:abc",
		// The catalog args come before vramgate's flags: argparse is
		// last-wins, so vramgate's values cannot be overridden.
		Cmd: []string{
			"/models", "--max-model-len", "32768",
			"--served-model-name", "qwen3-30b", "--host", "0.0.0.0", "--port", "8000",
			"--gpu-memory-utilization", "0.244", // 20000/81920 = 0.24414, rounded down
		},
		Env:    env,
		Mounts: []backend.Mount{{Source: "/store/qwen3-30b@x", Target: "/models", ReadOnly: true}},
		GPU:    true,
		Port:   8000,
		Tmpfs:  map[string]string{"/cache": "8g"},
		ShmMiB: 2048,
	}
	if !reflect.DeepEqual(spec, want) {
		t.Fatalf("spec = %+v\nwant %+v", spec, want)
	}
}

func TestContainerSpecWithStandby(t *testing.T) {
	m := model()
	m.StandbyMiB = 2000
	spec, err := Adapter{}.ContainerSpec(m, "/store/x", adapter.Params{TotalMiB: 81920, TotalMeasured: true})
	if err != nil {
		t.Fatalf("ContainerSpec: %v", err)
	}
	if got := spec.Cmd[len(spec.Cmd)-1]; got != "--enable-sleep-mode" {
		t.Errorf("last arg = %q, want --enable-sleep-mode", got)
	}
	if got := spec.Env[len(spec.Env)-1]; got != "VLLM_SERVER_DEV_MODE=1" {
		t.Errorf("last env = %q, want VLLM_SERVER_DEV_MODE=1", got)
	}
}

func TestContainerSpecErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		args  []string
		total int
		want  string
	}{
		"no GPU total":        {total: 0, want: "GPU total"},
		"estimate over GPU":   {total: 16000, want: "exceeds"},
		"model":               {args: []string{"--model", "x"}, total: 81920, want: "set by vramgate"},
		"utilization =":       {args: []string{"--gpu-memory-utilization=0.9"}, total: 81920, want: "set by vramgate"},
		"underscore spelling": {args: []string{"--gpu_memory_utilization", "0.9"}, total: 81920, want: "set by vramgate"},
		"sleep mode":          {args: []string{"--enable-sleep-mode"}, total: 81920, want: "set by vramgate"},
		"tokenizer":           {args: []string{"--tokenizer=/etc"}, total: 81920, want: "set by vramgate"},
		"remote code":         {args: []string{"--trust-remote-code"}, total: 81920, want: "set by vramgate"},
		"download dir":        {args: []string{"--download-dir", "/tmp"}, total: 81920, want: "set by vramgate"},
		"tiny estimate":       {total: 100000000, want: "too small"},
		"abbreviation":        {args: []string{"--gpu-mem=0.9"}, total: 81920, want: "set by vramgate"},
	} {
		m := model()
		m.Args = tc.args
		_, err := Adapter{}.ContainerSpec(m, "/store/x", adapter.Params{TotalMiB: tc.total, TotalMeasured: true})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestContainerSpecNeedsAMeasuredGPUTotal(t *testing.T) {
	// With --gpu none the total is the VRAM budget: vLLM would take its
	// fraction of the real, larger GPU.
	_, err := Adapter{}.ContainerSpec(model(), "/store/x", adapter.Params{TotalMiB: 61440})
	if err == nil || !strings.Contains(err.Error(), "vLLM needs the GPU's real memory total; it cannot run with --gpu none") {
		t.Fatalf("err = %v, want a refusal to guess the GPU total", err)
	}
}

// TestReservedArgs: every flag that could change what vramgate set, or reach
// beyond the model directory, is refused, in both spellings, and so is any
// abbreviation of a reserved flag (argparse accepts unambiguous prefixes).
func TestReservedArgs(t *testing.T) {
	reserved := []string{
		"--model", "--host", "--port", "--served-model-name", "--gpu-memory-utilization", "--enable-sleep-mode",
		"--download-dir", "--tokenizer", "--trust-remote-code", "--api-key", "--uds", "--kv-cache-memory-bytes",
		"--num-gpu-blocks-override", "--allowed-local-media-path", "--otlp-traces-endpoint", "--kv-events-config", "--config",
		"--ssl-keyfile", "--ssl-certfile", "--ssl-ca-certs", "--ssl-cert-reqs",
		"--tool-server-url", "--some-future-endpoint",
	}
	abbreviations := []string{
		"--gpu-mem", "--served", "--kv-cache-memory", "--num-gpu", "--allowed-local", "--otlp", "--kv-events",
		"--conf", "--ssl", "--api", "--uds", "--enable-sleep", "--trust", "--mod", "--ho", "--po", "--download", "--token",
	}
	for _, name := range append(reserved, abbreviations...) {
		for _, arg := range []string{name, name + "=x", "--" + strings.ReplaceAll(name[2:], "-", "_") + "=x"} {
			m := model()
			m.Args = []string{arg}
			if _, err := (Adapter{}).ContainerSpec(m, "/store/x", adapter.Params{TotalMiB: 81920, TotalMeasured: true}); err == nil || !strings.Contains(err.Error(), "set by vramgate") {
				t.Errorf("arg %q: err = %v, want it refused", arg, err)
			}
		}
	}
	for _, arg := range []string{"--max-model-len", "--max-model-len=4096", "--dtype", "--enable-prefix-caching", "--model-impl", "--quantization", "32768", "0.9"} {
		m := model()
		m.Args = []string{arg}
		if _, err := (Adapter{}).ContainerSpec(m, "/store/x", adapter.Params{TotalMiB: 81920, TotalMeasured: true}); err != nil {
			t.Errorf("arg %q: %v", arg, err)
		}
	}
}

func TestContainerSpecPassesMemoryMiB(t *testing.T) {
	m := model()
	m.MemoryMiB = 40960
	spec, err := Adapter{}.ContainerSpec(m, "/store/x", adapter.Params{TotalMiB: 81920, TotalMeasured: true})
	if err != nil || spec.MemoryMiB != 40960 {
		t.Fatalf("MemoryMiB = %d, %v; want 40960", spec.MemoryMiB, err)
	}
}

// fakeVLLM serves /health and the dev-mode sleep endpoints. Waking takes
// wakePolls polls of /is_sleeping.
type fakeVLLM struct {
	mu        sync.Mutex
	healthy   bool
	devMode   bool
	asleep    bool
	wakePolls int
	fail      bool // sleep and wake_up answer 500
	calls     []string
}

func (f *fakeVLLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	switch {
	case r.URL.Path == "/health":
		if !f.healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	case !f.devMode:
		http.NotFound(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/sleep":
		if f.fail {
			http.Error(w, "engine dead", http.StatusInternalServerError)
			return
		}
		f.asleep = true
		fmt.Fprint(w, `{"status":"sleeping","level":1}`)
	case r.Method == http.MethodPost && r.URL.Path == "/wake_up":
		if f.fail {
			http.Error(w, "engine dead", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, `{"status":"awake","tags":null}`)
	case r.Method == http.MethodGet && r.URL.Path == "/is_sleeping":
		if f.asleep && f.wakePolls > 0 && called(f.calls, "POST /wake_up") {
			f.wakePolls--
			if f.wakePolls == 0 {
				f.asleep = false
			}
		}
		fmt.Fprintf(w, `{"is_sleeping":%t}`, f.asleep)
	default:
		http.NotFound(w, r)
	}
}

func called(calls []string, call string) bool {
	for _, c := range calls {
		if c == call {
			return true
		}
	}
	return false
}

// set changes the fake under its lock.
func (f *fakeVLLM) set(change func(f *fakeVLLM)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

// state reports whether the runtime is asleep and whether call was made.
func (f *fakeVLLM) state(call string) (asleep, made bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asleep, called(f.calls, call)
}

func serve(t *testing.T, f *fakeVLLM) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv
}

func TestReadyAndAsleep(t *testing.T) {
	f := &fakeVLLM{}
	srv := serve(t, f)
	ready := func() bool { return Adapter{}.Ready(context.Background(), srv.Client(), srv.URL) }
	asleep := func() bool { return Adapter{}.Asleep(context.Background(), srv.Client(), srv.URL) }
	if ready() || asleep() {
		t.Fatal("Ready or Asleep while /health fails")
	}
	f.set(func(f *fakeVLLM) { f.healthy = true })
	if !ready() || asleep() {
		t.Fatal("not Ready, or Asleep, without sleep mode (/is_sleeping is 404)")
	}
	f.set(func(f *fakeVLLM) { f.devMode, f.asleep = true, true })
	if ready() || !asleep() {
		t.Fatal("Ready, or not Asleep, while asleep: a runtime found asleep is adopted as sleeping")
	}
	f.set(func(f *fakeVLLM) { f.healthy = false })
	if asleep() {
		t.Fatal("Asleep while /health fails")
	}
	f.set(func(f *fakeVLLM) { f.healthy, f.asleep = true, false })
	if !ready() || asleep() {
		t.Fatal("not Ready, or Asleep, while awake")
	}
}

func TestSleepAndWake(t *testing.T) {
	defer func(d time.Duration) { wakePoll = d }(wakePoll)
	wakePoll = time.Millisecond
	f := &fakeVLLM{healthy: true, devMode: true, wakePolls: 3}
	srv := serve(t, f)
	ctx := context.Background()
	if err := (Adapter{}).Sleep(ctx, srv.Client(), srv.URL); err != nil {
		t.Fatalf("Sleep: %v", err)
	}
	if asleep, made := f.state("POST /sleep?level=1"); !asleep || !made {
		t.Fatalf("after Sleep: asleep %v, POST /sleep?level=1 made %v", asleep, made)
	}
	if err := (Adapter{}).Wake(ctx, srv.Client(), srv.URL); err != nil {
		t.Fatalf("Wake: %v", err)
	}
	if asleep, made := f.state("POST /wake_up"); asleep || !made {
		t.Fatalf("after Wake: asleep %v, POST /wake_up made %v", asleep, made)
	}
}

func TestSleepAndWakeErrors(t *testing.T) {
	defer func(d time.Duration) { wakePoll = d }(wakePoll)
	wakePoll = time.Millisecond
	f := &fakeVLLM{healthy: true, devMode: true, fail: true}
	srv := serve(t, f)
	ctx := context.Background()
	if err := (Adapter{}).Sleep(ctx, srv.Client(), srv.URL); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("Sleep: %v, want the 500", err)
	}
	if err := (Adapter{}).Wake(ctx, srv.Client(), srv.URL); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("Wake: %v, want the 500", err)
	}
	// wake_up answers, but the runtime never wakes.
	f.set(func(f *fakeVLLM) { f.fail, f.asleep, f.wakePolls = false, true, 0 })
	ctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := (Adapter{}).Wake(ctx, srv.Client(), srv.URL); err == nil {
		t.Fatal("Wake returned while still asleep")
	}
}

func TestRewriteSetsTheServedModelName(t *testing.T) {
	m := model()
	body := `{"model":"chat","stream":true,"messages":[{"role":"user","content":"<b>hi</b>"}],"x":{"y": [1, 2]}}`
	for _, route := range []string{"/v1/chat/completions", "/v1/completions"} {
		r := httptest.NewRequest(http.MethodPost, route, strings.NewReader(body))
		up, err := Adapter{}.Rewrite(route, m, r, []byte(body))
		if err != nil {
			t.Fatalf("%s: %v", route, err)
		}
		if up.Path != "" || up.ContentType != "application/json" || up.Response != nil {
			t.Errorf("%s: upstream = %+v, want the route's path, JSON and no response rewrite", route, up)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(up.Body, &got); err != nil {
			t.Fatalf("%s: body %s: %v", route, up.Body, err)
		}
		want := map[string]string{
			"model":    `"qwen3-30b"`,
			"stream":   `true`,
			"messages": `[{"role":"user","content":"<b>hi</b>"}]`,
			"x":        `{"y":[1,2]}`,
		}
		if len(got) != len(want) {
			t.Errorf("%s: body %s, want keys %v", route, up.Body, want)
		}
		for k, v := range want {
			if string(got[k]) != v {
				t.Errorf("%s: %s = %s, want %s", route, k, got[k], v)
			}
		}
	}
}

func TestRewriteLeavesOtherRoutes(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"chat"}`))
	up, err := Adapter{}.Rewrite("/v1/embeddings", model(), r, []byte(`{"model":"chat"}`))
	if err != nil || up.Body != nil || up.Path != "" || up.ContentType != "" || up.Response != nil {
		t.Fatalf("Rewrite = %+v, %v; want the request unchanged", up, err)
	}
}

func TestRewriteRejectsNonObjects(t *testing.T) {
	for _, body := range []string{``, `[]`, `"x"`, `{"model":`} {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		if _, err := (Adapter{}).Rewrite("/v1/chat/completions", model(), r, []byte(body)); err == nil {
			t.Errorf("body %q: no error", body)
		}
	}
}
