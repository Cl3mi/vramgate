# ADR 0009: Traces written by hand in OTLP/JSON, stored in Tempo behind a sidecar

- **Status:** Accepted
- **Date:** 2026-12-30

## Context

The metrics show distributions: load times, time to first token, request durations. They cannot explain one slow or failed request. Was it queued behind another load? Did it wait for an image pull, a cold load or a wake? Was it the runtime? The scheduler knows each of these, but only as a log line with no link to the request.

OpenTelemetry tracing answers this, with a span per step and the load as a child of the request that caused it. The standard Go SDK and its OTLP exporter bring in about two dozen modules (gRPC, protobuf, the OpenTelemetry contrib packages). That breaks the dependency rule of [ADR 0001](0001-single-go-binary.md) and [ADR 0004](0004-hand-written-metrics.md), which kept the module at one dependency.

Traces also hold request metadata. The stack's rule is that no prompt, response or key is stored anywhere (LiteLLM's spend logs are checked for that). A trace store must not become the exception.

## Decision

- **A hand-written tracer, `internal/trace`.** It covers W3C `traceparent` (version 00) parsing and formatting, spans with an attribute allowlist, and a bounded batch exporter that posts OTLP/HTTP in its JSON encoding to `<endpoint>/v1/traces`. Like the metrics registry, it is a few hundred lines, tested against a golden file and against a real Tempo in `make compose-test`.
- **Attributes from an allowlist only.** Keys are constants in the package. A key outside the list panics in tests and is dropped otherwise. The model name a request gave is recorded only once the catalog has resolved it, because an unknown name is free text.
- **Tracing never costs a request.** Export runs in the background, with a queue of 4096 spans, batches of up to 512 or every 5 seconds, and 10 seconds per POST. When the queue is full or Tempo is down, spans are dropped and counted (`vramgate_trace_spans_dropped_total`, `vramgate_trace_export_failures_total`). At shutdown it flushes for at most 5 seconds.
- **The scheduler's work is part of the request's trace.** A load, wake or image pull is a child of the oldest request waiting for that model. An unload or sleep made for an eviction is a child of the request that needed the room. Work nobody waited for, such as a pinned model's load at startup, a standby or the image prefetch, is a root span.
- **Grafana Tempo 3.1.2 in the Compose stack**, pinned by digest, single binary. It sits on a new internal network, `tracing`, that only Tempo, its sidecar and Grafana share. Spans come in through `tempo-sidecar`: a vramgate sidecar that accepts the orchestrator's identity only and forwards to Tempo's OTLP HTTP receiver. Its name on the control network is `traces`, which is the orchestrator's `--otlp-endpoint`. Grafana queries Tempo's API on the tracing network.
- **Tempo stays small and quiet.** Traces are kept for 24 hours on a 512 MiB tmpfs owned by Tempo's own account (`VRAMGATE_TEMPO_UID`, 64184). Only the OTLP HTTP receiver is on; gRPC listens on Tempo's loopback, there is no gossip listener, and usage reporting is off.
- **Off by default in `serve`, on in Compose.** `--otlp-endpoint` is empty by default. In Compose, `VRAMGATE_OTLP_ENDPOINT` set to empty turns it off. Plain `http://` export is accepted only to a loopback address; anything else needs `https://`, which uses mTLS with the orchestrator's own leaf.

## Consequences

- One request can be followed through queueing, the load or wake it waited for, the evictions made for it, and the runtime call up to its first byte.
- The encoding is ours to keep correct. The golden-file test pins the OTLP/JSON mapping (hex ids, nanoseconds as decimal strings, enum numbers), and the Compose test reads the spans back from Tempo.
- Traces are lost when Tempo restarts and are gone after 24 hours. They are for debugging, not for history; history is in the metrics, which Prometheus now keeps for 400 days.
- Tempo is one more data store. It holds span metadata only: method, route, status, catalog model id, phase, runtime, measured VRAM, error codes and times. The Compose test sends a unique prompt and finds it, the response and the keys in no stored trace.
- One more account to reserve at setup (uid 64184) and one more certificate directory (`certs/tempo`).
- Caddy and LiteLLM add no spans yet. The orchestrator continues an incoming `traceparent`, so they can join the same traces later without changes here. LiteLLM's OpenTelemetry callback logs message content unless told not to, so it needs its own review.

## Alternatives considered

- **The OpenTelemetry Go SDK.** It is complete and standard, but costs two dozen modules and their release churn for the few features used here.
- **Structured logs with a request id and durations.** This adds nothing to install, but gives no timeline and no parent/child link between a request and the load it waited for. It answers "how long" no better than today.
- **Jaeger instead of Tempo.** Jaeger is equally capable for one host. Tempo has a first-party Grafana data source and the same configuration model as the rest of the Grafana stack already shipped.
- **Tempo with its own TLS on the receiver.** This would mean one hop fewer, but certificate rotation would depend on Tempo reloading files. The sidecar pattern is already proven under rotation in `make compose-test`, and keeps Tempo on a network that the control network does not reach.
- **Persistent trace storage on the host.** That means one more directory, owner and size to get right, for data that is only useful for a day.
