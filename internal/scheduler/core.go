// Package scheduler decides which models hold GPU memory. Its core, Decide,
// is a pure state machine: it takes an event (a request arrived, a load
// finished, ...) and returns the actions to carry out (load, unload, answer a
// request). It does no I/O, so it is tested in isolation, including with
// property-based tests of its invariants. Manager runs the core in a single
// goroutine and executes the actions against the container backend.
package scheduler

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/Cl3mi/vramgate/internal/state"
)

// Phase is where a model is in its lifecycle.
type Phase uint8

const (
	Idle       Phase = iota // not loaded, holds no VRAM
	Loading                 // runtime starting; VRAM reserved
	Ready                   // serving requests
	Draining                // finishing admitted requests, admits none; then unloads
	Unloading               // runtime being removed; VRAM still reserved
	Failed                  // rejects requests until RetryAt (circuit breaker)
	Suspending              // runtime going to sleep; VRAM still reserved
	Sleeping                // runtime asleep (standby); reserves StandbyMiB
	Waking                  // runtime waking up; VRAM reserved
)

var phaseNames = [...]string{"idle", "loading", "ready", "draining", "unloading", "failed", "suspending", "sleeping", "waking"}

func (p Phase) String() string { return phaseNames[p] }

// PhaseNames returns the name of every phase, in order.
func PhaseNames() []string { return slices.Clone(phaseNames[:]) }

// Breaker and retry settings.
const (
	maxFailures   = 3               // load failures or crashes that open the breaker
	breakerWindow = 5 * time.Minute // open breaker rejects this long; ready this long clears failures
	retryBase     = 5 * time.Second // first reload delay of a crashed pinned model
	unloadRetry   = 10 * time.Second
)

// Errors returned to requests and admin operations.
var (
	ErrUnknown     = errors.New("unknown model")
	ErrDisabled    = errors.New("model is disabled")
	ErrNoFit       = errors.New("model does not fit in the VRAM budget")
	ErrQueueFull   = errors.New("too many requests waiting for the model")
	ErrFailed      = errors.New("model failed to load")
	ErrSleepFailed = errors.New("model failed to go to sleep")
	ErrDraining    = errors.New("model is being unloaded")
	ErrBusy        = errors.New("model is busy changing state, retry later")
	ErrSwapBusy    = errors.New("another swap is in progress")
	ErrSwapFailed  = errors.New("swap failed")
	ErrNoStandby   = errors.New("model has no standby (standby_mib)")
	ErrNotLoaded   = errors.New("model is not loaded")
)

// Reasons of an Unload or Sleep: why the model leaves the GPU or goes to
// sleep. The retry of a failed unload has none.
const (
	ReasonEvicted     = "evicted"      // to make room for another model (By)
	ReasonDisabled    = "disabled"     // deactivated by the operator
	ReasonSwap        = "swap"         // an alias swap retired it
	ReasonStandby     = "standby"      // put to sleep by the operator
	ReasonSleepFailed = "sleep_failed" // its sleep failed, so it is unloaded
	ReasonStartup     = "startup"      // a runtime found at start that is not adopted
)

// ReqID identifies a waiting request or admin operation.
type ReqID uint64

// Model is the scheduler's view of one catalog model.
type Model struct {
	ID          string
	Mode        state.Mode
	Phase       Phase
	EstimateMiB int
	LearnedMiB  int
	StandbyMiB  int // VRAM held asleep; 0 if the model cannot sleep
	ReservedMiB int
	InFlight    int
	MaxQueue    int
	Queue       []ReqID
	LastUsed    uint64
	Failures    int
	RetryAt     time.Time
	ReadySince  time.Time // when the last load finished; failures clear after breakerWindow
	Reason      string    // last failure
	hold        bool      // loading for a swap: never evicted, loads without requests
	drainGen    uint64    // bumped by every drain; matches the live drain timer
	sleepReqs   []ReqID   // SetStandby calls waiting for Slept
	exit        string    // why the model drains: the Reason of its Unload
	// noSleepUntil: after a failed sleep, eviction unloads the model
	// instead of putting it to sleep until then (SetStandby still tries).
	noSleepUntil time.Time
	// readyGen is bumped each time the model becomes ready (a load, an
	// adoption, a wake): a Measured with an earlier one is of a runtime that
	// is gone or has slept since.
	readyGen uint64
	// lazy: the runtime of this load was measured below a tenth of the
	// estimate (0, no measurement, included), or, adopted, the learned
	// figure is. It probably loads its weights on the first request, so the
	// Manager measures it again after its first answer.
	lazy bool
}

// NeedMiB is the VRAM a load reserves: the larger of the catalog estimate and
// the last measurement.
func (m *Model) NeedMiB() int { return max(m.EstimateMiB, m.LearnedMiB) }

// lazyRatio: a runtime measured below 1/lazyRatio of its model's estimate
// has probably not loaded its weights yet (speaches loads them on the first
// request).
const lazyRatio = 10

// lazyReading reports whether mib is too low to be the VRAM of the model
// loaded: below a tenth of its estimate.
func (m *Model) lazyReading(mib int) bool { return mib*lazyRatio < m.EstimateMiB }

