package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/trace"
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

// NodeParams returns the adapter parameters of this node: the measured GPU
// total, or budgetMiB, not measured, when there is no GPU reader (g == nil).
func NodeParams(ctx context.Context, g gpu.GPU, budgetMiB int) (adapter.Params, error) {
	if g == nil {
		return adapter.Params{TotalMiB: budgetMiB}, nil
	}
	total, err := g.TotalMiB(ctx)
	if err != nil {
		return adapter.Params{}, fmt.Errorf("read GPU total: %w", err)
	}
	return adapter.Params{TotalMiB: total, TotalMeasured: true}, nil
}

func (m *Manager) ourLabels() map[string]string {
	return map[string]string{LabelManaged: "true", LabelInstance: m.cfg.Instance}
}

func (m *Manager) containerName(id string) string {
	return "vramgate-" + m.cfg.Instance + "-" + id
}

// acquireGPU waits for the GPU slot and returns its release. Loads, unloads,
// sleeps and wakes run one at a time (decision 10 of the M3 plan): vLLM
// sizes its KV cache from the memory it finds free while it starts, so
// another runtime must not allocate or free GPU memory meanwhile. Crash
// cleanup and log capture do not take the slot. It fails with
// errShuttingDown once ctx, the run context, is cancelled by Close: the
// operation has not started and the runtime is left as it was.
func (m *Manager) acquireGPU(ctx context.Context) (release func(), err error) {
	select {
	case m.gpu <- struct{}{}:
		return func() { <-m.gpu }, nil
	case <-ctx.Done():
		return nil, errShuttingDown
	}
}

// load starts the model's runtime and waits until it is ready. It reports
// the VRAM the runtime uses, or 0 if that cannot be measured. The image pull
// does not hold the GPU slot; the wait for the slot does not count against
// the load timeout.
func (m *Manager) load(ctx context.Context, model catalog.Model) (backend.Instance, int, error) {
	if err := m.pullImage(ctx, model); err != nil {
		return backend.Instance{}, 0, err
	}
	release, err := m.acquireGPU(ctx)
	if err != nil {
		return backend.Instance{}, 0, err
	}
	defer release()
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
	took := time.Since(began)
	m.cfg.Observer.Loaded(model.ID, took)
	m.log.Info("model ready", "model", model.ID, "load_seconds", took.Seconds(),
		"vram_mib", measured, "estimate_mib", model.VRAMEstimateMiB)
	return inst, measured, nil
}

// wantsRemeasure reports whether a request admitted to model id should
// report its answer: the runtime of this load was measured below a tenth of
// the model's estimate (Model.lazy), not measured again yet, and no such
// measurement is running. Runs on the loop.
func (m *Manager) wantsRemeasure(id string) bool {
	mod, inst, epoch := m.core.Models[id], m.insts[id], m.instEpoch[id]
	return m.cfg.GPU != nil && mod != nil && inst.PID > 0 && mod.lazy && m.remeasured[id] != epoch && m.measuring[id] != epoch
}

// remeasure measures the VRAM of model id again after its runtime's first
// successful answer (decision 13 of the M6 plan): speaches loads the model
// on the first request, so at load its runtime holds next to nothing. Once
// per load; the measurement replaces the learned figure like the one at
// load (see learn). Only a serving runtime is measured; the core drops the
// result if the runtime has slept, been unloaded or been replaced meanwhile
// (Measured.Gen). A measurement that fails, or arrives once that serving
// runtime is gone, does not count: a later answer measures again
// (measuredOnce). Runs on the loop.
func (m *Manager) remeasure(id string) {
	mod := m.core.Models[id]
	if !m.wantsRemeasure(id) || (mod.Phase != Ready && mod.Phase != Draining) {
		return
	}
	epoch := m.instEpoch[id]
	m.measuring[id] = epoch
	pid, estimate, gen := m.insts[id].PID, mod.EstimateMiB, mod.readyGen
	m.background(func() msg {
		ctx, cancel := context.WithTimeout(m.runCtx, removeTimeout)
		defer cancel()
		mib, err := m.cfg.GPU.ProcessMiB(ctx, pid)
		if err != nil {
			m.log.Warn("measuring VRAM after the first answer", "model", id, "err", err)
			return msg{ev: Measured{Model: id, Gen: gen}, measuredEpoch: epoch}
		}
		m.log.Info("model measured after its first answer", "model", id, "vram_mib", mib, "estimate_mib", estimate)
		return msg{ev: Measured{Model: id, MiB: mib, Gen: gen}, measuredEpoch: epoch, measuredOK: true}
	})
}

// measuredOnce records the end of remeasure's measurement of the load at
// epoch: it counts as the load's one measurement only if it succeeded and
// the core applies it (the same runtime, still serving, in the same ready
// period). Runs on the loop, before the core sees ev.
func (m *Manager) measuredOnce(ev Measured, epoch uint64, ok bool) {
	if m.measuring[ev.Model] == epoch {
		delete(m.measuring, ev.Model)
	}
	mod := m.core.Models[ev.Model]
	if ok && mod != nil && (mod.Phase == Ready || mod.Phase == Draining) && ev.Gen == mod.readyGen && m.instEpoch[ev.Model] == epoch {
		m.remeasured[ev.Model] = epoch
	}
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
	release, _ := m.acquireGPU(context.Background()) // cannot fail
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), removeTimeout+stopGrace)
	defer cancel()
	m.log.Info("unloading model", "model", id, "container", inst.Name)
	if err := m.cfg.Backend.Remove(ctx, inst.ID, stopGrace); err != nil {
		m.log.Error("unload failed", "model", id, "err", err)
		return err
	}
	return nil
}

