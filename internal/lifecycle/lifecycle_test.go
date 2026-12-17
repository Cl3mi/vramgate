package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/adapter"
	"github.com/Cl3mi/vramgate/internal/backend"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/proxy"
	"github.com/Cl3mi/vramgate/internal/store"
)

type fakeBackend struct {
	mu       sync.Mutex
	started  []backend.Spec
	removed  []string
	pulled   []string
	events   []string // "pull", "start" in call order
	stale    []string // IDs of stale containers removed before Start
	staleIDs []backend.Instance
	block    chan struct{}
	entered  chan struct{} // closed on entering Start
	startErr error
	listed   []map[string]string
	leftover []backend.Instance
	next     int
}

func (b *fakeBackend) Pull(_ context.Context, image string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pulled = append(b.pulled, image)
	b.events = append(b.events, "pull")
	return nil
}

func (b *fakeBackend) Start(ctx context.Context, spec backend.Spec) (backend.Instance, error) {
	if b.entered != nil {
		close(b.entered)
	}
	if b.block != nil {
		select {
		case <-b.block:
		case <-ctx.Done():
			return backend.Instance{}, ctx.Err()
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, "start")
	if b.startErr != nil {
		return backend.Instance{}, b.startErr
	}
	b.next++
	b.started = append(b.started, spec)
	return backend.Instance{ID: fmt.Sprintf("c%d", b.next), Name: spec.Name, Labels: spec.Labels, Running: true, Endpoint: "http://" + spec.Name}, nil
}

func (b *fakeBackend) Remove(_ context.Context, id string, _ time.Duration) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if strings.HasPrefix(id, "stale-") {
		b.stale = append(b.stale, id)
		return nil
	}
	b.removed = append(b.removed, id)
	return nil
}

func (b *fakeBackend) List(_ context.Context, labels map[string]string) ([]backend.Instance, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if labels[LabelModel] != "" {
		b.listed = append(b.listed, labels)
		return b.staleIDs, nil
	}
	return b.leftover, nil
}

func (b *fakeBackend) Inspect(_ context.Context, id string) (backend.Instance, error) {
	return backend.Instance{ID: id, Running: true}, nil
}

func (b *fakeBackend) Logs(context.Context, string, int) (string, error) {
	return "runtime log line", nil
}

type fakeAdapter struct{ notReady atomic.Bool }

func (a *fakeAdapter) ContainerSpec(m catalog.Model, dir string) (backend.Spec, error) {
	return backend.Spec{Image: m.Image, Mounts: []backend.Mount{{Source: dir, Target: "/models", ReadOnly: true}}, Port: 8080}, nil
}

func (a *fakeAdapter) Ready(context.Context, *http.Client, string) bool {
	return !a.notReady.Load()
}

func newManager(t *testing.T, pulled ...string) (*Manager, *fakeBackend, *fakeAdapter) {
	t.Helper()
	cat := &catalog.Catalog{Version: 1}
	st := store.New(t.TempDir())
	for _, id := range []string{"a", "b", "unpulled"} {
		m := catalog.Model{
			ID: id, Runtime: "fake", Image: "img@sha256:x",
			Source:      catalog.Source{Repo: "org/" + id, Revision: strings.Repeat("a", 40)},
			LoadTimeout: 200 * time.Millisecond, RequestTimeout: time.Minute,
		}
		cat.Models = append(cat.Models, m)
	}
	for _, id := range pulled {
		m, _ := cat.Get(id)
		if err := os.MkdirAll(st.Dir(m), 0o755); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(store.Manifest{ModelID: m.ID, Repo: m.Source.Repo, Revision: m.Source.Revision})
		if err := os.WriteFile(filepath.Join(st.Dir(m), "manifest.json"), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	be, ad := &fakeBackend{}, &fakeAdapter{}
	mgr := New(cat, st, be, adapter.Registry{"fake": ad}, slog.New(slog.DiscardHandler))
	mgr.poll = 5 * time.Millisecond
	return mgr, be, ad
}

func TestEnsureRejectsUnknownAndUnpulledModels(t *testing.T) {
	mgr, be, _ := newManager(t, "a")
	if _, err := mgr.Ensure(context.Background(), "nope"); !errors.Is(err, proxy.ErrUnknownModel) {
		t.Errorf("unknown model: err = %v", err)
	}
	if _, err := mgr.Ensure(context.Background(), "unpulled"); !errors.Is(err, proxy.ErrModelNotPulled) {
		t.Errorf("unpulled model: err = %v", err)
	}
	if len(be.started) != 0 {
		t.Errorf("started %d runtimes", len(be.started))
	}
}

func TestEnsureLoadsOnceForConcurrentRequests(t *testing.T) {
	mgr, be, _ := newManager(t, "a")
	var wg sync.WaitGroup
	targets := make([]proxy.Target, 10)
	for i := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tgt, err := mgr.Ensure(context.Background(), "a")
			if err != nil {
				t.Errorf("Ensure: %v", err)
			}
			targets[i] = tgt
		}()
	}
	wg.Wait()
	if len(be.started) != 1 {
		t.Fatalf("started %d runtimes, want 1", len(be.started))
	}
	spec := be.started[0]
	wantLabels := map[string]string{LabelManaged: "true", LabelModel: "a", LabelRevision: strings.Repeat("a", 40)}
	if spec.Name != "vramgate-a" || !reflect.DeepEqual(spec.Labels, wantLabels) {
		t.Errorf("spec name %q labels %v", spec.Name, spec.Labels)
	}
	for _, tgt := range targets {
		if tgt != (proxy.Target{Endpoint: "http://vramgate-a", Timeout: time.Minute}) {
			t.Fatalf("target = %+v", tgt)
		}
	}
}

