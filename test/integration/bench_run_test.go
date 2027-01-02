package integration

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"path/filepath"
	"testing"

	"github.com/Cl3mi/vramgate/internal/admin"
	"github.com/Cl3mi/vramgate/internal/bench"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/scheduler"
	"github.com/Cl3mi/vramgate/internal/state"
)

// adminClient serves the stack's admin API on a socket in a temp dir.
func (s *stack) adminClient(t *testing.T) *admin.Client {
	t.Helper()
	// A short path: a Unix socket path has at most 108 bytes.
	dir, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "a.sock")
	ln, err := admin.Listen(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	srv := admin.NewServer(s.mgr, nil, slog.New(slog.DiscardHandler))
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return admin.NewClient(path)
}

// benchConfig measures the stack through its front and admin socket.
func (s *stack) benchConfig(t *testing.T, runs int) bench.Config {
	return bench.Config{
		API: bench.API{Base: s.front.URL}, Admin: s.adminClient(t), Catalog: s.cfg.Catalog,
		Runs: runs, ColdRuns: 2, Log: slog.New(slog.DiscardHandler),
	}
}

// modes returns each model's mode and phase.
func modes(snap scheduler.Snapshot) (map[string]string, map[string]string) {
	mode, phase := map[string]string{}, map[string]string{}
	for _, m := range snap.Models {
		mode[m.ID], phase[m.ID] = string(m.Mode), m.Phase
	}
	return mode, phase
}

// sameState fails the test unless after has before's modes, aliases and
// ready models.
func sameState(t *testing.T, before, after scheduler.Snapshot) {
	t.Helper()
	bm, bp := modes(before)
	am, ap := modes(after)
	if !maps.Equal(bm, am) || !maps.Equal(before.Aliases, after.Aliases) {
		t.Errorf("modes %v aliases %v afterwards, want %v %v", am, after.Aliases, bm, before.Aliases)
	}
	for id, p := range bp {
		if p == "ready" && ap[id] != "ready" {
			t.Errorf("%s is %s afterwards, want ready as before", id, ap[id])
		}
	}
}

func results(r bench.Report) map[string]bench.Result {
	out := map[string]bench.Result{}
	for _, res := range r.Results {
		out[res.Name+" "+res.Model] = res
	}
	return out
}

func skips(r bench.Report) map[string]string {
	out := map[string]string{}
	for _, s := range r.Skipped {
		out[s.Name+" "+s.Model] = s.Reason
	}
	return out
}

func TestRunDefault(t *testing.T) {
	s := newStackWith(t, 8192, []catalog.Model{
		fakeModel("a", catalog.ModalityChat, "fake"),
		fakeModel("b", catalog.ModalityChat, "fake"),
		fakeModel("e", catalog.ModalityEmbed, "fake-tei"),
	})
	s.mustChat("a")
	if code := s.postJSON("/v1/embeddings", `{"model":"e","input":"x"}`, new(any)); code != 200 {
		t.Fatalf("load e: %d", code)
	}
	before := s.mgr.Status()

	cfg := s.benchConfig(t, 10)
	cfg.Models = []string{"a", "b", "e"}
	rep, err := bench.Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	res := results(rep)
	for _, k := range []string{"ttft a", "decode a", "total a", "latency e"} {
		if r, ok := res[k]; !ok || r.Runs != 10 {
			t.Errorf("%s: %+v, want 10 runs (results %v)", k, r, res)
		}
	}
	if got := skips(rep)["ttft b"]; got != "not loaded" {
		t.Errorf("b skipped %q, want \"not loaded\" (skips %v)", got, skips(rep))
	}
	after := s.mgr.Status()
	sameState(t, before, after)
	if s.phaseOf("b") != "idle" {
		t.Errorf("b is %s, want idle: the default mode loads nothing", s.phaseOf("b"))
	}
	if rep.Version != 1 || rep.Catalog.Models == nil || rep.Aliases["chat"] != "a" {
		t.Errorf("report header: version %d, models %v, aliases %v", rep.Version, rep.Catalog.Models, rep.Aliases)
	}
}

// disruptiveStack serves a and b (chat, alias chat -> a, a pinned), v (fake
// vLLM with standby_mib) and e (embed, alias embed locked, ready).
func disruptiveStack(t *testing.T) *stack {
	v := fakeModel("v", catalog.ModalityChat, "fake-vllm")
	v.StandbyMiB = 100
	s := newStackWith(t, 8192, []catalog.Model{
		fakeModel("a", catalog.ModalityChat, "fake"),
		fakeModel("b", catalog.ModalityChat, "fake"),
		v,
		fakeModel("e", catalog.ModalityEmbed, "fake-tei"),
	})
	s.cfg.Catalog.Aliases["embed"] = "e"
	s.cfg.Catalog.LockedAliases = []string{"embed"}
	s.restart()
	if err := s.mgr.Activate(context.Background(), "a", state.Pinned); err != nil {
		t.Fatal(err)
	}
	if code := s.postJSON("/v1/embeddings", `{"model":"e","input":"x"}`, new(any)); code != 200 {
		t.Fatalf("load e: %d", code)
	}
	return s
}

func TestRunDisruptive(t *testing.T) {
	s := disruptiveStack(t)
	before := s.mgr.Status()
	cfg := s.benchConfig(t, 3)
	cfg.Models = []string{"a", "b", "v", "e"}
	cfg.Disruptive = true
	rep, err := bench.Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	res := results(rep)
	for _, k := range []string{"cold_ttfb a", "cold_ttfb b", "cold_ttfb v", "cold_ttfb e", "standby v", "wake_ttfb v", "swap chat", "swap_failed_requests chat"} {
		if _, ok := res[k]; !ok {
			t.Errorf("no %s (results %v, skips %v)", k, res, skips(rep))
		}
	}
	if r := res["swap_failed_requests chat"]; r.P50 != 0 || r.Runs != 1 {
		t.Errorf("swap under load: %+v, want 0 failed requests in one sample", r)
	}
	if got := skips(rep)["swap embed"]; got != "locked alias" {
		t.Errorf("embed skipped %q, want \"locked alias\"", got)
	}
	sameState(t, before, s.mgr.Status())
}

// cancelAfter cancels the run once the first Deactivate returned.
type cancelAfter struct {
	bench.Admin
	cancel context.CancelFunc
}

func (c cancelAfter) Deactivate(ctx context.Context, id string) error {
	err := c.Admin.Deactivate(ctx, id)
	c.cancel()
	return err
}

func TestRunCancelled(t *testing.T) {
	s := disruptiveStack(t)
	before := s.mgr.Status()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := s.benchConfig(t, 2)
	cfg.Models = []string{"a", "b", "v", "e"}
	cfg.Disruptive = true
	cfg.Admin = cancelAfter{Admin: cfg.Admin, cancel: cancel}
	if _, err := bench.Run(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want context.Canceled", err)
	}
	sameState(t, before, s.mgr.Status())
}
