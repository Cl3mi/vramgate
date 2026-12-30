// Package vllm runs chat and OCR models on vLLM (prod). vLLM's sleep mode
// gives the scheduler a warm standby (adapter.Sleeper).
package vllm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
)

const (
	port      = 8000
	modelsDir = "/models"
	cacheDir  = "/cache"
)

// wakePoll is how often Wake checks whether the runtime is awake.
var wakePoll = 500 * time.Millisecond

// reservedFlags are the long flags vramgate sets, or that would point vLLM
// at files, sockets or services outside the verified model directory, or run
// code shipped with the model.
var reservedFlags = []string{
	"--model", "--host", "--port", "--served-model-name", "--gpu-memory-utilization",
	"--enable-sleep-mode", "--download-dir", "--tokenizer", "--trust-remote-code",
	"--api-key", "--uds", "--kv-cache-memory-bytes", "--num-gpu-blocks-override",
	"--allowed-local-media-path", "--otlp-traces-endpoint", "--kv-events-config", "--config",
}

// reservedArg reports whether a catalog arg (compared on the part before
// "=", with vLLM's underscore spelling folded to dashes) is a reserved flag,
// an abbreviation of one (argparse accepts any unambiguous prefix of a long
// flag), any --ssl-* flag, or a flag naming a URL or endpoint. Only full
// names can be matched against the last two patterns.
func reservedArg(arg string) bool {
	name, _, _ := strings.Cut(arg, "=")
	name = strings.ReplaceAll(name, "_", "-")
	if !strings.HasPrefix(name, "--") {
		return false
	}
	if strings.HasPrefix(name, "--ssl") || strings.HasSuffix(name, "-url") || strings.HasSuffix(name, "-endpoint") {
		return true
	}
	return slices.ContainsFunc(reservedFlags, func(flag string) bool { return strings.HasPrefix(flag, name) })
}

// Adapter is the vLLM adapter. vLLM speaks the OpenAI API, but knows the
// model only by its --served-model-name, the catalog id: requests get the id
// in place of the alias they may name.
type Adapter struct{}

var (
	_ adapter.Adapter  = Adapter{}
	_ adapter.Sleeper  = Adapter{}
	_ adapter.Rewriter = Adapter{}
)

// ContainerSpec runs `vllm serve` (the image's entrypoint) on the verified
// model directory. vLLM sizes its KV cache from --gpu-memory-utilization, a
// fraction of the whole GPU: it is the catalog estimate over the GPU total
// (p.TotalMiB), rounded down to 3 decimals, so vLLM stays within what the
// scheduler reserves. The total must be measured: with --gpu none it is the
// budget, and the fraction of the real, larger GPU would exceed the
// reservation. A model with standby_mib gets sleep mode and the
// dev-mode endpoints that drive it (/sleep, /wake_up, /is_sleeping); the
// gateway never routes to them. Caches go to a tmpfs, telemetry is off.
func (Adapter) ContainerSpec(m catalog.Model, modelDir string, p adapter.Params) (backend.Spec, error) {
	if !p.TotalMeasured {
		return backend.Spec{}, fmt.Errorf("model %s: vLLM needs the GPU's real memory total; it cannot run with --gpu none", m.ID)
	}
	if p.TotalMiB <= 0 {
		return backend.Spec{}, fmt.Errorf("model %s: the GPU total is unknown", m.ID)
	}
	if m.VRAMEstimateMiB > p.TotalMiB {
		return backend.Spec{}, fmt.Errorf("model %s: vram_estimate_mib %d exceeds the GPU total of %d MiB", m.ID, m.VRAMEstimateMiB, p.TotalMiB)
	}
	for _, a := range m.Args {
		if reservedArg(a) {
			return backend.Spec{}, fmt.Errorf("model %s: arg %q is set by vramgate", m.ID, a)
		}
	}
	util := math.Floor(float64(m.VRAMEstimateMiB)*1000/float64(p.TotalMiB)) / 1000
	if util <= 0 {
		return backend.Spec{}, fmt.Errorf("model %s: vram_estimate_mib %d is too small for a GPU of %d MiB (--gpu-memory-utilization would be 0)", m.ID, m.VRAMEstimateMiB, p.TotalMiB)
	}
	// The catalog args come first and vramgate's flags last: argparse is
	// last-wins, so nothing in the catalog can override them.
	cmd := slices.Concat([]string{modelsDir}, m.Args, []string{
		"--served-model-name", m.ID,
		"--host", "0.0.0.0",
		"--port", strconv.Itoa(port),
		"--gpu-memory-utilization", strconv.FormatFloat(util, 'f', 3, 64),
	})
	env := []string{
		"HOME=/tmp", "XDG_CACHE_HOME=" + cacheDir, "HF_HOME=" + cacheDir + "/hf", "HF_HUB_OFFLINE=1", "TRANSFORMERS_OFFLINE=1",
		"HF_HUB_DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1", "VLLM_NO_USAGE_STATS=1",
		"VLLM_CACHE_ROOT=" + cacheDir + "/vllm", "VLLM_CONFIG_ROOT=" + cacheDir + "/vllm-config",
		"TRITON_CACHE_DIR=" + cacheDir + "/triton", "TORCHINDUCTOR_CACHE_DIR=" + cacheDir + "/inductor",
	}
	if m.StandbyMiB > 0 {
		cmd = append(cmd, "--enable-sleep-mode")
		env = append(env, "VLLM_SERVER_DEV_MODE=1")
	}
	return backend.Spec{
		Image:     m.Image,
		Cmd:       cmd,
		Env:       env,
		Mounts:    []backend.Mount{{Source: modelDir, Target: modelsDir, ReadOnly: true}},
		GPU:       true,
		Port:      port,
		Tmpfs:     map[string]string{cacheDir: "8g"}, // compile caches; memory is used only as filled
		ShmMiB:    2048,
		MemoryMiB: m.MemoryMiB,
	}, nil
}

