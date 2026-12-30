package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/state"
	"github.com/Cl3mi/vramgate/internal/store"
	"github.com/Cl3mi/vramgate/internal/trace"
)

// Config configures a Manager.
type Config struct {
	Catalog  *catalog.Catalog
	Store    *store.Store
	Backend  backend.Backend
	Adapters adapter.Registry
	// GPU measures the VRAM of loaded runtimes; nil disables learning.
	GPU       gpu.GPU
	BudgetMiB int
	// StatePath is the state file (modes, aliases, learned VRAM).
	StatePath string
	// Instance tells this vramgate's runtimes apart from those of another
	// vramgate on the same Docker daemon.
	Instance string
	// DrainTimeout bounds how long an unload waits for in-flight requests.
	DrainTimeout time.Duration
	// ReconcileInterval is how often runtimes are checked for crashes.
	ReconcileInterval time.Duration
	Log               *slog.Logger
	// Observer is told about loads, swaps and lost runtimes (metrics); nil
	// for none.
	Observer Observer
	// PrefetchImages pulls the runtime image of every pulled model in the
	// background after Start, so that no first request waits for one.
	PrefetchImages bool
	// Tracer records spans of loads, wakes, sleeps, unloads and image
	// pulls, as children of the request that caused them; nil for none.
	Tracer *trace.Tracer
}

// Observer is told about scheduler events, for metrics; the gauges come
// from Status instead. Its methods run on the scheduler loop or a worker
// goroutine and must not block.
type Observer interface {
	// Loaded reports a load that finished: how long the runtime took from
	// its start to answering (the image pull and the wait for the GPU slot
	// not included).
	Loaded(model string, d time.Duration)
	// Swapped reports a swap that finished: from the command to the alias
	// pointing at the ready target. Refused and rolled-back swaps are not
	// reported.
	Swapped(alias string, d time.Duration)
	// RuntimeLost reports a runtime gone while its model was loaded: one
	// the reconciler found crashed or stopped, or one that did not wake.
	RuntimeLost(model string)
	// Arrived reports a request for a pulled model reaching the scheduler,
	// with the phase the model was in (Phase names). Admin activations are
	// not requests.
	Arrived(model, phase string)
	// Admitted reports a request admitted to a ready runtime, with how
	// long it waited since it arrived.
	Admitted(model string, wait time.Duration)
	// Exited reports a model leaving the GPU (action "unload") or going to
	// sleep ("sleep"), with the Reason (ReasonEvicted, ...) and, for an
	// eviction, the model it made room for. Retries are not reported.
	Exited(model, action, reason, by string)
}

type nopObserver struct{}

func (nopObserver) Loaded(string, time.Duration)          {}
func (nopObserver) Swapped(string, time.Duration)         {}
func (nopObserver) RuntimeLost(string)                    {}
func (nopObserver) Arrived(string, string)                {}
func (nopObserver) Admitted(string, time.Duration)        {}
func (nopObserver) Exited(string, string, string, string) {}

// Manager runs the scheduler core and carries out its actions. It
// implements proxy.Resolver.
type Manager struct {
	cfg    Config
	kept   state.File     // state entries the catalog does not use; saved unchanged
	params adapter.Params // set by Start, read-only afterwards
	log    *slog.Logger
	health *http.Client
	ops    *http.Client // sleep and wake; bounded by their context
	poll   time.Duration
	tick   time.Duration
	// gpu is the one slot for GPU lifecycle operations (load, unload, sleep,
	// wake): see acquireGPU.
	gpu chan struct{}

	msgs    chan msg
	stop    chan struct{}
	done    chan struct{}
	closing atomic.Bool
	nextReq atomic.Uint64
	snap    atomic.Pointer[Snapshot]
	runCtx  context.Context
	cancel  context.CancelFunc
	once    sync.Once

	// Owned by the loop goroutine.
	core        *State
	waiters     map[ReqID]chan result
	insts       map[string]backend.Instance
	instEpoch   map[string]uint64 // epoch at which insts[id] was set
	epoch       uint64
	outstanding int      // background goroutines that will post a result
	answers     []answer // replies of the event being applied; sent after publish
	reconciling bool
	removing    map[string]bool // container IDs being removed in the background
	swaps       map[ReqID]swapStart
	remeasured  map[string]uint64 // instEpoch of the load measured again (remeasure)
	measuring   map[string]uint64 // instEpoch of the load being measured again
	// reqSpans are the span contexts of waiting requests, the parents of
	// the scheduler work they wait for. evictedFor lists the models
	// evicted to make room for a model, for the span of its load or wake.
	reqSpans   map[ReqID]trace.SpanContext
	evictedFor map[string][]string
}

