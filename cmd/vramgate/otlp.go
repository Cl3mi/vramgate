package main

import (
	"flag"
	"fmt"
	"log/slog"
	"strings"

	"github.com/Cl3mi/vramgate/internal/pki"
	"github.com/Cl3mi/vramgate/internal/trace"
)

// otlpFlags are serve's flags for exporting traces.
type otlpFlags struct {
	endpoint, identity string
}

func (f *otlpFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.endpoint, "otlp-endpoint", "", "OTLP/HTTP endpoint for traces (spans go to <endpoint>/v1/traces); empty turns tracing off. https:// uses mTLS with the orchestrator's leaf; http:// only to a loopback address")
	fs.StringVar(&f.identity, "otlp-identity", "tempo", "identity the https OTLP endpoint must present (the service name of its leaf)")
}

// validate checks the endpoint; mode is serve's --mtls, which an https
// endpoint needs for the client certificate.
func (f *otlpFlags) validate(mode string) error {
	if f.endpoint == "" {
		return nil
	}
	u, err := trace.CheckEndpoint(f.endpoint)
	if err != nil {
		return fmt.Errorf("%w: --otlp-endpoint: %v", errUsage, err) //nolint:errorlint // the usage sentinel is what callers test
	}
	if u.Scheme == "https" && pki.Mode(mode) == pki.Off {
		return fmt.Errorf("%w: an https --otlp-endpoint needs --mtls permissive or required (the client certificate is the orchestrator's leaf)", errUsage)
	}
	if ids, err := pki.ParseServices(f.identity); err != nil || len(ids) != 1 {
		return fmt.Errorf("%w: --otlp-identity must be one service name", errUsage)
	}
	return nil
}

// exporter returns the span exporter, or nil when tracing is off. Its
// drops and failures count in met.
func (f *otlpFlags) exporter(mt *mtlsServer, met *serveMetrics, instance string, log *slog.Logger) (*trace.Batch, error) {
	if f.endpoint == "" {
		return nil, nil
	}
	cfg := trace.BatchConfig{
		Endpoint:  f.endpoint,
		Resource:  trace.Resource{Version: version, Instance: instance},
		OnDrop:    met.spansDropped,
		OnFailure: met.exportFailed,
		Log:       log,
	}
	if strings.HasPrefix(f.endpoint, "https://") {
		if mt.issuer == nil {
			return nil, fmt.Errorf("an https --otlp-endpoint needs mTLS")
		}
		cfg.TLS = pki.ClientConfig(mt.issuer, f.identity, nil)
	}
	return trace.NewBatch(cfg)
}
