package scheduler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/state"
)

// discover lists this instance's runtimes at startup. Healthy runtimes of
// current catalog models are returned for adoption, pinned models first;
// every other container is removed. Runtimes of other vramgate instances are
// left alone.
func (m *Manager) discover(ctx context.Context) ([]backend.Instance, error) {
	insts, err := m.cfg.Backend.List(ctx, m.ourLabels())
	if err != nil {
		return nil, fmt.Errorf("list runtimes: %w", err)
	}
	var adopt []backend.Instance
	var errs []error
	seen := map[string]bool{}
	for _, inst := range insts {
		id := inst.Labels[LabelModel]
		if reason := m.adoptable(ctx, inst, seen[id]); reason != "" {
			m.log.Info("removing leftover runtime", "container", inst.Name, "model", id, "reason", reason)
			if err := m.cfg.Backend.Remove(ctx, inst.ID, stopGrace); err != nil {
				errs = append(errs, fmt.Errorf("remove leftover runtime %s: %w", inst.Name, err))
			}
			continue
		}
		seen[id] = true
		m.log.Info("adopting runtime", "container", inst.Name, "model", id)
		adopt = append(adopt, inst)
	}
	pinned := func(inst backend.Instance) bool { return m.core.Models[inst.Labels[LabelModel]].Mode == state.Pinned }
	slices.SortStableFunc(adopt, func(a, b backend.Instance) int {
		switch {
		case pinned(a) && !pinned(b):
			return -1
		case pinned(b) && !pinned(a):
			return 1
		}
		return 0
	})
	return adopt, errors.Join(errs...)
}

// adoptable returns why inst cannot be adopted, or "" if it can. A runtime
// whose container spec (image, args, env, mounts, port) differs from what the
// catalog now yields is not adopted; neither is one without a spec label
// (started before the label existed), which is removed and reloaded once.
func (m *Manager) adoptable(ctx context.Context, inst backend.Instance, duplicate bool) string {
	model, ok := m.cfg.Catalog.Get(inst.Labels[LabelModel])
	switch {
	case !ok:
		return "model not in catalog"
	case inst.Labels[LabelRevision] != model.Source.Revision:
		return "stale revision"
	case !m.cfg.Store.Has(model):
		return "model not in store"
	case duplicate:
		return "duplicate runtime"
	case m.core.Models[model.ID].Mode == state.Disabled:
		return "model is disabled"
	case !inst.Running || inst.Endpoint == "":
		return "not running"
	}
	ad, err := m.cfg.Adapters.For(model)
	if err != nil {
		return err.Error()
	}
	spec, err := ad.ContainerSpec(model, m.cfg.Store.Dir(model), m.params)
	if err != nil {
		return err.Error()
	}
	if inst.Labels[LabelSpec] != specHash(spec) {
		return "spec changed"
	}
	if !ad.Ready(ctx, m.health, inst.Endpoint) {
		return "not ready"
	}
	return ""
}

// observe lists this instance's runtimes for the reconciler; ok is false if
// the listing failed.
func (m *Manager) observe() (insts []backend.Instance, ok bool) {
	ctx, cancel := context.WithTimeout(m.runCtx, removeTimeout)
	defer cancel()
	insts, err := m.cfg.Backend.List(ctx, m.ourLabels())
	if err != nil {
		if m.runCtx.Err() == nil { // not a clean shutdown
			m.log.Warn("reconcile: listing runtimes", "err", err)
		}
		return nil, false
	}
	return insts, true
}

// reconcile compares the observed runtimes with the scheduler's view: a
// loaded model whose runtime is gone or stopped has crashed, and a runtime
// the scheduler does not know about is removed. Runtimes loaded after the
// listing began (epoch) are skipped, as are runtimes already being removed.
// Runs on the loop.
func (m *Manager) reconcile(observed []backend.Instance, epoch uint64) {
	byID := map[string]backend.Instance{}
	for _, inst := range observed {
		byID[inst.ID] = inst
	}
	for _, id := range slices.Sorted(maps.Keys(m.insts)) {
		mod := m.core.Models[id]
		if mod == nil || (mod.Phase != Ready && mod.Phase != Draining && mod.Phase != Sleeping) || m.instEpoch[id] > epoch {
			continue // not running steadily, or loaded after the listing began
		}
		if cur, ok := byID[m.insts[id].ID]; !ok || !cur.Running {
			m.log.Error("runtime crashed", "model", id, "container", m.insts[id].Name)
			m.apply(Crashed{Model: id})
		}
	}
	known := map[string]bool{}
	for _, inst := range m.insts {
		known[inst.ID] = true
	}
	for _, inst := range observed {
		mod := m.core.Models[inst.Labels[LabelModel]]
		if known[inst.ID] || m.removing[inst.ID] || (mod != nil && mod.Phase == Loading) {
			continue
		}
		m.log.Warn("removing unknown runtime", "container", inst.Name)
		m.removing[inst.ID] = true
		m.background(func() msg {
			ctx, cancel := context.WithTimeout(context.Background(), removeTimeout)
			defer cancel()
			if err := m.cfg.Backend.Remove(ctx, inst.ID, 0); err != nil {
				m.log.Error("removing unknown runtime", "container", inst.Name, "err", err)
			}
			return msg{ev: Tick{}, removed: inst.ID}
		})
	}
}

// removeDead logs the last output of a crashed runtime and removes it.
func (m *Manager) removeDead(id string, inst backend.Instance) {
	ctx, cancel := context.WithTimeout(context.Background(), removeTimeout)
	defer cancel()
	logs, _ := m.cfg.Backend.Logs(ctx, inst.ID, 30)
	m.log.Error("crashed runtime output", "model", id, "runtime_logs", logs)
	if err := m.cfg.Backend.Remove(ctx, inst.ID, 0); err != nil {
		m.log.Error("removing crashed runtime", "model", id, "err", err)
	}
}
