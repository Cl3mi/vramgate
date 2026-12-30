package scheduler

import (
	"errors"
	"reflect"
	"testing"

	"github.com/Cl3mi/vramgate/internal/state"
)

// newStandbyCore builds a state with models a, b, c, d. standby gives the
// standby_mib of the models that can sleep.
func newStandbyCore(budget int, need, standby map[string]int) *State {
	var cfg []ModelConfig
	for _, id := range []string{"a", "b", "c", "d"} {
		if n, ok := need[id]; ok {
			cfg = append(cfg, ModelConfig{ID: id, EstimateMiB: n, StandbyMiB: standby[id], MaxQueue: 2})
		}
	}
	return NewState(budget, cfg, map[string]string{"chat": "a"})
}

// sleep puts the ready model id to sleep through SetStandby.
func sleep(t *testing.T, s *State, id string, req ReqID) {
	t.Helper()
	if acts := decide(s, SetStandby{Req: req, Model: id}); !reflect.DeepEqual(acts, []Action{Sleep{Model: id, Reason: ReasonStandby}}) {
		t.Fatalf("standby %s: %v, want Sleep", id, acts)
	}
	if err := replyErr(t, decide(s, Slept{Model: id}), req); err != nil {
		t.Fatalf("slept %s: %v", id, err)
	}
}

func TestEvictionSleepsBeforeUnloading(t *testing.T) {
	s := newStandbyCore(2500, map[string]int{"a": 1000, "b": 1000, "c": 1000}, map[string]int{"a": 200})
	load(t, s, "b", 1)
	load(t, s, "a", 2) // b is the least recently used, but a can sleep
	if acts := decide(s, Request{Req: 3, Name: "c"}); !reflect.DeepEqual(acts, []Action{Sleep{Model: "a", Reason: ReasonEvicted, By: "c"}}) {
		t.Fatalf("request c: %v, want Sleep a", acts)
	}
	if m := s.Models["a"]; m.Phase != Suspending || m.ReservedMiB != 1000 {
		t.Fatalf("a while going to sleep: %+v, want suspending with 1000 MiB", m)
	}
	if acts := decide(s, Slept{Model: "a"}); !reflect.DeepEqual(acts, []Action{Load{Model: "c"}}) {
		t.Fatalf("slept a: %v, want Load c", acts)
	}
	if m := s.Models["a"]; m.Phase != Sleeping || m.ReservedMiB != 200 {
		t.Fatalf("a asleep: %+v, want sleeping with 200 MiB", m)
	}
}

func TestRequestWakesSleepingModel(t *testing.T) {
	s := newStandbyCore(2500, map[string]int{"a": 1000, "b": 1000, "c": 1000}, map[string]int{"a": 200})
	load(t, s, "a", 1)
	sleep(t, s, "a", 2)
	load(t, s, "b", 3)
	load(t, s, "c", 4)
	// a needs 800 MiB more, 300 are free: b, the least recently used, goes.
	if acts := decide(s, Request{Req: 5, Name: "chat"}); !reflect.DeepEqual(acts, []Action{Unload{Model: "b", Reason: ReasonEvicted, By: "a"}}) {
		t.Fatalf("request a: %v, want Unload b", acts)
	}
	if acts := decide(s, Unloaded{Model: "b"}); !reflect.DeepEqual(acts, []Action{Wake{Model: "a"}}) {
		t.Fatalf("unloaded b: %v, want Wake a", acts)
	}
	if m := s.Models["a"]; m.Phase != Waking || m.ReservedMiB != 1000 {
		t.Fatalf("a waking: %+v, want 1000 MiB reserved", m)
	}
	if acts := decide(s, Woken{Model: "a"}); !reflect.DeepEqual(acts, []Action{Reply{Req: 5, Model: "a"}}) {
		t.Fatalf("woken a: %v, want request 5 admitted", acts)
	}
}

func TestWokenAdmitsQueue(t *testing.T) {
	s := newStandbyCore(2000, map[string]int{"a": 1000}, map[string]int{"a": 200})
	load(t, s, "a", 1)
	sleep(t, s, "a", 2)
	if acts := decide(s, Request{Req: 3, Name: "a"}); !reflect.DeepEqual(acts, []Action{Wake{Model: "a"}}) {
		t.Fatalf("request: %v, want Wake a", acts)
	}
	if acts := decide(s, Request{Req: 4, Name: "a"}); len(acts) != 0 {
		t.Fatalf("second request while waking: %v, want it queued", acts)
	}
	acts := decide(s, Woken{Model: "a"})
	if !reflect.DeepEqual(acts, []Action{Reply{Req: 3, Model: "a"}, Reply{Req: 4, Model: "a"}}) {
		t.Fatalf("woken: %v, want both admitted", acts)
	}
	if m := s.Models["a"]; m.Phase != Ready || m.ReservedMiB != 1000 || m.InFlight != 2 {
		t.Fatalf("a after waking: %+v", m)
	}
}

