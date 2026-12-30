package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/adapter/docling"
	"github.com/Cl3mi/vramgate/internal/adapter/llamacpp"
	"github.com/Cl3mi/vramgate/internal/adapter/speaches"
	"github.com/Cl3mi/vramgate/internal/adapter/tei"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/store"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name      string
		args, env []string
		port      int
		token     time.Duration
	}{
		{"default", nil, nil, 8000, 0},
		{"--port n", []string{"--model", "/m/x.gguf", "--port", "8080", "--offline"}, []string{"UVICORN_PORT=9"}, 8080, 0},
		{"--port=n", []string{"--port=9090"}, nil, 9090, 0},
		{"uvicorn", []string{"--unknown"}, []string{"UVICORN_HOST=0.0.0.0", "UVICORN_PORT=8001"}, 8001, 0},
		{"fake env", nil, []string{"FAKE_TOKEN_DELAY=5ms"}, 8000, 5 * time.Millisecond},
		{"arg wins over env", []string{"FAKE_TOKEN_DELAY=7ms"}, []string{"FAKE_TOKEN_DELAY=5ms"}, 8000, 7 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			port, cfg, err := parse(tt.args, tt.env)
			if err != nil || port != tt.port || cfg.TokenDelay != tt.token {
				t.Fatalf("parse = %d, %+v, %v; want port %d, token delay %v", port, cfg, err, tt.port, tt.token)
			}
		})
	}
	for _, bad := range [][]string{{"--port"}, {"--port", "x"}, {"--port=0"}, {"--port", "70000"}, {"FAKE_LOAD_DELAY=soon"}} {
		if _, _, err := parse(bad, nil); err == nil {
			t.Errorf("parse(%q) accepted", bad)
		}
	}
	if _, _, err := parse(nil, []string{"UVICORN_PORT=port"}); err == nil {
		t.Error("bad UVICORN_PORT accepted")
	}
}

// TestParseUnderAdapters runs the container spec of every model in the
// compose test catalog through parse: the fake must listen where the real
// adapter expects the runtime.
func TestParseUnderAdapters(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "..", "compose", "catalog.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	reg := adapter.Registry{"llamacpp": llamacpp.Adapter{}, "tei": tei.Adapter{}, "speaches": speaches.Adapter{}, "docling": docling.Adapter{}}
	var runtimes []string
	for _, m := range cat.Models {
		modelDir := filepath.Join(t.TempDir(), m.ID)
		// speaches starts only with a Hugging Face cache view of the model.
		refs := filepath.Join(store.HubViewDir(modelDir), store.HubRepoDir(m.Source.Repo), "refs")
		if err := os.MkdirAll(refs, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(refs, "main"), []byte(m.Source.Revision), 0o644); err != nil {
			t.Fatal(err)
		}
		a, err := reg.For(m)
		if err != nil {
			t.Fatal(err)
		}
		spec, err := a.ContainerSpec(m, modelDir, adapter.Params{TotalMiB: 8192})
		if err != nil {
			t.Fatalf("%s: %v", m.ID, err)
		}
		port, _, err := parse(spec.Cmd, spec.Env)
		if err != nil || port != spec.Port {
			t.Errorf("%s (%s): port %d, %v; the adapter expects %d", m.ID, m.Runtime, port, err, spec.Port)
		}
		if !slices.Contains(runtimes, m.Runtime) {
			runtimes = append(runtimes, m.Runtime)
		}
	}
	if want := []string{"llamacpp", "tei", "speaches", "docling"}; !slices.Equal(runtimes, want) {
		t.Errorf("runtimes %v, want %v", runtimes, want)
	}
}

func TestParseTakesFakeArgsFromTheCatalog(t *testing.T) {
	cat, err := catalog.Load(filepath.Join("..", "..", "..", "compose", "catalog.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m, _ := cat.Get("fake-chat")
	spec, err := llamacpp.Adapter{}.ContainerSpec(m, "/store/fake-chat", adapter.Params{TotalMiB: 8192})
	if err != nil {
		t.Fatal(err)
	}
	if _, cfg, err := parse(spec.Cmd, spec.Env); err != nil || cfg.TokenDelay != 50*time.Millisecond {
		t.Fatalf("token delay %v, %v; want the catalog's FAKE_TOKEN_DELAY=50ms", cfg.TokenDelay, err)
	}
}
