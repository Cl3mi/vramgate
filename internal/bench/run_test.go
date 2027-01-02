package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/scheduler"
	"github.com/Cl3mi/vramgate/internal/state"
)

// fakeAdmin keeps a snapshot that its calls change the way the scheduler
// would, and records the calls. fail[method] = n fails the nth call of
// method (1-based), -1 fails every call.
type fakeAdmin struct {
	mu    sync.Mutex
	snap  scheduler.Snapshot
	calls []string
	fail  map[string]int
	count map[string]int
	// onStandby runs after a successful Standby, without the lock.
	onStandby func(id string)
	// slowUnload leaves a deactivated model unloading until the next
	// Status, as the scheduler does; Activate and Swap refuse it meanwhile.
	slowUnload bool
}

func (f *fakeAdmin) busy(id string) error {
	if f.model(id).Phase == "unloading" {
		return fmt.Errorf("model is busy changing state, retry later: %s is unloading", id)
	}
	return nil
}

func newFakeAdmin(aliases map[string]string, models ...scheduler.ModelStatus) *fakeAdmin {
	return &fakeAdmin{snap: scheduler.Snapshot{Aliases: maps.Clone(aliases), Models: models}, fail: map[string]int{}, count: map[string]int{}}
}

func (f *fakeAdmin) call(method, desc string) error {
	f.calls = append(f.calls, desc)
	f.count[method]++
	if n, ok := f.fail[method]; ok && (n == -1 || n == f.count[method]) {
		return fmt.Errorf("%s failed", desc)
	}
	return nil
}

func (f *fakeAdmin) model(id string) *scheduler.ModelStatus {
	for i := range f.snap.Models {
		if f.snap.Models[i].ID == id {
			return &f.snap.Models[i]
		}
	}
	panic("no model " + id)
}

func (f *fakeAdmin) Status(context.Context) (scheduler.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.snap
	s.Aliases = maps.Clone(f.snap.Aliases)
	s.Models = slices.Clone(f.snap.Models)
	for i := range f.snap.Models {
		if f.snap.Models[i].Phase == "unloading" {
			f.snap.Models[i].Phase = "idle"
		}
	}
	return s, nil
}

func (f *fakeAdmin) Activate(_ context.Context, id string, mode state.Mode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("activate", "activate "+id+" "+string(mode)); err != nil {
		return err
	}
	if err := f.busy(id); err != nil {
		return err
	}
	m := f.model(id)
	m.Mode = mode
	if mode == state.Pinned {
		m.Phase = "ready"
	}
	return nil
}

func (f *fakeAdmin) Deactivate(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("deactivate", "deactivate "+id); err != nil {
		return err
	}
	m := f.model(id)
	m.Mode, m.Phase = state.Disabled, "idle"
	if f.slowUnload {
		m.Phase = "unloading"
	}
	return nil
}

func (f *fakeAdmin) Standby(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("standby", "standby "+id); err != nil {
		return err
	}
	f.model(id).Phase = "sleeping"
	if f.onStandby != nil {
		f.mu.Unlock()
		f.onStandby(id)
		f.mu.Lock()
	}
	return nil
}

func (f *fakeAdmin) Swap(_ context.Context, alias, from, to string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("swap", "swap "+alias+" "+from+" "+to); err != nil {
		return err
	}
	if err := f.busy(to); err != nil {
		return err
	}
	f.snap.Aliases[alias] = to
	fm, tm := f.model(from), f.model(to)
	if fm.Mode == state.Pinned {
		fm.Mode, tm.Mode = state.OnDemand, state.Pinned
	}
	fm.Phase, tm.Phase = "idle", "ready"
	return nil
}

// fakeAPI answers every workload and counts the requests per model; a
// request loads the model in fa.
type fakeAPI struct {
	mu    sync.Mutex
	count map[string]int
	fa    *fakeAdmin
	fail  map[string]bool // models whose requests answer 500
}

