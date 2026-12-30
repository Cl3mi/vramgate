package scheduler

import (
	"errors"
	"reflect"
	"strings"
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
	if !reflect.DeepEqual(acts, []Action{Unload{Model: "b", Reason: ReasonEvicted, By: "c"}}) {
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
	if !reflect.DeepEqual(acts, []Action{Unload{Model: "a", Reason: ReasonEvicted, By: "b"}}) {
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
	if !has(acts, StartDrainTimer{Model: "a", Gen: 1}) || replyErr(t, acts, 2) != nil {
		t.Fatalf("deactivate: %v", acts)
	}
	if err := replyErr(t, decide(s, Request{Req: 3, Name: "a"}), 3); !errors.Is(err, ErrDisabled) {
		t.Fatalf("request while disabled: %v", err)
	}
	if acts := decide(s, Done{Model: "a"}); !reflect.DeepEqual(acts, []Action{Unload{Model: "a", Reason: ReasonDisabled}}) {
		t.Fatalf("done: %v", acts)
	}
}

func TestDrainTimeoutForcesUnload(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000})
	decide(s, Request{Req: 1, Name: "a"})
	decide(s, Loaded{Model: "a"})
	decide(s, SetMode{Req: 2, Model: "a", Mode: state.Disabled})
	if acts := decide(s, DrainTimeout{Model: "a", Gen: 1}); !reflect.DeepEqual(acts, []Action{Unload{Model: "a", Reason: ReasonDisabled}}) {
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
	if replyErr(t, acts, 2) != nil || s.Aliases["chat"] != "b" || !has(acts, StartDrainTimer{Model: "a", Gen: 1}) {
		t.Fatalf("swap done: %v, alias %s", acts, s.Aliases["chat"])
	}
	if acts := decide(s, Done{Model: "a"}); !has(acts, Unload{Model: "a", Reason: ReasonSwap}) {
		t.Fatalf("a drained: %v", acts)
	}
}

func TestSwapWithoutRoomHoldsRequests(t *testing.T) {
	s := newCore(1500, map[string]int{"a": 1000, "b": 1000})
	load(t, s, "a", 1)
	acts := decide(s, Swap{Req: 2, Alias: "chat", From: "a", To: "b"})
	if !reflect.DeepEqual(acts, []Action{Unload{Model: "a", Reason: ReasonSwap}}) {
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
	if !has(acts, Unload{Model: "a", Reason: ReasonSwap}) || s.Models["b"].Mode != state.Pinned || s.Models["a"].Mode != state.OnDemand {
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
	if acts := decide(s, Adopt{Model: "b"}); !reflect.DeepEqual(acts, []Action{Unload{Model: "b", Reason: ReasonStartup}}) {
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

func newCfgCore(budget int, need map[string]int, aliases map[string]string) *State {
	var cfg []ModelConfig
	for id, n := range need {
		cfg = append(cfg, ModelConfig{ID: id, EstimateMiB: n, MaxQueue: 4})
	}
	return NewState(budget, cfg, aliases)
}

// Review findings C1/I3: idle pinned models count against capacity, so
// neither a pin nor a swap is accepted when it cannot be satisfied, and a
// swap whose target or restored model no longer fits ends instead of
// stalling.
func TestReviewSequences(t *testing.T) {
	type step struct {
		ev    Event
		check func(t *testing.T, s *State, acts []Action)
	}
	noErr := func(req ReqID) func(*testing.T, *State, []Action) {
		return func(t *testing.T, _ *State, acts []Action) {
			t.Helper()
			if err := replyErr(t, acts, req); err != nil {
				t.Fatalf("request %d: %v", req, err)
			}
		}
	}
	isErr := func(req ReqID, want error) func(*testing.T, *State, []Action) {
		return func(t *testing.T, _ *State, acts []Action) {
			t.Helper()
			if err := replyErr(t, acts, req); !errors.Is(err, want) {
				t.Fatalf("request %d: err = %v, want %v", req, err, want)
			}
		}
	}
	noSwap := func(t *testing.T, s *State, _ []Action) {
		t.Helper()
		if _, ok := s.Swapping(); ok {
			t.Fatalf("swap still in progress: %+v", s.swap)
		}
	}
	cases := []struct {
		name    string
		budget  int
		need    map[string]int
		aliases map[string]string
		steps   []step
	}{
		{
			name:   "swap is rejected when an idle pinned model leaves no room",
			budget: 2000, need: map[string]int{"a": 1000, "b": 1500, "c": 600, "d": 1000},
			aliases: map[string]string{"chat": "a"},
			steps: []step{
				{Request{Req: 1, Name: "a"}, nil},
				{Loaded{Model: "a"}, noErr(1)},
				{Request{Req: 2, Name: "d"}, nil},
				{Loaded{Model: "d"}, noErr(2)},
				{SetMode{Req: 3, Model: "c", Mode: state.Pinned}, noErr(3)},
				{Swap{Req: 4, Alias: "chat", From: "a", To: "b"}, isErr(4, ErrNoFit)},
				{Request{Req: 5, Name: "chat"}, noErr(5)},
			},
		},
		{
			name:   "pinning more than the budget is rejected",
			budget: 1500, need: map[string]int{"a": 1000, "b": 1000, "x": 1000},
			steps: []step{
				{Request{Req: 1, Name: "x"}, nil},
				{Loaded{Model: "x"}, noErr(1)},
				{SetMode{Req: 2, Model: "a", Mode: state.Pinned}, noErr(2)},
				{SetMode{Req: 3, Model: "b", Mode: state.Pinned}, isErr(3, ErrNoFit)},
				{Done{Model: "x"}, func(t *testing.T, _ *State, acts []Action) {
					if !has(acts, Unload{Model: "x", Reason: ReasonEvicted, By: "a"}) {
						t.Fatalf("done x: %v, want Unload x for pinned a", acts)
					}
				}},
				{Unloaded{Model: "x"}, func(t *testing.T, _ *State, acts []Action) {
					if !reflect.DeepEqual(acts, []Action{Load{Model: "a"}}) {
						t.Fatalf("unloaded x: %v, want Load a", acts)
					}
				}},
			},
		},
		{
			name:   "swap target that stops fitting rolls back",
			budget: 2000, need: map[string]int{"a": 1000, "b": 1400, "c": 600},
			aliases: map[string]string{"chat": "a"},
			steps: []step{
				{SetMode{Req: 1, Model: "c", Mode: state.Pinned}, noErr(1)},
				{Loaded{Model: "c"}, nil},
				{Crashed{Model: "c"}, nil},
				{Tick{}, nil}, // c reloads
				{Request{Req: 2, Name: "a"}, nil},
				{Loaded{Model: "a"}, noErr(2)}, // a busy
				{Swap{Req: 3, Alias: "chat", From: "a", To: "b"}, func(t *testing.T, s *State, acts []Action) {
					if s.Aliases["chat"] != "b" || !has(acts, StartDrainTimer{Model: "a", Gen: 1}) {
						t.Fatalf("swap start: %v, alias %s", acts, s.Aliases["chat"])
					}
				}},
				// c reloads and turns out bigger: b no longer fits beside it.
				{Loaded{Model: "c", MeasuredMiB: 700}, func(t *testing.T, s *State, acts []Action) {
					if err := replyErr(t, acts, 3); !errors.Is(err, ErrSwapFailed) {
						t.Fatalf("swap reply: %v", err)
					}
					if s.Aliases["chat"] != "a" || s.Models["a"].Phase != Ready {
						t.Fatalf("alias %s, a %v", s.Aliases["chat"], s.Models["a"].Phase)
					}
				}},
				{Request{Req: 4, Name: "chat"}, noErr(4)},
				{Swap{Req: 5, Alias: "chat", From: "a", To: "a"}, func(t *testing.T, _ *State, acts []Action) {
					if err := replyErr(t, acts, 5); errors.Is(err, ErrSwapBusy) {
						t.Fatalf("swap still busy: %v", err)
					}
				}},
			},
		},
		{
			name:   "restored model that stops fitting ends the swap",
			budget: 2000, need: map[string]int{"a": 1000, "b": 600, "x": 1400, "y": 500},
			aliases: map[string]string{"chat": "a"},
			steps: []step{
				{SetMode{Req: 1, Model: "a", Mode: state.Pinned}, noErr(1)},
				{Loaded{Model: "a"}, nil},
				{Request{Req: 2, Name: "y"}, nil},
				{Loaded{Model: "y"}, noErr(2)}, // y busy: b does not fit beside a
				{Swap{Req: 3, Alias: "chat", From: "a", To: "b"}, func(t *testing.T, _ *State, acts []Action) {
					if !has(acts, Unload{Model: "a", Reason: ReasonSwap}) {
						t.Fatalf("swap start: %v, want Unload a", acts)
					}
				}},
				{SetMode{Req: 4, Model: "x", Mode: state.Pinned}, noErr(4)},
				{Unloaded{Model: "a"}, func(t *testing.T, _ *State, acts []Action) {
					if !has(acts, Load{Model: "b"}) {
						t.Fatalf("unloaded a: %v, want Load b", acts)
					}
				}},
				{Loaded{Model: "b", Err: errors.New("bad weights")}, func(t *testing.T, s *State, acts []Action) {
					if err := replyErr(t, acts, 3); !errors.Is(err, ErrSwapFailed) {
						t.Fatalf("swap reply: %v", err)
					}
				}},
				{Tick{}, noSwap},
			},
		},
		{
			name:   "alias to a removed model fails the swap",
			budget: 2000, need: map[string]int{"b": 10},
			aliases: map[string]string{"chat": "gone"},
			steps: []step{
				{Swap{Req: 1, Alias: "chat", From: "gone", To: "b"}, isErr(1, ErrUnknown)},
				{Tick{}, noSwap},
			},
		},
		{
			name:   "a stale drain timer is ignored",
			budget: 2000, need: map[string]int{"a": 10},
			steps: []step{
				{Request{Req: 1, Name: "a"}, nil},
				{Loaded{Model: "a"}, noErr(1)},
				{SetMode{Req: 2, Model: "a", Mode: state.Disabled}, func(t *testing.T, _ *State, acts []Action) {
					if !has(acts, StartDrainTimer{Model: "a", Gen: 1}) {
						t.Fatalf("first drain: %v", acts)
					}
				}},
				{SetMode{Req: 3, Model: "a", Mode: state.OnDemand}, noErr(3)},
				{SetMode{Req: 4, Model: "a", Mode: state.Disabled}, func(t *testing.T, _ *State, acts []Action) {
					if !has(acts, StartDrainTimer{Model: "a", Gen: 2}) {
						t.Fatalf("second drain: %v", acts)
					}
				}},
				{DrainTimeout{Model: "a", Gen: 1}, func(t *testing.T, s *State, acts []Action) {
					if len(acts) != 0 || s.Models["a"].Phase != Draining {
						t.Fatalf("stale timer: %v, phase %v", acts, s.Models["a"].Phase)
					}
				}},
				{DrainTimeout{Model: "a", Gen: 2}, func(t *testing.T, _ *State, acts []Action) {
					if !reflect.DeepEqual(acts, []Action{Unload{Model: "a", Reason: ReasonDisabled}}) {
						t.Fatalf("current timer: %v", acts)
					}
				}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newCfgCore(tc.budget, tc.need, tc.aliases)
			now := t0
			for i, st := range tc.steps {
				if _, ok := st.ev.(Tick); ok {
					now = now.Add(retryBase)
				}
				acts := Decide(s, now, st.ev)
				t.Logf("step %d %T%+v -> %v", i, st.ev, st.ev, acts)
				if st.check != nil {
					st.check(t, s, acts)
				}
			}
		})
	}
}

// M6: an old model that is reloading when the target fails is restored
// once its load finishes.
func TestSwapRollbackWaitsForReloadingOldModel(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000, "b": 1000})
	decide(s, SetMode{Req: 1, Model: "a", Mode: state.Pinned})
	decide(s, Loaded{Model: "a"})
	if acts := decide(s, Swap{Req: 2, Alias: "chat", From: "a", To: "b"}); !has(acts, Load{Model: "b"}) {
		t.Fatalf("swap: %v", acts)
	}
	decide(s, Crashed{Model: "a"})
	if acts := Decide(s, t0.Add(retryBase), Tick{}); !has(acts, Load{Model: "a"}) {
		t.Fatalf("tick: %v, want a reloading", acts)
	}
	acts := decide(s, Loaded{Model: "b", Err: errors.New("bad weights")})
	for _, a := range acts {
		if r, ok := a.(Reply); ok && r.Req == 2 {
			t.Fatalf("swap answered before a is back: %v", acts)
		}
	}
	acts = decide(s, Loaded{Model: "a"})
	if err := replyErr(t, acts, 2); !errors.Is(err, ErrSwapFailed) || s.Aliases["chat"] != "a" {
		t.Fatalf("swap reply %v, alias %s", err, s.Aliases["chat"])
	}
}

// M2: a pinned model that loads and then keeps crashing opens the breaker.
func TestCrashLoopOpensBreaker(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000})
	decide(s, SetMode{Req: 1, Model: "a", Mode: state.Pinned})
	now := t0
	for i := range maxFailures {
		Decide(s, now, Loaded{Model: "a"})
		Decide(s, now, Crashed{Model: "a"})
		now = now.Add(retryBase << i)
		acts := Decide(s, now, Tick{})
		if i < maxFailures-1 && !has(acts, Load{Model: "a"}) {
			t.Fatalf("crash %d: tick %v, want reload", i+1, acts)
		}
	}
	if m := s.Models["a"]; m.Phase != Failed {
		t.Fatalf("after %d crashes: %+v, want failed", maxFailures, m)
	}
}

func TestFailuresClearAfterBreakerWindowReady(t *testing.T) {
	s := newCore(4096, map[string]int{"a": 1000})
	decide(s, SetMode{Req: 1, Model: "a", Mode: state.Pinned})
	decide(s, Loaded{Model: "a"})
	decide(s, Crashed{Model: "a"})
	now := t0.Add(retryBase)
	Decide(s, now, Tick{})
	Decide(s, now, Loaded{Model: "a"})
	if m := s.Models["a"]; m.Failures != 1 {
		t.Fatalf("failures right after reload = %d, want 1", m.Failures)
	}
	Decide(s, now.Add(breakerWindow-time.Second), Tick{})
	if m := s.Models["a"]; m.Failures != 1 {
		t.Fatalf("failures before window = %d, want 1", m.Failures)
	}
	Decide(s, now.Add(breakerWindow), Tick{})
	if m := s.Models["a"]; m.Failures != 0 || m.Reason != "" {
		t.Fatalf("after window: failures %d reason %q", m.Failures, m.Reason)
	}
}

// M3: a pending on-demand model that gets pinned moves ahead.
func TestPinnedPendingModelMovesAhead(t *testing.T) {
	s := newCfgCore(2000, map[string]int{"z": 1000, "y": 1500, "x": 800}, nil)
	decide(s, Request{Req: 1, Name: "z"})
	decide(s, Loaded{Model: "z"}) // z busy
	if acts := decide(s, Request{Req: 2, Name: "y"}); len(acts) != 0 {
		t.Fatalf("y: %v, want wait", acts)
	}
	if acts := decide(s, Request{Req: 3, Name: "x"}); len(acts) != 0 {
		t.Fatalf("x: %v, want wait behind y", acts)
	}
	acts := decide(s, SetMode{Req: 4, Model: "x", Mode: state.Pinned})
	if !has(acts, Load{Model: "x"}) {
		t.Fatalf("pin x: %v, want Load x", acts)
	}
}

// M4: ties in LastUsed are broken by id, so eviction is deterministic.
func TestEvictionTieBreaksByID(t *testing.T) {
	for range 30 {
		s := newCfgCore(2000, map[string]int{"a": 1000, "b": 1000, "c": 1000}, nil)
		for _, id := range []string{"b", "a"} {
			decide(s, SetMode{Req: 1, Model: id, Mode: state.Pinned})
			decide(s, Loaded{Model: id})
			decide(s, SetMode{Req: 2, Model: id, Mode: state.OnDemand})
		}
		if acts := decide(s, Request{Req: 3, Name: "c"}); !reflect.DeepEqual(acts, []Action{Unload{Model: "a", Reason: ReasonEvicted, By: "c"}}) {
			t.Fatalf("actions = %v, want Unload a", acts)
		}
	}
}

// M8: a zero MaxQueue still admits one waiting request.
func TestZeroMaxQueueAllowsOne(t *testing.T) {
	s := NewState(2000, []ModelConfig{{ID: "a", EstimateMiB: 100}}, nil)
	if acts := decide(s, Request{Req: 1, Name: "a"}); !has(acts, Load{Model: "a"}) {
		t.Fatalf("request: %v", acts)
	}
}

// M9: a model another alias still uses is not drained by a swap.
func TestSwapKeepsModelUsedByAnotherAlias(t *testing.T) {
	aliases := map[string]string{"chat": "a", "code": "a"}
	s := newCfgCore(4096, map[string]int{"a": 1000, "b": 1000}, aliases)
	load(t, s, "a", 1)
	decide(s, Swap{Req: 2, Alias: "chat", From: "a", To: "b"})
	acts := decide(s, Loaded{Model: "b"})
	if replyErr(t, acts, 2) != nil || s.Aliases["chat"] != "b" || s.Aliases["code"] != "a" {
		t.Fatalf("swap: %v, aliases %v", acts, s.Aliases)
	}
	if s.Models["a"].Phase != Ready {
		t.Fatalf("a %v, want still ready", s.Models["a"].Phase)
	}
	if acts := decide(s, Request{Req: 3, Name: "code"}); !has(acts, Reply{Req: 3, Model: "a"}) {
		t.Fatalf("code request: %v", acts)
	}

	s = newCfgCore(1500, map[string]int{"a": 1000, "b": 1000}, aliases)
	load(t, s, "a", 1)
	err := replyErr(t, decide(s, Swap{Req: 2, Alias: "chat", From: "a", To: "b"}), 2)
	if !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), "code") {
		t.Fatalf("no-room swap of a shared model: %v", err)
	}
	if _, ok := s.Swapping(); ok || s.Models["a"].Phase != Ready {
		t.Fatalf("swap state changed: a %v", s.Models["a"].Phase)
	}
}
