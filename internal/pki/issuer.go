package pki

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Cl3mi/vramgate/internal/health"
)

// Health thresholds (decision 9): a certificate with less than
// certWarning left, or an intermediate with less than
// intermediateWarning left, degrades health.
const (
	certWarning         = 48 * time.Hour
	intermediateWarning = 30 * 24 * time.Hour
)

// IssuerConfig configures an Issuer.
type IssuerConfig struct {
	CA *CA
	// Own is the identity of a leaf kept in memory for this process's own
	// listener ("" for none).
	Own string
	// Services get their leaves published under CertsDir/<service>.
	Services []string
	CertsDir string
	TTL      time.Duration
	Log      *slog.Logger
	Now      Clock
}

// issued is the state of one identity the issuer keeps fresh.
type issued struct {
	name    string
	cert    *x509.Certificate // nil until the first success
	err     error             // the last attempt's failure, nil after a success
	retryAt time.Time
}

// Issuer issues the configured leaves and renews each at 2/3 of its
// lifetime: the services' leaves into their directories, its own into
// memory (Material).
type Issuer struct {
	cfg IssuerConfig
	own atomic.Pointer[Material]

	mu    sync.Mutex
	certs []*issued
}

// NewIssuer validates cfg.
func NewIssuer(cfg IssuerConfig) (*Issuer, error) {
	switch {
	case cfg.CA == nil:
		return nil, errors.New("issuer: no CA")
	case cfg.TTL <= 0:
		return nil, errors.New("issuer: leaf lifetime must be positive")
	case len(cfg.Services) > 0 && cfg.CertsDir == "":
		return nil, errors.New("issuer: services to publish but no certificate directory")
	case cfg.Own == "" && len(cfg.Services) == 0:
		return nil, errors.New("issuer: nothing to issue")
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	i := &Issuer{cfg: cfg}
	names := slices.Clone(cfg.Services)
	if cfg.Own != "" {
		names = append([]string{cfg.Own}, names...)
	}
	for _, n := range names {
		if err := ValidService(n); err != nil {
			return nil, fmt.Errorf("issuer: %w", err)
		}
		if slices.ContainsFunc(i.certs, func(c *issued) bool { return c.name == n }) {
			return nil, fmt.Errorf("issuer: %q listed twice", n)
		}
		i.certs = append(i.certs, &issued{name: n})
	}
	return i, nil
}

// Start issues every leaf once; it fails if any issue fails, so a process
// never starts without its certificates.
func (i *Issuer) Start() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	now := i.cfg.Now.now()
	var errs []error
	for _, c := range i.certs {
		if err := i.issueLocked(c, now); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Material returns this process's own leaf (nil before Start).
func (i *Issuer) Material() *Material { return i.own.Load() }

// Run renews leaves when they are due until ctx ends.
func (i *Issuer) Run(ctx context.Context) {
	for {
		t := time.NewTimer(i.renewDue())
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// renewDue renews every leaf that is due now and returns the time until the
// next one is.
func (i *Issuer) renewDue() time.Duration {
	i.mu.Lock()
	defer i.mu.Unlock()
	now := i.cfg.Now.now()
	next := time.Time{}
	for _, c := range i.certs {
		if !now.Before(i.dueLocked(c)) {
			_ = i.issueLocked(c, now)
		}
		if d := i.dueLocked(c); next.IsZero() || d.Before(next) {
			next = d
		}
	}
	return max(0, next.Sub(now))
}

func (i *Issuer) dueLocked(c *issued) time.Time {
	if c.err != nil || c.cert == nil {
		return c.retryAt
	}
	return RenewalTime(c.cert)
}

// retryInterval spaces out attempts after a failed issue.
func retryInterval(ttl time.Duration) time.Duration { return min(time.Minute, ttl/10) }

func (i *Issuer) issueLocked(c *issued, now time.Time) error {
	err := i.issue(c.name, now, c)
	if err != nil {
		c.err = err
		c.retryAt = now.Add(retryInterval(i.cfg.TTL))
		i.cfg.Log.Error("mtls_issue_failed", "service", c.name, "err", err.Error(), "retry_at", c.retryAt)
		return err
	}
	c.err = nil
	i.cfg.Log.Info("mtls_certificate_issued", "service", c.name, "serial", c.cert.SerialNumber.String(), "not_after", c.cert.NotAfter)
	return nil
}

func (i *Issuer) issue(name string, now time.Time, c *issued) error {
	l, err := i.cfg.CA.Issue(name, i.cfg.TTL, now)
	if err != nil {
		return err
	}
	if name == i.cfg.Own {
		m, err := NewMaterial(l.ChainPEM, l.KeyPEM, l.RootPEM)
		if err != nil {
			return err
		}
		i.own.Store(m)
	} else if err := Publish(i.cfg.CertsDir, name, l); err != nil {
		return err
	}
	c.cert = l.Cert
	return nil
}

// Check adds the issued certificates to r: failing if one is expired or was
// never issued; degraded if a renewal failed while the previous leaf is
// still valid, if one has less than 48 h left (a quarter of the lifetime
// when that is shorter than the renewal margin) or the intermediate less
// than 30 days.
func (i *Issuer) Check(r *health.Report) {
	i.mu.Lock()
	defer i.mu.Unlock()
	now := i.cfg.Now.now()
	warn := certWarning
	if warn >= i.cfg.TTL/3 {
		// The leaf renews with less than 48 h left anyway: warn when the
		// renewal is overdue by a quarter of the lifetime instead.
		warn = i.cfg.TTL / 4
	}
	for _, c := range i.certs {
		hc := health.Cert{Name: c.name, Warning: warn}
		if c.cert != nil {
			hc.NotAfter = c.cert.NotAfter
		}
		if c.err != nil {
			hc.Error = c.err.Error()
		}
		switch {
		case c.cert == nil && c.err != nil:
			r.Fail("certificate %s: issue failed: %v", c.name, c.err)
		case c.cert == nil:
			r.Fail("certificate %s: not issued yet", c.name)
		case !now.Before(c.cert.NotAfter):
			r.Fail("certificate %s expired at %s", c.name, c.cert.NotAfter.Format(time.RFC3339))
		case c.err != nil:
			// The previous leaf is still in service; the retry may fix it.
			r.Degrade("certificate %s: renewal failed (valid until %s, retrying): %v", c.name, c.cert.NotAfter.Format(time.RFC3339), c.err)
		case c.cert.NotAfter.Sub(now) < warn:
			r.Degrade("certificate %s expires in %s", c.name, c.cert.NotAfter.Sub(now).Round(time.Second))
		}
		r.Certificates = append(r.Certificates, hc)
	}
	inter := i.cfg.CA.Intermediate
	r.Certificates = append(r.Certificates, health.Cert{Name: "intermediate-ca", NotAfter: inter.NotAfter, Warning: intermediateWarning})
	switch left := inter.NotAfter.Sub(now); {
	case left <= 0:
		r.Fail("intermediate CA expired at %s", inter.NotAfter.Format(time.RFC3339))
	case left < intermediateWarning:
		r.Degrade("intermediate CA expires in %d days (run vramgate ca renew-intermediate)", int(left.Hours()/24))
	}
}
