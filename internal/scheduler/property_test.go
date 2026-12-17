package scheduler

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/Cl3mi/vramgate/internal/state"
)

// world drives the core like the Manager does: it only sends events that
// can happen (a Loaded only after a Load, a Done only for an admitted
// request) and checks the invariants of §4.5 after every event.
type world struct {
	s        *State
	now      time.Time
	ids      []string
	nextReq  ReqID
	waiting  []ReqID          // requests not answered yet
	inFlight map[string]int   // admitted requests not yet Done
	loads    map[string]bool  // Load issued, Loaded not yet sent
	unloads  map[string]bool  // Unload issued, Unloaded not yet sent
	drains   map[string]bool  // drain timer running
	swapReq  ReqID            // pending swap reply, 0 if none
	admitted map[ReqID]string // for duplicate-answer detection
}

func newWorld(t *rapid.T) *world {
	n := rapid.IntRange(2, 4).Draw(t, "models")
	var cfg []ModelConfig
	var ids []string
	for i := range n {
		id := fmt.Sprintf("m%d", i)
		ids = append(ids, id)
		cfg = append(cfg, ModelConfig{
			ID:          id,
			EstimateMiB: rapid.IntRange(100, 3000).Draw(t, "need"),
			MaxQueue:    rapid.IntRange(1, 3).Draw(t, "queue"),
		})
	}
	budget := rapid.IntRange(1000, 6000).Draw(t, "budget")
	return &world{
		s:   NewState(budget, cfg, map[string]string{"alias": ids[0]}),
		now: t0, ids: ids,
		inFlight: map[string]int{}, loads: map[string]bool{}, unloads: map[string]bool{},
		drains: map[string]bool{}, admitted: map[ReqID]string{},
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
			if w.loads[a.Model] || w.unloads[a.Model] {
				t.Fatalf("Load %s while a load or unload is outstanding (%v)", a.Model, ev)
			}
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
			if w.unloads[a.Model] {
				t.Fatalf("second Unload of %s (%v)", a.Model, ev)
			}
			w.unloads[a.Model] = true
		case StartDrainTimer:
			w.drains[a.Model] = true
		}
	}
	w.check(t, ev)
}

func (w *world) check(t *rapid.T, ev Event) {
	sum := 0
	for id, m := range w.s.Models {
		sum += m.ReservedMiB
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
					if ph := w.s.Models[id].Phase; ph == Ready || ph == Draining {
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
				ds := keys(w.drains)
				if len(ds) == 0 {
					t.Skip("no drain timer")
				}
				id := rapid.SampledFrom(ds).Draw(t, "model")
				w.drains[id] = false
				w.apply(t, DrainTimeout{Model: id})
			},
			"tick": func(t *rapid.T) {
				w.now = w.now.Add(time.Duration(rapid.IntRange(1, 600).Draw(t, "seconds")) * time.Second)
				w.apply(t, Tick{})
			},
		})
	})
}