// CanSleep reports whether the model's runtime can be put to sleep.
func (m *Model) CanSleep() bool { return m.StandbyMiB > 0 }

// ModelConfig seeds one model in NewState.
type ModelConfig struct {
	ID          string
	Mode        state.Mode
	EstimateMiB int
	LearnedMiB  int
	// StandbyMiB is the VRAM the model holds asleep. It must be below
	// EstimateMiB; 0 means the model cannot sleep.
	StandbyMiB int
	MaxQueue   int
}

type swap struct {
	req              ReqID
	alias, from, to  string
	fits, rolledBack bool
	keepFrom         bool // another alias still points at from: never drain it
	fromMode, toMode state.Mode
}

// State is everything the scheduler knows. Only Decide changes it.
type State struct {
	BudgetMiB int
	Models    map[string]*Model
	Aliases   map[string]string
	swap      *swap
	pending   []string // models waiting for VRAM; pinned ones first
	clock     uint64
}

// NewState returns the initial state: every model idle.
func NewState(budgetMiB int, models []ModelConfig, aliases map[string]string) *State {
	s := &State{BudgetMiB: budgetMiB, Models: map[string]*Model{}, Aliases: map[string]string{}}
	for _, c := range models {
		mode := c.Mode
		if mode == "" {
			mode = state.OnDemand
		}
		s.Models[c.ID] = &Model{ID: c.ID, Mode: mode, EstimateMiB: c.EstimateMiB, LearnedMiB: c.LearnedMiB,
			StandbyMiB: c.StandbyMiB, MaxQueue: max(1, c.MaxQueue)}
	}
	for a, id := range aliases {
		s.Aliases[a] = id
	}
	return s
}

// Swapping reports the alias of the swap in progress, if any.
func (s *State) Swapping() (alias string, ok bool) {
	if s.swap == nil {
		return "", false
	}
	return s.swap.alias, true
}

// Event is an input to Decide.
type Event interface{ isEvent() }

type (
	// Request asks to admit a request for a model id or alias.
	Request struct {
		Req  ReqID
		Name string
	}
	// Cancel withdraws a waiting request.
	Cancel struct{ Req ReqID }
	// Done reports that an admitted request finished.
	Done struct{ Model string }
	// Loaded reports the end of a load. MeasuredMiB is 0 when unknown.
	Loaded struct {
		Model       string
		Err         error
		MeasuredMiB int
	}
	// Unloaded reports the end of an unload.
	Unloaded struct {
		Model string
		Err   error
	}
	// Crashed reports that a loaded model's runtime is gone.
	Crashed struct{ Model string }
	// Adopt reports a healthy runtime found at startup; Asleep if it was
	// found asleep (standby).
	Adopt struct {
		Model  string
		Asleep bool
	}
	// SetMode activates (pinned or on-demand) or deactivates a model.
	SetMode struct {
		Req   ReqID
		Model string
		Mode  state.Mode
	}
	// Swap points Alias at To instead of From (§4.4 of the design).
	Swap struct {
		Req             ReqID
		Alias, From, To string
	}
	// DrainTimeout forces the unload of a model that is still draining. Gen
	// is the drain generation of the StartDrainTimer that set the timer; a
	// timeout from an earlier drain is ignored.
	DrainTimeout struct {
		Model string
		Gen   uint64
	}
	// Tick drives retries and the circuit breaker.
	Tick struct{}
	// SetStandby puts an idle ready model to sleep. It is answered once the
	// model is asleep.
	SetStandby struct {
		Req   ReqID
		Model string
	}
	// Slept reports the end of a Sleep.
	Slept struct {
		Model string
		Err   error
	}
	// Woken reports the end of a Wake. An error means the runtime is gone:
	// the Manager removes it before reporting.
	Woken struct {
		Model string
		Err   error
	}
	// Measured reports a measurement of a loaded model's VRAM after its
	// load (a runtime that loads its weights on the first request). 0 is
	// no measurement. It changes what the next load reserves, not the
	// current reservation, like the measurement in Loaded. Gen is the
	// model's ready generation when the measurement began; it counts only
	// while that runtime still serves (ready or draining).
	Measured struct {
		Model string
		MiB   int
		Gen   uint64
	}
)

func (Request) isEvent()      {}
func (Cancel) isEvent()       {}
func (Done) isEvent()         {}
func (Loaded) isEvent()       {}
func (Unloaded) isEvent()     {}
func (Crashed) isEvent()      {}
func (Adopt) isEvent()        {}
func (SetMode) isEvent()      {}
func (Swap) isEvent()         {}
func (DrainTimeout) isEvent() {}
func (Tick) isEvent()         {}
func (SetStandby) isEvent()   {}
func (Slept) isEvent()        {}
func (Woken) isEvent()        {}
func (Measured) isEvent()     {}

// Action is an output of Decide.
type Action interface{ isAction() }