func TestEnsureReplacesRunningModel(t *testing.T) {
	mgr, be, _ := newManager(t, "a", "b")
	for _, id := range []string{"a", "b", "b"} {
		if _, err := mgr.Ensure(context.Background(), id); err != nil {
			t.Fatalf("Ensure(%s): %v", id, err)
		}
	}
	if len(be.started) != 2 || !reflect.DeepEqual(be.removed, []string{"c1"}) {
		t.Fatalf("started %d, removed %v; want 2 started and c1 removed", len(be.started), be.removed)
	}
}

func TestEnsureRemovesRuntimeThatNeverBecomesReady(t *testing.T) {
	mgr, be, ad := newManager(t, "a")
	ad.notReady.Store(true)
	if _, err := mgr.Ensure(context.Background(), "a"); !errors.Is(err, proxy.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if !reflect.DeepEqual(be.removed, []string{"c1"}) {
		t.Fatalf("removed = %v, want [c1]", be.removed)
	}
	ad.notReady.Store(false)
	if _, err := mgr.Ensure(context.Background(), "a"); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

func TestEnsureLoadSurvivesCancelledRequest(t *testing.T) {
	mgr, be, _ := newManager(t, "a")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := mgr.Ensure(ctx, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Ensure with cancelled context: err = %v, want context.Canceled", err)
	}
	if len(be.started) != 1 || len(be.removed) != 0 {
		t.Fatalf("started %d removed %v", len(be.started), be.removed)
	}
	// The next request finds the model loaded.
	if _, err := mgr.Ensure(context.Background(), "a"); err != nil || len(be.started) != 1 {
		t.Fatalf("second Ensure: err %v, started %d", err, len(be.started))
	}
}

func TestEnsureWaiterCancelledWhileLoading(t *testing.T) {
	mgr, be, _ := newManager(t, "a")
	be.block = make(chan struct{})
	be.entered = make(chan struct{})
	first := make(chan error, 1)
	go func() { _, err := mgr.Ensure(context.Background(), "a"); first <- err }()
	<-be.entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := mgr.Ensure(ctx, "a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter err = %v, want DeadlineExceeded", err)
	}
	close(be.block)
	if err := <-first; err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	if len(be.started) != 1 {
		t.Fatalf("started %d runtimes, want 1", len(be.started))
	}
}

func TestEnsureRemovesOwnStaleContainerBeforeStart(t *testing.T) {
	mgr, be, _ := newManager(t, "a")
	be.staleIDs = []backend.Instance{{ID: "stale-1", Name: "vramgate-a"}}
	if _, err := mgr.Ensure(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(be.stale, []string{"stale-1"}) {
		t.Fatalf("stale removals = %v", be.stale)
	}
	want := map[string]string{LabelManaged: "true", LabelModel: "a"}
	if len(be.listed) != 1 || !reflect.DeepEqual(be.listed[0], want) {
		t.Fatalf("stale lookup labels = %v, want %v", be.listed, want)
	}
}

func TestEnsurePullsImageBeforeStart(t *testing.T) {
	mgr, be, _ := newManager(t, "a")
	if _, err := mgr.Ensure(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(be.events, []string{"pull", "start"}) || !reflect.DeepEqual(be.pulled, []string{"img@sha256:x"}) {
		t.Fatalf("events %v pulled %v", be.events, be.pulled)
	}
}

func TestEnsureStartErrorIsClientSafe(t *testing.T) {
	mgr, be, _ := newManager(t, "a")
	be.startErr = errors.New("docker: /var/lib/docker/secret: boom")
	_, err := mgr.Ensure(context.Background(), "a")
	if !errors.Is(err, proxy.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if strings.Contains(err.Error(), "docker") || strings.Contains(err.Error(), "/var") {
		t.Fatalf("error leaks detail: %v", err)
	}
}

func TestEnsureAfterCloseIsUnavailable(t *testing.T) {
	mgr, be, _ := newManager(t, "a")
	if err := mgr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Ensure(context.Background(), "a"); !errors.Is(err, proxy.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if len(be.started) != 0 {
		t.Fatalf("started %d runtimes after Close", len(be.started))
	}
}

func TestCleanupAndClose(t *testing.T) {
	mgr, be, _ := newManager(t, "a")
	be.leftover = []backend.Instance{{ID: "old", Name: "vramgate-a"}}
	if err := mgr.Cleanup(context.Background()); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := mgr.Ensure(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !reflect.DeepEqual(be.removed, []string{"old", "c1"}) {
		t.Fatalf("removed = %v, want [old c1]", be.removed)
	}
}

func TestCloseWithCancelledContextStillRemoves(t *testing.T) {
	mgr, be, _ := newManager(t, "a")
	if _, err := mgr.Ensure(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := mgr.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !reflect.DeepEqual(be.removed, []string{"c1"}) {
		t.Fatalf("removed = %v, want [c1]", be.removed)
	}
}
