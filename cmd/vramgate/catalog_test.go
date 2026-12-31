package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Cl3mi/vramgate/internal/gpu"
)

const checkCatalogYAML = `version: 1
gpu: {name: Test GPU, compute: "7.5", vram_mib: 6144}
aliases: {chat: a}
models:
  - id: a
    modality: chat
    runtime: llamacpp
    image: ghcr.io/ggml-org/llama.cpp:server-cuda@sha256:bd2da299042a1d169a7ca237a2a87b99473ee18829c44900518c62cdcde19772
    source: {repo: Qwen/Qwen2.5-0.5B-Instruct-GGUF, revision: 9217f5db79a29953eb74d5343926648285ec7e67, include: [a.gguf]}
    vram_estimate_mib: 3000
    compute: "7.5"
  - id: b
    modality: chat
    runtime: llamacpp
    image: ghcr.io/ggml-org/llama.cpp:server-cuda@sha256:bd2da299042a1d169a7ca237a2a87b99473ee18829c44900518c62cdcde19772
    source: {repo: Qwen/Qwen2.5-1.5B-Instruct-GGUF, revision: 91cad51170dc346986eccefdc2dd33a9da36ead9, include: [b.gguf]}
    vram_estimate_mib: 3000
    compute: "7.5"
`

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCatalogCheckCommand(t *testing.T) {
	good := writeFile(t, "c.yaml", checkCatalogYAML)
	pinned := writeFile(t, "state.json", `{"version": 1, "modes": {"a": "pinned", "b": "pinned"}}`)
	blackwell := gpu.NewFake(97887)
	blackwell.SetInfo(gpu.Info{Name: "Blackwell", ComputeCap: "12.0", MemoryMiB: 97887, Driver: "580"})
	for _, tc := range []struct {
		name string
		args []string
		gpu  gpu.GPU
		code int
		want []string
	}{
		{"declared", []string{"--catalog", good}, nil, 0, []string{"ok    dry-run", "ok    compute", "ok    fit", "aliases: 1 models, 3000 of 5632 MiB: resident", "ok    pickle"}},
		{"no gpu block", []string{"--catalog", writeFile(t, "n.yaml", strings.Replace(checkCatalogYAML, "gpu: {name: Test GPU, compute: \"7.5\", vram_mib: 6144}\n", "", 1))}, nil, 2, nil},
		{"broken", []string{"--catalog", writeFile(t, "b.yaml", "version: 2\nmodels:\n  - id: Bad\n")}, nil, 2, []string{"fail  catalog", "unsupported catalog version", "invalid id"}},
		{"host", []string{"--catalog", good, "--host"}, blackwell, 2, []string{"warn  gpu", "fail  compute", "a: its image runs on compute 7.5, the GPU has 12.0"}},
		{"host without info", []string{"--catalog", good, "--host"}, gpu.NewFake(6144), 2, []string{"fail  gpu"}},
		{"pinned overflow", []string{"--catalog", good, "--state", pinned}, nil, 2, []string{"fail  fit", "pinned a, b (6000 MiB)"}},
		{"explicit budget", []string{"--catalog", good, "--vram-budget-mib", "2000"}, nil, 2, []string{"a needs 3000 MiB, the budget is 2000 MiB"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.gpu != nil {
				orig := newGPU
				newGPU = func(int) gpu.GPU { return tc.gpu }
				t.Cleanup(func() { newGPU = orig })
			}
			var out bytes.Buffer
			err := run(context.Background(), func() {}, append([]string{"catalog", "check"}, tc.args...), &out, discard)
			if exitCode(err) != tc.code {
				t.Fatalf("exit %d (%v), want %d:\n%s", exitCode(err), err, tc.code, out.String())
			}
			for _, w := range tc.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, out.String())
				}
			}
		})
	}
	var out bytes.Buffer
	if err := run(context.Background(), func() {}, []string{"catalog"}, &out, discard); exitCode(err) != 2 {
		t.Errorf("catalog without a subcommand: exit %d (%v), want 2", exitCode(err), err)
	}
}