type (
	// Reply answers a request or admin operation. For a request, Err == nil
	// means it was admitted to Model and counts as in flight until Done.
	Reply struct {
		Req   ReqID
		Model string
		Err   error
	}
	// Load starts the model's runtime.
	Load struct{ Model string }
	// Unload removes the model's runtime. Reason says why ("" for the
	// retry of a failed unload); By is the model an eviction made room for.
	Unload struct{ Model, Reason, By string }
	// StartDrainTimer schedules a DrainTimeout with the same fields.
	StartDrainTimer struct {
		Model string
		Gen   uint64
	}
	// Save persists modes, aliases and learned VRAM.
	Save struct{}
	// Sleep puts the model's runtime to sleep; Reason and By as for Unload.
	Sleep struct{ Model, Reason, By string }
	// Wake wakes the model's runtime up.
	Wake struct{ Model string }
)

func (Reply) isAction()           {}
func (Load) isAction()            {}
func (Unload) isAction()          {}
func (StartDrainTimer) isAction() {}
func (Save) isAction()            {}
func (Sleep) isAction()           {}
func (Wake) isAction()            {}

type decider struct {
	s   *State
	now time.Time
	out []Action
}

func (d *decider) emit(a Action) { d.out = append(d.out, a) }

// Decide applies ev to s at time now and returns the actions to carry out.
// It has no side effects besides changing s.
func Decide(s *State, now time.Time, ev Event) []Action {
	d := &decider{s: s, now: now}
	switch ev := ev.(type) {
	case Request:
		d.request(ev)
	case Cancel:
		d.cancel(ev)
	case Done:
		d.done(ev)
	case Loaded:
		d.loaded(ev)
	case Unloaded:
		d.unloaded(ev)
	case Crashed:
		d.crashed(ev)
	case Adopt:
		d.adopt(ev)
	case SetMode:
		d.setMode(ev)
	case Swap:
		d.startSwap(ev)
	case DrainTimeout:
		if m := s.Models[ev.Model]; m != nil && m.Phase == Draining && ev.Gen == m.drainGen {
			d.unload(m, m.exit, "")
		}
	case Tick:
		d.tick()
	case SetStandby:
		d.setStandby(ev)
	case Slept:
		d.slept(ev)
	case Woken:
		d.woken(ev)
	case Measured:
		if m := s.Models[ev.Model]; m != nil && (m.Phase == Ready || m.Phase == Draining) && ev.Gen == m.readyGen {
			d.learn(m, ev.MiB)
		}
	}
	d.schedule()
	return d.out
}

func (d *decider) resolve(name string) *Model {
	if id, ok := d.s.Aliases[name]; ok {
		name = id
	}
	return d.s.Models[name]
}

func (d *decider) request(ev Request) {
	m := d.resolve(ev.Name)
	if m == nil {
		d.emit(Reply{Req: ev.Req, Err: fmt.Errorf("%w: %q", ErrUnknown, ev.Name)})
		return
	}
	if m.Mode == state.Disabled {
		d.emit(Reply{Req: ev.Req, Err: fmt.Errorf("%w: %s", ErrDisabled, m.ID)})
		return
	}
	if m.Phase == Failed {
		if d.now.Before(m.RetryAt) || m.ReservedMiB > 0 {
			d.emit(Reply{Req: ev.Req, Err: fmt.Errorf("%w: %s: %s", ErrFailed, m.ID, m.Reason)})
			return
		}
		m.Phase = Idle // breaker half-open: try once more
	}
	switch m.Phase {
	case Ready:
		d.admit(m, ev.Req)
	case Draining:
		d.emit(Reply{Req: ev.Req, Err: fmt.Errorf("%w: %s", ErrDraining, m.ID)})
	case Loading, Unloading, Suspending, Waking:
		d.enqueue(m, ev.Req)
	case Idle, Sleeping:
		if m.NeedMiB() > d.capacity(m, "") {
			d.emit(Reply{Req: ev.Req, Err: fmt.Errorf("%w: %s needs %d MiB, at most %d MiB can be freed", ErrNoFit, m.ID, m.NeedMiB(), d.capacity(m, ""))})
			return
		}
		if d.enqueue(m, ev.Req) {
			d.addPending(m)
		}
	}
}

func (d *decider) admit(m *Model, req ReqID) {
	d.s.clock++
	m.LastUsed = d.s.clock
	m.InFlight++
	d.emit(Reply{Req: req, Model: m.ID})
}

func (d *decider) enqueue(m *Model, req ReqID) bool {
	if len(m.Queue) >= m.MaxQueue {
		d.emit(Reply{Req: req, Err: fmt.Errorf("%w: %s", ErrQueueFull, m.ID)})
		return false
	}
	m.Queue = append(m.Queue, req)
	return true
}

func (d *decider) rejectQueue(m *Model, err error) {
	for _, req := range m.Queue {
		d.emit(Reply{Req: req, Err: err})
	}
	m.Queue = nil
}

func (d *decider) admitQueue(m *Model) {
	for _, req := range m.Queue {
		d.admit(m, req)
	}
	m.Queue = nil
}

func (d *decider) cancel(ev Cancel) {
	for _, m := range d.s.Models {
		if i := slices.Index(m.Queue, ev.Req); i >= 0 {
			m.Queue = slices.Delete(m.Queue, i, i+1)
			return
		}
	}
}

