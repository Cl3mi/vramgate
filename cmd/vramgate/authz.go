package main

import (
	"fmt"
	"net/http"

	"github.com/Cl3mi/vramgate/internal/pki"
	"github.com/Cl3mi/vramgate/internal/proxy"
)

// The identities the API admits, each to its own paths (design §6.2;
// decision 3 of the M6 plan): /metrics is Prometheus's, every other path
// is the data API and LiteLLM's. Prometheus may not run inference, and
// LiteLLM may not read the metrics.
const (
	identityLiteLLM    = "litellm"
	identityPrometheus = "prometheus"
	metricsPath        = "/metrics"
)

// apiIdentities are the identities --mtls-allow may list: any other could
// pass the handshake but call no path.
var apiIdentities = []string{identityLiteLLM, identityPrometheus}

// authorize admits a request by its path and the identity its connection
// verified in the TLS handshake (the handshake already enforced
// --mtls-allow). In permissive mode a client without a verified identity
// reaches the data API, as the escape hatch intends, but never /metrics.
// Anything refused gets 403 in the OpenAI error format.
func authorize(next http.Handler, mode pki.Mode) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := pki.PeerIdentity(r.Context())
		want := identityLiteLLM
		if r.URL.Path == metricsPath {
			want = identityPrometheus
		}
		if id != want && (id != "" || mode != pki.Permissive || want != identityLiteLLM) {
			who := "a client without a verified identity"
			if id != "" {
				who = "identity " + id
			}
			proxy.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("%s may not call %s (only %s may)", who, r.URL.Path, want))
			return
		}
		next.ServeHTTP(w, r)
	})
}
