package scheduler

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/state"
)

var t0 = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

// newCore builds a state with models a, b, c needing the given MiB each and
// alias "chat" -> a.
func newCore(budget int, need map[string]int) *State {
	var cfg []ModelConfig
	for _, id := range []string{"a", "b", "c"} {
		if n, ok := need[id]; ok {
			cfg = append(cfg, ModelConfig{ID: id, EstimateMiB: n, MaxQueue: 2})
		}
	}
	return NewState(budget, cfg, map[string]string{"chat": "a"})
}

func decide(s *State, ev Event) []Action { return Decide(s, t0, ev) }

func replyErr(t *testing.T, acts []Action, req ReqID) error {
	t.Helper()
	for _, a := range acts {
		if r, ok := a.(Reply); ok && r.Req == req {
			return r.Err
		}
	}
	t.Fatalf("no reply for request %d in %v", req, acts)
	return nil
}

func has(acts []Action, want Action) bool {
	for _, a := range acts {
		if reflect.DeepEqual(a, want) {
			return true
		}
	}
	return false
}

// load drives model id to Ready through a request and a successful load.
func load(t *testing.T, s *State, id string, req ReqID) {
	t.Helper()
	acts := decide(s, Request{Req: req, Name: id})
	if !has(acts, Load{Model: id}) {
		t.Fatalf("request for %s: actions %v, want Load", id, acts)
	}
	acts = decide(s, Loaded{Model: id})
	if !has(acts, Reply{Req: req, Model: id}) {
		t.Fatalf("loaded %s: actions %v, want admission", id, acts)
	}
	decide(s, Done{Model: id})
}

func TestRequestLoadsOnceAndAdmitsQueue(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000})
	if acts := decide(s, Request{Req: 1, Name: "chat"}); !reflect.DeepEqual(acts, []Action{Load{Model: "a"}}) {
		t.Fatalf("first request: %v", acts)
	}
	if acts := decide(s, Request{Req: 2, Name: "a"}); len(acts) != 0 {
		t.Fatalf("second request while loading: %v, want none", acts)
	}
	acts := decide(s, Loaded{Model: "a", MeasuredMiB: 1200})
	want := []Action{Save{}, Reply{Req: 1, Model: "a"}, Reply{Req: 2, Model: "a"}}
	if !reflect.DeepEqual(acts, want) {
		t.Fatalf("loaded: %v, want %v", acts, want)
	}
	m := s.Models["a"]
	if m.Phase != Ready || m.InFlight != 2 || m.ReservedMiB != 1000 || m.LearnedMiB != 1200 || m.NeedMiB() != 1200 {
		t.Fatalf("model = %+v", m)
	}
}

func TestQueueOverflowIsRejected(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000})
	decide(s, Request{Req: 1, Name: "a"})
	decide(s, Request{Req: 2, Name: "a"})
	if err := replyErr(t, decide(s, Request{Req: 3, Name: "a"}), 3); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("err = %v, want ErrQueueFull", err)
	}
}

func TestCancelLeavesQueue(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000})
	decide(s, Request{Req: 1, Name: "a"})
	decide(s, Cancel{Req: 1})
	if acts := decide(s, Loaded{Model: "a"}); len(acts) != 0 {
		t.Fatalf("loaded after cancel: %v, want no replies", acts)
	}
}

func TestUnknownAndTooLargeFailFast(t *testing.T) {
	s := newCore(1000, map[string]int{"a": 2000})
	if err := replyErr(t, decide(s, Request{Req: 1, Name: "nope"}), 1); !errors.Is(err, ErrUnknown) {
		t.Fatalf("unknown: err = %v", err)
	}
	if err := replyErr(t, decide(s, Request{Req: 2, Name: "a"}), 2); !errors.Is(err, ErrNoFit) {
		t.Fatalf("too large: err = %v", err)
	}
}

func TestEvictsLeastRecentlyUsedIdleModel(t *testing.T) {
	s := newCore(2500, map[string]int{"a": 1000, "b": 1000, "c": 1000})
	load(t, s, "a", 1)
	load(t, s, "b", 2)
	decide(s, Request{Req: 3, Name: "a"}) // a is now more recently used than b
	decide(s, Done{Model: "a"})
	acts := decide(s, Request{Req: 4, Name: "c"})
	if !reflect.DeepEqual(acts, []Action{Unload{Model: "b"}}) {
		t.Fatalf("actions = %v, want Unload b", acts)
	}
	if acts := decide(s, Unloaded{Model: "b"}); !reflect.DeepEqual(acts, []Action{Load{Model: "c"}}) {
		t.Fatalf("after unload: %v, want Load c", acts)
	}
}