func (d *decider) done(ev Done) {
	m := d.s.Models[ev.Model]
	if m == nil || m.InFlight == 0 {
		return
	}
	m.InFlight--
	if m.Phase == Draining && m.InFlight == 0 {
		d.unload(m, m.exit, "")
	}
}

func (d *decider) loaded(ev Loaded) {
	m := d.s.Models[ev.Model]
	if m == nil || m.Phase != Loading {
		return
	}
	if ev.Err != nil {
		m.ReservedMiB = 0
		d.fail(m, ev.Err.Error())
		d.notReady(m)
		return
	}
	m.lazy = m.lazyReading(ev.MeasuredMiB)
	d.learn(m, ev.MeasuredMiB)
	d.ready(m)
}

// learn records a measurement of m's VRAM (0 is none). A reading below a
// tenth of the estimate, of a runtime that has not loaded its weights yet,
// does not replace a learned figure of a tenth or more: the one measured
// after an earlier first answer is what the next load must reserve.
func (d *decider) learn(m *Model, mib int) {
	if mib <= 0 || mib == m.LearnedMiB || (m.lazyReading(mib) && !m.lazyReading(m.LearnedMiB)) {
		return
	}
	m.LearnedMiB = mib
	d.emit(Save{})
}

// ready finishes a load or wake: the model serves its queue, or drains if it
// was deactivated meanwhile, and a swap waiting for it goes on.
func (d *decider) ready(m *Model) {
	sw := d.s.swap
	m.Phase = Ready
	m.readyGen++
	m.ReadySince, m.RetryAt = d.now, time.Time{}
	if m.Mode == state.Disabled { // deactivated while loading
		d.drain(m, ReasonDisabled)
		return
	}
	d.admitQueue(m)
	switch {
	case sw != nil && !sw.rolledBack && sw.to == m.ID:
		d.completeSwap()
	case sw != nil && sw.rolledBack && sw.from == m.ID:
		d.endSwap(fmt.Errorf("%w: loading %s failed; %s restored", ErrSwapFailed, sw.to, sw.from))
	}
}

// notReady handles a failed load or wake, after fail: the queue is rejected
// and a swap waiting for the model rolls back or ends.
func (d *decider) notReady(m *Model) {
	sw := d.s.swap
	d.rejectQueue(m, fmt.Errorf("%w: %s", ErrFailed, m.ID))
	switch {
	case sw != nil && !sw.rolledBack && sw.to == m.ID:
		d.rollback(m)
	case sw != nil && sw.rolledBack && sw.from == m.ID:
		d.endSwap(fmt.Errorf("%w: loading %s failed and reloading %s failed too", ErrSwapFailed, sw.to, sw.from))
	}
}

// fail records a failed load or crash: the model goes back to idle, or to
// failed once the breaker opens. A pinned model is reloaded after a backoff.
func (d *decider) fail(m *Model, reason string) {
	m.Failures++
	m.Reason = reason
	m.Phase = Idle
	if m.Failures >= maxFailures {
		m.Phase = Failed
		m.RetryAt = d.now.Add(breakerWindow)
		return
	}
	m.RetryAt = d.now.Add(retryBase << (m.Failures - 1))
}

func (d *decider) unloaded(ev Unloaded) {
	m := d.s.Models[ev.Model]
	if m == nil || m.Phase != Unloading {
		return
	}
	if ev.Err != nil {
		m.Phase = Failed
		m.Reason = "unload failed: " + ev.Err.Error()
		m.RetryAt = d.now.Add(unloadRetry)
		d.rejectQueue(m, fmt.Errorf("%w: %s", ErrFailed, m.ID))
		return
	}
	m.Phase = Idle
	m.ReservedMiB = 0
	if len(m.Queue) > 0 || m.hold {
		d.addPending(m)
	}
}

func (d *decider) crashed(ev Crashed) {
	m := d.s.Models[ev.Model]
	if m == nil || (m.Phase != Ready && m.Phase != Draining && m.Phase != Sleeping) {
		return
	}
	asleep := m.Phase == Sleeping
	m.ReservedMiB = 0
	d.fail(m, "runtime exited")
	if asleep {
		// Like a failed wake: its queue fails now, and a swap waiting to wake
		// it rolls back. Once the breaker opens, it leaves pending for good.
		d.notReady(m)
	}
}

func (d *decider) setStandby(ev SetStandby) {
	m := d.s.Models[ev.Model]
	fail := func(err error) { d.emit(Reply{Req: ev.Req, Err: err}) }
	switch {
	case m == nil:
		fail(fmt.Errorf("%w: %q", ErrUnknown, ev.Model))
	case !m.CanSleep():
		fail(fmt.Errorf("%w: %s", ErrNoStandby, m.ID))
	case d.s.swap != nil && (d.s.swap.from == m.ID || d.s.swap.to == m.ID):
		fail(fmt.Errorf("%w: %s is part of the swap of alias %s", ErrSwapBusy, m.ID, d.s.swap.alias))
	case m.Phase == Sleeping:
		d.emit(Reply{Req: ev.Req})
	case m.Phase == Suspending:
		m.sleepReqs = append(m.sleepReqs, ev.Req)
	case m.Mode == state.Pinned:
		fail(fmt.Errorf("%w: %s is pinned; pinned models stay awake", ErrBusy, m.ID))
	case m.Phase == Idle:
		fail(fmt.Errorf("%w: %s", ErrNotLoaded, m.ID))
	case m.Phase != Ready:
		fail(fmt.Errorf("%w: %s is %s", ErrBusy, m.ID, m.Phase))
	case m.InFlight > 0 || len(m.Queue) > 0:
		fail(fmt.Errorf("%w: %s has requests in flight", ErrBusy, m.ID))
	default:
		m.sleepReqs = append(m.sleepReqs, ev.Req)
		d.sleep(m, ReasonStandby, "")
	}
}