// Rewrite sets the "model" of a completion request to m.ID, the name vLLM
// serves the model under; vLLM answers 404 for any other, such as an alias.
// The other keys keep their values (re-encoded compactly). The response is
// passed through unchanged, so streams stay unbuffered.
func (Adapter) Rewrite(route string, m catalog.Model, _ *http.Request, body []byte) (adapter.Upstream, error) {
	if route != "/v1/chat/completions" && route != "/v1/completions" {
		return adapter.Upstream{}, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return adapter.Upstream{}, errors.New("request body must be a JSON object")
	}
	id, _ := json.Marshal(m.ID) // a string: cannot fail
	fields["model"] = id
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false) // keep the client's text as it is
	if err := enc.Encode(fields); err != nil {
		return adapter.Upstream{}, fmt.Errorf("encode request: %w", err)
	}
	return adapter.Upstream{Body: bytes.TrimSuffix(out.Bytes(), []byte("\n")), ContentType: "application/json"}, nil
}

// Ready is true once /health answers 200 and the runtime is not asleep. A
// runtime without sleep mode has no /is_sleeping (404) and counts as awake.
// A runtime found asleep at startup is not ready but Asleep: the Manager
// adopts it as sleeping.
func (Adapter) Ready(ctx context.Context, hc *http.Client, endpoint string) bool {
	if !adapter.HealthOK(ctx, hc, endpoint+"/health") {
		return false
	}
	asleep, err := isSleeping(ctx, hc, endpoint)
	return err == nil && !asleep
}

// Asleep is true when /health answers 200 and /is_sleeping says asleep.
func (Adapter) Asleep(ctx context.Context, hc *http.Client, endpoint string) bool {
	if !adapter.HealthOK(ctx, hc, endpoint+"/health") {
		return false
	}
	asleep, err := isSleeping(ctx, hc, endpoint)
	return err == nil && asleep
}

// Sleep puts the runtime to sleep, level 1: the weights move to CPU memory
// and the KV cache is dropped. It returns once vLLM is asleep.
func (Adapter) Sleep(ctx context.Context, hc *http.Client, endpoint string) error {
	return post(ctx, hc, endpoint+"/sleep?level=1")
}

// Wake wakes the runtime up and waits until it is awake and healthy.
func (Adapter) Wake(ctx context.Context, hc *http.Client, endpoint string) error {
	if err := post(ctx, hc, endpoint+"/wake_up"); err != nil {
		return err
	}
	tick := time.NewTicker(wakePoll)
	defer tick.Stop()
	for {
		asleep, err := isSleeping(ctx, hc, endpoint)
		if err == nil && !asleep && adapter.HealthOK(ctx, hc, endpoint+"/health") {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the runtime to wake up: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

// isSleeping asks GET /is_sleeping. A 404 (sleep mode off) means awake.
func isSleeping(ctx context.Context, hc *http.Client, endpoint string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/is_sleeping", nil)
	if err != nil {
		return false, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotFound:
		return false, nil
	case http.StatusOK:
	default:
		return false, fmt.Errorf("GET /is_sleeping: %s", resp.Status)
	}
	var body struct {
		IsSleeping bool `json:"is_sleeping"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body); err != nil {
		return false, fmt.Errorf("GET /is_sleeping: %w", err)
	}
	return body.IsSleeping, nil
}

// post sends an empty POST and wants 200.
func post(ctx context.Context, hc *http.Client, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("POST %s: %s: %s", req.URL.Path, resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}
