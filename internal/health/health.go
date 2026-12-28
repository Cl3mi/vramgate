// Package health is the aggregate status of a vramgate process (design §8):
// ok, degraded or failing, with the reasons. The admin API, the
// `vramgate health` command and /readyz report it.
package health

import (
	"fmt"
	"time"
)

// Status is the overall verdict.
type Status string

const (
	OK       Status = "ok"
	Degraded Status = "degraded"
	Failing  Status = "failing"
)

// ExitCode is the exit status of `vramgate health`: 0 ok, 1 degraded,
// 2 failing.
func (s Status) ExitCode() int {
	switch s {
	case OK, "":
		return 0
	case Degraded:
		return 1
	}
	return 2
}

// Cert is one certificate the process holds or issues.
type Cert struct {
	Name     string    `json:"name"`
	NotAfter time.Time `json:"not_after,omitzero"`
	// Warning is the time left at which the certificate degrades health
	// (in JSON, nanoseconds); the alert rules use the same threshold.
	Warning time.Duration `json:"warning,omitempty"`
	Error   string        `json:"error,omitempty"`
}

// Report is the aggregate status. The zero value is ok.
type Report struct {
	Status       Status   `json:"status"`
	Reasons      []string `json:"reasons,omitempty"`
	MTLS         string   `json:"mtls,omitempty"`
	Certificates []Cert   `json:"certificates,omitempty"`
}

// Level returns the status, ok for an empty report.
func (r *Report) Level() Status {
	if r.Status == "" {
		return OK
	}
	return r.Status
}

// Degrade records a reason and lowers an ok report to degraded.
func (r *Report) Degrade(format string, args ...any) {
	r.Reasons = append(r.Reasons, fmt.Sprintf(format, args...))
	if r.Level() == OK {
		r.Status = Degraded
	}
}

// Fail records a reason and marks the report failing.
func (r *Report) Fail(format string, args ...any) {
	r.Reasons = append(r.Reasons, fmt.Sprintf(format, args...))
	r.Status = Failing
}
