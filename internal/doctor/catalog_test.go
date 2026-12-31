package doctor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/state"
)

const checkedCatalog = `
version: 1
gpu: {name: Test GPU, compute: "7.5", vram_mib: 6144}
aliases: {embed: tei}
models:
  - id: tei
    modality: embed
    runtime: tei
    image: ghcr.io/huggingface/text-embeddings-inference:turing-1.10.1@sha256:` + sha + `
    source: {repo: BAAI/bge-small-en-v1.5, revision: 5c38ec7c405ec4b44b94cc5a9bb96e735b38267a, include: [model.safetensors]}
    vram_estimate_mib: 1024
    compute: "7.5"
`

const sha = "da7cd8662ddae9c41ee65f299e043cb808df1874d9f8ffc583444b236911f687"

func parseCatalog(t *testing.T, y string) *catalog.Catalog {
	t.Helper()
	c, err := catalog.Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// byCheck returns the worst result per check name.
func byCheck(rs []Result) map[string]Status {
	rank := map[Status]int{OK: 0, Skip: 0, Warn: 1, Fail: 2}
	out := map[string]Status{}
	for _, r := range rs {
		if s, ok := out[r.Check]; !ok || rank[r.Status] > rank[s] {
			out[r.Check] = r.Status
		}
	}
	return out
}

func TestCatalogChecks(t *testing.T) {
	turing := Target{Name: "Test GPU", Compute: catalog.ComputeCap{Major: 7, Minor: 5}, ComputeKnown: true, VRAMMiB: 6144, BudgetMiB: 5632}
	blackwell := turing
	blackwell.Compute = catalog.ComputeCap{Major: 12}
	noDryRunErr := func(context.Context, *catalog.Catalog, int) error { return nil }
	for _, tc := range []struct {
		name   string
		target Target
		st     state.File
		dryRun func(context.Context, *catalog.Catalog, int) error
		want   map[string]Status
	}{
		{"clean", turing, state.File{}, noDryRunErr, map[string]Status{"dry-run": OK, "compute": OK, "fit": OK, "pickle": OK}},
		{"turing build on blackwell", blackwell, state.File{}, noDryRunErr, map[string]Status{"dry-run": OK, "compute": Fail, "fit": OK, "pickle": OK}},
		{"dry run refuses", turing, state.File{}, func(context.Context, *catalog.Catalog, int) error { return errors.New("model tei: nope") },
			map[string]Status{"dry-run": Fail, "compute": OK, "fit": OK, "pickle": OK}},
		{"compute unknown", Target{VRAMMiB: 6144, BudgetMiB: 5632}, state.File{}, noDryRunErr,
			map[string]Status{"dry-run": OK, "compute": Warn, "fit": OK, "pickle": OK}},
		{"no VRAM figure", Target{Compute: turing.Compute, ComputeKnown: true}, state.File{}, noDryRunErr,
			map[string]Status{"dry-run": OK, "compute": OK, "fit": Skip, "pickle": OK}},
		{"learned VRAM overflows", turing, state.File{LearnedMiB: map[string]int{state.LearnedKey("tei", "5c38ec7c405ec4b44b94cc5a9bb96e735b38267a"): 6000}},
			noDryRunErr, map[string]Status{"dry-run": OK, "compute": OK, "fit": Fail, "pickle": OK}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var total int
			dry := func(ctx context.Context, c *catalog.Catalog, mib int) error {
				total = mib
				return tc.dryRun(ctx, c, mib)
			}
			rs := CatalogChecks(context.Background(), parseCatalog(t, checkedCatalog), tc.target, tc.st, dry)
			if got := byCheck(rs); fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("results %v, want %v: %+v", got, tc.want, rs)
			}
			if total != tc.target.VRAMMiB {
				t.Errorf("dry run with %d MiB, want the target's %d", total, tc.target.VRAMMiB)
			}
			for _, r := range rs {
				if r.Status != OK && r.Status != Skip && r.Fix == "" {
					t.Errorf("%s %s without a fix", r.Check, r.Status)
				}
			}
		})
	}
}

