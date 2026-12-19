package integration

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/pki"
	"github.com/Cl3mi/vramgate/internal/sidecar"
)

// Rotation test timing. Leaves live 6 s and renew after 4 s, so the 22 s
// load sees about five rotations; the test asks for three. The watchers
// poll every 100 ms (and reload at once near expiry), far inside the 2 s
// between renewal and expiry, which also absorbs a GC pause or a stalled
// runner under -race.
const (
	rotationTTL  = 6 * time.Second
	rotationLoad = 22 * time.Second
	rotationPoll = 100 * time.Millisecond
)

// serialLog records the distinct certificate serials a listener saw.
type serialLog struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (l *serialLog) add(serial string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen[serial] = true
}

func (l *serialLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seen)
}

// TestCertificateRotationUnderLoad runs the compose chain in process with
// 3 s leaves: client -> caddy sidecar (client role) -> litellm sidecar
// (server role, allows caddy) -> litellm sidecar (client role) ->
// orchestrator (mTLS required, allows litellm). Under continuous load,
// with new and kept-alive connections, no request may fail while every
// leaf rotates several times, and a stream that outlives two rotations
// completes.
func TestCertificateRotationUnderLoad(t *testing.T) {
	if testing.Short() {
		t.Skip("22 s of load")
	}
	defer pki.SetKDFIterationsForTest(1000)()
	log := slog.New(slog.DiscardHandler)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The PKI and the orchestrator's issuer.
	pkiDir := filepath.Join(t.TempDir(), "pki")
	if err := pki.InitCA(pkiDir, filepath.Join(filepath.Dir(pkiDir), "root"), "", []byte("root pw"), []byte("pw"), time.Now()); err != nil {
		t.Fatal(err)
	}
	ca, err := pki.LoadCA(pkiDir, []byte("pw"))
	if err != nil {
		t.Fatal(err)
	}
	certs := filepath.Join(t.TempDir(), "certs")
	issuer, err := pki.NewIssuer(pki.IssuerConfig{CA: ca, Own: "vramgate", Services: []string{"caddy", "litellm"},
		CertsDir: certs, TTL: rotationTTL, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if err := issuer.Start(); err != nil {
		t.Fatal(err)
	}
	issuerDone := make(chan struct{})
	go func() { issuer.Run(ctx); close(issuerDone) }()
	defer func() { cancel(); <-issuerDone }()

	// The orchestrator: the stack's API behind native mTLS. It records the
	// serial of every client certificate it sees.
	slow := fakeModel("slow", catalog.ModalityChat, "fake")
	slow.Args = []string{"FAKE_LOAD_DELAY=50ms", "FAKE_TOKEN_DELAY=3s", "FAKE_VRAM_MIB=900"}
	s := newStackWith(t, 4096, []catalog.Model{fakeModel("a", catalog.ModalityChat, "fake"), slow})
	s.mustChat("a")
	clientSerials := &serialLog{seen: map[string]bool{}}
	api := s.front.Config.Handler
	orch := &http.Server{
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			clientSerials.add(r.TLS.PeerCertificates[0].SerialNumber.String())
			api.ServeHTTP(w, r)
		}),
	}
	orchLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = orch.Serve(tls.NewListener(orchLn, pki.ServerConfig(issuer, pki.Required, []string{"litellm"}, log, nil)))
	}()
	defer orch.Close()

	// The sidecars, each following its service's directory.
	watch := func(service string) *pki.Watcher {
		w, err := pki.NewWatcher(filepath.Join(certs, service), log, nil)
		if err != nil {
			t.Fatal(err)
		}
		go w.Run(ctx, rotationPoll)
		return w
	}
	litellm, caddy := watch("litellm"), watch("caddy")
	litellmOut := startSidecar(t, litellm, sidecar.Route{Role: sidecar.Client, Upstream: orchLn.Addr().String(), Expect: "vramgate"})
	litellmIn := startSidecar(t, litellm, sidecar.Route{Role: sidecar.Server, Upstream: litellmOut, Allow: []string{"caddy"}})
	front := "http://" + startSidecar(t, caddy, sidecar.Route{Role: sidecar.Client, Upstream: litellmIn, Expect: "litellm"})

	// Load: half the clients open a new connection (and so new handshakes
	// on every hop) per request, half keep theirs across rotations.
	stop := make(chan struct{})
	loadStart := time.Now()
	var mu sync.Mutex
	ok, failed := 0, 0
	var wg sync.WaitGroup
	for i := range 8 {
		cl := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DisableKeepAlives: i%2 == 0}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer cl.CloseIdleConnections()
			for {
				select {
				case <-stop:
					return
				default:
				}
				served, code, err := chatAt(cl, front, "chat")
				mu.Lock()
				if err != nil || code != http.StatusOK || served != "a" {
					failed++
					t.Logf("request failed at +%v: served %q code %d err %v", time.Since(loadStart).Round(time.Millisecond), served, code, err)
				} else {
					ok++
				}
				mu.Unlock()
			}
		}()
	}

	// A stream of about 9 s, started a second in: it spans two rotations
	// of every leaf on its (already established) connections.
	time.Sleep(time.Second)
	ownBefore := issuer.Material().Cert.Leaf.SerialNumber
	streamCl := &http.Client{Timeout: 30 * time.Second}
	began := time.Now()
	served, code, err := chatAt(streamCl, front, "slow")
	took := time.Since(began)
	streamCl.CloseIdleConnections()
	if err != nil || code != http.StatusOK || served != "slow" {
		t.Errorf("long stream: served %q code %d err %v", served, code, err)
	}
	if issuer.Material().Cert.Leaf.SerialNumber.Cmp(ownBefore) == 0 {
		t.Errorf("the orchestrator's leaf did not rotate during the %v stream", took)
	}

	time.Sleep(rotationLoad - time.Since(began) - time.Second)
	close(stop)
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if failed != 0 {
		t.Fatalf("%d of %d requests failed during rotation", failed, ok+failed)
	}
	if ok < 50 {
		t.Fatalf("only %d requests in %v; the load did not run", ok, rotationLoad)
	}
	// Distinct client serials seen in handshakes at the orchestrator: the
	// first leaf plus one per rotation.
	if n := clientSerials.count(); n < 4 {
		t.Fatalf("the orchestrator saw %d litellm certificates, want at least 4 (3 rotations)", n)
	}
	t.Logf("%d requests, %d litellm certificates seen, stream took %v", ok, clientSerials.count(), took)
}

// startSidecar runs a one-route sidecar on a free loopback port and
// returns its address.
func startSidecar(t *testing.T, src pki.Source, r sidecar.Route) string {
	t.Helper()
	r.Listen = "127.0.0.1:0"
	p, err := sidecar.New(sidecar.Config{Routes: []sidecar.Route{r}, Source: src, Mode: pki.Required,
		Log: slog.New(slog.DiscardHandler)})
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
	return p.Addr(0).String()
}
