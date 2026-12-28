// Package integration runs the scheduler, the proxy and fake runtimes
// together, without Docker or a GPU.
package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/scheduler"
	"github.com/Cl3mi/vramgate/internal/state"
	"github.com/Cl3mi/vramgate/internal/store"
)

const rev = "0123456789012345678901234567890123456789"

// uploadLimit is the stack's limit for multipart uploads.
const uploadLimit = 1 << 20

type stack struct {
	t     testing.TB
	cfg   scheduler.Config
	be    *memBackend
	gpu   *gpu.Fake
	mgr   *scheduler.Manager
	front *httptest.Server
}

// defaultArgs are the fake runtime's settings unless a test sets others.
var defaultArgs = []string{"FAKE_LOAD_DELAY=50ms", "FAKE_TOKEN_DELAY=10ms", "FAKE_VRAM_MIB=900"}

// fakeModel returns a catalog entry for the stack: estimate 1000 MiB,
// default fake settings.
func fakeModel(id string, modality catalog.Modality, runtime string) catalog.Model {
	return catalog.Model{
		ID: id, Modality: modality, Runtime: runtime, Image: "fake@sha256:x", VRAMEstimateMiB: 1000, Args: defaultArgs,
		Source:      catalog.Source{Repo: "org/" + id, Revision: rev},
		LoadTimeout: 2 * time.Second, RequestTimeout: 30 * time.Second, MaxQueue: 32, QueueTimeout: 5 * time.Second,
	}
}

// newStack serves models a, b and c (estimate 1000 MiB each) behind the
// proxy, with alias chat -> a. args sets the fake runtime's settings per
// model; models missing from args use defaults.
func newStack(t testing.TB, budget int, args map[string][]string) *stack {
	t.Helper()
	var models []catalog.Model
	for _, id := range []string{"a", "b", "c"} {
		m := fakeModel(id, catalog.ModalityChat, "fake")
		if a, ok := args[id]; ok {
			m.Args = a
		}
		models = append(models, m)
	}
	return newStackWith(t, budget, models)
}

// newStackWith serves models behind the proxy, with alias chat -> a.
func newStackWith(t testing.TB, budget int, models []catalog.Model) *stack {
	t.Helper()
	cat := &catalog.Catalog{Version: 1, Aliases: map[string]string{"chat": "a"}}
	st := store.New(t.TempDir())
	for _, m := range models {
		cat.Models = append(cat.Models, m)
		if err := os.MkdirAll(st.Dir(m), 0o755); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(store.Manifest{ModelID: m.ID, Repo: m.Source.Repo, Revision: rev})
		if err := os.WriteFile(filepath.Join(st.Dir(m), "manifest.json"), data, 0o644); err != nil { //nolint:gosec // G306: test fixture
			t.Fatal(err)
		}
	}
	g := gpu.NewFake(8192)
	s := &stack{t: t, be: newMemBackend(g), gpu: g}
	s.cfg = scheduler.Config{
		Catalog: cat, Store: st, Backend: s.be, Adapters: fakeAdapters, GPU: g,
		BudgetMiB: budget, StatePath: filepath.Join(t.TempDir(), "state.json"), Instance: "it",
		DrainTimeout: 5 * time.Second, ReconcileInterval: 50 * time.Millisecond,
		Log: slog.New(slog.DiscardHandler),
	}
	s.start()
	t.Cleanup(func() {
		s.front.Close()
		_ = s.mgr.Close(context.Background())
		s.be.closeAll()
	})
	return s
}

func (s *stack) start() {
	s.t.Helper()
	mgr, err := scheduler.New(s.cfg)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		s.t.Fatal(err)
	}
	s.mgr = mgr
	mux := http.NewServeMux()
	mux.Handle("POST /v1/", proxy.New(mgr, s.cfg.Log).WithUploadLimit(uploadLimit))
	s.front = httptest.NewServer(mux)
}

func (s *stack) restart() {
	s.t.Helper()
	s.front.Close()
	if err := s.mgr.Close(context.Background()); err != nil {
		s.t.Fatal(err)
	}
	s.start()
}

// chat sends a streamed chat request and returns the model that answered.
func (s *stack) chat(model string) (string, int, error) {
	return chatAt(http.DefaultClient, s.front.URL, model)
}