// swapStart is a swap waiting for its reply, for Observer.Swapped.
type swapStart struct {
	alias string
	at    time.Time
}

var _ proxy.Resolver = (*Manager)(nil)

// msg is one input to the loop.
type msg struct {
	ev       Event
	reply    chan result        // for Request, SetMode, Swap
	ack      chan struct{}      // closed once ev is applied
	inst     backend.Instance   // with Loaded (success) and Adopt
	observed []backend.Instance // reconciler result (ev is nil)
	listed   bool               // with observed: the listing succeeded
	removed  string             // container ID whose background removal finished
	measure  string             // a model whose runtime answered successfully (remeasure)
	// With a Measured from remeasure: the instEpoch of the load it
	// measured, and whether the measurement succeeded.
	measuredEpoch uint64
	measuredOK    bool
	epoch         uint64 // with observed: m.epoch when the listing began
	bg            bool   // posted by a background goroutine
	drain         bool   // fail the current waiters (Drain)
	prefetch      bool   // start the image prefetch; with bg, it has ended
	// span is the span context of a Request's caller (the proxy's admit
	// span), if it is traced.
	span trace.SpanContext
}

type result struct {
	model    string
	endpoint string
	err      error
	// remeasure: report a successful answer, so the model's VRAM is
	// measured again (see remeasure).
	remeasure bool
}

type answer struct {
	to  chan result
	res result
}

// Snapshot is a read-only view of the scheduler for status pages.
type Snapshot struct {
	BudgetMiB int               `json:"budget_mib"`
	Aliases   map[string]string `json:"aliases"`
	Swapping  string            `json:"swapping,omitempty"`
	Models    []ModelStatus     `json:"models"`
}

// ModelStatus is one model in a Snapshot.
type ModelStatus struct {
	ID          string     `json:"id"`
	Mode        state.Mode `json:"mode"`
	Phase       string     `json:"phase"`
	ReservedMiB int        `json:"reserved_mib"`
	NeedMiB     int        `json:"need_mib"`
	LearnedMiB  int        `json:"learned_mib"`
	InFlight    int        `json:"in_flight"`
	Queued      int        `json:"queued"`
	StandbyMiB  int        `json:"standby_mib,omitempty"`
	Reason      string     `json:"reason,omitempty"`
}

// clientError carries a proxy sentinel (for the HTTP status) and the
// scheduler error (for the message and errors.Is).
type clientError struct{ kind, err error }

func (e clientError) Error() string   { return e.err.Error() }
func (e clientError) Unwrap() []error { return []error{e.kind, e.err} }

func toClient(err error) error {
	kind := proxy.ErrUnavailable
	switch {
	case errors.Is(err, ErrUnknown):
		kind = proxy.ErrUnknownModel
	case errors.Is(err, ErrQueueFull):
		kind = proxy.ErrQueueFull
	}
	return clientError{kind: kind, err: err}
}

var errShuttingDown = clientError{kind: proxy.ErrUnavailable, err: errors.New("shutting down")}

