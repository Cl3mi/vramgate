// Package llamacpp runs GGUF models on the llama.cpp server.
package llamacpp

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
)

const (
	port      = 8080
	modelsDir = "/models"
)

// reservedArg reports whether a catalog arg (compared on the part before "=")
// overrides vramgate's settings (llama-server is last-wins) or makes
// llama-server fetch weights itself, bypassing the verified model store, or
// loosen its network restrictions (private-URL toggles).
func reservedArg(arg string) bool {
	name, _, _ := strings.Cut(arg, "=")
	switch name {
	case "-m", "--model", "--host", "--port", "--offline", "-dr", "--docker-repo", "-mm", "--mmproj",
		"-hft", "--hf-token", "--spec-draft-hf", "-mu", "-mmu",
		"--media-allow-private-urls", "--ui-mcp-proxy-allow-private-urls":
		return true
	}
	return strings.HasPrefix(name, "-hf") || strings.HasPrefix(name, "--hf-") || strings.HasSuffix(name, "-url")
}

// Adapter is the llama.cpp server adapter.
type Adapter struct{}

var _ adapter.Adapter = Adapter{}

// ContainerSpec starts llama-server with every layer offloaded to the GPU,
// and with the multimodal projector if source.include names one (vision
// and OCR models). Catalog args are appended, but flags that vramgate sets
// or that make llama-server fetch weights itself are rejected. Params are
// not used.
func (Adapter) ContainerSpec(m catalog.Model, modelDir string, _ adapter.Params) (backend.Spec, error) {
	gguf, err := modelFile(m.Source.Include)
	if err != nil {
		return backend.Spec{}, fmt.Errorf("model %s: %w", m.ID, err)
	}
	mmproj, err := projectorFile(m.Source.Include)
	if err != nil {
		return backend.Spec{}, fmt.Errorf("model %s: %w", m.ID, err)
	}
	for _, a := range m.Args {
		if reservedArg(a) {
			return backend.Spec{}, fmt.Errorf("model %s: arg %q is set by vramgate", m.ID, a)
		}
	}
	cmd := []string{
		"--model", path.Join(modelsDir, gguf),
		"--host", "0.0.0.0",
		"--port", strconv.Itoa(port),
		"--n-gpu-layers", "999",
		"--offline",
	}
	if mmproj != "" {
		cmd = append(cmd, "--mmproj", path.Join(modelsDir, mmproj))
	}
	return backend.Spec{
		Image:     m.Image,
		Cmd:       append(cmd, m.Args...),
		Env:       []string{"HOME=/tmp"},
		Mounts:    []backend.Mount{{Source: modelDir, Target: modelsDir, ReadOnly: true}},
		GPU:       true,
		Port:      port,
		MemoryMiB: m.MemoryMiB,
	}, nil
}

// Ready uses llama-server's /health, which answers 503 until the model is loaded.
func (Adapter) Ready(ctx context.Context, hc *http.Client, endpoint string) bool {
	return adapter.HealthOK(ctx, hc, endpoint+"/health")
}

// modelFile picks the weights file from the include list. llama.cpp takes
// exactly one model file, so the catalog must name it literally; multimodal
// projector files (see isProjector) are not the model.
func modelFile(include []string) (string, error) {
	var found []string
	for _, p := range include {
		if strings.HasSuffix(p, ".gguf") && !isProjector(p) {
			found = append(found, p)
		}
	}
	if len(found) != 1 || strings.ContainsAny(found[0], "*?[") {
		return "", fmt.Errorf("llamacpp needs exactly one literal .gguf file in source.include, got %v", found)
	}
	if err := checkPath(found[0]); err != nil {
		return "", err
	}
	return found[0], nil
}

// projectorFile picks the multimodal projector (mmproj*.gguf) from the
// include list, or "" if there is none. llama-server takes at most one.
func projectorFile(include []string) (string, error) {
	var found []string
	for _, p := range include {
		if isProjector(p) {
			found = append(found, p)
		}
	}
	switch {
	case len(found) == 0:
		return "", nil
	case len(found) > 1 || strings.ContainsAny(found[0], "*?["):
		return "", fmt.Errorf("llamacpp takes at most one literal mmproj*.gguf file in source.include, got %v", found)
	}
	if err := checkPath(found[0]); err != nil {
		return "", fmt.Errorf("mmproj: %w", err)
	}
	return found[0], nil
}

// isProjector is the one rule for a multimodal projector: a .gguf file whose
// base name starts with "mmproj". modelFile and projectorFile both use it.
func isProjector(p string) bool {
	return strings.HasPrefix(path.Base(p), "mmproj") && strings.HasSuffix(p, ".gguf")
}

// checkPath rejects include entries that would leave the model directory.
func checkPath(f string) error {
	if strings.HasPrefix(f, "/") || strings.Contains(f, `\`) || slices.Contains(strings.Split(f, "/"), "..") {
		return fmt.Errorf("unsafe model path %q", f)
	}
	return nil
}
