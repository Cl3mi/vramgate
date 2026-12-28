package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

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
		got.DockerHost != "tcp://127.0.0.1:1" || !got.Online || got.TimeURL != "https://huggingface.co" {
		t.Errorf("env from the flags: %+v", got)
	}
	if got.Now == nil || got.Command == nil || got.FreeBytes == nil || got.HTTPDate == nil || got.Health == nil ||
		got.ValidateCatalog == nil || got.Docker == nil || len(got.CDIDirs) == 0 {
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
}
