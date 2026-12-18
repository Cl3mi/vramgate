package scheduler

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/Cl3mi/vramgate/internal/state"
)

// world drives the core like the Manager does: it only sends events that
// can happen (a Loaded only after a Load, a Done only for an admitted
// request) and checks the invariants of §4.5 after every event, as extended
// for standby by decision 9 of the M3 plan.
type world struct {
	s        *State
	now      time.Time
	ids      []string
	nextReq  ReqID
	waiting  []ReqID           // requests not answered yet
	inFlight map[string]int    // admitted requests not yet Done
	loads    map[string]bool   // Load issued, Loaded not yet sent
	unloads  map[string]bool   // Unload issued, Unloaded not yet sent
	sleeps   map[string]bool   // Sleep issued, Slept not yet sent
	wakes    map[string]bool   // Wake issued, Woken not yet sent
	timers   []StartDrainTimer // drain timers set and not fired yet
	swapReq  ReqID             // pending swap reply, 0 if none
	admitted map[ReqID]string  // for duplicate-answer detection
}

func newWorld(t *rapid.T) *world {
	n := rapid.IntRange(2, 4).Draw(t, "models")
	var cfg []ModelConfig
	var ids []string
	for i := range n {
		id := fmt.Sprintf("m%d", i)
		ids = append(ids, id)
		need := rapid.IntRange(100, 3000).Draw(t, "need")
		standby := 0
		if rapid.Bool().Draw(t, "can sleep") {
			standby = rapid.IntRange(1, need-1).Draw(t, "standby")
		}
		cfg = append(cfg, ModelConfig{
			ID:          id,
			EstimateMiB: need,
			StandbyMiB:  standby,
			MaxQueue:    rapid.IntRange(1, 3).Draw(t, "queue"),
		})
	}
	budget := rapid.IntRange(1000, 6000).Draw(t, "budget")
	return &world{
		s:   NewState(budget, cfg, map[string]string{"alias": ids[0]}),
		now: t0, ids: ids,
		inFlight: map[string]int{}, loads: map[string]bool{}, unloads: map[string]bool{},
		sleeps: map[string]bool{}, wakes: map[string]bool{}, admitted: map[ReqID]string{},
	}
}

func (w *world) apply(t *rapid.T, ev Event) {
	pre := map[string]Model{}
	for id, m := range w.s.Models {
		pre[id] = *m
	}
	acts := Decide(w.s, w.now, ev)
	for _, a := range acts {
		switch a := a.(type) {
		case Reply:
			if a.Req == w.swapReq && w.swapReq != 0 {
				w.swapReq = 0
				continue
			}
			i := slices.Index(w.waiting, a.Req)
			if i < 0 {
				t.Fatalf("reply to unknown or already answered request %d (%v)", a.Req, ev)
			}
			w.waiting = slices.Delete(w.waiting, i, i+1)
			if a.Err == nil && a.Model != "" {
				// Invariant 4: requests are only admitted to ready models.
				if ph := w.s.Models[a.Model].Phase; ph != Ready {
					t.Fatalf("admitted request %d to %s in phase %v (%v)", a.Req, a.Model, ph, ev)
				}
				w.inFlight[a.Model]++
			}
		case Load:
			w.checkNoOp(t, a, ev)
			w.loads[a.Model] = true
		case Unload:
			p := pre[a.Model]
			_, adopt := ev.(Adopt)
			_, forced := ev.(DrainTimeout)
			// Invariant 2: pinned models are never evicted.
			if p.Mode == state.Pinned && w.s.Models[a.Model].Mode == state.Pinned && !adopt && p.Phase != Failed {
				t.Fatalf("Unload of pinned %s (%v)", a.Model, ev)
			}
			// Invariant 3: no unload with requests in flight, unless forced.
			if w.inFlight[a.Model] > 0 && !forced && p.Phase != Failed {
				t.Fatalf("Unload of %s with %d in flight (%v)", a.Model, w.inFlight[a.Model], ev)
			}
			w.checkNoOp(t, a, ev)
			w.unloads[a.Model] = true
		case Sleep:
			m := w.s.Models[a.Model]
			// Invariant 3: never put a model with requests in flight to sleep;
			// only idle, unpinned models that can sleep.
			if m.Phase != Suspending || m.Mode == state.Pinned || !m.CanSleep() || m.InFlight > 0 || len(m.Queue) > 0 {
				t.Fatalf("Sleep of %s: phase %v mode %s standby %d, %d in flight, %d queued (%v)",
					a.Model, m.Phase, m.Mode, m.StandbyMiB, m.InFlight, len(m.Queue), ev)
			}
			w.checkNoOp(t, a, ev)
			w.sleeps[a.Model] = true
		case Wake:
			// Only a runtime that is (or has just gone) asleep is woken.
			if p := pre[a.Model]; p.Phase != Sleeping && p.Phase != Suspending {
				t.Fatalf("Wake of %s, which was %v (%v)", a.Model, p.Phase, ev)
			}
			w.checkNoOp(t, a, ev)
			w.wakes[a.Model] = true
		case StartDrainTimer:
			if m := w.s.Models[a.Model]; a.Gen != m.drainGen || m.Phase != Draining {
				t.Fatalf("StartDrainTimer %+v for %s in phase %v gen %d (%v)", a, a.Model, m.Phase, m.drainGen, ev)
			}
			w.timers = append(w.timers, a)
		}
	}
	w.check(t, ev)
}