func TestBusyModelIsNotEvicted(t *testing.T) {
	s := newCore(1500, map[string]int{"a": 1000, "b": 1000})
	decide(s, Request{Req: 1, Name: "a"})
	decide(s, Loaded{Model: "a"}) // request 1 in flight
	if acts := decide(s, Request{Req: 2, Name: "b"}); len(acts) != 0 {
		t.Fatalf("actions = %v, want b to wait", acts)
	}
	acts := decide(s, Done{Model: "a"})
	if !reflect.DeepEqual(acts, []Action{Unload{Model: "a"}}) {
		t.Fatalf("after done: %v, want Unload a", acts)
	}
}

func TestPinnedModelIsNeverEvicted(t *testing.T) {
	s := newCore(1500, map[string]int{"a": 1000, "b": 1000})
	if err := replyErr(t, decide(s, SetMode{Req: 1, Model: "a", Mode: state.Pinned}), 1); err != nil {
		t.Fatalf("pin: %v", err)
	}
	decide(s, Loaded{Model: "a"})
	if err := replyErr(t, decide(s, Request{Req: 2, Name: "b"}), 2); !errors.Is(err, ErrNoFit) {
		t.Fatalf("err = %v, want ErrNoFit (a is pinned)", err)
	}
}

func TestLoadFailureReleasesAndOpensBreaker(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000})
	for i := range maxFailures {
		decide(s, Request{Req: ReqID(i), Name: "a"})
		acts := decide(s, Loaded{Model: "a", Err: errors.New("oom")})
		if err := replyErr(t, acts, ReqID(i)); !errors.Is(err, ErrFailed) {
			t.Fatalf("attempt %d: err = %v", i, err)
		}
		if s.Models["a"].ReservedMiB != 0 {
			t.Fatalf("attempt %d: reservation kept", i)
		}
	}
	if s.Models["a"].Phase != Failed {
		t.Fatalf("phase = %v, want failed", s.Models["a"].Phase)
	}
	if err := replyErr(t, decide(s, Request{Req: 9, Name: "a"}), 9); !errors.Is(err, ErrFailed) {
		t.Fatalf("breaker open: err = %v", err)
	}
	later := t0.Add(breakerWindow)
	if acts := Decide(s, later, Request{Req: 10, Name: "a"}); !has(acts, Load{Model: "a"}) {
		t.Fatalf("after breaker window: %v, want a retry", acts)
	}
}

func TestCrashedPinnedModelReloadsAfterBackoff(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000})
	decide(s, SetMode{Req: 1, Model: "a", Mode: state.Pinned})
	decide(s, Loaded{Model: "a"})
	decide(s, Crashed{Model: "a"})
	if m := s.Models["a"]; m.Phase != Idle || m.ReservedMiB != 0 {
		t.Fatalf("after crash: %+v", m)
	}
	if acts := Decide(s, t0.Add(time.Second), Tick{}); len(acts) != 0 {
		t.Fatalf("tick before backoff: %v", acts)
	}
	if acts := Decide(s, t0.Add(retryBase), Tick{}); !has(acts, Load{Model: "a"}) {
		t.Fatalf("tick after backoff: %v, want Load", acts)
	}
}

func TestDeactivateDrainsThenUnloads(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000})
	decide(s, Request{Req: 1, Name: "a"})
	decide(s, Loaded{Model: "a"})
	acts := decide(s, SetMode{Req: 2, Model: "a", Mode: state.Disabled})
	if !has(acts, StartDrainTimer{Model: "a"}) || replyErr(t, acts, 2) != nil {
		t.Fatalf("deactivate: %v", acts)
	}
	if err := replyErr(t, decide(s, Request{Req: 3, Name: "a"}), 3); !errors.Is(err, ErrDisabled) {
		t.Fatalf("request while disabled: %v", err)
	}
	if acts := decide(s, Done{Model: "a"}); !reflect.DeepEqual(acts, []Action{Unload{Model: "a"}}) {
		t.Fatalf("done: %v", acts)
	}
}

func TestDrainTimeoutForcesUnload(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000})
	decide(s, Request{Req: 1, Name: "a"})
	decide(s, Loaded{Model: "a"})
	decide(s, SetMode{Req: 2, Model: "a", Mode: state.Disabled})
	if acts := decide(s, DrainTimeout{Model: "a"}); !reflect.DeepEqual(acts, []Action{Unload{Model: "a"}}) {
		t.Fatalf("drain timeout: %v", acts)
	}
}

func TestSwapWithRoomHasZeroDowntime(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000, "b": 1000})
	load(t, s, "a", 1)
	acts := decide(s, Swap{Req: 2, Alias: "chat", From: "a", To: "b"})
	if !reflect.DeepEqual(acts, []Action{Load{Model: "b"}}) {
		t.Fatalf("swap start: %v", acts)
	}
	// Requests keep going to a while b loads.
	if acts := decide(s, Request{Req: 3, Name: "chat"}); !has(acts, Reply{Req: 3, Model: "a"}) {
		t.Fatalf("request during swap: %v", acts)
	}
	acts = decide(s, Loaded{Model: "b"})
	if replyErr(t, acts, 2) != nil || s.Aliases["chat"] != "b" || !has(acts, StartDrainTimer{Model: "a"}) {
		t.Fatalf("swap done: %v, alias %s", acts, s.Aliases["chat"])
	}
	if acts := decide(s, Done{Model: "a"}); !has(acts, Unload{Model: "a"}) {
		t.Fatalf("a drained: %v", acts)
	}
}