// New loads the state file and returns a Manager. Call Start before use.
func New(cfg Config) (*Manager, error) {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Observer == nil {
		cfg.Observer = nopObserver{}
	}
	if cfg.DrainTimeout <= 0 {
		cfg.DrainTimeout = 2 * time.Minute
	}
	if cfg.ReconcileInterval <= 0 {
		cfg.ReconcileInterval = 10 * time.Second
	}
	st, err := state.Load(cfg.StatePath)
	if err != nil {
		return nil, err
	}
	var models []ModelConfig
	for _, cm := range cfg.Catalog.Models {
		standby := 0 // only runtimes that can sleep get a standby
		if ad, err := cfg.Adapters.For(cm); err == nil {
			if _, ok := ad.(adapter.Sleeper); ok {
				standby = cm.StandbyMiB
			}
		}
		models = append(models, ModelConfig{
			ID:          cm.ID,
			Mode:        st.Modes[cm.ID],
			EstimateMiB: cm.VRAMEstimateMiB,
			LearnedMiB:  st.LearnedMiB[state.LearnedKey(cm.ID, cm.Source.Revision)],
			StandbyMiB:  standby,
			MaxQueue:    cm.MaxQueue,
		})
	}
	aliases := map[string]string{}
	for a, id := range cfg.Catalog.Aliases {
		aliases[a] = id
	}
	for a, id := range st.Aliases {
		def, known := cfg.Catalog.Aliases[a]
		if _, ok := cfg.Catalog.Get(id); !known || !ok {
			cfg.Log.Warn("ignoring alias from state file", "alias", a, "model", id)
			continue
		}
		if id != def && cfg.Catalog.Locked(a) {
			cfg.Log.Warn("ignoring alias from state file: the alias is locked (locked_aliases), so it follows the catalog",
				"alias", a, "model", id, "default", def)
			continue
		}
		if modalityDiffers(cfg.Catalog, def, id) {
			cfg.Log.Warn("ignoring alias from state file: modality differs from the catalog default",
				"alias", a, "model", id, "default", def)
			continue
		}
		aliases[a] = id
	}
	// Entries for models and aliases missing from the catalog are not used,
	// but kept so that they come back when the catalog does.
	kept := state.File{Modes: map[string]state.Mode{}, Aliases: map[string]string{}, LearnedMiB: map[string]int{}}
	for id, mode := range st.Modes {
		if _, ok := cfg.Catalog.Get(id); !ok {
			cfg.Log.Warn("ignoring mode of a model not in the catalog", "model", id)
			kept.Modes[id] = mode
		}
	}
	for key, mib := range st.LearnedMiB {
		id, _, _ := strings.Cut(key, "@")
		if _, ok := cfg.Catalog.Get(id); !ok {
			kept.LearnedMiB[key] = mib
		}
	}
	for a, id := range st.Aliases {
		if _, ok := cfg.Catalog.Aliases[a]; !ok {
			kept.Aliases[a] = id
		}
	}
	m := &Manager{
		cfg:     cfg,
		log:     cfg.Log,
		health:  &http.Client{Timeout: 2 * time.Second, Transport: proxy.DirectTransport()},
		ops:     &http.Client{Transport: proxy.DirectTransport()},
		gpu:     make(chan struct{}, 1),
		poll:    500 * time.Millisecond,
		tick:    time.Second,
		msgs:    make(chan msg, 64),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
		core:    NewState(cfg.BudgetMiB, models, aliases),
		kept:    kept,
		waiters: map[ReqID]chan result{},
		insts:   map[string]backend.Instance{},

		instEpoch: map[string]uint64{},
		removing:  map[string]bool{},
		swaps:     map[ReqID]swapStart{},

		remeasured: map[string]uint64{},
		measuring:  map[string]uint64{},
		reqSpans:   map[ReqID]trace.SpanContext{},
		evictedFor: map[string][]string{},
	}
	m.runCtx, m.cancel = context.WithCancel(context.Background())
	m.publish()
	return m, nil
}

// Start adopts healthy runtimes left by a previous run, removes the rest,
// starts the scheduler loop and loads pinned models.
func (m *Manager) Start(ctx context.Context) error {
	params, err := NodeParams(ctx, m.cfg.GPU, m.cfg.BudgetMiB)
	if err != nil {
		return err
	}
	m.params = params
	adopt, err := m.discover(ctx)
	if err != nil {
		return err
	}
	go m.run()
	for _, f := range adopt {
		m.post(msg{ev: Adopt{Model: f.inst.Labels[LabelModel], Asleep: f.asleep}, inst: f.inst})
	}
	m.post(msg{ev: Tick{}})
	if m.cfg.PrefetchImages {
		m.post(msg{prefetch: true})
	}
	return nil
}

// post sends a message to the loop unless it has exited.
func (m *Manager) post(ms msg) bool {
	select {
	case m.msgs <- ms:
		return true
	case <-m.done:
		return false
	}
}

