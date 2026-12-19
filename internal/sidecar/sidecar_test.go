package sidecar

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/pki"
)

func TestMain(m *testing.M) {
	pki.SetKDFIterationsForTest(1000)
	os.Exit(m.Run())
}

var discard = slog.New(slog.DiscardHandler)

func TestParseRoute(t *testing.T) {
	for _, tc := range []struct {
		role Role
		spec string
		want Route
		ok   bool
	}{
		{Server, "0.0.0.0:4443=127.0.0.1:4000:caddy", Route{Role: Server, Listen: "0.0.0.0:4443", Upstream: "127.0.0.1:4000", Allow: []string{"caddy"}}, true},
		{Server, ":4443=127.0.0.1:4000:caddy,prometheus", Route{Role: Server, Listen: ":4443", Upstream: "127.0.0.1:4000", Allow: []string{"caddy", "prometheus"}}, true},
		{Client, "127.0.0.1:14000=litellm:4443:litellm", Route{Role: Client, Listen: "127.0.0.1:14000", Upstream: "litellm:4443", Expect: "litellm"}, true},
		{Client, "[::1]:14000=[fd00::1]:4443:litellm", Route{Role: Client, Listen: "[::1]:14000", Upstream: "[fd00::1]:4443", Expect: "litellm"}, true},
		{Client, "127.0.0.1:14000=litellm:4443:litellm,caddy", Route{}, false}, // one expected identity
		{Server, "0.0.0.0:4443", Route{}, false},
		{Server, "0.0.0.0:4443=127.0.0.1:4000", Route{}, false},
		{Server, "0.0.0.0:4443=127.0.0.1:4000:", Route{}, false},
		{Server, "0.0.0.0:4443=127.0.0.1:4000:Caddy", Route{}, false},
		{Server, "=127.0.0.1:4000:caddy", Route{}, false},
		{Server, "4443=127.0.0.1:4000:caddy", Route{}, false},
		{Server, "0.0.0.0:4443=4000:caddy", Route{}, false},
	} {
		got, err := ParseRoute(tc.role, tc.spec)
		if (err == nil) != tc.ok {
			t.Errorf("ParseRoute(%s, %q): %v, want ok=%v", tc.role, tc.spec, err, tc.ok)
			continue
		}
		if tc.ok && (got.Role != tc.want.Role || got.Listen != tc.want.Listen || got.Upstream != tc.want.Upstream ||
			!slices.Equal(got.Allow, tc.want.Allow) || got.Expect != tc.want.Expect) {
			t.Errorf("ParseRoute(%s, %q) = %+v, want %+v", tc.role, tc.spec, got, tc.want)
		}
	}
}

func TestNewValidates(t *testing.T) {
	src := pki.StaticSource(nil)
	client := func(listen string) Route {
		return Route{Role: Client, Listen: listen, Upstream: "x:1", Expect: "litellm"}
	}
	for _, listen := range []string{"0.0.0.0:1", ":1", "10.0.0.1:1", "localhost:1", "[::]:1"} {
		if _, err := New(Config{Routes: []Route{client(listen)}, Source: src, Mode: pki.Required}); err == nil {
			t.Errorf("client route listening on %s accepted", listen)
		}
	}
	for _, listen := range []string{"127.0.0.1:0", "127.0.0.2:1", "[::1]:0"} {
		if _, err := New(Config{Routes: []Route{client(listen)}, Source: src, Mode: pki.Required}); err != nil {
			t.Errorf("client route on %s: %v", listen, err)
		}
	}
	for name, cfg := range map[string]Config{
		"no routes":  {Source: src, Mode: pki.Required},
		"no source":  {Routes: []Route{client("127.0.0.1:0")}, Mode: pki.Required},
		"mode off":   {Routes: []Route{client("127.0.0.1:0")}, Source: src, Mode: pki.Off},
		"empty mode": {Routes: []Route{client("127.0.0.1:0")}, Source: src},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// testPKI issues materials from one CA.
type testPKI struct{ ca *pki.CA }

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "pki")
	if err := pki.InitCA(dir, filepath.Join(filepath.Dir(dir), "root"), "", []byte("root pw"), []byte("pw"), time.Now()); err != nil {
		t.Fatal(err)
	}
	ca, err := pki.LoadCA(dir, []byte("pw"))
	if err != nil {
		t.Fatal(err)
	}
	return &testPKI{ca}
}