// checkNoOp asserts that a model has at most one runtime operation (load,
// unload, sleep, wake) outstanding.
func (w *world) checkNoOp(t *rapid.T, a Action, ev Event) {
	id := reflect.ValueOf(a).Field(0).String()
	if w.loads[id] || w.unloads[id] || w.sleeps[id] || w.wakes[id] {
		t.Fatalf("%T%+v while another operation on %s is outstanding (%v)", a, a, id, ev)
	}
}

func (w *world) check(t *rapid.T, ev Event) {
	sum := 0
	for id, m := range w.s.Models {
		sum += m.ReservedMiB
		// Invariant 1 for standby: a sleeping model holds exactly its standby
		// VRAM, a waking one what a load would reserve.
		if m.Phase == Sleeping && m.ReservedMiB != m.StandbyMiB {
			t.Fatalf("%s sleeping with %d MiB reserved, standby is %d (%v)", id, m.ReservedMiB, m.StandbyMiB, ev)
		}
		if m.Phase == Waking && m.ReservedMiB != m.NeedMiB() {
			t.Fatalf("%s waking with %d MiB reserved, needs %d (%v)", id, m.ReservedMiB, m.NeedMiB(), ev)
		}
		// Going to sleep or waking up: exactly while the operation runs.
		if (m.Phase == Suspending) != w.sleeps[id] || (m.Phase == Waking) != w.wakes[id] {
			t.Fatalf("%s in phase %v; sleep outstanding %v, wake outstanding %v (%v)", id, m.Phase, w.sleeps[id], w.wakes[id], ev)
		}
		// Invariant 5: an idle model (including after a failed load) holds no VRAM.
		if m.Phase == Idle && m.ReservedMiB != 0 {
			t.Fatalf("%s idle with %d MiB reserved (%v)", id, m.ReservedMiB, ev)
		}
		if len(m.Queue) > m.MaxQueue {
			t.Fatalf("%s queue %d > max %d", id, len(m.Queue), m.MaxQueue)
		}
		if m.InFlight != w.inFlight[id] {
			t.Fatalf("%s InFlight %d, world says %d (%v)", id, m.InFlight, w.inFlight[id], ev)
		}
	}
	// Invariant 1: reservations never exceed the budget.
	if sum > w.s.BudgetMiB {
		t.Fatalf("reserved %d MiB > budget %d (%v)", sum, w.s.BudgetMiB, ev)
	}
	for a, id := range w.s.Aliases {
		if w.s.Models[id] == nil {
			t.Fatalf("alias %s points to unknown %s", a, id)
		}
	}
	w.checkSwapProgress(t, ev)
}

