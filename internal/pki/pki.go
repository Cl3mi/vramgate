// Package pki is vramgate's private certificate authority for mTLS between
// components. It holds a root and an intermediate CA with encrypted keys on
// disk, issues short-lived leaf certificates with SPIFFE-style identities
// (spiffe://vramgate/<service>), publishes each service's material
// atomically into its own directory, loads that material for consumers (per
// handshake, so rotation never restarts anything) and builds the TLS
// configurations that check peer identities.
package pki

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// TrustDomain is the authority of every identity URI. The intermediate CA
// is name-constrained to it.
const TrustDomain = "vramgate"

// Backdate is how far NotBefore lies before the issue time, against clock
// skew between components.
const Backdate = 5 * time.Minute

// servicePattern is what a service name (the last element of an identity)
// may look like.
var servicePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// ErrIdentity means a certificate does not carry exactly one acceptable
// identity.
var ErrIdentity = errors.New("certificate identity")

// Clock returns the current time; nil means time.Now. Tests inject one.
type Clock func() time.Time

func (c Clock) now() time.Time {
	if c == nil {
		return time.Now()
	}
	return c()
}

// ValidService rejects names that cannot be a service identity.
func ValidService(name string) error {
	if !servicePattern.MatchString(name) {
		return fmt.Errorf("service name %q must match %s", name, servicePattern)
	}
	return nil
}

// ParseServices splits a comma-separated list of service names, rejecting
// invalid and duplicate names. An empty string is an empty list.
func ParseServices(list string) ([]string, error) {
	var out []string
	if list == "" {
		return out, nil
	}
	seen := map[string]bool{}
	for _, s := range strings.Split(list, ",") {
		if err := ValidService(s); err != nil {
			return nil, err
		}
		if seen[s] {
			return nil, fmt.Errorf("service %q listed twice", s)
		}
		seen[s] = true
		out = append(out, s)
	}
	return out, nil
}

// IdentityURI returns spiffe://vramgate/<service>.
func IdentityURI(service string) *url.URL {
	return &url.URL{Scheme: "spiffe", Host: TrustDomain, Path: "/" + service}
}

// Identity returns the service name of a certificate: it must carry exactly
// one URI SAN, and that URI must be spiffe://vramgate/<service>.
func Identity(c *x509.Certificate) (string, error) {
	if len(c.URIs) != 1 {
		return "", fmt.Errorf("%w: want exactly one URI SAN, have %d", ErrIdentity, len(c.URIs))
	}
	u := c.URIs[0]
	name, ok := strings.CutPrefix(u.Path, "/")
	if u.Scheme != "spiffe" || u.Host != TrustDomain || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !ok || ValidService(name) != nil {
		return "", fmt.Errorf("%w: %q is not spiffe://%s/<service>", ErrIdentity, u.String(), TrustDomain)
	}
	return name, nil
}
