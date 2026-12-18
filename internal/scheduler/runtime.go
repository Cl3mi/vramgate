package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
)

// Labels on every runtime container vramgate manages.
const (
	LabelManaged  = "vramgate.managed"
	LabelInstance = "vramgate.instance"
	LabelModel    = "vramgate.model"
	LabelRevision = "vramgate.revision"
	LabelSpec     = "vramgate.spec"
)

const (
	stopGrace = 10 * time.Second
	// removeTimeout bounds one container removal.
	removeTimeout = 30 * time.Second
	// imagePullTimeout bounds the image pull, which does not count against the
	// model's load timeout: runtime images are several GB.
	imagePullTimeout = 30 * time.Minute
)

// specHash identifies the container a spec describes, so a runtime started
// from an older catalog entry is not adopted. Name and Labels are left out:
// they identify the container, not its configuration. The JSON encoding is
// deterministic: struct fields are in declaration order, slices keep the
// order the adapter fixes (which is significant to the container), Labels is
// zeroed, and the Tmpfs map is encoded with sorted keys. Fields added after
// M2 are omitted when unset, so the hash of an M2 spec does not change.
func specHash(spec backend.Spec) string {
	spec.Name, spec.Labels = "", nil
	data, _ := json.Marshal(spec) // plain strings, ints and bools: cannot fail
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16]
}

// NodeParams returns the adapter parameters of this node: the GPU total, or
// budgetMiB when there is no GPU reader (g == nil).
func NodeParams(ctx context.Context, g gpu.GPU, budgetMiB int) (adapter.Params, error) {
	if g == nil {
		return adapter.Params{TotalMiB: budgetMiB}, nil
	}
	total, err := g.TotalMiB(ctx)
	if err != nil {
		return adapter.Params{}, fmt.Errorf("read GPU total: %w", err)
	}
	return adapter.Params{TotalMiB: total}, nil
}

func (m *Manager) ourLabels() map[string]string {
	return map[string]string{LabelManaged: "true", LabelInstance: m.cfg.Instance}
}

func (m *Manager) containerName(id string) string {
	return "vramgate-" + m.cfg.Instance + "-" + id
}

// load starts the model's runtime and waits until it is ready. It reports
// the VRAM the runtime uses, or 0 if that cannot be measured.
func (m *Manager) load(ctx context.Context, model catalog.Model) (backend.Instance, int, error) {
	if err := m.pullImage(ctx, model); err != nil {
		return backend.Instance{}, 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, model.LoadTimeout)
	defer cancel()
	ad, err := m.cfg.Adapters.For(model)
	if err != nil {
		return backend.Instance{}, 0, err
	}
	spec, err := ad.ContainerSpec(model, m.cfg.Store.Dir(model), m.params)
	if err != nil {
		return backend.Instance{}, 0, err
	}
	specID := specHash(spec)
	spec.Name = m.containerName(model.ID)
	spec.Labels = m.ourLabels()
	spec.Labels[LabelSpec] = specID
	spec.Labels[LabelModel] = model.ID
	spec.Labels[LabelRevision] = model.Source.Revision

	// A leftover container of ours (crash, lost create response) would make
	// the create fail with a name conflict. Best effort.
	sel := m.ourLabels()
	sel[LabelModel] = model.ID
	if stale, err := m.cfg.Backend.List(ctx, sel); err != nil {
		m.log.Warn("listing stale runtimes before start", "model", model.ID, "err", err)
	} else {
		for _, inst := range stale {
			m.log.Info("removing stale runtime", "model", model.ID, "container", inst.Name)
			if err := m.cfg.Backend.Remove(ctx, inst.ID, stopGrace); err != nil {
				m.log.Warn("removing stale runtime", "model", model.ID, "err", err)
			}
		}
	}

	began := time.Now()
	m.log.Info("loading model", "model", model.ID, "image", model.Image)
	inst, err := m.cfg.Backend.Start(ctx, spec)
	if err != nil {
		m.log.Error("runtime failed to start", "model", model.ID, "err", err)
		return backend.Instance{}, 0, fmt.Errorf("%s failed to start: %w", model.ID, err)
	}
	if err := m.waitReady(ctx, ad, inst); err != nil {
		cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
		defer ccancel()
		logs, _ := m.cfg.Backend.Logs(cctx, inst.ID, 30)
		m.log.Error("model did not become ready", "model", model.ID, "endpoint", inst.Endpoint,
			"elapsed", time.Since(began).Round(time.Millisecond).String(), "err", err, "runtime_logs", logs)
		if rmErr := m.cfg.Backend.Remove(cctx, inst.ID, 0); rmErr != nil {
			m.log.Error("removing failed runtime", "model", model.ID, "err", rmErr)
		}
		return backend.Instance{}, 0, fmt.Errorf("%s did not become ready: %w", model.ID, err)
	}
	measured := 0
	if m.cfg.GPU != nil && inst.PID > 0 {
		if mib, err := m.cfg.GPU.ProcessMiB(ctx, inst.PID); err != nil {
			m.log.Warn("measuring VRAM", "model", model.ID, "err", err)
		} else {
			measured = mib
		}
	}
	m.log.Info("model ready", "model", model.ID, "load_seconds", time.Since(began).Seconds(),
		"vram_mib", measured, "estimate_mib", model.VRAMEstimateMiB)
	return inst, measured, nil
}

var errExited = errors.New("runtime exited")

// waitReady polls the runtime until it answers, and gives up early when its
// container is gone.
func (m *Manager) waitReady(ctx context.Context, ad adapter.Adapter, inst backend.Instance) error {
	if inst.Endpoint == "" {
		return errors.New("runtime has no reachable endpoint")
	}
	tick := time.NewTicker(m.poll)
	defer tick.Stop()
	for {
		if ad.Ready(ctx, m.health, inst.Endpoint) {
			return nil
		}
		cur, err := m.cfg.Backend.Inspect(ctx, inst.ID)
		if errors.Is(err, backend.ErrNotFound) || (err == nil && !cur.Running) {
			return errExited
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (m *Manager) unload(id string, inst backend.Instance) error {
	ctx, cancel := context.WithTimeout(context.Background(), removeTimeout+stopGrace)
	defer cancel()
	m.log.Info("unloading model", "model", id, "container", inst.Name)
	if err := m.cfg.Backend.Remove(ctx, inst.ID, stopGrace); err != nil {
		m.log.Error("unload failed", "model", id, "err", err)
		return err
	}
	return nil
}

// pullImage makes sure the runtime image is local, outside the load timeout.
func (m *Manager) pullImage(ctx context.Context, model catalog.Model) error {
	pctx, cancel := context.WithTimeout(ctx, imagePullTimeout)
	defer cancel()
	began := time.Now()
	m.log.Info("pulling runtime image", "model", model.ID, "image", model.Image)
	if err := m.cfg.Backend.Pull(pctx, model.Image); err != nil {
		m.log.Error("pulling runtime image failed", "model", model.ID, "image", model.Image, "err", err)
		return fmt.Errorf("runtime image for %s unavailable: %w", model.ID, err)
	}
	m.log.Info("runtime image ready", "model", model.ID, "elapsed", time.Since(began).Round(time.Millisecond).String())
	return nil
}
