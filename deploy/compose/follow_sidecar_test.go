package compose_test

import (
	"bytes"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// followSidecar starts follow-sidecar.sh with /bin/sh, checking every 0.1 s
// whether something listens on port, with the probe on PATH ("nc", or
// "python3": a PATH without nc), and returns the command and its stderr.
func followSidecar(t *testing.T, probe string, port int, args ...string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	tool, err := exec.LookPath(probe)
	if err != nil {
		t.Skipf("%s not installed", probe)
	}
	// Only the probe, sleep and the commands of the tests: the script must
	// fall back to Python when there is no nc.
	bin := t.TempDir()
	for name, target := range map[string]string{probe: tool, "sleep": "", "sh": ""} {
		if target == "" {
			if target, err = exec.LookPath(name); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(target, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("/bin/sh", append([]string{"follow-sidecar.sh"}, args...)...)
	cmd.Env = []string{
		"PATH=" + bin, "FOLLOW_SIDECAR_PORT=" + strconv.Itoa(port),
		"FOLLOW_SIDECAR_INTERVAL=0.1", "FOLLOW_SIDECAR_MISSES=3",
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, &stderr
}

// listen returns the port of a TCP listener on 127.0.0.1 that lives as long
// as the test (it accepts nothing: the kernel completes the handshakes).
func listen(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l.Addr().(*net.TCPAddr).Port
}

// freePort returns a port on 127.0.0.1 where nothing listens any more.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// exitStatus waits for cmd (at most 10 s) and returns its exit status.
func exitStatus(t *testing.T, cmd *exec.Cmd) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("follow-sidecar.sh did not exit within 10 s")
		return -1
	}
}

func TestFollowSidecar(t *testing.T) {
	for _, probe := range []string{"nc", "python3"} {
		t.Run(probe+"/exit status of the command", func(t *testing.T) {
			cmd, stderr := followSidecar(t, probe, listen(t), "sh", "-c", "sleep 0.5; exit 7")
			if got := exitStatus(t, cmd); got != 7 {
				t.Errorf("exit status %d, want 7; stderr: %s", got, stderr)
			}
			if stderr.Len() > 0 {
				t.Errorf("stderr: %s", stderr)
			}
		})
		t.Run(probe+"/stops the command once nothing listens", func(t *testing.T) {
			start := time.Now()
			cmd, stderr := followSidecar(t, probe, freePort(t), "sleep", "30")
			// sleep killed by TERM: 128 + 15.
			if got := exitStatus(t, cmd); got != 143 {
				t.Errorf("exit status %d, want 143; stderr: %s", got, stderr)
			}
			if !strings.Contains(stderr.String(), "nothing has listened on 127.0.0.1:") ||
				!strings.Contains(stderr.String(), "for 3 checks") || !strings.Contains(stderr.String(), "Stopping sleep 30 for") {
				t.Errorf("stderr: %s", stderr)
			}
			if d := time.Since(start); d < 300*time.Millisecond {
				t.Errorf("stopped after %v, before three checks", d)
			}
		})
	}
	t.Run("TERM is passed on", func(t *testing.T) {
		cmd, stderr := followSidecar(t, "python3", listen(t), "sh", "-c", `trap "exit 42" TERM; while :; do sleep 0.05; done`)
		time.Sleep(300 * time.Millisecond)
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if got := exitStatus(t, cmd); got != 42 {
			t.Errorf("exit status %d, want the command's 42; stderr: %s", got, stderr)
		}
	})
	t.Run("no command", func(t *testing.T) {
		cmd, stderr := followSidecar(t, "python3", listen(t))
		if got := exitStatus(t, cmd); got != 64 || !strings.Contains(stderr.String(), "usage:") {
			t.Errorf("exit status %d, stderr %q; want 64 and the usage", got, stderr)
		}
	})
}
