// Package speaches runs speech-to-text (faster-whisper) models on the
// speaches server.
package speaches

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/store"
)

const (
	port   = 8000
	hubDir = "/hub"
	// imageGroup is the image's ubuntu group. The virtualenv with uvicorn
	// lives under /home/ubuntu, which is mode 0750, so the runtime's fixed
	// non-root user needs this group to reach it.
	imageGroup = 1000
)

// settingArg is the only kind of catalog arg speaches takes: a Whisper
// setting as an environment variable (speaches reads its configuration
// from the environment), e.g. WHISPER__COMPUTE_TYPE=int8.
var settingArg = regexp.MustCompile(`^WHISPER__[A-Z0-9_]+=.*$`)

// Adapter is the speaches adapter. speaches finds models only in a Hugging
// Face cache, so it gets the store's cache view of the model (store.HubDir),
// read-only and offline. Requests name the model by its repo id there.
type Adapter struct{}

var (
	_ adapter.Adapter  = Adapter{}
	_ adapter.Rewriter = Adapter{}
)

// ContainerSpec runs the image's own command (uvicorn) configured through
// the environment: the cache view at /hub, offline, no web UI, no telemetry,
// and the model kept in memory for the life of the container. It fails with
// adapter.ErrIncompleteStore if the model was pulled before the store built
// cache views. Params are not used.
func (Adapter) ContainerSpec(m catalog.Model, modelDir string, _ adapter.Params) (backend.Spec, error) {
	for _, a := range m.Args {
		if !settingArg.MatchString(a) {
			return backend.Spec{}, fmt.Errorf("model %s: arg %q: speaches takes only WHISPER__<SETTING>=<value>", m.ID, a)
		}
	}
	hub := store.HubViewDir(modelDir)
	if _, err := os.Stat(filepath.Join(hub, store.HubRepoDir(m.Source.Repo), "refs", "main")); err != nil {
		return backend.Spec{}, fmt.Errorf("model %s: %w: no Hugging Face cache view (re-run `vramgate models pull %s`)",
			m.ID, adapter.ErrIncompleteStore, m.ID)
	}
	env := []string{
		"HOME=/tmp", "XDG_CACHE_HOME=/tmp/.cache", "HF_HOME=/tmp/hf", "HF_HUB_CACHE=" + hubDir,
		"HF_HUB_OFFLINE=1", "HF_HUB_DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1", "GRADIO_ANALYTICS_ENABLED=False",
		"UVICORN_HOST=0.0.0.0", "UVICORN_PORT=" + strconv.Itoa(port),
		"ENABLE_UI=false", "STT_MODEL_TTL=-1", "LOG_LEVEL=info",
	}
	return backend.Spec{
		Image:     m.Image,
		Env:       append(env, m.Args...),
		Mounts:    []backend.Mount{{Source: hub, Target: hubDir, ReadOnly: true}},
		Groups:    []int{imageGroup},
		GPU:       true,
		Port:      port,
		MemoryMiB: m.MemoryMiB,
	}, nil
}

// Ready uses speaches' /health. speaches loads the model on the first
// request, not at startup.
func (Adapter) Ready(ctx context.Context, hc *http.Client, endpoint string) bool {
	return adapter.HealthOK(ctx, hc, endpoint+"/health")
}

// Rewrite replaces the multipart "model" field of a transcription, the
// catalog id or alias, with the repo id speaches knows the model by. Every
// other part is copied unchanged.
func (Adapter) Rewrite(route string, m catalog.Model, r *http.Request, body []byte) (adapter.Upstream, error) {
	if route != "/v1/audio/transcriptions" {
		return adapter.Upstream{}, nil
	}
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || params["boundary"] == "" {
		return adapter.Upstream{}, errors.New("request body must be multipart/form-data")
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var out bytes.Buffer
	mw := multipart.NewWriter(&out)
	for {
		part, err := mr.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return adapter.Upstream{}, fmt.Errorf("invalid multipart body: %w", err)
		}
		w, err := mw.CreatePart(part.Header)
		if err != nil {
			return adapter.Upstream{}, err
		}
		if part.FormName() == "model" && part.FileName() == "" {
			_, err = io.WriteString(w, m.Source.Repo)
		} else {
			_, err = io.Copy(w, part)
		}
		if err != nil {
			return adapter.Upstream{}, fmt.Errorf("invalid multipart body: %w", err)
		}
	}
	if err := mw.Close(); err != nil {
		return adapter.Upstream{}, err
	}
	return adapter.Upstream{Body: out.Bytes(), ContentType: mw.FormDataContentType()}, nil
}
