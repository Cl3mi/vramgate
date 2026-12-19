package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/admin"
	"github.com/Cl3mi/vramgate/internal/health"
)

type staticHealth health.Report

func (s staticHealth) Health() health.Report { return health.Report(s) }

func TestHealthCommandExitCodes(t *testing.T) {
	for _, tc := range []struct {
		report health.Report
		code   int
		want   []string
	}{
		{health.Report{Status: health.OK, MTLS: "required", Certificates: []health.Cert{{Name: "vramgate", NotAfter: time.Now().Add(time.Hour)}}},
			0, []string{"status: ok", "mtls: required", "vramgate"}},
		{health.Report{Status: health.Degraded, Reasons: []string{"mTLS is permissive"}}, 1, []string{"status: degraded", "mTLS is permissive"}},
		{health.Report{Status: health.Failing, Reasons: []string{"certificate caddy expired"}}, 2, []string{"status: failing", "caddy expired"}},
	} {
		t.Run(string(tc.report.Status), func(t *testing.T) {
			sock := filepath.Join(t.TempDir(), "admin.sock")
			ln, err := admin.Listen(context.Background(), sock)
			if err != nil {
				t.Fatal(err)
			}
			srv := admin.NewServer(&fakeController{}, staticHealth(tc.report), discard)
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(func() { _ = srv.Close() })
			var out bytes.Buffer
			err = run(context.Background(), func() {}, []string{"health", "--admin-socket", sock}, &out, discard)
			if got := exitCode(err); got != tc.code {
				t.Fatalf("exit code %d (%v), want %d", got, err, tc.code)
			}
			for _, w := range tc.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, out.String())
				}
			}
		})
	}
	err := run(context.Background(), func() {}, []string{"health", "--admin-socket", filepath.Join(t.TempDir(), "none.sock")}, &bytes.Buffer{}, discard)
	if exitCode(err) != 2 {
		t.Fatalf("unreachable server: exit code %d (%v), want 2 (failing)", exitCode(err), err)
	}
	if err := run(context.Background(), func() {}, []string{"health", "extra"}, &bytes.Buffer{}, discard); !errors.Is(err, errUsage) {
		t.Fatalf("stray argument: %v", err)
	}
}

func TestExitCode(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, 0}, {errors.New("x"), 1}, {errUsage, 2}, {errReported, 2},
		{&exitError{code: 2}, 2}, {&exitError{code: 1, err: errors.New("x")}, 1},
	} {
		if got := exitCode(tc.err); got != tc.want {
			t.Errorf("exitCode(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
}
