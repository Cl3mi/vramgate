// Package llamacpp runs GGUF models on the llama.cpp server.
package llamacpp

import (
	"context"
	"fmt"
	"net/http"
	"path"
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

// Adapter is the llama.cpp server adapter.
type Adapter struct{}

var _ adapter.Adapter = Adapter{}

// ContainerSpec starts llama-server with every layer offloaded to the GPU.
// Catalog args are appended, so they can override the defaults.
func (Adapter) ContainerSpec(m catalog.Model, modelDir string) (backend.Spec, error) {
	gguf, err := modelFile(m.Source.Include)
	if err != nil {
		return backend.Spec{}, fmt.Errorf("model %s: %w", m.ID, err)
	}
	cmd := []string{
		"--model", path.Join(modelsDir, gguf),
		"--host", "0.0.0.0",
		"--port", strconv.Itoa(port),
		"--n-gpu-layers", "999",
	}
	return backend.Spec{
		Image:  m.Image,
		Cmd:    append(cmd, m.Args...),
		Env:    []string{"HOME=/tmp"},
		Mounts: []backend.Mount{{Source: modelDir, Target: modelsDir, ReadOnly: true}},
		GPU:    true,
		Port:   port,
	}, nil
}

// Ready uses llama-server's /health, which answers 503 until the model is loaded.
func (Adapter) Ready(ctx context.Context, hc *http.Client, endpoint string) bool {
	return adapter.HealthOK(ctx, hc, endpoint+"/health")
}

// modelFile picks the weights file from the include list. llama.cpp takes
// exactly one model file, so the catalog must name it literally; multimodal
// projector files (mmproj) are not the model.
func modelFile(include []string) (string, error) {
	var found []string
	for _, p := range include {
		if strings.HasSuffix(p, ".gguf") && !strings.Contains(p, "mmproj") {
			found = append(found, p)
		}
	}
	if len(found) != 1 || strings.ContainsAny(found[0], "*?[") {
		return "", fmt.Errorf("llamacpp needs exactly one literal .gguf file in source.include, got %v", found)
	}
	return found[0], nil
}