// checkSwapProgress asserts that a swap in progress always waits on
// something that is guaranteed to report back: before a rollback the target
// is held and loading or queued for a load; after it the old model is held
// and loading, queued for a load, or being unloaded (an unload that failed
// is retried by Tick).
func (w *world) checkSwapProgress(t *rapid.T, ev Event) {
	sw := w.s.swap
	if sw == nil {
		if w.swapReq != 0 {
			t.Fatalf("swap %d not answered but no swap in progress (%v)", w.swapReq, ev)
		}
		return
	}
	if w.swapReq != sw.req {
		t.Fatalf("swap state %+v, world waits for %d (%v)", *sw, w.swapReq, ev)
	}
	pending := func(m *Model) bool {
		return (m.Phase == Idle || m.Phase == Sleeping) && slices.Contains(w.s.pending, m.ID)
	}
	if !sw.rolledBack {
		to := w.s.Models[sw.to]
		if !to.hold || (to.Phase != Loading && to.Phase != Waking && !pending(to)) {
			t.Fatalf("swap %+v stalled: target %s %v hold=%v pending=%v (%v)", *sw, to.ID, to.Phase, to.hold, w.s.pending, ev)
		}
		if w.s.Aliases[sw.alias] != sw.from && w.s.Aliases[sw.alias] != sw.to {
			t.Fatalf("swap %+v: alias points to %s (%v)", *sw, w.s.Aliases[sw.alias], ev)
		}
		return
	}
	from := w.s.Models[sw.from]
	unloading := from.Phase == Unloading || (from.Phase == Failed && from.ReservedMiB > 0)
	if !from.hold || (from.Phase != Loading && !unloading && !pending(from)) {
		t.Fatalf("rolled-back swap %+v stalled: %s %v hold=%v pending=%v (%v)", *sw, from.ID, from.Phase, from.hold, w.s.pending, ev)
	}
	if w.s.Aliases[sw.alias] != sw.from {
		t.Fatalf("rolled-back swap %+v: alias points to %s (%v)", *sw, w.s.Aliases[sw.alias], ev)
	}
}

// fireDrainTimer sends a drain timeout. One from an earlier drain than the
// model's current one must change nothing.
func (w *world) fireDrainTimer(t *rapid.T, ev DrainTimeout) {
	m := w.s.Models[ev.Model]
	stale := ev.Gen != m.drainGen
	before := *m
	unloads := len(keys(w.unloads))
	w.apply(t, ev)
	if stale && (m.Phase != before.Phase || len(keys(w.unloads)) != unloads) {
		t.Fatalf("stale %+v (current gen %d) moved %s from %v to %v", ev, m.drainGen, m.ID, before.Phase, m.Phase)
	}
}

func keys(m map[string]bool) []string {
	var ks []string
	for k, v := range m {
		if v {
			ks = append(ks, k)
		}
	}
	slices.Sort(ks)
	return ks
}

