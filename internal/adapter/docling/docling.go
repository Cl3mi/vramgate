// Package docling runs document conversion (layout, tables, OCR) on
// docling-serve, behind a Mistral-compatible /v1/ocr.
package docling

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
)

const (
	port = 5001
	// artifactsDir holds the models baked into the image.
	artifactsDir = "/opt/app-root/src/.cache/docling/models"

	// DefaultMaxPages and DefaultMaxBytes are the limits of the zero
	// Adapter: Mistral's OCR limits.
	DefaultMaxPages = 1000
	DefaultMaxBytes = 50 << 20
)

// tuning are the settings a catalog entry may set (catalog validates the
// same list); every other docling-serve setting is fixed below.
var tuning = regexp.MustCompile(`^DOCLING_SERVE_(ENG_LOC_NUM_WORKERS|OCR_BATCH_SIZE|LAYOUT_BATCH_SIZE|TABLE_BATCH_SIZE|QUEUE_MAX_SIZE)=.+$`)

// Adapter is the docling adapter. Its weights are in the image (catalog
// Model.InImage): there is no store directory to mount. MaxPages and
// MaxBytes bound one document (0: the defaults); docling-serve refuses a
// longer or larger one before converting it.
type Adapter struct {
	MaxPages int
	MaxBytes int64
}

var (
	_ adapter.Adapter  = Adapter{}
	_ adapter.Rewriter = Adapter{}
)

func (a Adapter) maxPages() int {
	if a.MaxPages > 0 {
		return a.MaxPages
	}
	return DefaultMaxPages
}

func (a Adapter) maxBytes() int64 {
	if a.MaxBytes > 0 {
		return a.MaxBytes
	}
	return DefaultMaxBytes
}

// ContainerSpec runs docling-serve on port 5001, offline, with the models
// of the image loaded at startup, one worker (one copy of the models in
// VRAM) unless the catalog says otherwise, and everything that could reach
// out or load other code off: remote services (VLM and picture description
// APIs), external plugins, custom model configurations, the UI, the API
// docs, the management endpoints and artifact storage. Requests are
// synchronous: the sync wait and the document timeout are the model's
// request timeout. modelDir and Params are not used.
func (a Adapter) ContainerSpec(m catalog.Model, _ string, _ adapter.Params) (backend.Spec, error) {
	timeout := strconv.Itoa(int(m.RequestTimeout.Seconds()))
	env := []string{
		"HOME=/tmp", "XDG_CACHE_HOME=/tmp/.cache", "HF_HOME=/tmp/hf", "TORCH_HOME=/tmp/torch",
		"HF_HUB_OFFLINE=1", "HF_HUB_DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1",
		"DOCLING_SERVE_ARTIFACTS_PATH=" + artifactsDir,
		"DOCLING_SERVE_SCRATCH_PATH=/tmp/docling",
		"DOCLING_SERVE_LOAD_MODELS_AT_BOOT=true",
		"DOCLING_SERVE_ENABLE_REMOTE_SERVICES=false",
		"DOCLING_SERVE_ALLOW_EXTERNAL_PLUGINS=false",
		"DOCLING_SERVE_ALLOW_CUSTOM_VLM_CONFIG=false",
		"DOCLING_SERVE_ALLOW_CUSTOM_PICTURE_DESCRIPTION_CONFIG=false",
		"DOCLING_SERVE_ALLOW_CUSTOM_CODE_FORMULA_CONFIG=false",
		"DOCLING_SERVE_ALLOW_CUSTOM_CHART_EXTRACTION_CONFIG=false",
		"DOCLING_SERVE_ALLOW_CUSTOM_TABLE_STRUCTURE_CONFIG=false",
		"DOCLING_SERVE_ALLOW_CUSTOM_LAYOUT_CONFIG=false",
		"DOCLING_SERVE_ALLOW_CUSTOM_PICTURE_CLASSIFICATION_CONFIG=false",
		"DOCLING_SERVE_ALLOW_CUSTOM_OCR_CONFIG=false",
		"DOCLING_SERVE_ENABLE_UI=false",
		"DOCLING_SERVE_ENABLE_API_DOCS=false",
		"DOCLING_SERVE_ENABLE_MANAGEMENT_ENDPOINTS=false",
		"DOCLING_SERVE_ARTIFACT_STORAGE_ENABLED=false",
		"DOCLING_SERVE_MAX_NUM_PAGES=" + strconv.Itoa(a.maxPages()),
		"DOCLING_SERVE_MAX_FILE_SIZE=" + strconv.FormatInt(a.maxBytes(), 10),
		"DOCLING_SERVE_MAX_SYNC_WAIT=" + timeout,
		"DOCLING_SERVE_MAX_DOCUMENT_TIMEOUT=" + timeout,
		"DOCLING_SERVE_ENG_LOC_NUM_WORKERS=1",
	}
	for _, arg := range m.Args {
		if !tuning.MatchString(arg) {
			return backend.Spec{}, fmt.Errorf("model %s: arg %q: docling takes only its tuning settings (DOCLING_SERVE_<SETTING>=<value>)", m.ID, arg)
		}
		key, _, _ := strings.Cut(arg, "=")
		replaced := false
		for i, kv := range env {
			if strings.HasPrefix(kv, key+"=") {
				env[i], replaced = arg, true
			}
		}
		if !replaced {
			env = append(env, arg)
		}
	}
	return backend.Spec{
		Image:     m.Image,
		Cmd:       []string{"docling-serve", "run", "--host", "0.0.0.0", "--port", strconv.Itoa(port)},
		Env:       env,
		GPU:       true,
		Port:      port,
		MemoryMiB: m.MemoryMiB,
	}, nil
}

// Ready uses docling-serve's /health, which answers only once the models
// are loaded.
func (Adapter) Ready(ctx context.Context, hc *http.Client, endpoint string) bool {
	return adapter.HealthOK(ctx, hc, endpoint+"/health")
}
