# ADR 0003: mTLS through sidecars, certificates distributed as files

- **Status:** Accepted
- **Date:** 2026-12-19

## Context

Every hop between components should be mutually authenticated, with identities that can be checked per hop (design §6.2): only Caddy may call LiteLLM, only LiteLLM and Prometheus may call the orchestrator. Leaf certificates last 7 days and must rotate without restarts or dropped connections, including long streaming responses.

Two of the components cannot take part on their own: Caddy cannot hot-reload a client certificate per upstream, and LiteLLM can neither enforce client certificates nor reload its own. Certificates also have to reach each component somehow. Enrollment over the network needs a bootstrap secret per component and an issuing endpoint that is itself an attack surface.

## Decision

As planned for M5 (decisions 4, 5 and 10 of the M5 plan):

- **Issuer.** The orchestrator holds the intermediate CA (root 10 years, intermediate 1 year, ECDSA P-256; the root key can leave the box after `vramgate ca init`). It issues leaves with the SAN URI `spiffe://vramgate/<service>` and a DNS SAN `<service>`, valid 7 days and renewed at two thirds of their lifetime.
- **Distribution as files.** `serve --mtls-issue caddy,litellm` (M6 adds `prometheus`) writes each service's `cert.pem`, `key.pem` and `ca.pem` into a new version directory `<service>/.v<nanos>/` and then swaps the symlink `<service>/current` atomically, so a reader never sees a key that does not match its certificate. Each consumer mounts only its own directory, read-only. There is no network enrollment and no bootstrap token.
- **Loading.** A watcher re-reads `current/` by polling (every 10 s by default, and again when a handshake finds the cached leaf within a minute of expiry). It keeps the last good material when a reload fails. Certificates are taken per handshake (`GetCertificate`, `GetClientCertificate`), so rotation never restarts a process or drops a connection.
- **Sidecars.** `vramgate sidecar` shares a network namespace with Caddy or LiteLLM and proxies at the TCP level: `--server` listeners terminate mTLS and allow named identities, `--client` listeners accept plain connections on loopback only and dial out with the service's certificate and an expected server identity. The component itself talks plain HTTP to `localhost`. The orchestrator terminates mTLS natively. (As built: the sidecar owns the namespace and the component joins it with `network_mode: service:<sidecar>`, so a restart of the component rejoins it; design §6.2.)

## Consequences

- Third-party components need no TLS support or reload logic, and the authorization table of design §6.2 is enforced by our code.
- The trust anchor is the file system: anyone who can write a service's certificate directory can impersonate it. The directories are written only by the orchestrator, and each consumer mounts its own read-only.
- A TCP-level proxy passes SSE and uploads untouched but cannot authorize per HTTP path. Per-path rules (for example `/metrics` only for `prometheus`, M6) live in the orchestrator.
- Polling instead of fsnotify is a recorded deviation from design §6.2: no new dependency, and 10 s is far below the renewal margin of more than two days.
- One more container per wrapped component, built from the same image (ADR 0001).

## Alternatives considered

- **Network enrollment (ACME, SPIRE, step-ca).** Standard and flexible, but it needs bootstrap tokens, an always-on issuing endpoint and, for SPIRE, agents with node attestation: a lot of moving parts for one host.
- **Envoy or another service mesh.** Mature mTLS and rotation, but a large extra component per hop and its own control plane, for six services on one machine.
- **TLS in each component.** Not possible for LiteLLM's client-certificate enforcement, and Caddy and LiteLLM would need restarts to rotate.