// sleep puts an idle ready model to sleep. It keeps its reservation until
// Slept: the VRAM is only free once the runtime is asleep.
func (d *decider) sleep(m *Model, reason, by string) {
	m.Phase = Suspending
	d.emit(Sleep{Model: m.ID, Reason: reason, By: by})
}

// slept finishes a sleep. A model that could not be put to sleep is
// unloaded. One that was deactivated meanwhile is unloaded too, and one that
// got requests meanwhile is woken again.
func (d *decider) slept(ev Slept) {
	m := d.s.Models[ev.Model]
	if m == nil || m.Phase != Suspending {
		return
	}
	for _, req := range m.sleepReqs {
		err := ev.Err
		if err != nil {
			err = fmt.Errorf("%w: %s is unloaded: %w", ErrSleepFailed, m.ID, err)
		}
		d.emit(Reply{Req: req, Err: err})
	}
	m.sleepReqs = nil
	if ev.Err != nil {
		m.Reason = "sleep failed: " + ev.Err.Error()
		m.noSleepUntil = d.now.Add(breakerWindow)
		d.unload(m, ReasonSleepFailed, "")
		return
	}
	m.noSleepUntil = time.Time{}
	m.Phase = Sleeping
	m.ReservedMiB = m.StandbyMiB
	switch {
	case m.Mode == state.Disabled:
		d.unload(m, ReasonDisabled, "")
	case len(m.Queue) > 0:
		d.addPending(m)
	}
}

// woken finishes a wake. A failed wake counts as a crash: the Manager has
// removed the runtime.
func (d *decider) woken(ev Woken) {
	m := d.s.Models[ev.Model]
	if m == nil || m.Phase != Waking {
		return
	}
	if ev.Err != nil {
		m.ReservedMiB = 0
		d.fail(m, "wake failed: "+ev.Err.Error())
		d.notReady(m)
		return
	}
	d.ready(m)
}

func (d *decider) adopt(ev Adopt) {
	m := d.s.Models[ev.Model]
	if m == nil || m.Phase != Idle {
		return
	}
	need := m.NeedMiB()
	if ev.Asleep {
		need = m.StandbyMiB
	}
	if m.Mode == state.Disabled || (ev.Asleep && !m.CanSleep()) || need > d.free() {
		m.Phase = Unloading // reserves nothing; Unloaded returns it to idle
		d.emit(Unload{Model: m.ID, Reason: ReasonStartup})
		return
	}
	d.s.clock++
	m.LastUsed = d.s.clock
	if ev.Asleep {
		// As after Slept; a pinned model is woken as soon as it fits.
		m.Phase = Sleeping
		m.ReservedMiB = m.StandbyMiB
		if m.Mode == state.Pinned {
			d.addPending(m)
		}
		return
	}
	m.Phase = Ready
	m.readyGen++
	m.lazy = m.lazyReading(m.LearnedMiB) // not measured at adoption
	m.ReadySince = d.now
	m.ReservedMiB = m.NeedMiB()
}

func (d *decider) setMode(ev SetMode) {
	m := d.s.Models[ev.Model]
	if m == nil {
		d.emit(Reply{Req: ev.Req, Err: fmt.Errorf("%w: %q", ErrUnknown, ev.Model)})
		return
	}
	if sw := d.s.swap; sw != nil && (sw.from == m.ID || sw.to == m.ID) {
		d.emit(Reply{Req: ev.Req, Err: fmt.Errorf("%w: %s is part of the swap of alias %s", ErrSwapBusy, m.ID, sw.alias)})
		return
	}
	switch ev.Mode {
	case state.Pinned, state.OnDemand:
		if ev.Mode == state.Pinned && m.NeedMiB() > d.capacity(m, "") {
			d.emit(Reply{Req: ev.Req, Err: fmt.Errorf("%w: %s needs %d MiB, pinned models leave %d MiB", ErrNoFit, m.ID, m.NeedMiB(), d.capacity(m, ""))})
			return
		}
		if m.Phase == Unloading || m.Phase == Suspending || (m.Phase == Draining && m.Mode != state.Disabled) {
			d.emit(Reply{Req: ev.Req, Err: fmt.Errorf("%w: %s is %s", ErrBusy, m.ID, m.Phase)})
			return
		}
		if m.Phase == Draining { // re-activated while draining after a deactivate
			m.Phase = Ready
		}
		if m.Phase == Failed && m.ReservedMiB == 0 {
			m.Phase = Idle
		}
		m.Failures, m.RetryAt = 0, time.Time{}
		m.Mode = ev.Mode
		if m.Mode == state.Pinned && (m.Phase == Idle || m.Phase == Sleeping) {
			d.addPending(m)
		}
	case state.Disabled:
		m.Mode = state.Disabled
		d.rejectQueue(m, fmt.Errorf("%w: %s", ErrDisabled, m.ID))
		d.dropPending(m)
		switch m.Phase {
		case Ready:
			d.drain(m, ReasonDisabled)
		case Sleeping:
			d.unload(m, ReasonDisabled, "")
		}
	default:
		d.emit(Reply{Req: ev.Req, Err: fmt.Errorf("unknown mode %q", ev.Mode)})
		return
	}
	d.emit(Save{})
	d.emit(Reply{Req: ev.Req})
}

