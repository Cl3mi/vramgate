<div align="center">

# vramgate

**Run many local AI models on one GPU, behind one OpenAI-compatible API.**

[![CI](https://github.com/Cl3mi/vramgate/actions/workflows/ci.yml/badge.svg)](https://github.com/Cl3mi/vramgate/actions/workflows/ci.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/Cl3mi/vramgate/badge)](https://scorecard.dev/viewer/?uri=github.com/Cl3mi/vramgate)
[![Go](https://img.shields.io/github/go-mod/go-version/Cl3mi/vramgate)](go.mod)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)
[![Milestone](https://img.shields.io/badge/milestones-7%20of%2011%20done-green)](docs/ROADMAP.md)

</div>

<p align="center">
  <img src="docs/assets/demo.gif" alt="A terminal session: vramgate models status, a streamed chat request to the alias chat, a zero-downtime models swap to another model, models status with the learned VRAM, and vramgate doctor" width="944">
  <br>
  <sub>A real session on a GTX 1660 SUPER, recorded with <code>make demo</code>. Model loads are shortened to 2.5 s.</sub>
</p>

vramgate is a small Go orchestrator for teams that have to keep prompts and documents on their own hardware. It packs chat, OCR, embedding, rerank and speech-to-text models into a fixed VRAM budget, loads them when they are asked for, swaps them without dropping a request, and survives its own restarts without reloading anything.

> **Status:** v1 is feature-complete, not yet released. The production profile (vLLM on a ~96 GB GPU) has not run on that hardware yet. See the [roadmap](docs/ROADMAP.md).

## The problem

On a single GPU server:

- **VRAM runs out.** Every model wants a slice, and nothing tracks who holds what.
- **Switching models means downtime.** Restarting a runtime drops every request in flight.
- **Restarts are slow.** Each model pays a cold load again: on the dev GPU, a 1.5B llama.cpp model sends its first token about 90 s after the request that starts it.
- **The supply chain is trusted blindly.** Downloaded weights are rarely verified, and images are rarely pinned.

## Engineering highlights

- **A pure scheduler core.** All decisions come from one function without I/O, `Decide(state, now, event) → actions`. One goroutine owns the state, and workers carry out the actions against Docker. Property-based tests throw random event sequences at the core and check its [invariants](#scheduler-invariants) after every step.
- **Zero-downtime swaps with rollback.** Clients call a stable alias such as `chat`. A swap loads the new model next to the old one, flips the alias atomically and drains the old one. If the new model fails to load, the alias stays where it was.
- **Adoption across restarts.** A restarted gateway picks up its running runtimes in about 70 ms, where a cold load takes about 90 s to the first token. A hash of each container's spec makes sure it never adopts a runtime whose image, arguments or mounts have changed.
- **Learned VRAM.** It measures each runtime's real memory use across its whole process tree, then reserves `max(estimate, measured)`. Idle vLLM models are put to sleep before anything is unloaded, so the next request wakes them in seconds.
- **A verified model supply chain.** Weights are pinned to a Hugging Face commit and checked file by file against the hub's SHA-256. Pickle formats are refused and images are pinned by digest.
- **mTLS with its own CA.** Every hop behind the edge uses SPIFFE-style identities. Leaves last 7 days and are renewed at two thirds of their life, without a restart or a dropped request (tested under load).
- **Hardening tested at runtime.** Every container runs non-root, with a read-only root filesystem and no capabilities. Only the one-shot model download can reach the internet. Docker is reached through a proxy that allows exactly nine API calls. Tests inspect the running containers to prove all of this.
- **Observability that doesn't leak.** It has Prometheus metrics, alert rules with unit tests, and an OpenTelemetry trace for every request. Trace attributes come from a fixed allowlist, so a prompt, response or key never ends up in one. The metrics and the OTLP exporter are hand-written ([ADR 0004](docs/adr/0004-hand-written-metrics.md), [ADR 0009](docs/adr/0009-hand-written-tracing-to-tempo.md)).
- **Signed releases.** Static binaries and a multi-arch image, each with an SBOM, a cosign keyless signature and SLSA provenance.

## Architecture

```text
   clients                                     operator
      │  HTTPS + API key                          │  vramgate models swap …
      v                                           │
   Caddy      TLS, route allowlist, size limits   │
      │  mTLS                                     │
      v                                           │
   LiteLLM    keys, rate limits, budgets          │
      │  mTLS                                     │  Unix socket, audited
      v                                           v
 ┌─ vramgate serve ───────────────────────────────────────────────┐
 │                                                                │
 │   proxy ── Ensure(model) ──> event loop <──> Decide(state, ev) │
 │     │                            │            pure, no I/O     │
 │     │                            v                             │
 │     │                         workers ──> Docker socket proxy  │
 │     │                            │                             │
 └─────┼────────────────────────────┼─────────────────────────────┘
       │  127.0.0.1 only            │  start · stop · sleep · wake
       v                            v
   runtimes on one GPU:   llama.cpp · vLLM · TEI · speaches
```

A request for a model that isn't loaded waits in that model's queue. Meanwhile the scheduler makes room, starts the runtime and waits for it to become healthy, and later requests share the same load. The queues are bounded and the errors are honest: a full queue answers `429`, a timeout `504`, and a model that can never fit fails at once with `503`.

Each model moves through these phases. A model with requests in flight never leaves `ready` until it has drained.

```text
idle ──> loading ──> ready ──> draining ──> unloading ──> idle
                       │ ^
                       v │                       (vLLM with standby)
                 suspending ──> sleeping ──> waking
```

### Scheduler invariants

These hold after every step of every generated event sequence ([rapid](https://github.com/flyingmutant/rapid)):

1. VRAM reservations never exceed the budget.
2. Pinned models are never evicted.
3. A model with requests in flight is never evicted or put to sleep.
4. Requests are admitted only to ready models, and an alias moves only at a swap or a rollback.
5. A failed load always releases its reservation.
6. A model has at most one runtime operation in flight.

## Benchmarks

Measured on a GTX 1660 SUPER (6 GB) with an i5-9400F, using llama.cpp and Q4_K_M models, by `make bench` ([report](docs/benchmarks/dev-gtx1660s.json), [how to run it on your hardware](docs/benchmarks/README.md)). The [reference](docs/reference.md#benchmarks) has every model's figures.

<!-- bench:summary:begin -->
| Measurement | Result |
|---|---:|
| Gateway overhead per request (in-process) | **≈ 0.14 ms** (231 µs vs. 88 µs direct) |
| Cold load to first token, qwen2.5-1.5b-instruct | **88.9 s** |
| Time to first token, loaded | **7.65 ms** |
| Decode speed | **150 tok/s** |
| Alias flip to a resident model | **10.1 ms** |
| Requests dropped during a swap, 8 concurrent streams | **0** |
<!-- bench:summary:end -->

A restarted gateway serves again in **≈ 70 ms with 0 reloads**, adopting its running runtimes (`make e2e-gpu`).

## Quickstart

You need Go 1.27+, plus Docker with the NVIDIA Container Toolkit and CDI.

```bash
make build
./bin/vramgate models pull --catalog catalog/dev.yaml --store .data/models --all
./bin/vramgate serve --catalog catalog/dev.yaml --store .data/models \
  --state .data/state.json --admin-socket .data/admin.sock

curl -s localhost:8090/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model":"chat","messages":[{"role":"user","content":"Hello"}]}'
```

Any OpenAI SDK works. The gateway serves `/v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, `/v1/rerank`, `/v1/audio/transcriptions` and `/v1/ocr` (documents, in Mistral's OCR format), and nothing else. Operators manage it with `vramgate models status | activate | swap | standby | deactivate`, `vramgate health` and `vramgate doctor`; `vramgate catalog check --host` says before a deploy whether a catalog can work on this GPU.

For a shared server, the [Docker Compose stack](deploy/compose/README.md) adds Caddy, LiteLLM, Postgres, the mTLS sidecars, Prometheus, Grafana, Tempo and Alertmanager.

## Testing

You don't need a GPU to test the scheduler. CI runs every layer except the GPU suites on every push.

| Layer | What it proves |
|---|---|
| Unit (`make test`) | Every package, under the race detector |
| Property-based | The six invariants hold over random event sequences |
| Integration | Swaps under load, rollback, adoption, crash recovery, certificate rotation under load |
| Compose (`make compose-test`) | The full stack with fake runtimes: keys, limits, mTLS refusals, no internet egress, container policy, traces with no prompts |
| GPU (`make e2e-gpu`) | Real models: every modality, swap, restart adoption, learned VRAM |

## How it compares

- **[llama-swap](https://github.com/mostlygeek/llama-swap)** starts and stops model servers on demand. You decide which models share the GPU. It doesn't track VRAM.
- **[Ollama](https://github.com/ollama/ollama)** keeps several models loaded while they fit, but only inside its own runtime. vLLM, TEI and speech servers are outside it.
- **[LiteLLM](https://github.com/BerriAI/litellm)** routes requests to model servers but doesn't place them. vramgate uses it for keys and budgets ([ADR 0002](docs/adr/0002-litellm-for-the-api-product.md)) and sits behind it.

vramgate is narrower than these on purpose: one GPU per gateway, Docker only, a hand-written catalog and no web UI.

## Documentation

- [Reference](docs/reference.md): the catalog, CLI, metrics, traces, alerts, security controls, tests and limitations
- [Design spec](docs/design/2026-12-17-vramgate-design.md) and [ADRs](docs/adr/README.md)
- [Threat model](docs/THREAT_MODEL.md) and [`SECURITY.md`](SECURITY.md)
- [Compose setup guide](deploy/compose/README.md) and [runbooks](docs/runbooks/README.md)
- [Roadmap](docs/ROADMAP.md)

**Built with** Go · Docker · llama.cpp · vLLM · TEI · speaches · LiteLLM · Caddy · Prometheus · Grafana · Tempo · GoReleaser · cosign

## License

[Apache-2.0](LICENSE)
