package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Cl3mi/vramgate/internal/scheduler"
	"github.com/Cl3mi/vramgate/internal/state"
)

type fakeController struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (f *fakeController) record(s string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
	return f.err
}

func (f *fakeController) Status() scheduler.Snapshot {
	return scheduler.Snapshot{BudgetMiB: 5000, Aliases: map[string]string{"chat": "a"},
		Models: []scheduler.ModelStatus{{ID: "a", Mode: state.Pinned, Phase: "ready", ReservedMiB: 1000}}}
}

func (f *fakeController) Activate(_ context.Context, id string, mode state.Mode) error {
	return f.record("activate " + id + " " + string(mode))
}

func (f *fakeController) Deactivate(_ context.Context, id string) error {
	return f.record("deactivate " + id)
}

func (f *fakeController) Swap(_ context.Context, alias, from, to string) error {
	return f.record(fmt.Sprintf("swap %s %s %s", alias, from, to))
}

// syncBuffer is a log sink the server goroutine and the test both touch.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func serve(t *testing.T, c Controller) (*Client, *syncBuffer, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "run", "admin.sock")
	ln, err := Listen(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	srv := NewServer(c, slog.New(slog.NewJSONHandler(logs, nil)))
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return NewClient(path), logs, path
}

func TestAdminRoundTripAndAudit(t *testing.T) {
	fc := &fakeController{}
	cl, logs, path := serve(t, fc)
	ctx := context.Background()

	st, err := cl.Status(ctx)
	if err != nil || st.BudgetMiB != 5000 || st.Models[0].ID != "a" || st.Aliases["chat"] != "a" {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	if err := cl.Activate(ctx, "a", state.Pinned); err != nil {
		t.Fatal(err)
	}
	if err := cl.Deactivate(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if err := cl.Swap(ctx, "chat", "a", "b"); err != nil {
		t.Fatal(err)
	}
	want := []string{"activate a pinned", "deactivate b", "swap chat a b"}
	if strings.Join(fc.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls = %v", fc.calls)
	}

	var events []map[string]any
	for line := range strings.Lines(logs.String()) {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		events = append(events, ev)
	}
	if len(events) != 3 {
		t.Fatalf("audit events = %v", events)
	}
	for _, ev := range events {
		if ev["actor_uid"] != float64(os.Getuid()) {
			t.Errorf("actor_uid = %v, want %d", ev["actor_uid"], os.Getuid())
		}
	}

	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o660 {
		t.Fatalf("socket mode = %v, %v", fi.Mode(), err)
	}
}

func TestAdminErrors(t *testing.T) {
	fc := &fakeController{err: fmt.Errorf("%w: zzz", scheduler.ErrUnknown)}
	cl, _, _ := serve(t, fc)
	err := cl.Deactivate(context.Background(), "zzz")
	if err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Fatalf("err = %v", err)
	}
	if err := cl.Activate(context.Background(), "a", state.Disabled); err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("bad mode: %v", err)
	}
	fc.err = errors.New("does not fit")
	if err := cl.Swap(context.Background(), "chat", "a", "b"); err == nil || err.Error() != "does not fit" {
		t.Fatalf("swap err = %v", err)
	}
}

func TestListenReplacesStaleSocketOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "admin.sock")
	stale, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = stale.Close() // leaves the socket file behind, like a crashed run
	ln, err := Listen(context.Background(), path)
	if err != nil {
		t.Fatalf("second Listen: %v", err)
	}
	_ = ln.Close()

	file := filepath.Join(dir, "not-a-socket")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(context.Background(), file); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("err = %v", err)
	}
}

func TestClientReportsMissingServer(t *testing.T) {
	cl := NewClient(filepath.Join(t.TempDir(), "none.sock"))
	if _, err := cl.Status(context.Background()); err == nil || !strings.Contains(err.Error(), "vramgate serve") {
		t.Fatalf("err = %v", err)
	}
}