func (d *decider) startSwap(ev Swap) {
	fail := func(err error) { d.emit(Reply{Req: ev.Req, Err: err}) }
	if d.s.swap != nil {
		fail(fmt.Errorf("%w (alias %s)", ErrSwapBusy, d.s.swap.alias))
		return
	}
	cur, ok := d.s.Aliases[ev.Alias]
	if !ok {
		fail(fmt.Errorf("%w: alias %q", ErrUnknown, ev.Alias))
		return
	}
	if cur != ev.From {
		fail(fmt.Errorf("alias %s points to %s, not %s", ev.Alias, cur, ev.From))
		return
	}
	from, to := d.s.Models[ev.From], d.s.Models[ev.To]
	shared := d.otherAlias(ev.Alias, ev.From)
	except := ev.From
	if shared != "" {
		except = "" // the old model stays loaded beside the target
	}
	switch {
	case from == nil:
		fail(fmt.Errorf("%w: alias %s points to %q", ErrUnknown, ev.Alias, ev.From))
		return
	case to == nil:
		fail(fmt.Errorf("%w: %q", ErrUnknown, ev.To))
		return
	case to == from:
		fail(fmt.Errorf("alias %s already points to %s", ev.Alias, ev.To))
		return
	case to.Mode == state.Disabled:
		fail(fmt.Errorf("%w: %s", ErrDisabled, to.ID))
		return
	case to.NeedMiB() > d.capacity(to, except):
		fail(fmt.Errorf("%w: %s needs %d MiB", ErrNoFit, to.ID, to.NeedMiB()))
		return
	case from.Phase != Ready && from.Phase != Idle && from.Phase != Failed && from.Phase != Sleeping:
		fail(fmt.Errorf("%w: %s is %s", ErrBusy, from.ID, from.Phase))
		return
	case to.Phase != Ready && to.Phase != Idle && to.Phase != Loading && to.Phase != Sleeping && to.Phase != Waking:
		fail(fmt.Errorf("%w: %s is %s", ErrBusy, to.ID, to.Phase))
		return
	}
	// A sleeping old model stays asleep; a sleeping target is woken.
	flipNow := from.Phase != Ready || to.Phase == Ready
	room := d.free() + d.evictable(from.ID)
	if d.canEvict(to, from.ID) {
		room -= to.ReservedMiB // a sleeping target cannot make room for itself
	}
	fits := to.Phase == Loading || to.Phase == Waking || to.NeedMiB()-to.ReservedMiB <= room
	if !flipNow && !fits && shared != "" {
		fail(fmt.Errorf("%w: %s does not fit beside %s, which alias %s still uses", ErrBusy, to.ID, from.ID, shared))
		return
	}
	d.s.swap = &swap{req: ev.Req, alias: ev.Alias, from: from.ID, to: to.ID, keepFrom: shared != "", fromMode: from.Mode, toMode: to.Mode}
	if flipNow {
		// Nothing to drain, or the target is already serving: flip now.
		d.completeSwap()
		return
	}
	to.hold = true
	if fits {
		// Zero downtime: load the target beside the old model, flip, drain.
		d.s.swap.fits = true
		if to.Phase == Idle || to.Phase == Sleeping {
			d.addPending(to)
		}
		return
	}
	// No room for both: drain the old model first. New alias requests wait
	// in the target's queue meanwhile. A pinned old model hands its mode
	// over now, so that it can be unloaded.
	d.s.Aliases[ev.Alias] = to.ID
	d.transferMode()
	d.addPending(to)
	d.drain(from, ReasonSwap)
}

