package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Cl3mi/vramgate/internal/admin"
	"github.com/Cl3mi/vramgate/internal/gpu"
	"github.com/Cl3mi/vramgate/internal/scheduler"
	"github.com/Cl3mi/vramgate/internal/state"
)

type fakeController struct {
	mu    sync.Mutex
	calls []string
	fail  error // returned by Activate, Deactivate and Swap when set
}

func (f *fakeController) add(s string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
	return f.fail
}

func (f *fakeController) Status() scheduler.Snapshot {
	return scheduler.Snapshot{BudgetMiB: 5632, Aliases: map[string]string{"chat": "a"}, Models: []scheduler.ModelStatus{
		{ID: "a", Mode: state.Pinned, Phase: "ready", ReservedMiB: 1024, NeedMiB: 1024, LearnedMiB: 900},
		{ID: "b", Mode: state.OnDemand, Phase: "idle", NeedMiB: 2048},
		{ID: "c", Mode: state.OnDemand, Phase: "sleeping", ReservedMiB: 300, NeedMiB: 3000, StandbyMiB: 300},
	}}
}

func (f *fakeController) Activate(_ context.Context, id string, mode state.Mode) error {
	return f.add("activate " + id + " " + string(mode))
}
func (f *fakeController) Deactivate(_ context.Context, id string) error {
	return f.add("deactivate " + id)
}
func (f *fakeController) Swap(_ context.Context, alias, from, to string) error {
	return f.add("swap " + alias + " " + from + " " + to)
}
func (f *fakeController) Standby(_ context.Context, id string) error {
	return f.add("standby " + id)
}

func adminServer(t *testing.T) (*fakeController, string) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "admin.sock")
	ln, err := admin.Listen(context.Background(), sock)
	if err != nil {
		t.Fatal(err)
	}
	fc := &fakeController{}
	srv := admin.NewServer(fc, nil, discard)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return fc, sock
}

func TestAdminCommands(t *testing.T) {
	fc, sock := adminServer(t)
	runOK := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := run(context.Background(), func() {}, args, &out, discard); err != nil {
			t.Fatalf("run(%v): %v", args, err)
		}
		return out.String()
	}
	out := runOK("models", "status", "--admin-socket", sock)
	for _, want := range []string{"MODEL", "STANDBY", "pinned", "ready", "sleeping", "VRAM reserved 1324 of 5632 MiB", "alias chat -> a"} {
		if !strings.Contains(out, want) {
			t.Errorf("status output lacks %q:\n%s", want, out)
		}
	}
	runOK("models", "activate", "--admin-socket", sock, "a")
	runOK("models", "activate", "--admin-socket", sock, "--on-demand", "b")
	runOK("models", "swap", "--admin-socket", sock, "chat", "a", "b")
	if out := runOK("models", "standby", "--admin-socket", sock, "b", "c"); out != "b: sleeping\nc: sleeping\n" {
		t.Errorf("standby output = %q", out)
	}
	runOK("models", "deactivate", "--admin-socket", sock, "--all")
	want := "activate a pinned|activate b on-demand|swap chat a b|standby b|standby c|deactivate a|deactivate b|deactivate c"
	if got := strings.Join(fc.calls, "|"); got != want {
		t.Fatalf("calls = %s, want %s", got, want)
	}
}

func TestAdminCommandFailures(t *testing.T) {
	fc, sock := adminServer(t)
	fc.fail = scheduler.ErrDisabled
	var out bytes.Buffer
	err := run(context.Background(), func() {}, []string{"models", "activate", "--admin-socket", sock, "a", "b"}, &out, discard)
	if err == nil || errors.Is(err, errUsage) {
		t.Fatalf("activate error = %v, want a non-usage error (exit 1)", err)
	}
	msg := err.Error()
	for _, want := range []string{"activate a:", "activate b:"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error lacks %q (every model must be attempted and named):\n%s", want, msg)
		}
	}
	if len(fc.calls) != 2 {
		t.Errorf("calls = %v, want both models attempted", fc.calls)
	}

	missing := filepath.Join(t.TempDir(), "nope.sock")
	err = run(context.Background(), func() {}, []string{"models", "status", "--admin-socket", missing}, &out, discard)
	if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), missing) {
		t.Fatalf("status without server: %v, want a non-usage error naming the socket", err)
	}
}