func (p *testPKI) source(t *testing.T, service string) pki.Source {
	t.Helper()
	l, err := p.ca.Issue(service, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m, err := pki.NewMaterial(l.ChainPEM, l.KeyPEM, l.RootPEM)
	if err != nil {
		t.Fatal(err)
	}
	return pki.StaticSource(m)
}

// start runs a sidecar with one route and returns its listen address.
func start(t *testing.T, src pki.Source, mode pki.Mode, r Route) (*Proxy, string) {
	t.Helper()
	r.Listen = "127.0.0.1:0"
	p, err := New(Config{Routes: []Route{r}, Source: src, Mode: mode, Log: discard,
		HandshakeTimeout: 5 * time.Second, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = p.Serve(); close(done) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.Shutdown(ctx)
		<-done
	})
	return p, p.Addr(0).String()
}

// chain builds plain client -> client sidecar (caddy) -> server sidecar
// (litellm, allows allow) -> upstream, and returns the client sidecar's
// address.
func chain(t *testing.T, p *testPKI, upstream string, clientID, expect string, allow ...string) string {
	t.Helper()
	_, srvAddr := start(t, p.source(t, "litellm"), pki.Required, Route{Role: Server, Upstream: upstream, Allow: allow})
	_, cliAddr := start(t, p.source(t, clientID), pki.Required, Route{Role: Client, Upstream: srvAddr, Expect: expect})
	return cliAddr
}

func TestHTTPThroughBothRoles(t *testing.T) {
	p := newTestPKI(t)
	upstream := httpUpstream(t)
	front := chain(t, p, upstream, "caddy", "litellm", "caddy")
	for range 3 {
		body, err := httpGet("http://" + front + "/stream")
		if err != nil || body != "data: 0\n\ndata: 1\n\ndata: 2\n\n" {
			t.Fatalf("through the chain: %q, %v", body, err)
		}
	}
}

func TestIdentityChecks(t *testing.T) {
	p := newTestPKI(t)
	upstream := httpUpstream(t)
	for name, front := range map[string]string{
		"client identity not allowed": chain(t, p, upstream, "prometheus", "litellm", "caddy"),
		"server is not who we expect": chain(t, p, upstream, "caddy", "vramgate", "caddy"),
	} {
		if body, err := httpGet("http://" + front + "/stream"); err == nil {
			t.Errorf("%s: request succeeded (%q)", name, body)
		}
	}
	// A foreign CA's client is refused by the server role.
	foreign := newTestPKI(t)
	_, srvAddr := start(t, p.source(t, "litellm"), pki.Required, Route{Role: Server, Upstream: upstream, Allow: []string{"caddy"}})
	_, cliAddr := start(t, foreign.source(t, "caddy"), pki.Required, Route{Role: Client, Upstream: srvAddr, Expect: "litellm"})
	if _, err := httpGet("http://" + cliAddr + "/stream"); err == nil {
		t.Error("foreign CA: request succeeded")
	}
}

func TestPermissiveServerAcceptsPlainTLSClient(t *testing.T) {
	p := newTestPKI(t)
	upstream := httpUpstream(t)
	logs := &syncBuffer{}
	srv, err := New(Config{Routes: []Route{{Role: Server, Listen: "127.0.0.1:0", Upstream: upstream, Allow: []string{"caddy"}}},
		Source: p.source(t, "litellm"), Mode: pki.Permissive, Log: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	defer func() { _ = srv.Shutdown(context.Background()) }()
	// The client role needs a certificate, so use one the server does not
	// allow: permissive lets it in and warns.
	_, cliAddr := start(t, p.source(t, "prometheus"), pki.Required, Route{Role: Client, Upstream: srv.Addr(0).String(), Expect: "litellm"})
	if _, err := httpGet("http://" + cliAddr + "/stream"); err != nil {
		t.Fatalf("permissive refused: %v", err)
	}
	if !strings.Contains(logs.String(), "mtls_permissive_unauthenticated") {
		t.Fatalf("no permissive warning: %s", logs)
	}
}

// TestHalfClose: the client sends its request and closes its write side;
// the upstream answers only after EOF. Both sidecars must pass the
// half-close on and keep the other direction open.
func TestHalfClose(t *testing.T) {
	p := newTestPKI(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				data, _ := io.ReadAll(c)
				_, _ = c.Write(bytes.ToUpper(data))
			}()
		}
	}()
	front := chain(t, p, ln.Addr().String(), "caddy", "litellm", "caddy")
	c, err := net.Dial("tcp", front)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(c)
	if err != nil || string(got) != "HELLO" {
		t.Fatalf("after half-close: %q, %v; want HELLO", got, err)
	}
}

// TestShutdownDrains: a stream in flight when shutdown starts completes;
// new connections are refused; a connection that outlives the drain
// deadline is closed.
func TestShutdownDrains(t *testing.T) {
	p := newTestPKI(t)
	upstream := httpUpstream(t)
	_, srvAddr := start(t, p.source(t, "litellm"), pki.Required, Route{Role: Server, Upstream: upstream, Allow: []string{"caddy"}})
	cli, err := New(Config{Routes: []Route{{Role: Client, Listen: "127.0.0.1:0", Upstream: srvAddr, Expect: "litellm"}},
		Source: p.source(t, "caddy"), Mode: pki.Required, Log: discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- cli.Serve() }()
	front := cli.Addr(0).String()

	// A slow stream (300 ms per event) and an idle connection.
	result := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		resp, err := http.Get("http://" + front + "/slow") //nolint:noctx // test
		if err != nil {
			result <- err
			return
		}
		defer resp.Body.Close()
		close(started)
		body, err := io.ReadAll(resp.Body)
		if err == nil && strings.Count(string(body), "data:") != 3 {
			err = fmt.Errorf("stream cut short: %q", body)
		}
		result <- err
	}()
	<-started
	idle, err := net.Dial("tcp", front)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	shutdown := make(chan error, 1)
	go func() { shutdown <- cli.Shutdown(ctx) }()
	time.Sleep(100 * time.Millisecond)
	if c, err := net.DialTimeout("tcp", front, time.Second); err == nil {
		_ = c.Close()
		t.Error("new connection accepted during the drain")
	}
	if err := <-result; err != nil {
		t.Fatalf("stream in flight during shutdown: %v", err)
	}
	if err := <-shutdown; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown with an idle connection open: %v, want the drain deadline", err)
	}
	_ = idle.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := idle.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("idle connection after the drain deadline: %v, want it closed", err)
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve after Shutdown: %v", err)
	}
}

// httpUpstream serves /stream (three SSE events) and /slow (three events
// 300 ms apart) on plain HTTP.
func httpUpstream(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delay := time.Duration(0)
		if r.URL.Path == "/slow" {
			delay = 300 * time.Millisecond
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for i := range 3 {
			fmt.Fprintf(w, "data: %d\n\n", i)
			w.(http.Flusher).Flush()
			time.Sleep(delay)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

func httpGet(url string) (string, error) {
	cl := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := cl.Get(url) //nolint:noctx // test
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var b strings.Builder
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		b.WriteString(sc.Text() + "\n")
	}
	return b.String(), sc.Err()
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
