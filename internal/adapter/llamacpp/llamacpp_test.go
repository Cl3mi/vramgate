package llamacpp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
)

func model(include ...string) catalog.Model {
	return catalog.Model{
		ID:     "qwen",
		Image:  "ghcr.io/ggml-org/llama.cpp@sha256:abc",
		Source: catalog.Source{Include: include},
		Args:   []string{"--ctx-size", "4096"},
	}
}

func TestContainerSpec(t *testing.T) {
	spec, err := Adapter{}.ContainerSpec(model("qwen-q4_k_m.gguf", "README.md"), "/store/qwen@rev", adapter.Params{TotalMiB: 6144})
	if err != nil {
		t.Fatalf("ContainerSpec: %v", err)
	}
	want := backend.Spec{
		Image: "ghcr.io/ggml-org/llama.cpp@sha256:abc",
		Cmd: []string{"--model", "/models/qwen-q4_k_m.gguf", "--host", "0.0.0.0", "--port", "8080",
			"--n-gpu-layers", "999", "--offline", "--ctx-size", "4096"},
		Env:    []string{"HOME=/tmp"},
		Mounts: []backend.Mount{{Source: "/store/qwen@rev", Target: "/models", ReadOnly: true}},
		GPU:    true,
		Port:   8080,
	}
	if !reflect.DeepEqual(spec, want) {
		t.Fatalf("spec = %+v\nwant %+v", spec, want)
	}
}

func TestContainerSpecPassesMemoryMiB(t *testing.T) {
	m := model("qwen-q4_k_m.gguf")
	m.MemoryMiB = 8192
	spec, err := Adapter{}.ContainerSpec(m, "/store/qwen@rev", adapter.Params{TotalMiB: 6144})
	if err != nil || spec.MemoryMiB != 8192 {
		t.Fatalf("MemoryMiB = %d, %v; want 8192", spec.MemoryMiB, err)
	}
}

func TestContainerSpecNeedsExactlyOneLiteralGGUF(t *testing.T) {
	for _, include := range [][]string{
		nil,
		{"a.gguf", "b.gguf"},
		{"*.gguf"},
	} {
		if _, err := (Adapter{}).ContainerSpec(model(include...), "/d", adapter.Params{}); err == nil {
			t.Errorf("include %v: no error", include)
		}
	}
	if _, err := (Adapter{}).ContainerSpec(model("m.gguf", "mmproj-m.gguf"), "/d", adapter.Params{}); err != nil {
		t.Errorf("mmproj file is the projector, not a second model: %v", err)
	}
}

func TestContainerSpecAddsProjector(t *testing.T) {
	spec, err := Adapter{}.ContainerSpec(model("vl-q4_k_m.gguf", "mmproj-vl-q8_0.gguf"), "/d", adapter.Params{})
	if err != nil {
		t.Fatalf("ContainerSpec: %v", err)
	}
	want := []string{"--model", "/models/vl-q4_k_m.gguf", "--host", "0.0.0.0", "--port", "8080",
		"--n-gpu-layers", "999", "--offline", "--mmproj", "/models/mmproj-vl-q8_0.gguf", "--ctx-size", "4096"}
	if !reflect.DeepEqual(spec.Cmd, want) {
		t.Fatalf("Cmd = %q\nwant %q", spec.Cmd, want)
	}
	for _, include := range [][]string{
		{"m.gguf", "mmproj-a.gguf", "mmproj-b.gguf"},
		{"m.gguf", "mmproj-*.gguf"},
		{"m.gguf", "../mmproj-a.gguf"},
	} {
		if _, err := (Adapter{}).ContainerSpec(model(include...), "/d", adapter.Params{}); err == nil || !strings.Contains(err.Error(), "mmproj") {
			t.Errorf("include %v: err = %v, want a projector error", include, err)
		}
	}
}

func TestProjectorRuleIsTheSameForModelAndProjector(t *testing.T) {
	// A projector whose base name does not start with "mmproj" is a second model file.
	if _, err := (Adapter{}).ContainerSpec(model("m.gguf", "Qwen-VL-mmproj-f16.gguf"), "/d", adapter.Params{}); err == nil {
		t.Error("Qwen-VL-mmproj-f16.gguf was silently ignored")
	}
	// In a subdirectory the base name decides.
	spec, err := Adapter{}.ContainerSpec(model("m.gguf", "sub/mmproj-f16.gguf"), "/d", adapter.Params{})
	if err != nil || !slices.Contains(spec.Cmd, "/models/sub/mmproj-f16.gguf") {
		t.Errorf("sub/mmproj-f16.gguf: %v, %q", err, spec.Cmd)
	}
}

func TestReady(t *testing.T) {
	var ready atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable) // llama.cpp answers 503 while loading
		}
	}))
	defer srv.Close()
	if (Adapter{}).Ready(context.Background(), srv.Client(), srv.URL) {
		t.Fatal("Ready = true while loading")
	}
	ready.Store(true)
	if !(Adapter{}).Ready(context.Background(), srv.Client(), srv.URL) {
		t.Fatal("Ready = false after loading")
	}
}

func TestContainerSpecRejectsReservedArgs(t *testing.T) {
	for _, arg := range []string{"--port", "--port=9000", "--hf-repo=x/y", "-hf", "--model-url=http://x", "-m",
		"-hfd", "-hfrd", "--hf-repo-draft=x", "--spec-draft-hf", "-hft", "--hf-token=t", "--mmproj-url=u", "--offline",
		"-mu", "-mmu", "--media-allow-private-urls", "--ui-mcp-proxy-allow-private-urls", "--mmproj", "-mm=x.gguf", "--model-url", "--mmproj-url"} {
		m := model("m.gguf")
		m.Args = []string{arg, "9000"}
		if _, err := (Adapter{}).ContainerSpec(m, "/d", adapter.Params{}); err == nil {
			t.Errorf("arg %q: no error", arg)
		}
	}
	m := model("m.gguf")
	m.Args = []string{"--ctx-size", "2048", "--flash-attn=on", "--model-draft", "/models/x.gguf", "--temp", "0.5"}
	if _, err := (Adapter{}).ContainerSpec(m, "/d", adapter.Params{}); err != nil {
		t.Errorf("allowed args rejected: %v", err)
	}
}

func TestContainerSpecModelPath(t *testing.T) {
	for _, bad := range []string{"../x.gguf", "/abs.gguf", "a/../b.gguf", `a\b.gguf`} {
		if _, err := (Adapter{}).ContainerSpec(model(bad), "/d", adapter.Params{}); err == nil {
			t.Errorf("path %q: no error", bad)
		}
	}
	spec, err := Adapter{}.ContainerSpec(model("Q4_K_M/model.gguf"), "/d", adapter.Params{})
	if err != nil {
		t.Fatalf("subdirectory: %v", err)
	}
	if spec.Cmd[1] != "/models/Q4_K_M/model.gguf" {
		t.Errorf("model arg = %q", spec.Cmd[1])
	}
}
