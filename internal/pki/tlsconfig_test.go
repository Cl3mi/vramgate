package pki

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// handshake runs a TLS handshake over a pipe and returns both sides'
// errors. In TLS 1.3 the client finishes before the server has checked its
// certificate, so the client reads once to learn the server's verdict (an
// alert, or the close of an accepted connection).
func handshake(t *testing.T, server, client *tls.Config) (serverErr, clientErr error) {
	t.Helper()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	_ = a.SetDeadline(time.Now().Add(10 * time.Second))
	_ = b.SetDeadline(time.Now().Add(10 * time.Second))
	done := make(chan error, 1)
	go func() {
		c := tls.Server(a, server)
		err := c.Handshake()
		_ = c.Close()
		done <- err
	}()
	c := tls.Client(b, client)
	clientErr = c.Handshake()
	if clientErr == nil {
		if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			clientErr = err
		}
	}
	_ = c.Close()
	return <-done, clientErr
}

// material issues a leaf for service from ca, valid around t0.
func material(t *testing.T, ca *CA, service string) *Material {
	t.Helper()
	l, err := ca.Issue(service, time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMaterial(l.ChainPEM, l.KeyPEM, l.RootPEM)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestPeerAuthorization(t *testing.T) {
	ca, _ := newTestCA(t)
	foreign, _ := newTestCA(t)
	at := func(ts time.Time) Clock { return func() time.Time { return ts } }
	now := at(t0.Add(time.Minute))
	server := StaticSource(material(t, ca, "vramgate"))
	litellm := StaticSource(material(t, ca, "litellm"))
	caddy := StaticSource(material(t, ca, "caddy"))
	impostor := StaticSource(material(t, foreign, "litellm"))
	noCert := &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13} //nolint:gosec // test: a client without a certificate

	for _, tc := range []struct {
		name       string
		mode       Mode
		serverAt   Clock
		client     *tls.Config
		serverOK   bool
		clientOK   bool
		warnLogged bool
	}{
		{"allowed identity", Required, now, ClientConfig(litellm, "vramgate", now), true, true, false},
		{"wrong identity", Required, now, ClientConfig(caddy, "vramgate", now), false, false, false},
		{"wrong CA", Required, now, ClientConfig(impostor, "vramgate", now), false, false, false},
		{"no client certificate", Required, now, noCert, false, false, false},
		{"expired client certificate", Required, at(t0.Add(2 * time.Hour)), ClientConfig(litellm, "vramgate", now), false, false, false},
		{"client expects another server", Required, now, ClientConfig(litellm, "caddy", now), false, false, false},
		{"client distrusts a foreign server", Required, now, ClientConfig(StaticSource(material(t, foreign, "x")), "vramgate", now), false, false, false},
		{"permissive: allowed identity", Permissive, now, ClientConfig(litellm, "vramgate", now), true, true, false},
		{"permissive: no client certificate", Permissive, now, noCert, true, true, true},
		{"permissive: wrong identity", Permissive, now, ClientConfig(caddy, "vramgate", now), true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncBuffer{}
			log := slog.New(slog.NewJSONHandler(logs, nil))
			scfg := ServerConfig(server, tc.mode, []string{"litellm", "prometheus"}, log, tc.serverAt)
			serr, cerr := handshake(t, scfg, tc.client)
			if (serr == nil) != tc.serverOK || (cerr == nil) != tc.clientOK {
				t.Fatalf("server err %v, client err %v; want server ok %v, client ok %v", serr, cerr, tc.serverOK, tc.clientOK)
			}
			if got := strings.Count(logs.String(), "mtls_permissive_unauthenticated"); got != map[bool]int{true: 1}[tc.warnLogged] {
				t.Fatalf("%d permissive warnings, want warned=%v; logs: %s", got, tc.warnLogged, logs)
			}
			if tc.warnLogged && !strings.Contains(logs.String(), `"remote":"pipe"`) {
				t.Fatalf("warning lacks the remote address: %s", logs)
			}
		})
	}
}

func TestTLSConfigsFollowTheSource(t *testing.T) {
	ca, _ := newTestCA(t)
	now := Clock(func() time.Time { return t0.Add(time.Minute) })
	src := &swapSource{}
	src.set(material(t, ca, "vramgate"))
	client := StaticSource(material(t, ca, "litellm"))
	scfg := ServerConfig(src, Required, []string{"litellm"}, discard, now)
	var serials []string
	for range 2 {
		ccfg := ClientConfig(client, "vramgate", now)
		ccfg.VerifyConnection = wrapVerify(ccfg.VerifyConnection, func(cs tls.ConnectionState) {
			serials = append(serials, cs.PeerCertificates[0].SerialNumber.String())
		})
		if serr, cerr := handshake(t, scfg, ccfg); serr != nil || cerr != nil {
			t.Fatal(serr, cerr)
		}
		src.set(material(t, ca, "vramgate"))
	}
	if len(serials) != 2 || serials[0] == serials[1] {
		t.Fatalf("server presented %v; want a new certificate after the swap", serials)
	}
}

type swapSource struct {
	mu sync.Mutex
	m  *Material
}

func (s *swapSource) set(m *Material)     { s.mu.Lock(); s.m = m; s.mu.Unlock() }
func (s *swapSource) Material() *Material { s.mu.Lock(); defer s.mu.Unlock(); return s.m }

func wrapVerify(next func(tls.ConnectionState) error, observe func(tls.ConnectionState)) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		if err := next(cs); err != nil {
			return err
		}
		observe(cs)
		return nil
	}
}

func TestParseMode(t *testing.T) {
	for _, tc := range []struct {
		in       string
		allowOff bool
		want     Mode
		ok       bool
	}{
		{"required", false, Required, true}, {"permissive", true, Permissive, true},
		{"off", true, Off, true}, {"off", false, "", false}, {"strict", true, "", false},
	} {
		got, err := ParseMode(tc.in, tc.allowOff)
		if got != tc.want || (err == nil) != tc.ok {
			t.Errorf("ParseMode(%q, %v) = %q, %v", tc.in, tc.allowOff, got, err)
		}
	}
}
