package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/doctor"
)

func TestDoctorCommand(t *testing.T) {
	var got *doctor.Env
	stub := func(status doctor.Status) []doctor.Check {
		return []doctor.Check{{Name: "stub", Run: func(_ context.Context, env *doctor.Env) doctor.Result {
			got = env
			return doctor.Result{Status: status, Message: "stubbed", Fix: "nothing"}
		}}}
	}
	defer func(c []doctor.Check) { doctorChecks = c }(doctorChecks)
	for _, tc := range []struct {
		status doctor.Status
		code   int
	}{{doctor.OK, 0}, {doctor.Skip, 0}, {doctor.Warn, 1}, {doctor.Fail, 2}} {
		doctorChecks = stub(tc.status)
		var out bytes.Buffer
		err := run(context.Background(), func() {}, []string{"doctor", "--catalog", "c.yaml", "--store", "/s", "--pki-dir", "/p",
			"--mtls-certs-dir", "/c", "--admin-socket", "/a.sock", "--docker-host", "tcp://127.0.0.1:1", "--online"}, &out, discard)
		if exitCode(err) != tc.code {
			t.Errorf("%s: exit %d (%v), want %d", tc.status, exitCode(err), err, tc.code)
		}
		if f := strings.Fields(out.String()); len(f) < 2 || f[0] != string(tc.status) || f[1] != "stub" {
			t.Errorf("%s: output %q", tc.status, out.String())
		}
	}
	if got.CatalogPath != "c.yaml" || got.StoreDir != "/s" || got.PKIDir != "/p" || got.CertsDir != "/c" || got.AdminSocket != "/a.sock" ||
		got.DockerHost != "tcp://127.0.0.1:1" || !got.Online || got.TimeURL != "https://huggingface.co" ||
		got.StatePath != "/var/lib/vramgate/state.json" || got.VRAMMarginMiB != 512 {
		t.Errorf("env from the flags: %+v", got)
	}
	if got.Now == nil || got.Command == nil || got.FreeBytes == nil || got.HTTPDate == nil || got.Health == nil ||
		got.ValidateCatalog == nil || got.Docker == nil || len(got.CDIDirs) == 0 || got.GPU == nil {
		t.Errorf("env lacks a host function: %+v", got)
	}

	doctorChecks = stub(doctor.OK)
	if err := run(context.Background(), func() {}, []string{"doctor", "--docker-host", "ssh://x"}, &bytes.Buffer{}, discard); err != nil {
		t.Fatalf("a bad --docker-host is the docker check's finding, not an error: %v", err)
	}
	if got.Docker != nil || got.DockerErr == nil {
		t.Errorf("bad --docker-host: Docker %v, error %v", got.Docker, got.DockerErr)
	}
	if err := run(context.Background(), func() {}, []string{"doctor", "extra"}, &bytes.Buffer{}, discard); !errors.Is(err, errUsage) {
		t.Fatalf("stray argument: %v", err)
	}
	// doctor names the store as the operator did, like every other path: it
	// mounts nothing, so it needs no absolute path.
	if err := run(context.Background(), func() {}, []string{"doctor", "--store", "./.data//models"}, &bytes.Buffer{}, discard); err != nil {
		t.Fatal(err)
	}
	if got.StoreDir != ".data/models" {
		t.Errorf("StoreDir %q, want .data/models", got.StoreDir)
	}
}

// TestHTTPDate: a response from a cache (huggingface.co is behind a CDN)
// carries the Date of the cached original; its Age says how old that is.
func TestHTTPDate(t *testing.T) {
	date := time.Date(2026, 12, 28, 17, 47, 44, 0, time.UTC)
	for _, tc := range []struct {
		age  string
		want time.Time
	}{{"", date}, {"25", date.Add(25 * time.Second)}, {"junk", date}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead {
				t.Errorf("method %s", r.Method)
			}
			w.Header().Set("Date", date.Format(http.TimeFormat))
			if tc.age != "" {
				w.Header().Set("Age", tc.age)
			}
		}))
		got, err := httpDate(context.Background(), srv.URL)
		srv.Close()
		if err != nil || !got.Equal(tc.want) {
			t.Errorf("Age %q: %v, %v; want %v", tc.age, got, err, tc.want)
		}
	}
}

// TestDoctorUsageNamesTheExitStatus: 2 is a failed check, and also what
// every command exits with for a usage error.
func TestDoctorUsageNamesTheExitStatus(t *testing.T) {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	var b bytes.Buffer
	fs.SetOutput(&b)
	fs.Bool("online", false, "compare the clock")
	doctorUsage(fs)
	text := strings.Join(strings.Fields(b.String()), " ")
	for _, want := range []string{"Usage: vramgate doctor [flags]", "0 when every check is ok or skipped, 1 when one warns, 2 when one fails or the flags are wrong", "-online"} {
		if !strings.Contains(text, want) {
			t.Errorf("usage lacks %q:\n%s", want, b.String())
		}
	}
}
