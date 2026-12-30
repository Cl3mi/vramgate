package docling

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/catalog"
)

const image = "quay.io/docling-project/docling-serve-cu128:v1.39.0@sha256:16085398144b51996062d664a7a2420da80d08d1bcce12b2dac2f5513db8b797"

func model() catalog.Model {
	return catalog.Model{
		ID: "doc", Modality: catalog.ModalityDocument, Runtime: "docling", Image: image,
		VRAMEstimateMiB: 2048, RequestTimeout: 15 * time.Minute, MemoryMiB: 12288,
	}
}

func TestContainerSpec(t *testing.T) {
	spec, err := Adapter{MaxPages: 1000, MaxBytes: 50 << 20}.ContainerSpec(model(), "/unused", adapter.Params{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"docling-serve", "run", "--host", "0.0.0.0", "--port", "5001"}; !slices.Equal(spec.Cmd, want) {
		t.Errorf("cmd %v, want %v", spec.Cmd, want)
	}
	if spec.Image != image || spec.Port != 5001 || !spec.GPU || len(spec.Mounts) != 0 || spec.MemoryMiB != 12288 {
		t.Errorf("spec %+v", spec)
	}
	for _, kv := range []string{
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
		"HF_HUB_OFFLINE=1",
		"DOCLING_SERVE_ARTIFACTS_PATH=/opt/app-root/src/.cache/docling/models",
		"DOCLING_SERVE_LOAD_MODELS_AT_BOOT=true",
		"DOCLING_SERVE_MAX_NUM_PAGES=1000",
		"DOCLING_SERVE_MAX_FILE_SIZE=52428800",
		"DOCLING_SERVE_MAX_SYNC_WAIT=900",
		"DOCLING_SERVE_MAX_DOCUMENT_TIMEOUT=900",
		"DOCLING_SERVE_ENG_LOC_NUM_WORKERS=1",
		"HOME=/tmp",
		"DOCLING_SERVE_SCRATCH_PATH=/tmp/docling",
	} {
		if !slices.Contains(spec.Env, kv) {
			t.Errorf("env lacks %s", kv)
		}
	}
	for _, kv := range spec.Env {
		if strings.HasPrefix(kv, "UVICORN_") || strings.HasPrefix(kv, "OTEL_") {
			t.Errorf("env sets %s", kv)
		}
	}
}

// TestContainerSpecArgs: a catalog setting replaces its default, once.
func TestContainerSpecArgs(t *testing.T) {
	m := model()
	m.Args = []string{"DOCLING_SERVE_ENG_LOC_NUM_WORKERS=2", "DOCLING_SERVE_OCR_BATCH_SIZE=8"}
	spec, err := Adapter{}.ContainerSpec(m, "", adapter.Params{})
	if err != nil {
		t.Fatal(err)
	}
	var workers []string
	for _, kv := range spec.Env {
		if strings.HasPrefix(kv, "DOCLING_SERVE_ENG_LOC_NUM_WORKERS=") {
			workers = append(workers, kv)
		}
	}
	if !slices.Equal(workers, []string{"DOCLING_SERVE_ENG_LOC_NUM_WORKERS=2"}) || !slices.Contains(spec.Env, "DOCLING_SERVE_OCR_BATCH_SIZE=8") {
		t.Errorf("env %v", spec.Env)
	}
	// The zero adapter has the default limits.
	if !slices.Contains(spec.Env, "DOCLING_SERVE_MAX_NUM_PAGES=1000") || !slices.Contains(spec.Env, "DOCLING_SERVE_MAX_FILE_SIZE=52428800") {
		t.Errorf("zero adapter limits: %v", spec.Env)
	}
}

// TestContainerSpecRefusesSecuritySettings: the catalog validates args, but
// the adapter does not rely on it.
func TestContainerSpecRefusesSecuritySettings(t *testing.T) {
	m := model()
	m.Args = []string{"DOCLING_SERVE_ENABLE_REMOTE_SERVICES=true"}
	if _, err := (Adapter{}).ContainerSpec(m, "", adapter.Params{}); err == nil {
		t.Fatal("a security setting in args was accepted")
	}
}
