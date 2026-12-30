package scheduler

import (
	"errors"
	"testing"

	"github.com/Cl3mi/vramgate/internal/state"
)

// TestExitReasons: every unload or sleep the core decides says why, and an
// eviction says for whom.
func TestExitReasons(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T) []Action
		want Action
	}{
		{"eviction unloads", func(t *testing.T) []Action {
			s := newCore(2000, map[string]int{"a": 1000, "b": 1000, "c": 1000})
			load(t, s, "a", 1)
			load(t, s, "b", 2)
			return decide(s, Request{Req: 3, Name: "c"})
		}, Unload{Model: "a", Reason: ReasonEvicted, By: "c"}},
		{"eviction sleeps", func(t *testing.T) []Action {
			s := newStandbyCore(2500, map[string]int{"a": 1000, "b": 1000, "c": 1000}, map[string]int{"a": 200})
			load(t, s, "b", 1)
			load(t, s, "a", 2)
			return decide(s, Request{Req: 3, Name: "c"})
		}, Sleep{Model: "a", Reason: ReasonEvicted, By: "c"}},
		{"eviction for a wake", func(t *testing.T) []Action {
			s := newStandbyCore(2500, map[string]int{"a": 1000, "b": 1000, "c": 1000}, map[string]int{"a": 200})
			load(t, s, "a", 1)
			sleep(t, s, "a", 2)
			load(t, s, "b", 3)
			load(t, s, "c", 4)
			return decide(s, Request{Req: 5, Name: "chat"})
		}, Unload{Model: "b", Reason: ReasonEvicted, By: "a"}},
		{"deactivate idle", func(t *testing.T) []Action {
			s := newCore(4096, map[string]int{"a": 1000})
			load(t, s, "a", 1)
			return decide(s, SetMode{Req: 2, Model: "a", Mode: state.Disabled})
		}, Unload{Model: "a", Reason: ReasonDisabled}},
		{"deactivate busy, after the drain", func(t *testing.T) []Action {
			s := newCore(4096, map[string]int{"a": 1000})
			decide(s, Request{Req: 1, Name: "a"})
			decide(s, Loaded{Model: "a"})
			decide(s, SetMode{Req: 2, Model: "a", Mode: state.Disabled})
			return decide(s, Done{Model: "a"})
		}, Unload{Model: "a", Reason: ReasonDisabled}},
		{"deactivate busy, drain timeout", func(t *testing.T) []Action {
			s := newCore(4096, map[string]int{"a": 1000})
			decide(s, Request{Req: 1, Name: "a"})
			decide(s, Loaded{Model: "a"})
			decide(s, SetMode{Req: 2, Model: "a", Mode: state.Disabled})
			return decide(s, DrainTimeout{Model: "a", Gen: 1})
		}, Unload{Model: "a", Reason: ReasonDisabled}},
		{"deactivate while loading", func(t *testing.T) []Action {
			s := newCore(4096, map[string]int{"a": 1000})
			decide(s, Request{Req: 1, Name: "a"})
			decide(s, Cancel{Req: 1})
			decide(s, SetMode{Req: 2, Model: "a", Mode: state.Disabled})
			return decide(s, Loaded{Model: "a"})
		}, Unload{Model: "a", Reason: ReasonDisabled}},
		{"deactivate asleep", func(t *testing.T) []Action {
			s := newStandbyCore(4096, map[string]int{"a": 1000}, map[string]int{"a": 200})
			load(t, s, "a", 1)
			sleep(t, s, "a", 2)
			return decide(s, SetMode{Req: 3, Model: "a", Mode: state.Disabled})
		}, Unload{Model: "a", Reason: ReasonDisabled}},
		{"deactivate while suspending", func(t *testing.T) []Action {
			s := newStandbyCore(4096, map[string]int{"a": 1000}, map[string]int{"a": 200})
			load(t, s, "a", 1)
			decide(s, SetStandby{Req: 2, Model: "a"})
			decide(s, SetMode{Req: 3, Model: "a", Mode: state.Disabled})
			return decide(s, Slept{Model: "a"})
		}, Unload{Model: "a", Reason: ReasonDisabled}},
		{"swap with room drains the old model", func(t *testing.T) []Action {
			s := newCore(4096, map[string]int{"a": 1000, "b": 1000})
			load(t, s, "a", 1)
			decide(s, Request{Req: 2, Name: "chat"}) // a busy, so it drains
			decide(s, Swap{Req: 3, Alias: "chat", From: "a", To: "b"})
			decide(s, Loaded{Model: "b"})
			return decide(s, Done{Model: "a"})
		}, Unload{Model: "a", Reason: ReasonSwap}},
		{"swap without room", func(t *testing.T) []Action {
			s := newCore(1500, map[string]int{"a": 1000, "b": 1000})
			load(t, s, "a", 1)
			return decide(s, Swap{Req: 2, Alias: "chat", From: "a", To: "b"})
		}, Unload{Model: "a", Reason: ReasonSwap}},
		{"standby", func(t *testing.T) []Action {
			s := newStandbyCore(4096, map[string]int{"a": 1000}, map[string]int{"a": 200})
			load(t, s, "a", 1)
			return decide(s, SetStandby{Req: 2, Model: "a"})
		}, Sleep{Model: "a", Reason: ReasonStandby}},
		{"failed sleep", func(t *testing.T) []Action {
			s := newStandbyCore(4096, map[string]int{"a": 1000}, map[string]int{"a": 200})
			load(t, s, "a", 1)
			decide(s, SetStandby{Req: 2, Model: "a"})
			return decide(s, Slept{Model: "a", Err: errors.New("timeout")})
		}, Unload{Model: "a", Reason: ReasonSleepFailed}},
		{"not adopted at startup", func(t *testing.T) []Action {
			s := newCore(1500, map[string]int{"a": 1000, "b": 1000})
			decide(s, Adopt{Model: "a"})
			return decide(s, Adopt{Model: "b"})
		}, Unload{Model: "b", Reason: ReasonStartup}},
		{"retry of a failed unload is not an exit", func(t *testing.T) []Action {
			s := newCore(4096, map[string]int{"a": 1000})
			load(t, s, "a", 1)
			decide(s, SetMode{Req: 2, Model: "a", Mode: state.Disabled})
			decide(s, Unloaded{Model: "a", Err: errors.New("daemon down")})
			return Decide(s, t0.Add(unloadRetry), Tick{})
		}, Unload{Model: "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if acts := tc.run(t); !has(acts, tc.want) {
				t.Fatalf("actions %v, want %#v", acts, tc.want)
			}
		})
	}
}
