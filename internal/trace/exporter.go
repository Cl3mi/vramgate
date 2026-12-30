package trace

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// BatchConfig configures a Batch. Zero sizes and durations take the
// defaults: a queue of 4096 spans, batches of up to 512, sent at least
// every 5 s, each POST bounded by 10 s.
type BatchConfig struct {
	// Endpoint is the OTLP/HTTP base URL; spans go to <Endpoint>/v1/traces.
	// See CheckEndpoint.
	Endpoint string
	// TLS is the client configuration for an https endpoint.
	TLS      *tls.Config
	Resource Resource
	// OnDrop is told about spans that were lost: queue full, a failed POST
	// or the end of the shutdown budget. OnFailure is told about each
	// failed POST. Both run on the caller's or the worker's goroutine and
	// must not block.
	OnDrop    func(n int)
	OnFailure func()
	QueueSize int
	BatchSize int
	Interval  time.Duration
	Timeout   time.Duration
	Log       *slog.Logger
}

// CheckEndpoint validates an OTLP endpoint: https to any host, or plain
// http only to a loopback address (development); no user info, query or
// fragment.
func CheckEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("OTLP endpoint %q: %w", raw, err)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, fmt.Errorf("OTLP endpoint %q: want an http:// or https:// URL", raw)
	case u.Host == "" || u.Opaque != "":
		return nil, fmt.Errorf("OTLP endpoint %q: no host", raw)
	case u.User != nil:
		return nil, fmt.Errorf("OTLP endpoint %q: user info is not allowed", raw)
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return nil, fmt.Errorf("OTLP endpoint %q: a query or fragment is not allowed", raw)
	}
	if u.Scheme == "http" && !loopback(u.Hostname()) {
		return nil, fmt.Errorf("OTLP endpoint %q: plain http only to a loopback address; use https (mTLS)", raw)
	}
	return u, nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// Batch is an Exporter that sends spans in batches from a bounded queue.
// Export never blocks: a full queue drops the span.
type Batch struct {
	cfg    BatchConfig
	url    string
	client *http.Client
	queue  chan *SpanData

	stopped atomic.Bool
	once    sync.Once
	stop    chan struct{}
	done    chan struct{}
	ctx     context.Context // cancelled when the shutdown budget runs out
	abort   context.CancelFunc

	lastWarn time.Time // worker only
}

// NewBatch validates the endpoint and starts the sending goroutine.
func NewBatch(cfg BatchConfig) (*Batch, error) {
	u, err := CheckEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 4096
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 512
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Second
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.OnDrop == nil {
		cfg.OnDrop = func(int) {}
	}
	if cfg.OnFailure == nil {
		cfg.OnFailure = func() {}
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	// Never through HTTP(S)_PROXY: traces stay on the host.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.TLSClientConfig = cfg.TLS
	tr.DialContext = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	b := &Batch{
		cfg:    cfg,
		url:    strings.TrimSuffix(u.String(), "/") + "/v1/traces",
		client: &http.Client{Transport: tr, Timeout: cfg.Timeout},
		queue:  make(chan *SpanData, cfg.QueueSize),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	b.ctx, b.abort = context.WithCancel(context.Background())
	go b.run()
	return b, nil
}

// Export queues s, or drops it if the queue is full or Shutdown was called.
func (b *Batch) Export(s *SpanData) {
	if b.stopped.Load() {
		b.cfg.OnDrop(1)
		return
	}
	select {
	case b.queue <- s:
	default:
		b.cfg.OnDrop(1)
	}
}

// Shutdown sends what is queued and stops. When ctx ends first, the send
// in progress is aborted, the spans left are counted as dropped, and ctx's
// error is returned.
func (b *Batch) Shutdown(ctx context.Context) error {
	b.once.Do(func() {
		b.stopped.Store(true)
		close(b.stop)
	})
	select {
	case <-b.done:
		return nil
	case <-ctx.Done():
		b.abort()
		<-b.done
		return ctx.Err()
	}
}

func (b *Batch) run() {
	defer close(b.done)
	defer b.abort()
	tick := time.NewTicker(b.cfg.Interval)
	defer tick.Stop()
	batch := make([]*SpanData, 0, b.cfg.BatchSize)
	add := func(s *SpanData) {
		batch = append(batch, s)
		if len(batch) == b.cfg.BatchSize {
			b.send(batch)
			batch = batch[:0]
		}
	}
	for {
		select {
		case s := <-b.queue:
			add(s)
		case <-tick.C:
			if len(batch) > 0 {
				b.send(batch)
				batch = batch[:0]
			}
		case <-b.stop:
			for {
				select {
				case s := <-b.queue:
					add(s)
				default:
					if len(batch) > 0 {
						b.send(batch)
					}
					return
				}
			}
		}
	}
}

// send posts one batch; a failure loses it (the next batch is the retry).
func (b *Batch) send(batch []*SpanData) {
	if b.ctx.Err() != nil {
		b.cfg.OnDrop(len(batch))
		return
	}
	err := b.post(batch)
	if err == nil {
		return
	}
	b.cfg.OnFailure()
	b.cfg.OnDrop(len(batch))
	if now := time.Now(); now.Sub(b.lastWarn) >= time.Minute {
		b.lastWarn = now
		b.cfg.Log.Warn("exporting spans failed; they are dropped", "endpoint", b.url, "spans", len(batch), "err", err)
	}
}

func (b *Batch) post(batch []*SpanData) error {
	body, err := encode(b.cfg.Resource, batch)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(b.ctx, http.MethodPost, b.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return errors.New("OTLP endpoint answered " + resp.Status)
	}
	return nil
}
