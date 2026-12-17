// Package lifecycle starts model runtimes on demand. This version runs at most
// one model at a time: a request for another model replaces the running one.
// Replacing the running model removes its container immediately, so in-flight
// requests to the previous model, including streams, are aborted. Draining
// arrives with the VRAM scheduler (milestone M2), which replaces this policy.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/store"
)

// Labels on every runtime container vramgate manages.
const (
	LabelManaged  = "vramgate.managed"
	LabelModel    = "vramgate.model"
	LabelRevision = "vramgate.revision"
)

const (
	stopGrace = 10 * time.Second
	// removeTimeout bounds container removal on cleanup and in Close.
	removeTimeout = 30 * time.Second
	// imagePullTimeout bounds the image pull, which does not count against the
	// model's load timeout: runtime images are several GB.
	imagePullTimeout = 30 * time.Minute
)

// Manager loads models on demand.
type Manager struct {
	cat      *catalog.Catalog
	store    *store.Store
	backend  backend.Backend
	adapters adapter.Registry
	log      *slog.Logger
	health   *http.Client
	poll     time.Duration

	// lock is a one-slot semaphore instead of a sync.Mutex so that a request
	// waiting behind a running load can give up when its client goes away.
	lock    chan struct{}
	current *running
	closed  bool
}

type running struct {
	model catalog.Model
	inst  backend.Instance
}

var _ proxy.Resolver = (*Manager)(nil)

// New returns a Manager.
func New(cat *catalog.Catalog, st *store.Store, be backend.Backend, adapters adapter.Registry, log *slog.Logger) *Manager {
	return &Manager{
		cat:      cat,
		store:    st,
		backend:  be,
		adapters: adapters,
		log:      log,
		health:   &http.Client{Timeout: 2 * time.Second, Transport: proxy.DirectTransport()},
		poll:     500 * time.Millisecond,
		lock:     make(chan struct{}, 1),
	}
}

