package scheduler

import (
	"context"
	"slices"
	"testing"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/adapter/llamacpp"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/state"
)

// leftover builds a container as an earlier run would have left it, with the
// spec label the current catalog entry yields (none for unknown models).
func (h *harness) leftover(id, instance, model, revision string, running bool) backend.Instance {
	inst := backend.Instance{
		ID: id, Name: "old-" + id, Running: running, Endpoint: "http://" + id,
		Labels: map[string]string{LabelManaged: "true", LabelInstance: instance, LabelModel: model, LabelRevision: revision},
	}
	if m, ok := h.cat.Get(model); ok {
		spec, err := h.ad.ContainerSpec(m, h.cfg.Store.Dir(m), adapter.Params{})
		if err != nil {
			panic(err)
		}
		inst.Labels[LabelSpec] = specHash(spec)
	}
	return inst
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
	h.be.add(h.leftover("good", "test", "a", rev, true))
	h.be.add(h.leftover("dup", "test", "a", rev, true))
	h.be.add(h.leftover("stale", "test", "b", "ffffffffffffffffffffffffffffffffffffffff", true))
	h.be.add(h.leftover("dead", "test", "b", rev, false))
	h.be.add(h.leftover("gone", "test", "zzz", rev, true))
	h.be.add(h.leftover("foreign", "other", "a", rev, true))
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
	h.be.add(h.leftover("old", "test", "a", rev, true))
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
	h.be.add(h.leftover("intruder", "test", "b", rev, true))
	waitFor(t, "intruder removed", func() bool {
		_, err := h.be.Inspect(context.Background(), "intruder")
		return err != nil
	})
	h.be.add(h.leftover("neighbour", "other", "b", rev, true))
	h.be.add(h.leftover("intruder2", "test", "b", rev, true))
	waitFor(t, "second intruder removed", func() bool {
		_, err := h.be.Inspect(context.Background(), "intruder2")
		return err != nil
	})
	if _, err := h.be.Inspect(context.Background(), "neighbour"); err != nil {
		t.Fatal("removed a runtime of another vramgate instance")
	}
}

func TestVanishedRuntimeIsDetectedAsCrash(t *testing.T) {
	h := newHarness(t, 4096)
	ensure(t, h.mgr, "a").Release()
	h.be.drop("c1") // the only container, removed outside vramgate
	waitFor(t, "crash noticed", func() bool { return phase(h.mgr, "a") != "ready" })
	if run := h.be.running(); len(run) != 0 {
		t.Fatalf("running = %v", run)
	}
}

func TestLeftoverOutsideTheStoreIsNotAdopted(t *testing.T) {
	h := newHarness(t, 4096)
	if err := h.mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.be.add(h.leftover("unpulled", "test", "c", rev, true))
	h.start(t)
	if _, err := h.be.Inspect(context.Background(), "unpulled"); err == nil {
		t.Fatal("adopted a runtime of a model that is not in the store")
	}
	if phase(h.mgr, "c") == "ready" {
		t.Fatal("c is ready")
	}
}

func TestLeftoverThatIsNotReadyIsRemoved(t *testing.T) {
	h := newHarness(t, 4096)
	if err := h.mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.ad.notReady.Store(true)
	h.be.add(h.leftover("sick", "test", "a", rev, true))
	h.start(t)
	if _, err := h.be.Inspect(context.Background(), "sick"); err == nil {
		t.Fatal("adopted a runtime that failed its readiness probe")
	}
	if phase(h.mgr, "a") == "ready" {
		t.Fatal("a is ready")
	}
}

func TestPinnedModelIsAdoptedFirst(t *testing.T) {
	h := newHarness(t, 1500) // a and b do not both fit
	if err := h.mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := state.Save(h.state, state.File{Modes: map[string]state.Mode{"b": state.Pinned}}); err != nil {
		t.Fatal(err)
	}
	h.be.add(h.leftover("od", "test", "a", rev, true))
	h.be.add(h.leftover("pin", "test", "b", rev, true))
	h.start(t)
	waitFor(t, "b adopted", func() bool { return phase(h.mgr, "b") == "ready" })
	if phase(h.mgr, "a") == "ready" {
		t.Fatal("the on-demand runtime took the budget of the pinned one")
	}
}

func TestLeftoverWithMatchingSpecIsAdopted(t *testing.T) {
	h := newHarness(t, 4096)
	if err := h.mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.be.add(h.leftover("fit", "test", "a", rev, true))
	h.start(t)
	waitFor(t, "a adopted", func() bool { return phase(h.mgr, "a") == "ready" })
	if _, err := h.be.Inspect(context.Background(), "fit"); err != nil {
		t.Fatal("removed a runtime whose spec matches")
	}
}

func TestLeftoverWithChangedOrMissingSpecIsReplaced(t *testing.T) {
	for name, mutate := range map[string]func(h *harness, inst *backend.Instance){
		"image changed": func(h *harness, _ *backend.Instance) { h.cat.Models[0].Image = "img@sha256:new" },
		"label missing": func(_ *harness, inst *backend.Instance) { delete(inst.Labels, LabelSpec) },
		"label wrong":   func(_ *harness, inst *backend.Instance) { inst.Labels[LabelSpec] = "0000000000000000" },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, 4096)
			if err := h.mgr.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			inst := h.leftover("old", "test", "a", rev, true)
			mutate(h, &inst)
			h.be.add(inst)
			h.start(t)
			waitFor(t, "old removed", func() bool {
				_, err := h.be.Inspect(context.Background(), "old")
				return err != nil
			})
			if phase(h.mgr, "a") == "ready" {
				t.Fatal("adopted a runtime with a different spec")
			}
			ensure(t, h.mgr, "a").Release()
			if started, _ := h.be.counts(); started != 1 {
				t.Fatalf("started %d, want a fresh runtime", started)
			}
		})
	}
}

// TestSpecHashOfLlamaCppIsStable pins the hash of a llama.cpp spec as M2
// computed it: a change would make every running llama.cpp runtime look
// changed after an upgrade, so it would be removed instead of adopted.
func TestSpecHashOfLlamaCppIsStable(t *testing.T) {
	m := catalog.Model{ID: "qwen", Image: "ghcr.io/ggml-org/llama.cpp@sha256:abc",
		Source: catalog.Source{Include: []string{"qwen-q4_k_m.gguf"}}, Args: []string{"--ctx-size", "4096"}}
	spec, err := llamacpp.Adapter{}.ContainerSpec(m, "/store/qwen@rev", adapter.Params{TotalMiB: 6144})
	if err != nil {
		t.Fatal(err)
	}
	if got := specHash(spec); got != "be9c8c3f891d0bdd" {
		t.Fatalf("specHash = %s, want be9c8c3f891d0bdd (the M2 value)", got)
	}
	m.MemoryMiB = 40960
	if withMem, err := (llamacpp.Adapter{}).ContainerSpec(m, "/store/qwen@rev", adapter.Params{TotalMiB: 6144}); err != nil || specHash(withMem) == "be9c8c3f891d0bdd" {
		t.Fatalf("memory_mib does not change the hash (err %v)", err)
	}
	spec.ShmMiB = 2048
	spec.Tmpfs = map[string]string{"/cache": "1g"}
	if specHash(spec) == "be9c8c3f891d0bdd" {
		t.Fatal("ShmMiB and Tmpfs do not change the hash")
	}
}