func TestFlagValidation(t *testing.T) {
	cat := filepath.Join(t.TempDir(), "catalog.yaml")
	cases := []struct {
		args []string
		flag string
	}{
		{[]string{"serve", "--catalog", cat, "--drain-timeout", "0s"}, "--drain-timeout"},
		{[]string{"serve", "--catalog", cat, "--reconcile-interval", "-1s"}, "--reconcile-interval"},
		{[]string{"serve", "--catalog", cat, "--vram-margin-mib", "-1"}, "--vram-margin-mib"},
		{[]string{"serve", "--catalog", cat, "--gpu-index", "-1"}, "--gpu-index"},
		{[]string{"serve", "--catalog", cat, "--max-upload-mib", "0"}, "--max-upload-mib"},
		{[]string{"serve", "--catalog", cat, "--max-document-mib", "0"}, "--max-document-mib"},
		{[]string{"serve", "--catalog", cat, "--max-document-pages", "-1"}, "--max-document-pages"},
		{[]string{"models", "activate", "--timeout", "0s", "a"}, "--timeout"},
		{[]string{"models", "deactivate", "--timeout", "-1s", "--all"}, "--timeout"},
		{[]string{"models", "swap", "--timeout", "0s", "c", "a", "b"}, "--timeout"},
		{[]string{"models", "standby", "--timeout", "0s", "a"}, "--timeout"},
	}
	for _, c := range cases {
		err := run(context.Background(), func() {}, c.args, &bytes.Buffer{}, discard)
		if !errors.Is(err, errUsage) || !strings.Contains(err.Error(), c.flag) {
			t.Errorf("run(%v) = %v, want a usage error naming %s", c.args, err, c.flag)
		}
	}
}

func TestServeBudget(t *testing.T) {
	f := serveFlags{gpu: "none", budgetMiB: 4096}
	if b, g, err := f.budget(context.Background()); err != nil || b != 4096 || g != nil {
		t.Fatalf("budget = %d, %v, %v", b, g, err)
	}
	f.budgetMiB = 0
	if _, _, err := f.budget(context.Background()); !errors.Is(err, errUsage) {
		t.Fatalf("--gpu none without budget: %v", err)
	}
	f.gpu = "nvml"
	if _, _, err := f.budget(context.Background()); !errors.Is(err, errUsage) {
		t.Fatalf("unknown --gpu: %v", err)
	}

	fake := gpu.NewFake(6144)
	orig := newGPU
	newGPU = func(int) gpu.GPU { return fake }
	t.Cleanup(func() { newGPU = orig })
	f = serveFlags{gpu: "nvidia-smi", marginMiB: 512}
	if b, g, err := f.budget(context.Background()); err != nil || b != 5632 || g != gpu.GPU(fake) {
		t.Fatalf("derived budget = %d, %v, %v; want 5632 (total - margin)", b, g, err)
	}
	f.budgetMiB = 4000
	if b, _, err := f.budget(context.Background()); err != nil || b != 4000 {
		t.Fatalf("explicit budget = %d, %v", b, err)
	}
	f.budgetMiB = 6145
	if _, _, err := f.budget(context.Background()); err == nil || errors.Is(err, errUsage) {
		t.Fatalf("budget above total: %v, want an error", err)
	}
	f.budgetMiB, f.marginMiB = 0, 6144
	if _, _, err := f.budget(context.Background()); err == nil {
		t.Fatal("margin consuming the whole GPU must fail")
	}
}