func (m *Manager) acquire(ctx context.Context) error {
	// Prefer a free lock even if ctx is already done: the load then still
	// happens and the next request finds the model ready.
	select {
	case m.lock <- struct{}{}:
		return nil
	default:
	}
	select {
	case m.lock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) release() { <-m.lock }

// Cleanup removes runtime containers left behind by a previous run.
func (m *Manager) Cleanup(ctx context.Context) error {
	insts, err := m.backend.List(ctx, map[string]string{LabelManaged: "true"})
	if err != nil {
		return fmt.Errorf("list leftover runtimes: %w", err)
	}
	for _, inst := range insts {
		m.log.Info("removing leftover runtime", "container", inst.Name)
		if err := m.backend.Remove(ctx, inst.ID, stopGrace); err != nil {
			return err
		}
	}
	return nil
}

// Ensure makes the model ready and returns where it is served.
func (m *Manager) Ensure(ctx context.Context, id string) (proxy.Target, error) {
	model, ok := m.cat.Get(id)
	if !ok {
		return proxy.Target{}, fmt.Errorf("%w: %q", proxy.ErrUnknownModel, id)
	}
	if !m.store.Has(model) {
		return proxy.Target{}, fmt.Errorf("%w: run `vramgate models pull %s`", proxy.ErrModelNotPulled, id)
	}
	if err := m.acquire(ctx); err != nil {
		return proxy.Target{}, err
	}
	defer m.release()
	if m.closed {
		return proxy.Target{}, fmt.Errorf("%w: shutting down", proxy.ErrUnavailable)
	}
	if m.current == nil || m.current.model.ID != id {
		if err := m.replaceLocked(ctx, model); err != nil {
			return proxy.Target{}, err
		}
	}
	// The load above is not aborted by a departed client, so the model stays
	// loaded for the next request, but this caller gets no target.
	if err := ctx.Err(); err != nil {
		return proxy.Target{}, err
	}
	return proxy.Target{Endpoint: m.current.inst.Endpoint, Timeout: model.RequestTimeout}, nil
}

func (m *Manager) replaceLocked(ctx context.Context, model catalog.Model) error {
	if err := m.pullImage(ctx, model); err != nil {
		return err
	}
	// The load outlives the request that triggered it; otherwise an impatient
	// client would abort a load that other requests are waiting for. The load
	// timeout covers unloading the previous model, start and readiness.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), model.LoadTimeout)
	defer cancel()
	if m.current != nil {
		m.log.Info("unloading model", "model", m.current.model.ID, "replaced_by", model.ID)
		if err := m.backend.Remove(ctx, m.current.inst.ID, stopGrace); err != nil {
			m.log.Error("unload failed", "model", m.current.model.ID, "err", err)
			return fmt.Errorf("%w: could not free the GPU for %s", proxy.ErrUnavailable, model.ID)
		}
		m.current = nil
	}
	inst, err := m.start(ctx, model)
	if err != nil {
		return err
	}
	m.current = &running{model: model, inst: inst}
	return nil
}

func (m *Manager) start(ctx context.Context, model catalog.Model) (backend.Instance, error) {
	ad, err := m.adapters.For(model)
	if err != nil {
		return backend.Instance{}, err
	}
	spec, err := ad.ContainerSpec(model, m.store.Dir(model))
	if err != nil {
		return backend.Instance{}, err
	}
	spec.Name = "vramgate-" + model.ID
	spec.Labels = map[string]string{LabelManaged: "true", LabelModel: model.ID, LabelRevision: model.Source.Revision}

	// A leftover container of ours (crash, lost create response) would make the
	// create fail with a name conflict. Remove only containers carrying our
	// labels; a foreign container with the same name is left alone. Best effort.
	if stale, err := m.backend.List(ctx, map[string]string{LabelManaged: "true", LabelModel: model.ID}); err != nil {
		m.log.Warn("listing stale runtimes before start", "model", model.ID, "err", err)
	} else {
		for _, inst := range stale {
			m.log.Info("removing stale runtime", "model", model.ID, "container", inst.Name)
			if err := m.backend.Remove(ctx, inst.ID, stopGrace); err != nil {
				m.log.Warn("removing stale runtime", "model", model.ID, "err", err)
			}
		}
	}

	began := time.Now()
	m.log.Info("loading model", "model", model.ID, "image", model.Image)
	inst, err := m.backend.Start(ctx, spec)
	if err != nil {
		m.log.Error("runtime failed to start", "model", model.ID, "err", err)
		return backend.Instance{}, fmt.Errorf("%w: %s failed to start", proxy.ErrUnavailable, model.ID)
	}
	if err := m.waitReady(ctx, ad, inst); err != nil {
		cleanup, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
		defer cancelCleanup()
		logs, _ := m.backend.Logs(cleanup, inst.ID, 30)
		m.log.Error("model did not become ready", "model", model.ID, "endpoint", inst.Endpoint,
			"elapsed", time.Since(began).Round(time.Millisecond).String(), "err", err, "runtime_logs", logs)
		if rmErr := m.backend.Remove(cleanup, inst.ID, 0); rmErr != nil {
			m.log.Error("removing failed runtime", "model", model.ID, "err", rmErr)
		}
		return backend.Instance{}, fmt.Errorf("%w: %s did not become ready", proxy.ErrUnavailable, model.ID)
	}
	m.log.Info("model ready", "model", model.ID, "load_seconds", time.Since(began).Seconds())
	return inst, nil
}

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
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// Close unloads the running model. The removal gets its own time budget, so
// it still happens when ctx has already expired. If a load is still in
// progress when ctx expires, Close returns ctx.Err() and leftovers are removed
// by Cleanup at the next start.
func (m *Manager) Close(ctx context.Context) error {
	if err := m.acquire(ctx); err != nil {
		return err
	}
	defer m.release()
	m.closed = true
	if m.current == nil {
		return nil
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
	defer cancel()
	err := m.backend.Remove(rctx, m.current.inst.ID, stopGrace)
	m.current = nil
	return err
}

// pullImage makes sure the runtime image is local, outside the load timeout.
func (m *Manager) pullImage(ctx context.Context, model catalog.Model) error {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), imagePullTimeout)
	defer cancel()
	began := time.Now()
	m.log.Info("pulling runtime image", "model", model.ID, "image", model.Image)
	if err := m.backend.Pull(pctx, model.Image); err != nil {
		m.log.Error("pulling runtime image failed", "model", model.ID, "image", model.Image, "err", err)
		return fmt.Errorf("%w: runtime image for %s unavailable", proxy.ErrUnavailable, model.ID)
	}
	m.log.Info("runtime image ready", "model", model.ID, "elapsed", time.Since(began).Round(time.Millisecond).String())
	return nil
}