func TestUnloadsSleepingBeforeReady(t *testing.T) {
	s := newStandbyCore(2200, map[string]int{"a": 1000, "b": 1000, "c": 1100}, map[string]int{"a": 200})
	load(t, s, "a", 1)
	sleep(t, s, "a", 2)
	load(t, s, "b", 3)
	if acts := decide(s, Request{Req: 4, Name: "c"}); !reflect.DeepEqual(acts, []Action{Unload{Model: "a", Reason: ReasonEvicted, By: "c"}}) {
		t.Fatalf("request c: %v, want Unload of sleeping a", acts)
	}
}

func TestUnloadsInsteadOfSleepingWhenSleepIsNotEnough(t *testing.T) {
	s := newStandbyCore(2000, map[string]int{"a": 1000, "b": 1800}, map[string]int{"a": 400})
	load(t, s, "a", 1)
	if acts := decide(s, Request{Req: 2, Name: "b"}); !reflect.DeepEqual(acts, []Action{Unload{Model: "a", Reason: ReasonEvicted, By: "b"}}) {
		t.Fatalf("request b: %v, want Unload a (asleep it would still hold 400 MiB)", acts)
	}
}

func TestSetStandby(t *testing.T) {
	s := newStandbyCore(4000, map[string]int{"a": 1000, "b": 1000, "c": 1000}, map[string]int{"a": 200, "c": 200})
	for name, tc := range map[string]struct {
		model string
		want  error
	}{
		"unknown":    {"zzz", ErrUnknown},
		"no standby": {"b", ErrNoStandby},
		"not loaded": {"a", ErrNotLoaded},
	} {
		if err := replyErr(t, decide(s, SetStandby{Req: 1, Model: tc.model}), 1); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
	decide(s, Request{Req: 2, Name: "a"})
	decide(s, Loaded{Model: "a"}) // request 2 in flight
	if err := replyErr(t, decide(s, SetStandby{Req: 3, Model: "a"}), 3); !errors.Is(err, ErrBusy) {
		t.Fatalf("with a request in flight: err = %v, want ErrBusy", err)
	}
	decide(s, Done{Model: "a"})
	if acts := decide(s, SetStandby{Req: 4, Model: "a"}); !reflect.DeepEqual(acts, []Action{Sleep{Model: "a", Reason: ReasonStandby}}) {
		t.Fatalf("standby: %v, want Sleep a and no reply yet", acts)
	}
	if acts := decide(s, SetStandby{Req: 5, Model: "a"}); len(acts) != 0 {
		t.Fatalf("second standby while going to sleep: %v, want it to wait", acts)
	}
	acts := decide(s, Slept{Model: "a"})
	if replyErr(t, acts, 4) != nil || replyErr(t, acts, 5) != nil {
		t.Fatalf("slept: %v", acts)
	}
	if err := replyErr(t, decide(s, SetStandby{Req: 6, Model: "a"}), 6); err != nil {
		t.Fatalf("standby while asleep: %v, want nil", err)
	}
	// Pinned models stay awake.
	decide(s, SetMode{Req: 7, Model: "c", Mode: state.Pinned})
	decide(s, Loaded{Model: "c"})
	if err := replyErr(t, decide(s, SetStandby{Req: 8, Model: "c"}), 8); !errors.Is(err, ErrBusy) {
		t.Fatalf("pinned: err = %v, want ErrBusy", err)
	}
}

func TestRequestsDuringSleepWakeItAfterwards(t *testing.T) {
	s := newStandbyCore(2000, map[string]int{"a": 1000}, map[string]int{"a": 200})
	load(t, s, "a", 1)
	decide(s, SetStandby{Req: 2, Model: "a"})
	if acts := decide(s, Request{Req: 3, Name: "a"}); len(acts) != 0 {
		t.Fatalf("request while going to sleep: %v, want it queued", acts)
	}
	acts := decide(s, Slept{Model: "a"})
	if replyErr(t, acts, 2) != nil || !has(acts, Wake{Model: "a"}) {
		t.Fatalf("slept: %v, want the standby answered and Wake a", acts)
	}
}

func TestFailedSleepUnloads(t *testing.T) {
	s := newStandbyCore(2000, map[string]int{"a": 1000}, map[string]int{"a": 200})
	load(t, s, "a", 1)
	decide(s, SetStandby{Req: 2, Model: "a"})
	acts := decide(s, Slept{Model: "a", Err: errors.New("timeout")})
	if err := replyErr(t, acts, 2); !errors.Is(err, ErrSleepFailed) || errors.Is(err, ErrFailed) || !has(acts, Unload{Model: "a", Reason: ReasonSleepFailed}) {
		t.Fatalf("failed sleep: %v, want an ErrSleepFailed reply and Unload a", acts)
	}
	if m := s.Models["a"]; m.Phase != Unloading || m.ReservedMiB != 1000 {
		t.Fatalf("a: %+v, want unloading with its reservation", m)
	}
}

func TestFailedWakeCountsAsCrash(t *testing.T) {
	s := newStandbyCore(2000, map[string]int{"a": 1000}, map[string]int{"a": 200})
	load(t, s, "a", 1)
	sleep(t, s, "a", 2)
	decide(s, Request{Req: 3, Name: "a"})
	acts := decide(s, Woken{Model: "a", Err: errors.New("cuda error")})
	if err := replyErr(t, acts, 3); !errors.Is(err, ErrFailed) {
		t.Fatalf("failed wake: err = %v, want ErrFailed", err)
	}
	if m := s.Models["a"]; m.Phase != Idle || m.ReservedMiB != 0 || m.Failures != 1 {
		t.Fatalf("a: %+v, want idle with no reservation and one failure", m)
	}
}

func TestCrashWhileAsleep(t *testing.T) {
	s := newStandbyCore(2000, map[string]int{"a": 1000}, map[string]int{"a": 200})
	load(t, s, "a", 1)
	sleep(t, s, "a", 2)
	decide(s, Crashed{Model: "a"})
	if m := s.Models["a"]; m.Phase != Idle || m.ReservedMiB != 0 {
		t.Fatalf("a: %+v, want idle with no reservation", m)
	}
}

func TestModeChangesOfSleepingModel(t *testing.T) {
	s := newStandbyCore(2000, map[string]int{"a": 1000}, map[string]int{"a": 200})
	load(t, s, "a", 1)
	sleep(t, s, "a", 2)
	if acts := decide(s, SetMode{Req: 3, Model: "a", Mode: state.Pinned}); !has(acts, Wake{Model: "a"}) {
		t.Fatalf("pin: %v, want Wake a", acts)
	}
	decide(s, Woken{Model: "a"})
	decide(s, SetMode{Req: 4, Model: "a", Mode: state.OnDemand})
	sleep(t, s, "a", 5)
	if acts := decide(s, SetMode{Req: 6, Model: "a", Mode: state.Disabled}); !has(acts, Unload{Model: "a", Reason: ReasonDisabled}) {
		t.Fatalf("deactivate: %v, want Unload a", acts)
	}
	// Deactivated while going to sleep: unloaded once asleep.
	s = newStandbyCore(2000, map[string]int{"a": 1000}, map[string]int{"a": 200})
	load(t, s, "a", 1)
	decide(s, SetStandby{Req: 2, Model: "a"})
	if err := replyErr(t, decide(s, SetMode{Req: 3, Model: "a", Mode: state.Pinned}), 3); !errors.Is(err, ErrBusy) {
		t.Fatalf("pin while going to sleep: %v, want ErrBusy", err)
	}
	decide(s, SetMode{Req: 4, Model: "a", Mode: state.Disabled})
	if acts := decide(s, Slept{Model: "a"}); !has(acts, Unload{Model: "a", Reason: ReasonDisabled}) {
		t.Fatalf("slept while disabled: %v, want Unload a", acts)
	}
}

func TestSwapWithSleepingModels(t *testing.T) {
	// To a sleeping model: it is woken, then the alias flips.
	s := newStandbyCore(4000, map[string]int{"a": 1000, "b": 1000}, map[string]int{"b": 200})
	load(t, s, "a", 1)
	load(t, s, "b", 2)
	sleep(t, s, "b", 3)
	if acts := decide(s, Swap{Req: 4, Alias: "chat", From: "a", To: "b"}); !reflect.DeepEqual(acts, []Action{Wake{Model: "b"}}) {
		t.Fatalf("swap to sleeping b: %v, want Wake b", acts)
	}
	acts := decide(s, Woken{Model: "b"})
	if replyErr(t, acts, 4) != nil || s.Aliases["chat"] != "b" || !has(acts, Unload{Model: "a", Reason: ReasonSwap}) {
		t.Fatalf("woken b: %v, alias %s", acts, s.Aliases["chat"])
	}
	// From a sleeping model: the alias flips at once and it stays asleep.
	s = newStandbyCore(4000, map[string]int{"a": 1000, "b": 1000}, map[string]int{"a": 200})
	load(t, s, "a", 1)
	sleep(t, s, "a", 2)
	if err := replyErr(t, decide(s, Swap{Req: 3, Alias: "chat", From: "a", To: "b"}), 3); err != nil || s.Aliases["chat"] != "b" {
		t.Fatalf("swap from sleeping a: %v, alias %s", err, s.Aliases["chat"])
	}
	if s.Models["a"].Phase != Sleeping {
		t.Fatalf("a %v, want still sleeping", s.Models["a"].Phase)
	}
	// A failed wake of the target rolls the swap back.
	s = newStandbyCore(4000, map[string]int{"a": 1000, "b": 1000}, map[string]int{"b": 200})
	load(t, s, "a", 1)
	load(t, s, "b", 2)
	sleep(t, s, "b", 3)
	decide(s, Swap{Req: 4, Alias: "chat", From: "a", To: "b"})
	acts = decide(s, Woken{Model: "b", Err: errors.New("cuda error")})
	if err := replyErr(t, acts, 4); !errors.Is(err, ErrSwapFailed) || s.Aliases["chat"] != "a" {
		t.Fatalf("failed wake: %v, alias %s", err, s.Aliases["chat"])
	}
}

// A sleeping swap target whose crash opens the breaker leaves the pending
// queue: the crash must roll the swap back, or it never ends.
func TestCrashOfSleepingSwapTargetRollsBack(t *testing.T) {
	s := newStandbyCore(2000, map[string]int{"a": 1000, "b": 1500}, map[string]int{"b": 200})
	for i := range ReqID(2) {
		load(t, s, "b", 1+i)
		decide(s, Crashed{Model: "b"})
	}
	load(t, s, "b", 3)
	sleep(t, s, "b", 4)
	decide(s, Request{Req: 5, Name: "chat"})
	decide(s, Loaded{Model: "a"}) // request 5 in flight
	// No room for both: a drains, b waits to be woken.
	if acts := decide(s, Swap{Req: 6, Alias: "chat", From: "a", To: "b"}); !reflect.DeepEqual(acts, []Action{StartDrainTimer{Model: "a", Gen: 1}}) {
		t.Fatalf("swap: %v, want a draining", acts)
	}
	var acts []Action
	for _, ev := range []Event{Crashed{Model: "b"}, Done{Model: "a"}, Unloaded{Model: "a"}} {
		acts = append(acts, decide(s, ev)...)
	}
	if err := replyErr(t, acts, 6); !errors.Is(err, ErrSwapFailed) {
		t.Fatalf("swap after b crashed: err = %v, want ErrSwapFailed (%v)", err, acts)
	}
	if _, ok := s.Swapping(); ok || s.Aliases["chat"] != "a" || s.Models["a"].Phase != Ready {
		t.Fatalf("after rollback: alias %s, a %v, swap in progress %v", s.Aliases["chat"], s.Models["a"].Phase, ok)
	}
	if m := s.Models["b"]; m.Phase != Failed || m.hold {
		t.Fatalf("b: %+v, want failed and not held", m)
	}
}

// A request waiting for a sleeping model fails at once when the runtime
// crashes, instead of waiting for the queue timeout.
func TestCrashWhileAsleepRejectsQueue(t *testing.T) {
	s := newStandbyCore(2000, map[string]int{"a": 1000, "b": 1500}, map[string]int{"a": 200})
	load(t, s, "a", 1)
	sleep(t, s, "a", 2)
	load(t, s, "b", 3)
	decide(s, Request{Req: 4, Name: "b"}) // b busy: a cannot be woken yet
	if acts := decide(s, Request{Req: 5, Name: "a"}); len(acts) != 0 {
		t.Fatalf("request a: %v, want it queued", acts)
	}
	if err := replyErr(t, decide(s, Crashed{Model: "a"}), 5); !errors.Is(err, ErrFailed) {
		t.Fatalf("crash: err = %v, want ErrFailed", err)
	}
}

func TestAdoptAsleep(t *testing.T) {
	s := newStandbyCore(1300, map[string]int{"a": 1000, "c": 1000}, map[string]int{"a": 200})
	if acts := decide(s, Adopt{Model: "a", Asleep: true}); len(acts) != 0 {
		t.Fatalf("adopt a asleep: %v, want nothing", acts)
	}
	if m := s.Models["a"]; m.Phase != Sleeping || m.ReservedMiB != 200 {
		t.Fatalf("a adopted asleep: %+v, want sleeping with its 200 MiB standby", m)
	}
	// c has no standby_mib: a runtime of it found asleep is not adopted.
	if acts := decide(s, Adopt{Model: "c", Asleep: true}); !reflect.DeepEqual(acts, []Action{Unload{Model: "c", Reason: ReasonStartup}}) {
		t.Fatalf("adopt c asleep: %v, want Unload c", acts)
	}
	decide(s, Unloaded{Model: "c"})
	if acts := decide(s, Request{Req: 1, Name: "chat"}); !reflect.DeepEqual(acts, []Action{Wake{Model: "a"}}) {
		t.Fatalf("request a: %v, want Wake a", acts)
	}
	if acts := decide(s, Woken{Model: "a"}); !reflect.DeepEqual(acts, []Action{Reply{Req: 1, Model: "a"}}) {
		t.Fatalf("woken a: %v, want request 1 admitted", acts)
	}
}

func TestAdoptAsleepPinnedWakesAndBudget(t *testing.T) {
	s := newStandbyCore(1300, map[string]int{"a": 1000, "b": 1000}, map[string]int{"a": 200, "b": 200})
	s.Models["a"].Mode = state.Pinned
	// Pinned models stay awake: a pinned model found asleep is woken.
	if acts := decide(s, Adopt{Model: "a", Asleep: true}); !reflect.DeepEqual(acts, []Action{Wake{Model: "a"}}) {
		t.Fatalf("adopt pinned a asleep: %v, want Wake a", acts)
	}
	// 300 MiB are left; b asleep would fit, but not with a disabled mode.
	s.Models["b"].Mode = state.Disabled
	if acts := decide(s, Adopt{Model: "b", Asleep: true}); !reflect.DeepEqual(acts, []Action{Unload{Model: "b", Reason: ReasonStartup}}) {
		t.Fatalf("adopt disabled b asleep: %v, want Unload b", acts)
	}
	decide(s, Unloaded{Model: "b"})
	s.Models["b"].Mode = state.OnDemand
	s.Models["b"].StandbyMiB = 400 // more than the 300 MiB left
	if acts := decide(s, Adopt{Model: "b", Asleep: true}); !reflect.DeepEqual(acts, []Action{Unload{Model: "b", Reason: ReasonStartup}}) {
		t.Fatalf("adopt b asleep over budget: %v, want Unload b", acts)
	}
}

// After a failed sleep, eviction unloads the model instead of trying to put
// it to sleep again, for breakerWindow; then it sleeps it again.
func TestFailedSleepIsNotRetriedByEviction(t *testing.T) {
	s := newStandbyCore(1500, map[string]int{"a": 1000, "b": 1000}, map[string]int{"a": 200})
	load(t, s, "a", 1)
	if acts := decide(s, Request{Req: 2, Name: "b"}); !reflect.DeepEqual(acts, []Action{Sleep{Model: "a", Reason: ReasonEvicted, By: "b"}}) {
		t.Fatalf("request b: %v, want Sleep a", acts)
	}
	if acts := decide(s, Slept{Model: "a", Err: errors.New("timeout")}); !has(acts, Unload{Model: "a", Reason: ReasonSleepFailed}) {
		t.Fatalf("failed sleep: %v, want Unload a", acts)
	}
	decide(s, Unloaded{Model: "a"})
	decide(s, Loaded{Model: "b"})
	decide(s, Done{Model: "b"})
	if acts := decide(s, Request{Req: 3, Name: "a"}); !reflect.DeepEqual(acts, []Action{Unload{Model: "b", Reason: ReasonEvicted, By: "a"}}) {
		t.Fatalf("request a: %v, want Unload b", acts)
	}
	decide(s, Unloaded{Model: "b"})
	decide(s, Loaded{Model: "a"})
	decide(s, Done{Model: "a"})
	if acts := decide(s, Request{Req: 4, Name: "b"}); !reflect.DeepEqual(acts, []Action{Unload{Model: "a", Reason: ReasonEvicted, By: "b"}}) {
		t.Fatalf("request b within the window: %v, want Unload a, not another sleep", acts)
	}
	decide(s, Unloaded{Model: "a"})
	decide(s, Loaded{Model: "b"})
	decide(s, Done{Model: "b"})
	decide(s, Request{Req: 5, Name: "a"})
	decide(s, Unloaded{Model: "b"})
	decide(s, Loaded{Model: "a"})
	decide(s, Done{Model: "a"})
	later := t0.Add(breakerWindow)
	if acts := Decide(s, later, Request{Req: 6, Name: "b"}); !reflect.DeepEqual(acts, []Action{Sleep{Model: "a", Reason: ReasonEvicted, By: "b"}}) {
		t.Fatalf("request b after the window: %v, want Sleep a", acts)
	}
}