func TestSwapWithoutRoomHoldsRequests(t *testing.T) {
	s := newCore(1500, map[string]int{"a": 1000, "b": 1000})
	load(t, s, "a", 1)
	acts := decide(s, Swap{Req: 2, Alias: "chat", From: "a", To: "b"})
	if !reflect.DeepEqual(acts, []Action{Unload{Model: "a"}}) {
		t.Fatalf("swap start: %v, want Unload a", acts)
	}
	if acts := decide(s, Request{Req: 3, Name: "chat"}); len(acts) != 0 {
		t.Fatalf("request during swap: %v, want it held", acts)
	}
	if acts := decide(s, Unloaded{Model: "a"}); !reflect.DeepEqual(acts, []Action{Load{Model: "b"}}) {
		t.Fatalf("after unload: %v", acts)
	}
	acts = decide(s, Loaded{Model: "b"})
	if replyErr(t, acts, 2) != nil || !has(acts, Reply{Req: 3, Model: "b"}) {
		t.Fatalf("swap done: %v", acts)
	}
}

func TestSwapRollsBackWhenTargetFails(t *testing.T) {
	s := newCore(1500, map[string]int{"a": 1000, "b": 1000})
	decide(s, SetMode{Req: 1, Model: "a", Mode: state.Pinned})
	decide(s, Loaded{Model: "a"})
	decide(s, Swap{Req: 2, Alias: "chat", From: "a", To: "b"})
	decide(s, Unloaded{Model: "a"})
	acts := decide(s, Loaded{Model: "b", Err: errors.New("bad weights")})
	if s.Aliases["chat"] != "a" || !has(acts, Load{Model: "a"}) {
		t.Fatalf("rollback: %v, alias %s", acts, s.Aliases["chat"])
	}
	acts = decide(s, Loaded{Model: "a"})
	if err := replyErr(t, acts, 2); !errors.Is(err, ErrSwapFailed) {
		t.Fatalf("swap reply: %v", err)
	}
	if s.Models["a"].Mode != state.Pinned || s.Models["b"].Mode != state.OnDemand {
		t.Fatalf("modes not restored: a=%s b=%s", s.Models["a"].Mode, s.Models["b"].Mode)
	}
}

func TestSwapTransfersPin(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000, "b": 1000})
	decide(s, SetMode{Req: 1, Model: "a", Mode: state.Pinned})
	decide(s, Loaded{Model: "a"})
	decide(s, Swap{Req: 2, Alias: "chat", From: "a", To: "b"})
	acts := decide(s, Loaded{Model: "b"})
	if !has(acts, Unload{Model: "a"}) || s.Models["b"].Mode != state.Pinned || s.Models["a"].Mode != state.OnDemand {
		t.Fatalf("actions %v, modes a=%s b=%s", acts, s.Models["a"].Mode, s.Models["b"].Mode)
	}
}

func TestSwapValidation(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000, "b": 1000})
	for name, ev := range map[string]Swap{
		"wrong from":    {Req: 1, Alias: "chat", From: "b", To: "a"},
		"unknown alias": {Req: 1, Alias: "nope", From: "a", To: "b"},
		"unknown to":    {Req: 1, Alias: "chat", From: "a", To: "zzz"},
		"same model":    {Req: 1, Alias: "chat", From: "a", To: "a"},
	} {
		if err := replyErr(t, decide(s, ev), 1); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestAdoptReservesOrUnloads(t *testing.T) {
	s := newCore(1500, map[string]int{"a": 1000, "b": 1000})
	if acts := decide(s, Adopt{Model: "a"}); len(acts) != 0 || s.Models["a"].Phase != Ready {
		t.Fatalf("adopt a: %v, phase %v", acts, s.Models["a"].Phase)
	}
	if acts := decide(s, Adopt{Model: "b"}); !reflect.DeepEqual(acts, []Action{Unload{Model: "b"}}) {
		t.Fatalf("adopt b over budget: %v", acts)
	}
}

func TestUnloadFailureKeepsReservationAndRetries(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000})
	load(t, s, "a", 1)
	decide(s, SetMode{Req: 2, Model: "a", Mode: state.Disabled})
	decide(s, Unloaded{Model: "a", Err: errors.New("daemon down")})
	if m := s.Models["a"]; m.Phase != Failed || m.ReservedMiB != 1000 {
		t.Fatalf("after failed unload: %+v", m)
	}
	if acts := Decide(s, t0.Add(unloadRetry), Tick{}); !reflect.DeepEqual(acts, []Action{Unload{Model: "a"}}) {
		t.Fatalf("retry: %v", acts)
	}
}
