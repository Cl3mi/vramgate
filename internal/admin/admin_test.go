package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Cl3mi/vramgate/internal/health"
	"github.com/Cl3mi/vramgate/internal/proxy"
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

func (f *fakeController) Standby(_ context.Context, id string) error {
	return f.record("standby " + id)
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
	srv := NewServer(c, nil, slog.New(slog.NewJSONHandler(logs, nil)))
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
	if err := cl.Standby(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	want := []string{"activate a pinned", "deactivate b", "swap chat a b", "standby a"}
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
	if len(events) != 4 || events[3]["action"] != "standby" || events[3]["target"] != "a" {
		t.Fatalf("audit events = %v", events)
	}
	wantUID := float64(os.Getuid())
	if runtime.GOOS != "linux" {
		wantUID = -1 // no SO_PEERCRED
	}
	for _, ev := range events {
		if ev["actor_uid"] != wantUID {
			t.Errorf("actor_uid = %v, want %v", ev["actor_uid"], wantUID)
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

// TestClientNamesTheSocketGroup: a caller outside the socket's group is told
// which group to join. The socket takes the server's group (vramgate in the
// Compose stack); there is no group of its own.
func TestClientNamesTheSocketGroup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root is never denied")
	}
	path := filepath.Join(t.TempDir(), "admin.sock")
	ln, err := Listen(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	group, err := user.LookupGroupId(strconv.Itoa(os.Getegid()))
	if err != nil {
		t.Skipf("no name for gid %d: %v", os.Getegid(), err)
	}
	_, err = NewClient(path).Status(context.Background())
	want := fmt.Sprintf("permission denied on admin socket %s: add your user to its group %s", path, group.Name)
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestListenRefusesLiveSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin.sock")
	live, err := Listen(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if _, err := Listen(context.Background(), path); err == nil || !strings.Contains(err.Error(), "another vramgate is running") {
		t.Fatalf("err = %v", err)
	}
	// the first instance's socket must still be there and usable
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("live socket was removed: %v", err)
	}
	_ = conn.Close()
}

func TestAdminStatusCodes(t *testing.T) {
	fc := &fakeController{}
	cl, _, _ := serve(t, fc)
	cases := []struct {
		err  error
		want int
	}{
		{fmt.Errorf("%w: zzz", scheduler.ErrUnknown), http.StatusNotFound},
		{scheduler.ErrBusy, http.StatusConflict},
		{fmt.Errorf("%w: a", scheduler.ErrNotLoaded), http.StatusConflict},
		{errors.New("does not fit"), http.StatusConflict},
		{fmt.Errorf("%w: a", scheduler.ErrFailed), http.StatusBadGateway},
		{fmt.Errorf("%w: a", scheduler.ErrSleepFailed), http.StatusBadGateway},
		{fmt.Errorf("%w: chat", scheduler.ErrSwapFailed), http.StatusBadGateway},
		{proxy.ErrUnavailable, http.StatusServiceUnavailable},
		{scheduler.ErrQueueFull, http.StatusServiceUnavailable},
		{context.DeadlineExceeded, http.StatusGatewayTimeout},
	}
	for _, tc := range cases {
		fc.err = tc.err
		err := cl.Deactivate(context.Background(), "a")
		var ae *APIError
		if !errors.As(err, &ae) || ae.Status != tc.want {
			t.Errorf("%v: err = %v, want status %d", tc.err, err, tc.want)
		}
	}
}

func TestAdminBadBodyIsAudited(t *testing.T) {
	fc := &fakeController{}
	cl, logs, _ := serve(t, fc)
	err := cl.do(context.Background(), http.MethodPost, "/v1/models/a/activate", map[string]string{"mode": "bogus"}, nil)
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusBadRequest || !strings.Contains(ae.Message, "body must be") {
		t.Fatalf("err = %v", err)
	}
	err = cl.do(context.Background(), http.MethodPost, "/v1/aliases/chat/swap", map[string]string{"from": "a"}, nil)
	if !errors.As(err, &ae) || ae.Status != http.StatusBadRequest {
		t.Fatalf("swap err = %v", err)
	}
	if len(fc.calls) != 0 {
		t.Fatalf("controller called: %v", fc.calls)
	}
	if n := strings.Count(logs.String(), `"result":"error"`); n != 2 {
		t.Fatalf("audit error events = %d, logs: %s", n, logs.String())
	}
}

func TestAdminCancelledCallAuditedAsPending(t *testing.T) {
	fc := &fakeController{err: context.DeadlineExceeded}
	cl, logs, _ := serve(t, fc)
	_ = cl.Swap(context.Background(), "chat", "a", "b")
	if !strings.Contains(logs.String(), `"result":"pending"`) || strings.Contains(logs.String(), `"result":"error"`) {
		t.Fatalf("logs: %s", logs.String())
	}
}

type fakeHealth health.Report

func (f fakeHealth) Health() health.Report { return health.Report(f) }

func TestHealth(t *testing.T) {
	ctx := context.Background()
	cl, _, _ := serve(t, &fakeController{})
	if r, err := cl.Health(ctx); err != nil || r.Status != health.OK {
		t.Fatalf("no health source: %+v, %v; want ok", r, err)
	}

	path := filepath.Join(t.TempDir(), "admin.sock")
	ln, err := Listen(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	want := health.Report{Status: health.Degraded, Reasons: []string{"mTLS is permissive"}, MTLS: "permissive"}
	srv := NewServer(&fakeController{}, fakeHealth(want), slog.New(slog.DiscardHandler))
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	r, err := NewClient(path).Health(ctx)
	if err != nil || r.Status != want.Status || r.MTLS != want.MTLS || len(r.Reasons) != 1 {
		t.Fatalf("Health = %+v, %v; want %+v", r, err, want)
	}
}