// Ensure admits a request for a model id or alias, loading the model if
// needed. The returned Target's Release must be called when the request is
// over. The load (or wake) it waits for is traced as a child of ctx's span.
func (m *Manager) Ensure(ctx context.Context, name string) (proxy.Target, error) {
	return m.ensure(ctx, name, true)
}

// PhaseOf returns the phase of model id ("" if unknown). It implements
// proxy.PhaseSource.
func (m *Manager) PhaseOf(id string) string {
	for _, mod := range m.snap.Load().Models {
		if mod.ID == id {
			return mod.Phase
		}
	}
	return ""
}

// ensure is Ensure; request says whether the call is an API request, which
// the Observer is told about (Activate's is not).
func (m *Manager) ensure(ctx context.Context, name string, request bool) (proxy.Target, error) {
	// A request whose client has already gone must not trigger a load.
	if err := ctx.Err(); err != nil {
		return proxy.Target{}, err
	}
	if m.closing.Load() {
		return proxy.Target{}, errShuttingDown
	}
	model, err := m.Lookup(name)
	if err != nil {
		return proxy.Target{}, err
	}
	id := model.ID
	if !m.cfg.Store.Has(model) {
		return proxy.Target{}, fmt.Errorf("%w: run `vramgate models pull %s`", proxy.ErrModelNotPulled, id)
	}
	arrived := time.Now()
	if request {
		m.cfg.Observer.Arrived(id, m.PhaseOf(id))
	}
	req := m.reqID()
	reply := make(chan result, 1)
	if !m.post(msg{ev: Request{Req: req, Name: name}, reply: reply, span: trace.SpanContextFrom(ctx)}) {
		return proxy.Target{}, errShuttingDown
	}
	timer := time.NewTimer(model.QueueTimeout)
	defer timer.Stop()
	select {
	case r := <-reply:
		if request && r.err == nil {
			m.cfg.Observer.Admitted(r.model, time.Since(arrived))
		}
		return m.target(r)
	case <-ctx.Done():
		m.withdraw(req, reply)
		return proxy.Target{}, ctx.Err()
	case <-timer.C:
		m.withdraw(req, reply)
		return proxy.Target{}, fmt.Errorf("waiting for %s: %w", id, context.DeadlineExceeded)
	}
}

// Lookup returns the catalog entry that name, a model id or alias, refers to
// now. It implements proxy.Resolver.
func (m *Manager) Lookup(name string) (catalog.Model, error) {
	id := name
	if target, ok := m.snap.Load().Aliases[name]; ok {
		id = target
	}
	model, ok := m.cfg.Catalog.Get(id)
	if !ok {
		return catalog.Model{}, fmt.Errorf("%w: %q", proxy.ErrUnknownModel, name)
	}
	return model, nil
}

func (m *Manager) target(r result) (proxy.Target, error) {
	if r.err != nil {
		return proxy.Target{}, toClient(r.err)
	}
	model, _ := m.cfg.Catalog.Get(r.model)
	var once sync.Once
	release := func() { once.Do(func() { m.post(msg{ev: Done{Model: r.model}}) }) }
	t := proxy.Target{Endpoint: r.endpoint, Timeout: model.RequestTimeout, Release: release, Model: model}
	if r.remeasure {
		var answered sync.Once
		t.Answered = func(status int) {
			if status >= 200 && status <= 299 {
				answered.Do(func() { m.post(msg{measure: r.model}) })
			}
		}
	}
	return t, nil
}

var _ proxy.RewriterSource = (*Manager)(nil)

// RewriterFor returns the adapter of m as a Rewriter, or nil if it does not
// rewrite requests. It implements proxy.RewriterSource.
func (m *Manager) RewriterFor(model catalog.Model) adapter.Rewriter {
	ad, err := m.cfg.Adapters.For(model)
	if err != nil {
		return nil
	}
	rw, _ := ad.(adapter.Rewriter)
	return rw
}

// withdraw cancels a waiting request. If it was admitted in the meantime,
// the admission is released again.
func (m *Manager) withdraw(req ReqID, reply chan result) {
	ack := make(chan struct{})
	if m.post(msg{ev: Cancel{Req: req}, ack: ack}) {
		select {
		case <-ack:
		case <-m.done:
		}
	}
	select {
	case r := <-reply:
		if r.err == nil {
			m.post(msg{ev: Done{Model: r.model}})
		}
	default:
	}
}