// otherAlias returns an alias other than alias that points at id, or "".
func (d *decider) otherAlias(alias, id string) string {
	var names []string
	for a, target := range d.s.Aliases {
		if a != alias && target == id {
			names = append(names, a)
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	return names[0]
}

// transferMode hands a pinned old model's mode to the target, unless another
// alias keeps using the old model.
func (d *decider) transferMode() {
	sw := d.s.swap
	if sw.fromMode == state.Pinned && !sw.keepFrom {
		d.s.Models[sw.to].Mode = state.Pinned
		d.s.Models[sw.from].Mode = state.OnDemand
	}
}

func (d *decider) completeSwap() {
	sw := d.s.swap
	from, to := d.s.Models[sw.from], d.s.Models[sw.to]
	d.s.Aliases[sw.alias] = to.ID
	to.hold = false
	d.transferMode()
	if to.Mode == state.Pinned && (to.Phase == Idle || to.Phase == Sleeping) {
		d.addPending(to)
	}
	if from.Phase == Ready && !sw.keepFrom {
		d.drain(from, ReasonSwap)
	}
	d.endSwap(nil)
}

// rollback handles a failed load of the swap target: the alias points back
// at the old model, which is reloaded if the swap had already unloaded it.
func (d *decider) rollback(to *Model) {
	sw := d.s.swap
	to.hold = false
	d.s.Aliases[sw.alias] = sw.from
	from := d.s.Models[sw.from]
	from.Mode, to.Mode = sw.fromMode, sw.toMode
	kept := fmt.Errorf("%w: %s did not load; alias %s still points to %s", ErrSwapFailed, to.ID, sw.alias, sw.from)
	switch {
	case from.Phase == Ready:
		d.endSwap(kept)
	case from.Phase == Draining: // still serving: keep it
		from.Phase = Ready
		d.endSwap(kept)
	case from.Phase == Unloading || from.Phase == Loading:
		// Reload once the unload finishes, or wait for the reload under way.
		sw.rolledBack = true
		from.hold = true
	case from.Phase == Idle || (from.Phase == Failed && from.ReservedMiB == 0):
		from.Phase = Idle
		sw.rolledBack = true
		from.hold = true
		d.addPending(from)
	default:
		d.endSwap(fmt.Errorf("%w: %s did not load and %s could not be restored", ErrSwapFailed, to.ID, sw.from))
	}
}

func (d *decider) endSwap(err error) {
	sw := d.s.swap
	d.s.swap = nil
	if from := d.s.Models[sw.from]; from != nil {
		from.hold = false
	}
	if to := d.s.Models[sw.to]; to != nil {
		to.hold = false
	}
	d.emit(Save{})
	d.emit(Reply{Req: sw.req, Err: err})
}

func (d *decider) tick() {
	for _, id := range d.sortedIDs() {
		m := d.s.Models[id]
		if m.Phase == Ready && m.Failures > 0 && !d.now.Before(m.ReadySince.Add(breakerWindow)) {
			m.Failures, m.Reason = 0, ""
		}
		switch {
		case m.Phase == Failed && m.ReservedMiB > 0 && !d.now.Before(m.RetryAt):
			m.Phase = Unloading // retry the failed unload
			d.emit(Unload{Model: m.ID})
		case m.Phase == Failed && !d.now.Before(m.RetryAt):
			m.Phase = Idle
			fallthrough
		case m.Phase == Idle && m.Mode == state.Pinned && !d.now.Before(m.RetryAt):
			if m.Mode == state.Pinned {
				d.addPending(m)
			}
		}
	}
}

// drain stops admitting requests and unloads the model once they finish,
// for reason.
func (d *decider) drain(m *Model, reason string) {
	if m.InFlight == 0 {
		d.unload(m, reason, "")
		return
	}
	m.exit = reason
	m.Phase = Draining
	m.drainGen++
	d.emit(StartDrainTimer{Model: m.ID, Gen: m.drainGen})
}

func (d *decider) unload(m *Model, reason, by string) {
	m.Phase = Unloading
	d.emit(Unload{Model: m.ID, Reason: reason, By: by})
}

func (d *decider) reserved() int {
	sum := 0
	for _, m := range d.s.Models {
		sum += m.ReservedMiB
	}
	return sum
}

func (d *decider) free() int { return d.s.BudgetMiB - d.reserved() }

// capacity is the VRAM m could get after evicting everything evictable:
// the budget minus what pinned and swap-held models hold or will need once
// loaded, whatever their phase. except is a model to leave out of the sum
// (the old model of a swap).
func (d *decider) capacity(m *Model, except string) int {
	c := d.s.BudgetMiB
	for _, o := range d.s.Models {
		if o != m && o.ID != except && (o.Mode == state.Pinned || o.hold) {
			c -= max(o.ReservedMiB, o.NeedMiB())
		}
	}
	return c
}

// canEvict reports whether m may be put to sleep or unloaded to make room:
// an on-demand model, ready or asleep, without requests.
func (d *decider) canEvict(m *Model, except string) bool {
	return (m.Phase == Ready || m.Phase == Sleeping) && m.Mode == state.OnDemand && !m.hold && m.InFlight == 0 &&
		len(m.Queue) == 0 && m.ID != except && (d.s.swap == nil || d.s.swap.from != m.ID)
}

// evictable sums the VRAM of models that could be evicted right now.
func (d *decider) evictable(except string) int {
	sum := 0
	for _, m := range d.s.Models {
		if d.canEvict(m, except) {
			sum += m.ReservedMiB
		}
	}
	return sum
}

func (d *decider) addPending(m *Model) {
	if m.Mode != state.Pinned && !m.hold {
		if !slices.Contains(d.s.pending, m.ID) {
			d.s.pending = append(d.s.pending, m.ID)
		}
		return
	}
	d.dropPending(m) // an entry that became pinned or held moves ahead
	// Pinned and swap targets go ahead of on-demand loads.
	i := 0
	for i < len(d.s.pending) {
		p := d.s.Models[d.s.pending[i]]
		if p.Mode != state.Pinned && !p.hold {
			break
		}
		i++
	}
	d.s.pending = slices.Insert(d.s.pending, i, m.ID)
}

func (d *decider) dropPending(m *Model) {
	if i := slices.Index(d.s.pending, m.ID); i >= 0 {
		d.s.pending = slices.Delete(d.s.pending, i, i+1)
	}
}

// schedule starts the pending loads and wakes that fit, in order, evicting
// idle on-demand models (see evict) to make room. A load that does not fit
// yet waits for evictions or for busy models to go idle; loads behind it
// wait too, so none is starved.
func (d *decider) schedule() {
	for len(d.s.pending) > 0 {
		m := d.s.Models[d.s.pending[0]]
		if m.Phase == Unloading {
			return // reloads once the unload finishes
		}
		wanted := len(m.Queue) > 0 || m.Mode == state.Pinned || m.hold
		if (m.Phase != Idle && m.Phase != Sleeping) || !wanted || m.Mode == state.Disabled {
			d.s.pending = d.s.pending[1:]
			continue
		}
		// A sleeping model already holds its standby VRAM.
		need := m.NeedMiB() - m.ReservedMiB
		except := ""
		if sw := d.s.swap; sw != nil && sw.to == m.ID && !sw.keepFrom {
			except = sw.from
		}
		if m.NeedMiB() > d.capacity(m, except) {
			d.s.pending = d.s.pending[1:]
			d.rejectQueue(m, fmt.Errorf("%w: %s needs %d MiB", ErrNoFit, m.ID, m.NeedMiB()))
			switch sw := d.s.swap; {
			case sw != nil && !sw.rolledBack && sw.to == m.ID:
				d.rollback(m)
			case sw != nil && sw.rolledBack && sw.from == m.ID:
				d.endSwap(fmt.Errorf("%w: %s did not load and %s no longer fits to be restored", ErrSwapFailed, sw.to, sw.from))
			}
			continue
		}
		if need <= d.free() {
			d.s.pending = d.s.pending[1:]
			if m.Phase == Sleeping {
				m.Phase = Waking
				d.emit(Wake{Model: m.ID})
			} else {
				m.Phase = Loading
				d.emit(Load{Model: m.ID})
			}
			m.ReservedMiB = m.NeedMiB()
			continue
		}
		coming := d.free()
		for _, o := range d.s.Models {
			switch o.Phase {
			case Unloading:
				coming += o.ReservedMiB
			case Suspending:
				coming += o.ReservedMiB - o.StandbyMiB
			}
		}
		if need <= coming {
			return // enough is already being freed
		}
		d.evict(need-coming, m.ID)
		return
	}
}

// sleepable reports whether eviction may put m to sleep: it can sleep, and
// its last sleep did not fail within breakerWindow.
func (d *decider) sleepable(m *Model) bool {
	return m.CanSleep() && !d.now.Before(m.noSleepUntil)
}

// evict frees want MiB for model by, or nothing if that is not possible now (busy models
// must finish first). Idle models that can sleep are put to sleep first,
// then sleeping models are unloaded, then ready ones, least recently used
// first in each group. If that is still not enough, models are unloaded
// instead of put to sleep. A model whose sleep failed recently is unloaded
// like one that cannot sleep.
func (d *decider) evict(want int, by string) {
	var sleepers, asleep, others []*Model
	for _, m := range d.victims() {
		switch {
		case m.Phase == Sleeping:
			asleep = append(asleep, m)
		case d.sleepable(m):
			sleepers = append(sleepers, m)
		default:
			others = append(others, m)
		}
	}
	freed := 0
	for i, v := range sleepers {
		freed += v.ReservedMiB - v.StandbyMiB
		if freed >= want {
			for _, v := range sleepers[:i+1] {
				d.sleep(v, ReasonEvicted, by)
			}
			return
		}
	}
	var unload []*Model
	for _, v := range slices.Concat(asleep, others, sleepers) {
		if v.Phase == Ready && d.sleepable(v) {
			freed += v.StandbyMiB // the rest is counted above
		} else {
			freed += v.ReservedMiB
		}
		unload = append(unload, v)
		if freed >= want {
			for _, v := range unload {
				d.unload(v, ReasonEvicted, by)
			}
			for _, v := range sleepers {
				if v.Phase == Ready {
					d.sleep(v, ReasonEvicted, by)
				}
			}
			return
		}
	}
}

// victims are the evictable models, least recently used first.
func (d *decider) victims() []*Model {
	var vs []*Model
	for _, m := range d.s.Models {
		if d.canEvict(m, "") {
			vs = append(vs, m)
		}
	}
	sort.Slice(vs, func(i, j int) bool {
		if vs[i].LastUsed != vs[j].LastUsed {
			return vs[i].LastUsed < vs[j].LastUsed
		}
		return vs[i].ID < vs[j].ID
	})
	return vs
}

func (d *decider) sortedIDs() []string {
	ids := make([]string, 0, len(d.s.Models))
	for id := range d.s.Models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
