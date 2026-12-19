# ADR 0004: Prometheus metrics written by hand, without client_golang

- **Status:** Accepted
- **Date:** 2026-12-19

## Context

The orchestrator exports the metrics of design §9: model states, load and swap durations, queue depth, VRAM use and reservations, request counts and durations, time to first token, certificate expiry, runtime restarts and GPU utilization, temperature and power. That is about fifteen families of counters, gauges and histograms with low-cardinality labels (catalog ids, HTTP status codes, service names).

The usual library, `prometheus/client_golang` v1.25.0, brings 12 direct and 11 indirect requirements into `go.mod` (protobuf, compression, `prometheus/common` with YAML, x/net, oauth2 and JWT, procfs, x/sys). vramgate's `go.mod` requires only `gopkg.in/yaml.v3` (ADR 0001). Prometheus 3 also rejects a scrape without a valid `Content-Type`, so the format details matter.

## Decision

As planned for M6 (decision 1 of the M6 plan): `internal/metrics` writes the Prometheus text exposition format 0.0.4 itself, in about 200 lines.

- A small registry of counter, gauge and histogram vectors with fixed buckets and sorted label keys.
- `# HELP` and `# TYPE` once per family, samples of a family together, label values escaped (`\`, `"`, newline), `+Inf`, `-Inf` and `NaN` spelled as the format requires, histograms with cumulative `_bucket{le=...}` including `le="+Inf"`, then `_sum` and `_count`.
- `Content-Type: text/plain; version=0.0.4; charset=utf-8`.
- Tests check the output against these rules; the Compose test runs `promtool check metrics` from the pinned Prometheus image against a live scrape.

`/metrics` is served on the orchestrator's mTLS data API, and only the `prometheus` identity may read it (ADR 0003).

## Consequences

- `go.mod` keeps its single requirement, so the SBOM, Renovate updates and govulncheck findings stay small.
- We own the correctness of the format. The `promtool` check in CI catches violations that our own tests could share with our own code.
- No exemplars, native histograms, OpenMetrics or default process and Go runtime collectors. vramgate needs none of them today; a few Go runtime figures can be exported by hand from `runtime/metrics` if wanted.
- Should those features become necessary, switching to client_golang is contained: the metric names and labels are the interface, not the library.

## Alternatives considered

- **client_golang.** The standard choice, with every feature, at the cost of the dependency tree above.
- **OpenTelemetry metrics with a Prometheus exporter.** More dependencies still, and OpenTelemetry is on the post-v1 roadmap for tracing (design §14), not needed for metrics now.
- **A smaller third-party exposition library** (for example VictoriaMetrics/metrics). Fewer dependencies than client_golang, but still a module to trust for what is a short, well-specified text format.
