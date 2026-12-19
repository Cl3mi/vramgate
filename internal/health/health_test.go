package health

import (
	"slices"
	"testing"
)

func TestReportEscalates(t *testing.T) {
	var r Report
	if r.Level() != OK || r.Level().ExitCode() != 0 {
		t.Fatalf("empty report: %q", r.Level())
	}
	r.Degrade("mTLS is %s", "permissive")
	if r.Status != Degraded || r.Status.ExitCode() != 1 {
		t.Fatalf("after Degrade: %q", r.Status)
	}
	r.Fail("certificate %s expired", "caddy")
	r.Degrade("later warning")
	if r.Status != Failing || r.Status.ExitCode() != 2 {
		t.Fatalf("after Fail and Degrade: %q, want failing", r.Status)
	}
	want := []string{"mTLS is permissive", "certificate caddy expired", "later warning"}
	if !slices.Equal(r.Reasons, want) {
		t.Fatalf("reasons %q, want %q", r.Reasons, want)
	}
}
