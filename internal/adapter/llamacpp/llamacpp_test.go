package llamacpp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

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
	spec, err := Adapter{}.ContainerSpec(model("qwen-q4_k_m.gguf", "README.md"), "/store/qwen@rev")
	if err != nil {
		t.Fatalf("ContainerSpec: %v", err)
	}
	want := backend.Spec{
		Image: "ghcr.io/ggml-org/llama.cpp@sha256:abc",
		Cmd: []string{"--model", "/models/qwen-q4_k_m.gguf", "--host", "0.0.0.0", "--port", "8080",
			"--n-gpu-layers", "999", "--ctx-size", "4096"},
		Env:    []string{"HOME=/tmp"},
		Mounts: []backend.Mount{{Source: "/store/qwen@rev", Target: "/models", ReadOnly: true}},
		GPU:    true,
		Port:   8080,
	}
	if !reflect.DeepEqual(spec, want) {
		t.Fatalf("spec = %+v\nwant %+v", spec, want)
	}
}

func TestContainerSpecNeedsExactlyOneLiteralGGUF(t *testing.T) {
	for _, include := range [][]string{
		nil,
		{"a.gguf", "b.gguf"},
		{"*.gguf"},
	} {
		if _, err := (Adapter{}).ContainerSpec(model(include...), "/d"); err == nil {
			t.Errorf("include %v: no error", include)
		}
	}
	if _, err := (Adapter{}).ContainerSpec(model("m.gguf", "mmproj-m.gguf"), "/d"); err != nil {
		t.Errorf("mmproj file should be ignored: %v", err)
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