func newFakeAPI(t *testing.T, fa *fakeAdmin) (*fakeAPI, API) {
	f := &fakeAPI{count: map[string]int{}, fa: fa, fail: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		model := modelOf(r)
		f.mu.Lock()
		f.count[model]++
		fail := f.fail[model]
		f.mu.Unlock()
		if fail {
			http.Error(w, `{"error":{"message":"boom"}}`, http.StatusInternalServerError)
			return
		}
		if fa != nil {
			fa.mu.Lock()
			if id, ok := fa.snap.Aliases[model]; ok {
				model = id
			}
			fa.model(model).Phase = "ready"
			fa.mu.Unlock()
		}
		switch r.URL.Path {
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\ndata: [DONE]\n\n")
		case "/v1/ocr":
			fmt.Fprint(w, `{"usage_info":{"pages_processed":2}}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	return f, API{Base: srv.URL}
}

// modelOf reads the model of a JSON or multipart request.
func modelOf(r *http.Request) string {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		return r.FormValue("model")
	}
	var b struct{ Model string }
	_ = json.NewDecoder(r.Body).Decode(&b)
	return b.Model
}

func (f *fakeAPI) requests(model string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.count[model]
}

func testCatalog(models ...catalog.Model) *catalog.Catalog {
	return &catalog.Catalog{Version: 1, Models: models}
}

func TestRestore(t *testing.T) {
	cat := testCatalog(
		catalog.Model{ID: "a", Modality: catalog.ModalityChat},
		catalog.Model{ID: "b", Modality: catalog.ModalityChat},
		catalog.Model{ID: "p", Modality: catalog.ModalityChat},
		catalog.Model{ID: "d", Modality: catalog.ModalityChat},
		catalog.Model{ID: "w", Modality: catalog.ModalityEmbed},
	)
	before := scheduler.Snapshot{Aliases: map[string]string{"chat": "a"}, Models: []scheduler.ModelStatus{
		{ID: "a", Mode: state.OnDemand, Phase: "ready"},
		{ID: "b", Mode: state.OnDemand, Phase: "idle"},
		{ID: "p", Mode: state.Pinned, Phase: "ready"},
		{ID: "d", Mode: state.Disabled, Phase: "idle"},
		{ID: "w", Mode: state.OnDemand, Phase: "ready"},
	}}
	now := func() *fakeAdmin {
		return newFakeAdmin(map[string]string{"chat": "b"},
			scheduler.ModelStatus{ID: "a", Mode: state.OnDemand, Phase: "idle"},
			scheduler.ModelStatus{ID: "b", Mode: state.OnDemand, Phase: "ready"},
			scheduler.ModelStatus{ID: "p", Mode: state.Disabled, Phase: "idle"},
			scheduler.ModelStatus{ID: "d", Mode: state.OnDemand, Phase: "idle"},
			scheduler.ModelStatus{ID: "w", Mode: state.OnDemand, Phase: "idle"},
		)
	}

	t.Run("puts everything back", func(t *testing.T) {
		fa := now()
		reqs, api := newFakeAPI(t, fa)
		if err := Restore(context.Background(), fa, api, cat, before); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"activate p pinned", "swap chat b a", "deactivate d"} {
			if !slices.Contains(fa.calls, want) {
				t.Errorf("calls %q lack %q", fa.calls, want)
			}
		}
		after, _ := fa.Status(context.Background())
		if !equalState(after, before) {
			t.Errorf("after restore: %+v, want the modes and aliases of %+v", after, before)
		}
		if reqs.requests("w") != 1 || reqs.requests("a") != 0 {
			t.Errorf("warm requests: w %d, a %d; want 1 for w (was ready) and none for a (the swap back loaded it)", reqs.requests("w"), reqs.requests("a"))
		}
		if reqs.requests("d") != 0 || reqs.requests("p") != 0 {
			t.Errorf("requests to d %d and p %d, want none (disabled, or loaded by its activation)", reqs.requests("d"), reqs.requests("p"))
		}
	})

	t.Run("joins every error and still runs the rest", func(t *testing.T) {
		fa := now()
		fa.fail["activate"] = -1
		reqs, api := newFakeAPI(t, fa)
		err := Restore(context.Background(), fa, api, cat, before)
		if err == nil || !strings.Contains(err.Error(), "activate p pinned failed") {
			t.Fatalf("err %v, want the failed activation", err)
		}
		if !slices.Contains(fa.calls, "swap chat b a") || !slices.Contains(fa.calls, "deactivate d") {
			t.Errorf("calls %q: the swap and the deactivation should still run", fa.calls)
		}
		if reqs.requests("w") != 1 {
			t.Errorf("w got %d warm requests, want 1", reqs.requests("w"))
		}
	})
}

func TestResolveModels(t *testing.T) {
	cat := testCatalog(catalog.Model{ID: "a", Modality: catalog.ModalityChat}, catalog.Model{ID: "e", Modality: catalog.ModalityEmbed})
	snap := scheduler.Snapshot{Aliases: map[string]string{"chat": "a", "embed": "e", "chat2": "a"}}
	if got, err := ResolveModels(cat, snap, nil); err != nil || !slices.Equal(got, []string{"a", "e"}) {
		t.Errorf("default: %v, %v; want the distinct alias targets [a e]", got, err)
	}
	if got, err := ResolveModels(cat, snap, []string{"embed", "a"}); err != nil || !slices.Equal(got, []string{"e", "a"}) {
		t.Errorf("aliases and ids: %v, %v; want [e a]", got, err)
	}
	if _, err := ResolveModels(cat, snap, []string{"nope"}); err == nil {
		t.Error("an unknown model: want an error")
	}
}

func TestRunNeedsPositiveRuns(t *testing.T) {
	fa := newFakeAdmin(nil)
	_, api := newFakeAPI(t, fa)
	if _, err := Run(context.Background(), Config{API: api, Admin: fa, Catalog: testCatalog(), Runs: 0}); err == nil {
		t.Error("Runs 0: want an error")
	}
}

func TestRunRestoresAfterFailure(t *testing.T) {
	cat := testCatalog(catalog.Model{ID: "a", Modality: catalog.ModalityChat}, catalog.Model{ID: "b", Modality: catalog.ModalityChat})
	fa := newFakeAdmin(map[string]string{"chat": "a"},
		scheduler.ModelStatus{ID: "a", Mode: state.Pinned, Phase: "ready"},
		scheduler.ModelStatus{ID: "b", Mode: state.OnDemand, Phase: "idle"},
	)
	fa.fail["swap"] = 2
	before, _ := fa.Status(context.Background())
	_, api := newFakeAPI(t, fa)
	_, err := Run(context.Background(), Config{API: api, Admin: fa, Catalog: cat, Runs: 1, ColdRuns: 1, Disruptive: true})
	if err == nil || !strings.Contains(err.Error(), "swap chat b a failed") {
		t.Fatalf("err %v, want the failed swap back", err)
	}
	after, _ := fa.Status(context.Background())
	if !equalState(after, before) {
		t.Errorf("after the failed run: %+v, want the modes and aliases of %+v (calls %q)", after, before, fa.calls)
	}
}

func TestRunSkips(t *testing.T) {
	cat := testCatalog(
		catalog.Model{ID: "a", Modality: catalog.ModalityChat},
		catalog.Model{ID: "e", Modality: catalog.ModalityEmbed},
		catalog.Model{ID: "r", Modality: catalog.ModalityRerank},
	)
	cat.LockedAliases = []string{"embed"}
	fa := newFakeAdmin(map[string]string{"chat": "a", "embed": "e", "rerank": "r"},
		scheduler.ModelStatus{ID: "a", Mode: state.OnDemand, Phase: "ready"},
		scheduler.ModelStatus{ID: "e", Mode: state.OnDemand, Phase: "ready"},
		scheduler.ModelStatus{ID: "r", Mode: state.OnDemand, Phase: "ready"},
	)
	_, api := newFakeAPI(t, fa)
	rep, err := Run(context.Background(), Config{API: api, Admin: fa, Catalog: cat, Runs: 1, ColdRuns: 1, Disruptive: true})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range rep.Skipped {
		got[s.Name+" "+s.Model] = s.Reason
	}
	want := map[string]string{
		"standby ":                    "no standby_mib",
		"swap embed":                  "locked alias",
		"swap chat":                   "no second model of its modality",
		"swap rerank":                 "no second model of its modality",
		"swap_failed_requests chat":   "no second model of its modality",
		"swap_failed_requests rerank": "no second model of its modality",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("skip %q = %q, want %q (skips %v)", k, got[k], v, got)
		}
	}
	if slices.ContainsFunc(fa.calls, func(c string) bool { return strings.HasPrefix(c, "swap") || strings.HasPrefix(c, "standby") }) {
		t.Errorf("calls %q: nothing to swap or put to sleep", fa.calls)
	}
}

func TestRunStandbyFailureSkipsOnlyThatModel(t *testing.T) {
	cat := testCatalog(
		catalog.Model{ID: "v1", Modality: catalog.ModalityChat, StandbyMiB: 100},
		catalog.Model{ID: "v2", Modality: catalog.ModalityChat, StandbyMiB: 100},
	)
	fa := newFakeAdmin(map[string]string{"chat": "v1"},
		scheduler.ModelStatus{ID: "v1", Mode: state.OnDemand, Phase: "ready"},
		scheduler.ModelStatus{ID: "v2", Mode: state.OnDemand, Phase: "ready"},
	)
	reqs, api := newFakeAPI(t, fa)
	// v1 answers until its standby measurement, then fails.
	var once sync.Once
	fa.onStandby = func(id string) {
		if id == "v1" {
			once.Do(func() { reqs.mu.Lock(); reqs.fail["v1"] = true; reqs.mu.Unlock() })
		}
	}
	rep, err := Run(context.Background(), Config{API: api, Admin: fa, Catalog: cat, Models: []string{"v1", "v2"}, Runs: 1, ColdRuns: 1, Disruptive: true})
	if err != nil {
		t.Fatal(err)
	}
	var v1Failed, v2Measured bool
	for _, s := range rep.Skipped {
		v1Failed = v1Failed || (s.Name == "wake_ttfb" && s.Model == "v1" && strings.HasPrefix(s.Reason, "failed:"))
	}
	for _, r := range rep.Results {
		v2Measured = v2Measured || (r.Name == "wake_ttfb" && r.Model == "v2")
	}
	if !v1Failed || !v2Measured {
		t.Errorf("v1's wake failed: %v, v2's wake measured: %v; want both (results %+v, skips %+v)", v1Failed, v2Measured, rep.Results, rep.Skipped)
	}
}

func TestRunWaitsForUnloads(t *testing.T) {
	cat := testCatalog(catalog.Model{ID: "a", Modality: catalog.ModalityChat}, catalog.Model{ID: "b", Modality: catalog.ModalityChat})
	fa := newFakeAdmin(map[string]string{"chat": "a"},
		scheduler.ModelStatus{ID: "a", Mode: state.OnDemand, Phase: "ready"},
		scheduler.ModelStatus{ID: "b", Mode: state.OnDemand, Phase: "ready"},
	)
	fa.slowUnload = true
	before, _ := fa.Status(context.Background())
	_, api := newFakeAPI(t, fa)
	rep, err := Run(context.Background(), Config{API: api, Admin: fa, Catalog: cat, Models: []string{"a", "b"}, Runs: 1, ColdRuns: 2, Disruptive: true})
	if err != nil {
		t.Fatalf("a deactivation that returns while the model unloads: %v", err)
	}
	for _, id := range []string{"a", "b"} {
		if !slices.ContainsFunc(rep.Results, func(r Result) bool { return r.Name == "cold_ttfb" && r.Model == id && r.Runs == 2 }) {
			t.Errorf("no cold_ttfb for %s with 2 runs: %+v", id, rep.Results)
		}
	}
	after, _ := fa.Status(context.Background())
	if !equalState(after, before) {
		t.Errorf("after the run: %+v, want %+v", after, before)
	}
}

func TestRunReportsAnEarlyEnd(t *testing.T) {
	cat := testCatalog(catalog.Model{ID: "a", Modality: catalog.ModalityChat})
	fa := newFakeAdmin(map[string]string{"chat": "a"}, scheduler.ModelStatus{ID: "a", Mode: state.OnDemand, Phase: "ready"})
	fa.fail["deactivate"] = 1
	_, api := newFakeAPI(t, fa)
	rep, err := Run(context.Background(), Config{API: api, Admin: fa, Catalog: cat, Runs: 1, ColdRuns: 1, Disruptive: true})
	if err == nil || !strings.Contains(rep.Error, "deactivate a failed") {
		t.Errorf("err %v, report error %q: want the run's error in the report", err, rep.Error)
	}
	if !strings.Contains(rep.Markdown(), "deactivate a failed") {
		t.Errorf("the Markdown does not say the run ended early:\n%s", rep.Markdown())
	}
}

func TestRunReportsLearnedVRAMAfterTheRun(t *testing.T) {
	cat := testCatalog(catalog.Model{ID: "a", Modality: catalog.ModalityChat})
	fa := newFakeAdmin(map[string]string{"chat": "a"}, scheduler.ModelStatus{ID: "a", Mode: state.OnDemand, Phase: "ready"})
	_, api := newFakeAPI(t, fa)
	cfg := Config{API: api, Admin: learnOnStatus{fa}, Catalog: cat, Runs: 1}
	rep, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Catalog.Models[0].LearnedMiB != 900 {
		t.Errorf("learned %d MiB, want the 900 the gateway learned during the run", rep.Catalog.Models[0].LearnedMiB)
	}
}

// learnOnStatus reports 900 MiB learned for every model from its second
// Status on, as a gateway that learned them during the run.
type learnOnStatus struct{ *fakeAdmin }

func (l learnOnStatus) Status(ctx context.Context) (scheduler.Snapshot, error) {
	s, err := l.fakeAdmin.Status(ctx)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.count["status"]++; l.count["status"] > 1 {
		for i := range s.Models {
			s.Models[i].LearnedMiB = 900
		}
	}
	return s, err
}