// chatAt sends a streamed chat request to the API at base with cl.
func chatAt(cl *http.Client, base, model string) (string, int, error) {
	resp, err := cl.Post(base+"/v1/chat/completions", "application/json",
		strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":true,"messages":[]}`, model)))
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, nil
	}
	served, done := "", false
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := strings.TrimPrefix(sc.Text(), "data: ")
		if line == "[DONE]" {
			done = true
			continue
		}
		var chunk struct {
			Model string `json:"model"`
		}
		if json.Unmarshal([]byte(line), &chunk) == nil && chunk.Model != "" {
			served = chunk.Model
		}
	}
	if !done {
		return served, resp.StatusCode, fmt.Errorf("stream from %s ended without [DONE]", served)
	}
	return served, resp.StatusCode, nil
}

func (s *stack) mustChat(model string) string {
	s.t.Helper()
	served, code, err := s.chat(model)
	if err != nil || code != http.StatusOK {
		s.t.Fatalf("chat %s: code %d, err %v", model, code, err)
	}
	return served
}

// loadStats records what the clients of load saw.
type loadStats struct {
	mu      sync.Mutex
	served  map[string]int
	failed  int
	slowest time.Duration
}

func (l *loadStats) record(model string, d time.Duration, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !ok {
		l.failed++
		return
	}
	l.served[model]++
	l.slowest = max(l.slowest, d)
}

// load keeps clients streaming to model until stop is closed and records
// which model served each request, failures and the slowest request.
func (s *stack) load(model string, clients int, stop <-chan struct{}) (stats *loadStats, wait func()) {
	stats = &loadStats{served: map[string]int{}}
	var wg sync.WaitGroup
	for range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				start := time.Now()
				served, code, err := s.chat(model)
				ok := err == nil && code == http.StatusOK
				if !ok {
					s.t.Logf("request failed: code %d err %v", code, err)
				}
				stats.record(served, time.Since(start), ok)
			}
		}()
	}
	return stats, wg.Wait
}

// phaseOf returns the phase Status reports for a model.
func (s *stack) phaseOf(id string) string {
	for _, m := range s.mgr.Status().Models {
		if m.ID == id {
			return m.Phase
		}
	}
	return ""
}

func TestSwapUnderLoadDropsNoRequests(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget int
		// zeroDowntime: b loads for a full second while a keeps serving,
		// so no request may take anywhere near that long.
		zeroDowntime bool
	}{
		{"room for both (zero downtime)", 4096, true},
		{"room for one (drain, hold, load)", 1500, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var args map[string][]string
			if tc.zeroDowntime {
				args = map[string][]string{"b": {"FAKE_LOAD_DELAY=1s", "FAKE_TOKEN_DELAY=10ms", "FAKE_VRAM_MIB=900"}}
			}
			s := newStack(t, tc.budget, args)
			if got := s.mustChat("chat"); got != "a" {
				t.Fatalf("chat served by %s, want a", got)
			}
			stop := make(chan struct{})
			stats, wait := s.load("chat", 8, stop)
			time.Sleep(200 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := s.mgr.Swap(ctx, "chat", "a", "b"); err != nil {
				t.Fatalf("Swap: %v", err)
			}
			time.Sleep(200 * time.Millisecond)
			close(stop)
			wait()
			stats.mu.Lock()
			defer stats.mu.Unlock()
			if stats.failed != 0 {
				t.Fatalf("%d requests failed during the swap (served %v)", stats.failed, stats.served)
			}
			if stats.served["a"] == 0 || stats.served["b"] == 0 {
				t.Fatalf("served %v; both a (before the flip) and b (after) must have answered requests", stats.served)
			}
			if tc.zeroDowntime && stats.slowest > 500*time.Millisecond {
				t.Fatalf("slowest request took %v; requests waited for b's 1s load", stats.slowest)
			}
			if got := s.mustChat("chat"); got != "b" {
				t.Fatalf("after swap chat served by %s, want b", got)
			}
		})
	}
}

func TestFailedSwapRollsBack(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget int
		starts int
	}{
		{"room for both", 4096, 2},             // a, b
		{"room for one (a reloaded)", 1500, 3}, // a, b, a again
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStack(t, tc.budget, map[string][]string{"b": {"FAKE_FAIL_READY=1"}})
			s.mustChat("chat")
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			err := s.mgr.Swap(ctx, "chat", "a", "b")
			if !errors.Is(err, scheduler.ErrSwapFailed) {
				t.Fatalf("Swap err = %v, want scheduler.ErrSwapFailed", err)
			}
			// The success wordings of core.go; the failure variants say
			// "could not be restored", "reloading a failed too" or "no
			// longer fits".
			msg := err.Error()
			if !strings.Contains(msg, "still points to a") && !strings.Contains(msg, "failed; a restored") {
				t.Fatalf("Swap err = %q, want a successful rollback", msg)
			}
			// Straight after Swap returns, before any request.
			if got := s.mgr.Status().Aliases["chat"]; got != "a" {
				t.Fatalf("alias chat = %q, want a", got)
			}
			if ph := s.phaseOf("a"); ph != "ready" {
				t.Fatalf("a is %s right after the rollback, want ready", ph)
			}
			if got := s.mustChat("chat"); got != "a" {
				t.Fatalf("after rollback chat served by %s, want a", got)
			}
			if n := s.be.startCount(); n != tc.starts {
				t.Fatalf("started %d runtimes, want %d", n, tc.starts)
			}
		})
	}
}