// call sends an admin event and waits for its reply.
func (m *Manager) call(ctx context.Context, ev Event) error {
	if m.closing.Load() {
		return errShuttingDown
	}
	reply := make(chan result, 1)
	if !m.post(msg{ev: ev, reply: reply}) {
		return errShuttingDown
	}
	select {
	case r := <-reply:
		return r.err
	case <-ctx.Done():
		return fmt.Errorf("%w (the operation continues in the background)", ctx.Err())
	}
}

func (m *Manager) reqID() ReqID { return ReqID(m.nextReq.Add(1)) }

// Activate sets a model to pinned or on-demand. A pinned model is loaded
// before Activate returns.
func (m *Manager) Activate(ctx context.Context, id string, mode state.Mode) error {
	model, ok := m.cfg.Catalog.Get(id)
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknown, id)
	}
	if !m.cfg.Store.Has(model) {
		return fmt.Errorf("%s is not pulled: run `vramgate models pull %s`", id, id)
	}
	if err := m.call(ctx, SetMode{Req: m.reqID(), Model: id, Mode: mode}); err != nil {
		return err
	}
	if mode != state.Pinned {
		return nil
	}
	t, err := m.ensure(ctx, id, false) // waits for the load
	if err != nil {
		return err
	}
	t.Release()
	return nil
}

// Deactivate stops serving a model and unloads it once its requests finish.
func (m *Manager) Deactivate(ctx context.Context, id string) error {
	return m.call(ctx, SetMode{Req: m.reqID(), Model: id, Mode: state.Disabled})
}

// Standby puts an idle, ready, on-demand model to sleep (vLLM sleep mode),
// so that it keeps only its standby_mib of VRAM. It returns once the model is
// asleep. The next request wakes it.
func (m *Manager) Standby(ctx context.Context, id string) error {
	return m.call(ctx, SetStandby{Req: m.reqID(), Model: id})
}

// Swap points alias at to instead of from (§4.4 of the design). It returns
// once the swap has finished or rolled back, or when ctx expires.
func (m *Manager) Swap(ctx context.Context, alias, from, to string) error {
	if m.cfg.Catalog.Locked(alias) {
		return fmt.Errorf("alias %s is locked (locked_aliases in the catalog): change its target in the catalog instead", alias)
	}
	model, ok := m.cfg.Catalog.Get(to)
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknown, to)
	}
	if !m.cfg.Store.Has(model) {
		return fmt.Errorf("%s is not pulled: run `vramgate models pull %s`", to, to)
	}
	if modalityDiffers(m.cfg.Catalog, from, to) {
		return fmt.Errorf("cannot swap %s to %s: they serve different modalities", from, to)
	}
	return m.call(ctx, Swap{Req: m.reqID(), Alias: alias, From: from, To: to})
}

// modalityDiffers reports whether models a and b are both in the catalog and
// serve different modalities.
func modalityDiffers(cat *catalog.Catalog, a, b string) bool {
	ma, okA := cat.Get(a)
	mb, okB := cat.Get(b)
	return okA && okB && ma.Modality != mb.Modality
}

// Status returns the current snapshot.
func (m *Manager) Status() Snapshot {
	s := *m.snap.Load()
	s.Aliases = maps.Clone(s.Aliases)
	return s
}

// Drain makes new and waiting Ensure, Activate and Swap calls fail with
// "shutting down" without unloading anything or aborting loads; Close
// finishes the shutdown. Call it before draining the HTTP server so that
// requests queued behind a long load do not hold the drain.
func (m *Manager) Drain() {
	m.closing.Store(true)
	m.post(msg{drain: true})
}

// failWaiters answers every waiting request with errShuttingDown.
func (m *Manager) failWaiters() {
	for req, w := range m.waiters {
		w <- result{err: errShuttingDown}
		delete(m.waiters, req)
	}
	clear(m.reqSpans)
}