func TestCompareGPU(t *testing.T) {
	declared := &catalog.GPU{Name: "GTX 1660 SUPER", Compute: "7.5", VRAMMiB: 6144}
	for _, tc := range []struct {
		name string
		host gpu.Info
		want Status
		msg  string
	}{
		{"same", gpu.Info{Name: "NVIDIA GeForce GTX 1660 SUPER", ComputeCap: "7.5", MemoryMiB: 6144}, OK, "matches"},
		{"other compute", gpu.Info{Name: "B", ComputeCap: "12.0", MemoryMiB: 97887}, Warn, "compute 7.5"},
		{"less VRAM", gpu.Info{Name: "C", ComputeCap: "7.5", MemoryMiB: 4096}, Warn, "6144 MiB"},
		{"compute unknown", gpu.Info{Name: "D", MemoryMiB: 6144}, Warn, "compute capability"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs := CompareGPU(declared, tc.host)
			if len(rs) != 1 || rs[0].Check != "gpu" || rs[0].Status != tc.want || !strings.Contains(rs[0].Message, tc.msg) {
				t.Fatalf("CompareGPU = %+v, want one gpu %s containing %q", rs, tc.want, tc.msg)
			}
			if tc.want != OK && rs[0].Fix == "" {
				t.Error("no fix")
			}
		})
	}
	if rs := CompareGPU(nil, gpu.Info{}); len(rs) != 0 {
		t.Errorf("no declared GPU: %+v, want none", rs)
	}
}

func TestLoadErrors(t *testing.T) {
	rs := LoadErrors(errors.Join(errors.New("models[0] (a): bad"), errors.New("alias x: unknown")))
	if len(rs) != 2 || rs[0].Check != "catalog" || rs[0].Status != Fail || rs[1].Message != "alias x: unknown" || rs[0].Fix == "" {
		t.Fatalf("LoadErrors = %+v", rs)
	}
	if rs := LoadErrors(errors.New("read catalog: no such file")); len(rs) != 1 {
		t.Fatalf("one error: %+v", rs)
	}
}

func TestCheckCatalogAgainstGPU(t *testing.T) {
	path := writeCatalog(t, checkedCatalog)
	noCompute := writeCatalog(t, strings.Replace(checkedCatalog, "    compute: \"7.5\"\n", "", 1))
	host := func(cc string, mib int) func(context.Context) (gpu.Info, error) {
		return func(context.Context) (gpu.Info, error) {
			return gpu.Info{Name: "host", ComputeCap: cc, MemoryMiB: mib}, nil
		}
	}
	for _, tc := range []struct {
		name   string
		path   string
		gpu    func(context.Context) (gpu.Info, error)
		state  string
		status Status
		msg    string
		dryMiB int
	}{
		{"same GPU", path, host("7.5", 6144), "", OK, "1 model, 1 alias, checked against compute 7.5", 6144},
		{"blackwell host", path, host("12.0", 97887), "", Fail, "tei: its image runs on compute 7.5, the GPU has 12.0", 97887},
		{"GPU not read", path, func(context.Context) (gpu.Info, error) { return gpu.Info{}, errors.New("nvidia-smi: not found") }, "", Warn, "GPU not read", 6144},
		{"no compute in the catalog", noCompute, host("7.5", 6144), "", OK, "1 model", 6144},
		{"missing state file", path, host("7.5", 6144), "/nonexistent/state.json", OK, "1 model", 6144},
		{"bad state file", path, host("7.5", 6144), writeCatalog(t, "{"), Warn, "state", 6144},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dryMiB := -1
			env := &Env{CatalogPath: tc.path, GPU: tc.gpu, StatePath: tc.state, VRAMMarginMiB: 512,
				ValidateCatalog: func(_ context.Context, _ *catalog.Catalog, mib int) error { dryMiB = mib; return nil }}
			expect(t, run(t, checkCatalog, env), tc.status, tc.msg)
			if dryMiB != tc.dryMiB {
				t.Errorf("dry run with %d MiB, want %d", dryMiB, tc.dryMiB)
			}
		})
	}
}