func TestRestartAdoptsRuntimes(t *testing.T) {
	s := newStack(t, 4096, nil)
	s.mustChat("a")
	s.mustChat("b")
	s.restart()
	s.mustChat("a")
	s.mustChat("b")
	if n := s.be.startCount(); n != 2 {
		t.Fatalf("started %d runtimes, want 2 (both adopted after restart)", n)
	}
}

func TestCrashedPinnedModelIsReloadedWithoutRequests(t *testing.T) {
	s := newStack(t, 4096, nil)
	if err := s.mgr.Activate(context.Background(), "a", state.Pinned); err != nil {
		t.Fatal(err)
	}
	s.be.kill("a")
	// Send no requests: a request to an idle model reloads it at once and
	// would hide a broken pinned auto-reload. The scheduler retries a
	// crashed pinned model after retryBase (5s, unexported in scheduler).
	deadline := time.Now().Add(10 * time.Second)
	for s.be.startCount() != 2 || s.phaseOf("a") != "ready" {
		if time.Now().After(deadline) {
			t.Fatalf("pinned a was not reloaded: %d starts, phase %s", s.be.startCount(), s.phaseOf("a"))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := s.mustChat("a"); got != "a" {
		t.Fatalf("chat served by %s, want a", got)
	}
}

type apiError struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	} `json:"error"`
}

func TestErrorsFollowTheOpenAIFormat(t *testing.T) {
	s := newStack(t, 1500, nil)
	// c needs more than the budget once a is pinned: fail fast with 503.
	if err := s.mgr.Activate(context.Background(), "a", state.Pinned); err != nil {
		t.Fatal(err)
	}
	post := func(model string) (*http.Response, apiError) {
		t.Helper()
		resp, err := http.Post(s.front.URL+"/v1/chat/completions", "application/json", strings.NewReader(fmt.Sprintf(`{"model":%q}`, model)))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body apiError
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("model %s: body is not the OpenAI error format: %v", model, err)
		}
		return resp, body
	}
	resp, body := post("c")
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("no-fit: %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if body.Error.Type != "server_error" || body.Error.Message == "" {
		t.Fatalf("no-fit error = %+v", body.Error)
	}
	resp, body = post("nope")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown model: %d", resp.StatusCode)
	}
	if body.Error.Type != "invalid_request_error" || body.Error.Message == "" {
		t.Fatalf("unknown-model error = %+v", body.Error)
	}
}

func TestLearnedVRAMIsPersisted(t *testing.T) {
	s := newStack(t, 4096, map[string][]string{"a": {"FAKE_VRAM_MIB=1300"}})
	s.mustChat("a")
	f, err := state.Load(s.cfg.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.LearnedMiB[state.LearnedKey("a", rev)]; got != 1300 {
		t.Fatalf("learned = %d, want 1300", got)
	}
}

// TestLazyRuntimeIsMeasuredAfterItsFirstAnswer: a runtime that holds no
// VRAM when it is ready (speaches loads its model on the first request) is
// measured again once the proxy has seen its first successful answer.
func TestLazyRuntimeIsMeasuredAfterItsFirstAnswer(t *testing.T) {
	s := newStack(t, 4096, map[string][]string{"a": {"FAKE_LOAD_DELAY=50ms", "FAKE_VRAM_MIB=0"}})
	if err := s.mgr.Activate(context.Background(), "a", state.Pinned); err != nil {
		t.Fatal(err)
	}
	learned := func() int {
		for _, m := range s.mgr.Status().Models {
			if m.ID == "a" {
				return m.LearnedMiB
			}
		}
		return -1
	}
	if got := learned(); got != 0 {
		t.Fatalf("learned %d MiB at load, want 0", got)
	}
	s.gpu.SetProcess(5001, 1300) // the first container's runtime, its model now in VRAM
	s.mustChat("a")
	deadline := time.Now().Add(5 * time.Second)
	for learned() != 1300 {
		if time.Now().After(deadline) {
			t.Fatalf("learned %d MiB after the first answer, want 1300", learned())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
