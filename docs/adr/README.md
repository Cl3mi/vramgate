# Architecture decision records

Each record states one decision that is expensive to reverse: the context, the decision, its consequences and the alternatives that were rejected. The design spec ([`docs/design/2026-12-17-vramgate-design.md`](../design/2026-12-17-vramgate-design.md)) describes the whole system; these records explain why it looks the way it does.

The risks these decisions leave are collected in the [threat model](../THREAT_MODEL.md#6-residual-risks); the procedures that operate the result are the [runbooks](../runbooks/README.md).

A record is not edited once accepted. A decision that changes gets a new record that supersedes the old one, and the old one's status says so.

| ADR | Decision | Status |
|---|---|---|
| [0001](0001-single-go-binary.md) | One static Go binary for every vramgate role | Accepted |
| [0002](0002-litellm-for-the-api-product.md) | LiteLLM provides the API product (keys, limits, budgets) | Accepted |
| [0003](0003-sidecar-mtls-with-file-distribution.md) | mTLS through sidecars, certificates distributed as files | Accepted |
| [0004](0004-hand-written-metrics.md) | Prometheus metrics written by hand, without client_golang | Accepted |
| [0005](0005-nvidia-smi-instead-of-nvml.md) | GPU figures from `nvidia-smi`, not NVML through cgo | Accepted |
| [0006](0006-host-pid-namespace-for-learned-vram.md) | The orchestrator shares the host's PID namespace to learn VRAM use | Accepted |
| [0007](0007-docker-socket-proxy-allowlist.md) | Docker access only through a socket proxy with an exact allowlist | Accepted |
| [0008](0008-alertmanager-with-a-webhook-and-its-own-egress.md) | Alertmanager delivers the alerts, through a webhook and a network of its own | Accepted |
| [0009](0009-hand-written-tracing-to-tempo.md) | Traces written by hand in OTLP/JSON, stored in Tempo behind a sidecar | Accepted |
| [0010](0010-docling-for-document-ocr.md) | Document OCR with Docling behind a Mistral-compatible /v1/ocr | Accepted |
| [0011](0011-one-catalog-per-gpu-profile.md) | One catalog per GPU profile, checked against its GPU | Accepted |

New records use the next number, the file name `NNNN-short-title.md`, and the same sections: Context, Decision, Consequences, Alternatives considered.
