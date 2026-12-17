// Package integration runs the scheduler, the proxy and fake runtimes
// together, without Docker or a GPU.
package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/scheduler"
	"github.com/Cl3mi/vramgate/internal/state"
	"github.com/Cl3mi/vramgate/internal/store"
)

const rev = "0123456789012345678901234567890123456789"

type stack struct {
	t     *testing.T
	cfg   scheduler.Config
	be    *memBackend
	gpu   *gpu.Fake
	mgr   *scheduler.Manager
	front *httptest.Server
}

// newStack serves models a, b and c (estimate 1000 MiB each) behind the
// proxy, with alias chat -> a. args sets the fake runtime's settings per
// model; models missing from args use defaults.
func newStack(t *testing.T, budget int, args map[string][]string) *stack {
	t.Helper()
	cat := &catalog.Catalog{Version: 1, Aliases: map[string]string{"chat": "a"}}
	st := store.New(t.TempDir())
	for _, id := range []string{"a", "b", "c"} {
		a, ok := args[id]
		if !ok {
			a = []string{"FAKE_LOAD_DELAY=50ms", "FAKE_TOKEN_DELAY=10ms", "FAKE_VRAM_MIB=900"}
		}
		m := catalog.Model{
			ID: id, Runtime: "fake", Image: "fake@sha256:x", VRAMEstimateMiB: 1000, Args: a,
			Source:      catalog.Source{Repo: "org/" + id, Revision: rev},
			LoadTimeout: 2 * time.Second, RequestTimeout: 30 * time.Second, MaxQueue: 32, QueueTimeout: 5 * time.Second,
		}
		cat.Models = append(cat.Models, m)
		if err := os.MkdirAll(st.Dir(m), 0o755); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(store.Manifest{ModelID: id, Repo: m.Source.Repo, Revision: rev})
		if err := os.WriteFile(filepath.Join(st.Dir(m), "manifest.json"), data, 0o644); err != nil { //nolint:gosec // G306: test fixture
			t.Fatal(err)
		}
	}
	g := gpu.NewFake(8192)
	s := &stack{t: t, be: newMemBackend(g), gpu: g}
	s.cfg = scheduler.Config{
		Catalog: cat, Store: st, Backend: s.be, Adapters: adapter.Registry{"fake": fakeAdapter{}}, GPU: g,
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
	mux.Handle("POST /v1/", proxy.New(mgr, s.cfg.Log))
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
	resp, err := http.Post(s.front.URL+"/v1/chat/completions", "application/json",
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

// load keeps clients streaming to model until stop is closed and counts
// requests and failures.
func (s *stack) load(model string, clients int, stop <-chan struct{}) (total, failed *atomic.Int64, wait func()) {
	total, failed = &atomic.Int64{}, &atomic.Int64{}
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
				total.Add(1)
				if _, code, err := s.chat(model); err != nil || code != http.StatusOK {
					failed.Add(1)
					s.t.Logf("request failed: code %d err %v", code, err)
				}
			}
		}()
	}
	return total, failed, wg.Wait
}

func TestSwapUnderLoadDropsNoRequests(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget int
	}{
		{"room for both (zero downtime)", 4096},
		{"room for one (drain, hold, load)", 1500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStack(t, tc.budget, nil)
			if got := s.mustChat("chat"); got != "a" {
				t.Fatalf("chat served by %s, want a", got)
			}
			stop := make(chan struct{})
			total, failed, wait := s.load("chat", 8, stop)
			time.Sleep(200 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := s.mgr.Swap(ctx, "chat", "a", "b"); err != nil {
				t.Fatalf("Swap: %v", err)
			}
			time.Sleep(200 * time.Millisecond)
			close(stop)
			wait()
			if failed.Load() != 0 {
				t.Fatalf("%d of %d requests failed during the swap", failed.Load(), total.Load())
			}
			if total.Load() < 20 {
				t.Fatalf("only %d requests ran; the load generator did not exercise the swap", total.Load())
			}
			if got := s.mustChat("chat"); got != "b" {
				t.Fatalf("after swap chat served by %s, want b", got)
			}
		})
	}
}

func TestFailedSwapRollsBack(t *testing.T) {
	s := newStack(t, 1500, map[string][]string{"b": {"FAKE_FAIL_READY=1"}})
	s.mustChat("chat")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := s.mgr.Swap(ctx, "chat", "a", "b")
	if err == nil || !strings.Contains(err.Error(), "swap failed") {
		t.Fatalf("Swap err = %v, want a rolled-back swap", err)
	}
	if got := s.mustChat("chat"); got != "a" {
		t.Fatalf("after rollback chat served by %s, want a", got)
	}
	if s.mgr.Status().Aliases["chat"] != "a" {
		t.Fatalf("aliases = %v", s.mgr.Status().Aliases)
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

func TestCrashedRuntimeRecovers(t *testing.T) {
	s := newStack(t, 4096, nil)
	if err := s.mgr.Activate(context.Background(), "a", state.Pinned); err != nil {
		t.Fatal(err)
	}
	s.be.kill("a")
	deadline := time.Now().Add(10 * time.Second)
	for {
		served, code, err := s.chat("a")
		if err == nil && code == http.StatusOK && served == "a" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a did not recover: code %d err %v", code, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n := s.be.startCount(); n != 2 {
		t.Fatalf("started %d runtimes, want 2", n)
	}
}

func TestErrorsFollowTheOpenAIFormat(t *testing.T) {
	s := newStack(t, 1500, map[string][]string{"c": {"FAKE_LOAD_DELAY=1s"}})
	// c needs more than the budget once a is pinned: fail fast with 503.
	if err := s.mgr.Activate(context.Background(), "a", state.Pinned); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(s.front.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"c"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("no-fit: %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	resp, err = http.Post(s.front.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"nope"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown model: %d", resp.StatusCode)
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