func TestCoreInvariants(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		w := newWorld(t)
		// Startup: some runtimes from a previous run are adopted.
		for _, id := range w.ids {
			if rapid.Bool().Draw(t, "adopt "+id) {
				w.apply(t, Adopt{Model: id})
			}
		}
		names := append(slices.Clone(w.ids), "alias", "unknown")
		t.Repeat(map[string]func(*rapid.T){
			"request": func(t *rapid.T) {
				w.nextReq++
				w.waiting = append(w.waiting, w.nextReq)
				w.apply(t, Request{Req: w.nextReq, Name: rapid.SampledFrom(names).Draw(t, "name")})
			},
			"cancel": func(t *rapid.T) {
				var queued []ReqID
				for _, m := range w.s.Models {
					queued = append(queued, m.Queue...)
				}
				if len(queued) == 0 {
					t.Skip("nothing queued")
				}
				slices.Sort(queued)
				req := rapid.SampledFrom(queued).Draw(t, "req")
				w.apply(t, Cancel{Req: req})
				w.waiting = slices.DeleteFunc(w.waiting, func(r ReqID) bool { return r == req })
			},
			"done": func(t *rapid.T) {
				var busy []string
				for _, id := range w.ids {
					if w.inFlight[id] > 0 {
						busy = append(busy, id)
					}
				}
				if len(busy) == 0 {
					t.Skip("nothing in flight")
				}
				id := rapid.SampledFrom(busy).Draw(t, "model")
				w.inFlight[id]--
				w.apply(t, Done{Model: id})
			},
			"loaded": func(t *rapid.T) {
				ls := keys(w.loads)
				if len(ls) == 0 {
					t.Skip("no load outstanding")
				}
				id := rapid.SampledFrom(ls).Draw(t, "model")
				w.loads[id] = false
				ev := Loaded{Model: id, MeasuredMiB: rapid.IntRange(0, 3500).Draw(t, "measured")}
				if rapid.Bool().Draw(t, "fail") {
					ev.Err = errors.New("load failed")
				}
				w.apply(t, ev)
			},
			"unloaded": func(t *rapid.T) {
				us := keys(w.unloads)
				if len(us) == 0 {
					t.Skip("no unload outstanding")
				}
				id := rapid.SampledFrom(us).Draw(t, "model")
				w.unloads[id] = false
				ev := Unloaded{Model: id}
				if rapid.IntRange(0, 9).Draw(t, "fail") == 0 {
					ev.Err = errors.New("unload failed")
				}
				w.apply(t, ev)
			},
			"crash": func(t *rapid.T) {
				var live []string
				for _, id := range w.ids {
					if ph := w.s.Models[id].Phase; ph == Ready || ph == Draining || ph == Sleeping {
						live = append(live, id)
					}
				}
				if len(live) == 0 {
					t.Skip("nothing loaded")
				}
				w.apply(t, Crashed{Model: rapid.SampledFrom(live).Draw(t, "model")})
			},
			"setmode": func(t *rapid.T) {
				w.nextReq++
				w.waiting = append(w.waiting, w.nextReq)
				mode := rapid.SampledFrom([]state.Mode{state.Pinned, state.OnDemand, state.Disabled}).Draw(t, "mode")
				w.apply(t, SetMode{Req: w.nextReq, Model: rapid.SampledFrom(w.ids).Draw(t, "model"), Mode: mode})
			},
			"swap": func(t *rapid.T) {
				if w.swapReq != 0 {
					t.Skip("swap in progress")
				}
				w.nextReq++
				w.swapReq = w.nextReq
				w.apply(t, Swap{Req: w.nextReq, Alias: "alias", From: w.s.Aliases["alias"], To: rapid.SampledFrom(w.ids).Draw(t, "to")})
			},
			"drain-timeout": func(t *rapid.T) {
				if len(w.timers) == 0 {
					t.Skip("no drain timer")
				}
				i := rapid.IntRange(0, len(w.timers)-1).Draw(t, "timer")
				timer := w.timers[i]
				w.timers = slices.Delete(w.timers, i, i+1)
				w.fireDrainTimer(t, DrainTimeout(timer))
			},
			"stale-drain-timeout": func(t *rapid.T) {
				id := rapid.SampledFrom(w.ids).Draw(t, "model")
				gen := w.s.Models[id].drainGen
				if gen == 0 {
					t.Skip("never drained")
				}
				w.fireDrainTimer(t, DrainTimeout{Model: id, Gen: rapid.Uint64Range(0, gen-1).Draw(t, "gen")})
			},
			"standby": func(t *rapid.T) {
				w.nextReq++
				w.waiting = append(w.waiting, w.nextReq)
				w.apply(t, SetStandby{Req: w.nextReq, Model: rapid.SampledFrom(append(slices.Clone(w.ids), "unknown")).Draw(t, "model")})
			},
			"slept": func(t *rapid.T) {
				ss := keys(w.sleeps)
				if len(ss) == 0 {
					t.Skip("no sleep outstanding")
				}
				id := rapid.SampledFrom(ss).Draw(t, "model")
				w.sleeps[id] = false
				ev := Slept{Model: id}
				if rapid.IntRange(0, 4).Draw(t, "fail") == 0 {
					ev.Err = errors.New("sleep failed")
				}
				w.apply(t, ev)
			},
			"woken": func(t *rapid.T) {
				ws := keys(w.wakes)
				if len(ws) == 0 {
					t.Skip("no wake outstanding")
				}
				id := rapid.SampledFrom(ws).Draw(t, "model")
				w.wakes[id] = false
				ev := Woken{Model: id}
				if rapid.IntRange(0, 4).Draw(t, "fail") == 0 {
					ev.Err = errors.New("wake failed")
				}
				w.apply(t, ev)
			},
			"tick": func(t *rapid.T) {
				w.now = w.now.Add(time.Duration(rapid.IntRange(1, 600).Draw(t, "seconds")) * time.Second)
				w.apply(t, Tick{})
			},
		})
	})
}
