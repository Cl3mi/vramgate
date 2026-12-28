package pki

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/health"
)

func newTestIssuer(t *testing.T, ttl time.Duration, clock *fakeClock) (*Issuer, string) {
	t.Helper()
	ca, _ := newTestCA(t)
	certs := filepath.Join(t.TempDir(), "certs")
	iss, err := NewIssuer(IssuerConfig{CA: ca, Own: "vramgate", Services: []string{"caddy", "litellm"},
		CertsDir: certs, TTL: ttl, Log: discard, Now: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	return iss, certs
}

func serialIn(t *testing.T, dir string) string {
	t.Helper()
	m, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return m.Cert.Leaf.SerialNumber.String()
}

func TestIssuerIssuesAndRenewsAtTwoThirds(t *testing.T) {
	clock := &fakeClock{t: t0}
	iss, certs := newTestIssuer(t, 3*time.Hour, clock)
	if err := iss.Start(); err != nil {
		t.Fatal(err)
	}
	own := iss.Material()
	if own.Identity != "vramgate" || !own.NotAfter.Equal(t0.Add(3*time.Hour)) {
		t.Fatalf("own leaf: %q until %v", own.Identity, own.NotAfter)
	}
	if _, err := os.Stat(filepath.Join(certs, "vramgate")); !os.IsNotExist(err) {
		t.Fatalf("own leaf was published: %v", err)
	}
	caddy := serialIn(t, filepath.Join(certs, "caddy"))
	_ = serialIn(t, filepath.Join(certs, "litellm"))

	clock.set(t0.Add(time.Hour))
	if wait := iss.renewDue(); wait != time.Hour {
		t.Fatalf("an hour in: next renewal in %v, want 1h (at 2/3 of 3h)", wait)
	}
	if serialIn(t, filepath.Join(certs, "caddy")) != caddy || iss.Material() != own {
		t.Fatal("renewed before 2/3 of the lifetime")
	}
	clock.set(t0.Add(2 * time.Hour))
	if wait := iss.renewDue(); wait != 2*time.Hour {
		t.Fatalf("after renewal: next in %v, want 2h", wait)
	}
	if serialIn(t, filepath.Join(certs, "caddy")) == caddy || iss.Material() == own {
		t.Fatal("not renewed at 2/3 of the lifetime")
	}
	var r health.Report
	iss.Check(&r)
	if r.Level() != health.OK || len(r.Certificates) != 4 || r.Certificates[0].Name != "vramgate" || r.Certificates[3].Name != "intermediate-ca" {
		t.Fatalf("health after renewal: %+v", r)
	}
}

func TestIssuerRetriesFailures(t *testing.T) {
	clock := &fakeClock{t: t0}
	iss, certs := newTestIssuer(t, 3*time.Hour, clock)
	if err := iss.Start(); err != nil {
		t.Fatal(err)
	}
	// Make publishing caddy fail: its directory becomes a file.
	if err := os.RemoveAll(filepath.Join(certs, "caddy")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certs, "caddy"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	clock.set(t0.Add(2 * time.Hour))
	if wait := iss.renewDue(); wait != retryInterval(3*time.Hour) {
		t.Fatalf("after a failure: next attempt in %v, want the retry interval %v", wait, retryInterval(3*time.Hour))
	}
	// The old leaf is still in service for an hour: degraded, not failing.
	var r health.Report
	iss.Check(&r)
	if r.Level() != health.Degraded || !strings.Contains(strings.Join(r.Reasons, ";"), "caddy") || r.Certificates[1].Error == "" {
		t.Fatalf("health after a failed renewal of a valid leaf: %+v", r)
	}
	// Once it expires without a successful renewal: failing.
	clock.set(t0.Add(3 * time.Hour))
	iss.renewDue()
	r = health.Report{}
	iss.Check(&r)
	if r.Level() != health.Failing || !strings.Contains(strings.Join(r.Reasons, ";"), "caddy") {
		t.Fatalf("health with the leaf expired and renewal failing: %+v", r)
	}
	if err := os.Remove(filepath.Join(certs, "caddy")); err != nil {
		t.Fatal(err)
	}
	clock.set(t0.Add(3*time.Hour + retryInterval(3*time.Hour)))
	iss.renewDue()
	r = health.Report{}
	iss.Check(&r)
	if r.Level() != health.OK {
		t.Fatalf("health after the retry: %+v", r)
	}
}

func TestIssuerHealth(t *testing.T) {
	for _, tc := range []struct {
		name string
		ttl  time.Duration
		at   time.Duration // after Start, without renewing
		want health.Status
	}{
		{"fresh", 168 * time.Hour, 0, health.OK},
		{"less than 48h left", 168 * time.Hour, 121 * time.Hour, health.Degraded},
		{"expired", 168 * time.Hour, 169 * time.Hour, health.Failing},
		// Short lifetimes scale the warning to a quarter of the lifetime.
		{"short ttl, fresh", time.Hour, 30 * time.Minute, health.OK},
		{"short ttl, overdue", time.Hour, 50 * time.Minute, health.Degraded},
		{"intermediate under 30 days", time.Hour, 0, health.Degraded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &fakeClock{t: t0}
			if tc.name == "intermediate under 30 days" {
				clock.set(t0.Add(IntermediateLifetime - 29*24*time.Hour))
			}
			iss, _ := newTestIssuer(t, tc.ttl, clock)
			if err := iss.Start(); err != nil {
				t.Fatal(err)
			}
			clock.set(clock.now().Add(tc.at))
			var r health.Report
			iss.Check(&r)
			if r.Level() != tc.want {
				t.Fatalf("status %q (%v), want %q", r.Level(), r.Reasons, tc.want)
			}
		})
	}
}

// TestIssuerHealthReportsWarnings: each certificate carries the time left
// at which it degrades health, so that the alert rules use the same
// thresholds: 48 h for leaves, a quarter of a short lifetime, 30 days for
// the intermediate.
func TestIssuerHealthReportsWarnings(t *testing.T) {
	for _, tc := range []struct {
		ttl, leaf time.Duration
	}{
		{168 * time.Hour, 48 * time.Hour},
		{time.Hour, 15 * time.Minute},
		{time.Minute, 15 * time.Second},
	} {
		iss, _ := newTestIssuer(t, tc.ttl, &fakeClock{t: t0})
		if err := iss.Start(); err != nil {
			t.Fatal(err)
		}
		var r health.Report
		iss.Check(&r)
		if len(r.Certificates) < 2 {
			t.Fatalf("certificates %+v", r.Certificates)
		}
		for _, c := range r.Certificates {
			want := tc.leaf
			if c.Name == "intermediate-ca" {
				want = 30 * 24 * time.Hour
			}
			if c.Warning != want {
				t.Errorf("ttl %s: %s warning %s, want %s", tc.ttl, c.Name, c.Warning, want)
			}
		}
	}
}

func TestIssuerRun(t *testing.T) {
	ca, _ := newTestCA(t)
	iss, err := NewIssuer(IssuerConfig{CA: ca, Own: "vramgate", TTL: 600 * time.Millisecond, Log: discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := iss.Start(); err != nil {
		t.Fatal(err)
	}
	first := iss.Material()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { iss.Run(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for iss.Material() == first {
		if time.Now().After(deadline) {
			t.Fatal("Run did not renew")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestNewIssuerValidates(t *testing.T) {
	ca, _ := newTestCA(t)
	for name, cfg := range map[string]IssuerConfig{
		"no CA":             {Own: "vramgate", TTL: time.Hour},
		"zero ttl":          {CA: ca, Own: "vramgate"},
		"bad service":       {CA: ca, Services: []string{"Bad"}, CertsDir: "/x", TTL: time.Hour},
		"own also served":   {CA: ca, Own: "x", Services: []string{"x"}, CertsDir: "/x", TTL: time.Hour},
		"services, no dir":  {CA: ca, Services: []string{"x"}, TTL: time.Hour},
		"nothing to issue":  {CA: ca, TTL: time.Hour},
		"duplicate service": {CA: ca, Services: []string{"x", "x"}, CertsDir: "/x", TTL: time.Hour},
	} {
		if _, err := NewIssuer(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestIssuerHealthBeforeStart(t *testing.T) {
	iss, certs := newTestIssuer(t, time.Hour, &fakeClock{t: t0})
	var r health.Report
	iss.Check(&r)
	if r.Level() != health.Failing {
		t.Fatalf("health before the first issue: %+v, want failing", r)
	}
	// A first issue that fails leaves no certificate: failing.
	if err := os.MkdirAll(certs, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certs, "caddy"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := iss.Start(); err == nil {
		t.Fatal("Start succeeded with caddy unpublishable")
	}
	r = health.Report{}
	iss.Check(&r)
	if r.Level() != health.Failing {
		t.Fatalf("health after a failed first issue: %+v, want failing", r)
	}
}