// Close stops the scheduler. Loaded runtimes keep running and are adopted
// by the next Start; loads in progress are aborted and their runtimes
// removed. Close waits for background work until ctx expires.
func (m *Manager) Close(ctx context.Context) error {
	m.once.Do(func() {
		m.closing.Store(true)
		close(m.stop)
	})
	select {
	case <-m.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) run() {
	defer close(m.done)
	tick := time.NewTicker(m.tick)
	defer tick.Stop()
	reconcile := time.NewTicker(m.cfg.ReconcileInterval)
	defer reconcile.Stop()
	stop := m.stop
	for {
		select {
		case ms := <-m.msgs:
			m.handle(ms)
		case <-tick.C:
			if stop != nil {
				m.apply(Tick{})
			}
		case <-reconcile.C:
			if !m.reconciling && stop != nil {
				m.reconciling = true
				epoch := m.epoch
				m.background(func() msg {
					insts, ok := m.observe()
					return msg{observed: insts, listed: ok, epoch: epoch}
				})
			}
		case <-stop:
			stop = nil
			m.cancel()
			m.failWaiters()
		}
		if stop == nil && m.outstanding == 0 {
			return
		}
	}
}

// background runs f in a goroutine and posts its result to the loop.
func (m *Manager) background(f func() msg) {
	m.outstanding++
	go func() {
		ms := f()
		ms.bg = true
		m.post(ms)
	}()
}

func (m *Manager) handle(ms msg) {
	if ms.drain {
		m.failWaiters()
		return
	}
	if ms.measure != "" {
		m.remeasure(ms.measure)
		return
	}
	if ms.prefetch {
		if ms.bg {
			m.outstanding--
		} else {
			m.background(func() msg { m.prefetchImages(m.runCtx); return msg{prefetch: true} })
		}
		return
	}
	if ms.bg {
		m.outstanding--
	}
	if ms.ev == nil {
		m.reconciling = false
		if ms.listed {
			m.reconcile(ms.observed, ms.epoch)
		}
		return
	}
	if ms.removed != "" {
		delete(m.removing, ms.removed)
	}
	if m.closing.Load() {
		switch ms.ev.(type) {
		case Request, SetMode, Swap, SetStandby:
			ms.reply <- result{err: errShuttingDown}
			return
		}
	}
	switch ev := ms.ev.(type) {
	case Request:
		m.waiters[ev.Req] = ms.reply
		if ms.span.Valid() {
			m.reqSpans[ev.Req] = ms.span
		}
	case SetMode:
		m.waiters[ev.Req] = ms.reply
	case Swap:
		m.waiters[ev.Req] = ms.reply
		m.swaps[ev.Req] = swapStart{alias: ev.Alias, at: time.Now()}
	case SetStandby:
		m.waiters[ev.Req] = ms.reply
	case Cancel:
		delete(m.waiters, ev.Req)
		delete(m.reqSpans, ev.Req)
	case Loaded:
		if ev.Err == nil {
			m.setInst(ev.Model, ms.inst)
		}
	case Adopt:
		m.setInst(ev.Model, ms.inst)
	case Measured:
		if ms.measuredEpoch != 0 {
			m.measuredOnce(ev, ms.measuredEpoch, ms.measuredOK)
		}
	}
	m.apply(ms.ev)
	if ms.ack != nil {
		close(ms.ack)
	}
}

// setInst records the runtime instance of a model.
func (m *Manager) setInst(id string, inst backend.Instance) {
	m.epoch++
	m.insts[id] = inst
	m.instEpoch[id] = m.epoch
}

// apply runs ev through the core and carries out the resulting actions.
// Actions can produce follow-up events, which are applied in turn.
func (m *Manager) apply(ev Event) {
	queue := []Event{ev}
	for len(queue) > 0 {
		ev := queue[0]
		queue = queue[1:]
		for _, a := range Decide(m.core, time.Now(), ev) {
			if next := m.execute(a); next != nil {
				queue = append(queue, next)
			}
		}
		switch ev := ev.(type) {
		case Unloaded:
			if ev.Err == nil {
				delete(m.insts, ev.Model)
				delete(m.instEpoch, ev.Model)
			}
		case Woken:
			// A failed wake removed the runtime; one aborted by Close never ran.
			if ev.Err != nil && !errors.Is(ev.Err, errShuttingDown) {
				delete(m.insts, ev.Model)
				delete(m.instEpoch, ev.Model)
				m.cfg.Observer.RuntimeLost(ev.Model)
			}
		case Crashed:
			if inst, ok := m.insts[ev.Model]; ok {
				m.cfg.Observer.RuntimeLost(ev.Model)
				delete(m.insts, ev.Model)
				delete(m.instEpoch, ev.Model)
				m.removing[inst.ID] = true
				m.background(func() msg { m.removeDead(ev.Model, inst); return msg{ev: Tick{}, removed: inst.ID} })
			}
		}
	}
	m.publish()
	// Answer only now, so that a caller sees the state its call left in
	// Status (the phase after Standby, the alias after Swap).
	for _, a := range m.answers {
		a.to <- a.res
	}
	m.answers = nil
}

// execute carries out one action and returns a follow-up event, if any.
func (m *Manager) execute(a Action) Event {
	switch a := a.(type) {
	case Reply:
		if sw, ok := m.swaps[a.Req]; ok {
			delete(m.swaps, a.Req)
			if a.Err == nil {
				m.cfg.Observer.Swapped(sw.alias, time.Since(sw.at))
			}
		}
		delete(m.reqSpans, a.Req)
		w, ok := m.waiters[a.Req]
		if !ok {
			if a.Err == nil && a.Model != "" { // nobody is waiting: release at once
				return Done{Model: a.Model}
			}
			return nil
		}
		delete(m.waiters, a.Req)
		res := result{model: a.Model, endpoint: m.insts[a.Model].Endpoint, err: a.Err}
		res.remeasure = a.Err == nil && m.wantsRemeasure(a.Model)
		m.answers = append(m.answers, answer{to: w, res: res})
	case Load:
		if m.closing.Load() {
			return Loaded{Model: a.Model, Err: errShuttingDown}
		}
		model, _ := m.cfg.Catalog.Get(a.Model)
		ctx, sp := m.startOp(m.parentFor(a.Model), "vramgate.load", model, "", "")
		m.background(func() msg {
			inst, measured, err := m.load(ctx, model)
			if err == nil {
				sp.SetAttr(trace.MeasuredMiB, measured)
			}
			endOp(sp, err, "load_failed")
			return msg{ev: Loaded{Model: a.Model, Err: err, MeasuredMiB: measured}, inst: inst}
		})
	case Unload:
		if m.closing.Load() {
			// Runtimes outlive Close; the next Start adopts them.
			return Unloaded{Model: a.Model, Err: errShuttingDown}
		}
		model, _ := m.cfg.Catalog.Get(a.Model)
		_, sp := m.exit(model, "unload", a.Reason, a.By)
		inst, ok := m.insts[a.Model]
		m.background(func() msg {
			var err error
			if ok {
				err = m.unload(a.Model, inst)
			}
			endOp(sp, err, "unload_failed")
			return msg{ev: Unloaded{Model: a.Model, Err: err}}
		})
	case Sleep:
		if m.closing.Load() {
			return Slept{Model: a.Model, Err: errShuttingDown}
		}
		model, _ := m.cfg.Catalog.Get(a.Model)
		_, sp := m.exit(model, "sleep", a.Reason, a.By)
		inst := m.insts[a.Model]
		m.background(func() msg {
			err := m.sleep(model, inst)
			endOp(sp, err, "sleep_failed")
			return msg{ev: Slept{Model: a.Model, Err: err}}
		})
	case Wake:
		if m.closing.Load() {
			// The runtime stays asleep; the next Start adopts it as sleeping.
			return Woken{Model: a.Model, Err: errShuttingDown}
		}
		model, _ := m.cfg.Catalog.Get(a.Model)
		_, sp := m.startOp(m.parentFor(a.Model), "vramgate.wake", model, "", "")
		inst := m.insts[a.Model]
		m.background(func() msg {
			err := m.wake(model, inst)
			endOp(sp, err, "wake_failed")
			return msg{ev: Woken{Model: a.Model, Err: err}}
		})
	case StartDrainTimer:
		time.AfterFunc(m.cfg.DrainTimeout, func() { m.post(msg{ev: DrainTimeout(a)}) })
	case Save:
		m.save()
	}
	return nil
}

// parentFor returns the span context of the oldest request waiting for
// model id, or a zero one. Runs on the loop.
func (m *Manager) parentFor(id string) trace.SpanContext {
	if mod := m.core.Models[id]; mod != nil && len(mod.Queue) > 0 {
		return m.reqSpans[mod.Queue[0]]
	}
	return trace.SpanContext{}
}

// startOp starts the span of a GPU operation on model under parent (a root
// span if it is zero). A load or wake gets the models evicted for it. Runs
// on the loop.
func (m *Manager) startOp(parent trace.SpanContext, name string, model catalog.Model, reason, by string) (context.Context, *trace.Span) {
	ctx, sp := m.cfg.Tracer.StartRemote(m.runCtx, parent, name, trace.Internal)
	sp.SetAttr(trace.Model, model.ID)
	sp.SetAttr(trace.Runtime, model.Runtime)
	if reason != "" {
		sp.SetAttr(trace.Reason, reason)
	}
	if by != "" {
		sp.SetAttr(trace.By, by)
	}
	if name == "vramgate.load" || name == "vramgate.wake" {
		if ev := m.evictedFor[model.ID]; len(ev) > 0 {
			sp.SetAttr(trace.Evicted, strings.Join(ev, ","))
		}
		delete(m.evictedFor, model.ID)
	}
	return ctx, sp
}

// exit reports an unload or sleep to the Observer (not a retry: no reason)
// and starts its span: for an eviction, a child of the request that needed
// the room. Runs on the loop.
func (m *Manager) exit(model catalog.Model, action, reason, by string) (context.Context, *trace.Span) {
	if reason != "" {
		m.cfg.Observer.Exited(model.ID, action, reason, by)
	}
	var parent trace.SpanContext
	if by != "" {
		m.evictedFor[by] = append(m.evictedFor[by], model.ID)
		parent = m.parentFor(by)
	}
	return m.startOp(parent, "vramgate."+action, model, reason, by)
}

// endOp ends the span of an operation, marking it failed with errType.
func endOp(sp *trace.Span, err error, errType string) {
	if err != nil {
		if errors.Is(err, errShuttingDown) || errors.Is(err, context.Canceled) {
			errType = "canceled"
		}
		sp.SetError(errType)
	}
	sp.End()
}

func (m *Manager) save() {
	f := state.File{Modes: maps.Clone(m.kept.Modes), Aliases: maps.Clone(m.kept.Aliases), LearnedMiB: maps.Clone(m.kept.LearnedMiB)}
	for id, mod := range m.core.Models {
		if mod.Mode != state.OnDemand {
			f.Modes[id] = mod.Mode
		}
		if mod.LearnedMiB > 0 {
			cm, _ := m.cfg.Catalog.Get(id)
			f.LearnedMiB[state.LearnedKey(id, cm.Source.Revision)] = mod.LearnedMiB
		}
	}
	// Only swapped aliases are saved; the catalog owns the defaults.
	for a, id := range m.core.Aliases {
		if id != m.cfg.Catalog.Aliases[a] {
			f.Aliases[a] = id
		}
	}
	if err := state.Save(m.cfg.StatePath, f); err != nil {
		m.log.Error("saving state", "path", m.cfg.StatePath, "err", err)
	}
}

func (m *Manager) publish() {
	s := &Snapshot{BudgetMiB: m.core.BudgetMiB, Aliases: map[string]string{}}
	for a, id := range m.core.Aliases {
		s.Aliases[a] = id
	}
	s.Swapping, _ = m.core.Swapping()
	for _, mod := range m.core.Models {
		s.Models = append(s.Models, ModelStatus{
			ID: mod.ID, Mode: mod.Mode, Phase: mod.Phase.String(), ReservedMiB: mod.ReservedMiB,
			NeedMiB: mod.NeedMiB(), LearnedMiB: mod.LearnedMiB, InFlight: mod.InFlight,
			Queued: len(mod.Queue), StandbyMiB: mod.StandbyMiB, Reason: mod.Reason,
		})
	}
	slices.SortFunc(s.Models, func(a, b ModelStatus) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		}
		return 0
	})
	m.snap.Store(s)
}