// sleeper returns the adapter of model as a Sleeper.
func (m *Manager) sleeper(model catalog.Model) (adapter.Sleeper, error) {
	ad, err := m.cfg.Adapters.For(model)
	if err != nil {
		return nil, err
	}
	sl, ok := ad.(adapter.Sleeper)
	if !ok {
		return nil, fmt.Errorf("runtime %s of %s cannot sleep", model.Runtime, model.ID)
	}
	return sl, nil
}

// sleep puts the model's runtime to sleep. It is bounded by the load
// timeout: sleeping moves the weights out of VRAM.
func (m *Manager) sleep(model catalog.Model, inst backend.Instance) error {
	sl, err := m.sleeper(model)
	if err != nil {
		return err
	}
	release, err := m.acquireGPU(m.runCtx)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(m.runCtx, model.LoadTimeout)
	defer cancel()
	began := time.Now()
	if err := sl.Sleep(ctx, m.ops, inst.Endpoint); err != nil {
		m.log.Error("putting model to sleep failed", "model", model.ID, "err", err)
		return err
	}
	m.log.Info("model asleep", "model", model.ID, "sleep_seconds", time.Since(began).Seconds())
	return nil
}

// wake wakes the model's runtime up. If that fails, the runtime is removed
// before wake returns: the scheduler counts a failed wake as a crash. On
// shutdown it returns errShuttingDown and leaves the runtime asleep.
func (m *Manager) wake(model catalog.Model, inst backend.Instance) error {
	sl, err := m.sleeper(model)
	if err != nil {
		return err
	}
	release, err := m.acquireGPU(m.runCtx)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(m.runCtx, model.LoadTimeout)
	defer cancel()
	began := time.Now()
	if err := sl.Wake(ctx, m.ops, inst.Endpoint); err != nil {
		rctx, rcancel := context.WithTimeout(context.Background(), removeTimeout)
		defer rcancel()
		logs, _ := m.cfg.Backend.Logs(rctx, inst.ID, 30)
		m.log.Error("waking model failed; removing its runtime", "model", model.ID, "err", err, "runtime_logs", logs)
		if rmErr := m.cfg.Backend.Remove(rctx, inst.ID, 0); rmErr != nil {
			m.log.Error("removing runtime that did not wake", "model", model.ID, "err", rmErr)
		}
		return err
	}
	m.log.Info("model awake", "model", model.ID, "wake_seconds", time.Since(began).Seconds())
	return nil
}

// prefetchImages pulls the runtime image of every pulled model, one at a
// time and each image once, in catalog order. A load that needs an image
// meanwhile pulls it itself (Docker joins pulls of the same image). Failures
// are logged; the load pulls again.
func (m *Manager) prefetchImages(ctx context.Context) {
	var images []string
	for _, model := range m.cfg.Catalog.Models {
		if m.cfg.Store.Has(model) && !slices.Contains(images, model.Image) {
			images = append(images, model.Image)
		}
	}
	_, sp := m.cfg.Tracer.Start(ctx, "vramgate.prefetch", trace.Internal)
	defer sp.End()
	began := time.Now()
	failed := 0
	defer func() {
		sp.SetAttr(trace.Images, len(images))
		sp.SetAttr(trace.ImagesFailed, failed)
	}()
	for _, image := range images {
		pctx, cancel := context.WithTimeout(ctx, imagePullTimeout)
		err := m.cfg.Backend.Pull(pctx, image)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			failed++
			m.log.Warn("prefetching runtime image failed; a load pulls it again", "image", image, "err", err)
		}
	}
	m.log.Info("runtime images prefetched", "images", len(images), "failed", failed,
		"elapsed", time.Since(began).Round(time.Millisecond).String())
}

// pullImage makes sure the runtime image is local, outside the load timeout.
func (m *Manager) pullImage(ctx context.Context, model catalog.Model) error {
	ctx, sp := m.cfg.Tracer.Start(ctx, "vramgate.image_pull", trace.Internal)
	sp.SetAttr(trace.Model, model.ID)
	defer sp.End()
	pctx, cancel := context.WithTimeout(ctx, imagePullTimeout)
	defer cancel()
	began := time.Now()
	m.log.Info("pulling runtime image", "model", model.ID, "image", model.Image)
	if err := m.cfg.Backend.Pull(pctx, model.Image); err != nil {
		sp.SetError("image_pull_failed")
		m.log.Error("pulling runtime image failed", "model", model.ID, "image", model.Image, "err", err)
		return fmt.Errorf("runtime image for %s unavailable: %w", model.ID, err)
	}
	m.log.Info("runtime image ready", "model", model.ID, "elapsed", time.Since(began).Round(time.Millisecond).String())
	return nil
}
