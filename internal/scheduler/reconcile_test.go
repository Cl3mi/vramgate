package scheduler

import (
	"context"
	"slices"
	"testing"

	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/state"
)

func leftover(id, instance, model, revision string, running bool) backend.Instance {
	return backend.Instance{
		ID: id, Name: "old-" + id, Running: running, Endpoint: "http://" + id,
		Labels: map[string]string{LabelManaged: "true", LabelInstance: instance, LabelModel: model, LabelRevision: revision},
	}
}

func TestRestartAdoptsRunningRuntimes(t *testing.T) {
	h := newHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	h.restart(t)
	if phase(h.mgr, "a") != "ready" {
		// adoption is applied by the loop; give it a moment
		waitFor(t, "a adopted", func() bool { return phase(h.mgr, "a") == "ready" })
	}
	tgt := ensure(t, h.mgr, "a")
	tgt.Release()
	if started, removed := h.be.counts(); started != 1 || removed != 0 {
		t.Fatalf("started %d removed %d; want the runtime adopted, not restarted", started, removed)
	}
	if tgt.Endpoint != "http://vramgate-test-a" {
		t.Fatalf("endpoint = %s", tgt.Endpoint)
	}
}

func TestStartupSortsOutLeftovers(t *testing.T) {
	h := newHarness(t, 4096)
	if err := h.mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.be.add(leftover("good", "test", "a", rev, true))
	h.be.add(leftover("dup", "test", "a", rev, true))
	h.be.add(leftover("stale", "test", "b", "ffffffffffffffffffffffffffffffffffffffff", true))
	h.be.add(leftover("dead", "test", "b", rev, false))
	h.be.add(leftover("gone", "test", "zzz", rev, true))
	h.be.add(leftover("foreign", "other", "a", rev, true))
	h.start(t)
	waitFor(t, "a adopted", func() bool { return phase(h.mgr, "a") == "ready" })
	h.be.mu.Lock()
	removed := slices.Clone(h.be.removed)
	h.be.mu.Unlock()
	slices.Sort(removed)
	// one of good/dup is adopted, the other removed as a duplicate
	if len(removed) != 4 || !slices.Contains(removed, "stale") || !slices.Contains(removed, "dead") ||
		!slices.Contains(removed, "gone") || slices.Contains(removed, "foreign") {
		t.Fatalf("removed = %v", removed)
	}
}

func TestDisabledModelIsNotAdopted(t *testing.T) {
	h := newHarness(t, 4096)
	if err := h.mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := state.Save(h.state, state.File{Modes: map[string]state.Mode{"a": state.Disabled}}); err != nil {
		t.Fatal(err)
	}
	h.be.add(leftover("old", "test", "a", rev, true))
	h.start(t)
	if run := h.be.running(); len(run) != 0 {
		t.Fatalf("running = %v, want the disabled model's runtime removed", run)
	}
}

func TestCrashedPinnedModelIsReloaded(t *testing.T) {
	h := newHarness(t, 4096)
	if err := h.mgr.Activate(context.Background(), "a", state.Pinned); err != nil {
		t.Fatal(err)
	}
	h.be.kill("c1")
	waitFor(t, "crash noticed", func() bool { return phase(h.mgr, "a") != "ready" })
	// The backoff for the first crash is retryBase (5s); shorten the wait by
	// asking for the model, which reloads it at once.
	ensure(t, h.mgr, "a").Release()
	if started, _ := h.be.counts(); started != 2 {
		t.Fatalf("started %d, want a reload", started)
	}
	waitFor(t, "dead container removed", func() bool {
		_, err := h.be.Inspect(context.Background(), "c1")
		return err != nil
	})
}

func TestUnknownRuntimeIsRemoved(t *testing.T) {
	h := newHarness(t, 4096)
	h.be.add(leftover("intruder", "test", "b", rev, true))
	waitFor(t, "intruder removed", func() bool {
		_, err := h.be.Inspect(context.Background(), "intruder")
		return err != nil
	})
	h.be.add(leftover("neighbour", "other", "b", rev, true))
	ensure(t, h.mgr, "a").Release() // let a few reconcile rounds pass
	if _, err := h.be.Inspect(context.Background(), "neighbour"); err != nil {
		t.Fatal("removed a runtime of another vramgate instance")
	}
}
