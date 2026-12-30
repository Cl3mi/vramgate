<div align="center">

# vramgate

**Run many local AI models on one GPU, behind one OpenAI-compatible API.**

vramgate packs several models into a fixed VRAM budget and loads them on demand. It swaps models without dropping a request and survives its own restarts without reloading a single runtime. Inference data never leaves the machine.

[![CI](https://github.com/Cl3mi/vramgate/actions/workflows/ci.yml/badge.svg)](https://github.com/Cl3mi/vramgate/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/Cl3mi/vramgate?include_prereleases&sort=semver)](https://github.com/Cl3mi/vramgate/releases)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/Cl3mi/vramgate/badge)](https://scorecard.dev/viewer/?uri=github.com/Cl3mi/vramgate)
[![Go](https://img.shields.io/github/go-mod/go-version/Cl3mi/vramgate)](go.mod)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)
[![Milestone](https://img.shields.io/badge/milestones-7%20of%2011%20done-green)](docs/ROADMAP.md)

[Why](#why-vramgate) · [Prior art](#prior-art) · [Features](#features) · [Architecture](#architecture) · [Benchmarks](#benchmarks) · [Quickstart](#quickstart) · [Deployment](#deployment) · [Operations](#operating-the-gateway) · [Observability](#observability) · [Security](#security-model) · [Testing](#testing) · [Documentation](#documentation) · [Roadmap](docs/ROADMAP.md)

</div>

---

<p align="center">
  <img src="docs/assets/demo.gif" alt="A terminal session: vramgate models status, a streamed chat request to the alias chat, a zero-downtime models swap to another model, models status with the learned VRAM, and vramgate doctor" width="944">
  <br>
  <sub>A real session on the GTX 1660 SUPER in host mode, recorded with <code>make demo</code> (<a href="docs/assets/demo/demo.sh">the script</a>, <a href="docs/assets/demo/demo.cast">the cast</a>). Waits for model loads are shortened to 2.5 s; a <code>sed</code> in the command masks the GPU's UUID in <code>doctor</code>'s output.</sub>
</p>

> **Status: v1 feature-complete, not yet released.** All six milestones are done: verified model pulls, hardened runtimes, the VRAM scheduler, every modality (chat, OCR, embeddings, rerank, speech-to-text) on llama.cpp, vLLM, TEI and speaches, a Docker Compose deployment with API keys, rate limits, a TLS edge and self-rotating mTLS between its components, metrics, dashboards and alerts, `vramgate doctor`, a signed release pipeline, a threat model and runbooks. No release has been tagged yet, and the prod profile has not run on prod hardware: `make e2e-prod-gpu` is the acceptance test for it (see [Limitations](#limitations)). The full design is in [`docs/design/2026-12-17-vramgate-design.md`](docs/design/2026-12-17-vramgate-design.md).

## Why vramgate

Companies that must keep prompts and documents in-house end up running local models on a single GPU server, and they hit the same problems:

- **VRAM is the scarce resource.** A chat model, an embedder and a speech model each want their own slice, and nobody tracks who holds what until something runs out of memory.
- **Switching models means downtime.** Restarting a runtime with a new model drops every request in flight.
- **Restarts are expensive.** Restarting the gateway kills its runtimes, and every model pays a cold load again, roughly a minute per model on the development GPU.
- **Supply chain.** Weights downloaded from a hub are rarely verified, and runtime images are rarely pinned.

vramgate is a small Go orchestrator that owns these problems. Its scheduler core is pure and property-tested, the scheduler goroutine is the only one that changes state, and every load, eviction and swap follows written invariants.

## Prior art

Three widely used projects cover parts of this. vramgate builds on one of them and differs from the other two in scope.

- **[llama-swap](https://github.com/mostlygeek/llama-swap)** is a Go proxy in front of local OpenAI-compatible servers, llama.cpp's `llama-server` first and others such as vLLM. Each model is a command in a YAML file. A request for another model stops the running server and starts the one that serves it, a `ttl` unloads idle models, and a `matrix` lets chosen sets of models run at the same time. Servers run as processes, or as containers through `cmd` and `cmdStop`. Which models may share the GPU is the operator's configuration: it does not account for VRAM.
- **[Ollama](https://github.com/ollama/ollama)** runs the models itself, with llama.cpp among its backends, and pulls them from its own library by name. It keeps several models loaded while they fit in VRAM (`OLLAMA_MAX_LOADED_MODELS`), unloads idle ones after `keep_alive` (5 minutes by default), queues requests, and serves its own REST API and a subset of the OpenAI API. It is one runtime: servers such as vLLM, TEI or faster-whisper are outside it.
- **[LiteLLM](https://github.com/BerriAI/litellm)** is a Python SDK and an AI gateway that calls 100+ providers in the OpenAI format, with virtual keys, spend tracking, rate limits, budgets, load balancing and fallbacks. It routes requests to model servers, Ollama and vLLM among them, but does not start, stop or place them. vramgate's Compose stack uses LiteLLM for exactly that API product ([ADR 0002](docs/adr/0002-litellm-for-the-api-product.md)) and sits behind it.

What vramgate adds:

- **VRAM-budget scheduling across runtimes and modalities.** One scheduler packs llama.cpp, vLLM, TEI and speaches models (chat, OCR, embeddings, rerank, speech-to-text) into a budget. It reserves the larger of the catalog estimate and the VRAM it measured, evicts the least recently used idle model or puts a vLLM model to sleep, and refuses at once what can never fit.
- **Swaps with rollback behind stable aliases.** Clients call `chat`. `models swap` loads the new model beside the old one when both fit, flips the alias atomically, drains the old one, and keeps or reloads the old one if the new one fails. A restarted gateway adopts its running runtimes instead of reloading them.
- **A verified model supply chain.** Weights are pinned to a Hugging Face commit and checked file by file against the hub's SHA-256, pickle formats are refused, and runtime images are pinned by digest.
- **mTLS with rotation.** Its own CA issues 7-day certificates and renews them at two thirds of their life; sidecars give Caddy and LiteLLM mutual TLS that rotates without restarts.
- **Hardened containers.** Every service and runtime runs non-root on a read-only root filesystem without capabilities, no component but the one-shot model download has internet access (Caddy's edge network included), and Docker is reached only through an allowlisting proxy. Tests inspect the running containers.

What it does not do: more than one GPU per gateway, backends other than Docker, a model library (catalog entries are written by hand), or a web UI. It is also much younger and far less used than any of the three.

## Features

| | Feature | What it does |
|:-:|---|---|
| ✅ | **VRAM-budget scheduling** | Keeps several models resident at once inside a budget (GPU total minus a safety margin). Evicts the least recently used *idle* on-demand model when room is needed. |
| ✅ | **Pinned and on-demand models** | Pinned models are loaded first and never evicted. On-demand models load on their first request, and concurrent requests share that one load. |
| ✅ | **Learned VRAM** | Measures each runtime's real memory use over its whole process tree with `nvidia-smi`, persists it, and reserves `max(estimate, learned)` from then on. |
| ✅ | **Zero-downtime swaps** | `models swap chat A B` loads B beside A, flips the alias atomically and drains A, so no request is dropped. Without room it drains first and holds requests. A failed load rolls back. |
| ✅ | **Stable aliases** | Clients call `chat`, not `qwen2.5-1.5b-instruct@91cad51`. The catalog sets the defaults, and swaps persist. |
| ✅ | **Adoption across restarts** | A restarted gateway adopts healthy running runtimes in milliseconds. A content hash of the container spec makes sure it never adopts a runtime whose image, args or mounts changed. |
| ✅ | **Crash recovery** | A reconciler detects runtimes that crashed or vanished. Pinned models reload with backoff, and repeated failures open a circuit breaker. |
| ✅ | **Bounded queues, honest errors** | Per-model `max_queue` (`429`) and `queue_timeout` (`504`). A model that can never fit fails at once with `503` + `Retry-After`, never by waiting forever. Errors use the OpenAI schema. |
| ✅ | **Unbuffered streaming** | SSE responses pass straight through. A client disconnect cancels the request upstream. |
| ✅ | **Verified model supply chain** | Hugging Face repos pinned to a commit, images pinned by digest, every file checked against the hub's SHA-256, only allowlisted weight formats accepted, resumable atomic pulls. |
| ✅ | **Hardened runtimes** | Non-root, read-only root filesystem, all capabilities dropped, `no-new-privileges`, pid and memory limits, read-only model mounts, loopback-only ports, offline runtimes. |
| ✅ | **Audited admin plane** | Admin commands reach the gateway only through a `0660` Unix socket. Every action is logged with the caller's uid. |
| ✅ | **Every modality** | Chat and OCR (llama.cpp on the dev GPU, vLLM on prod), embeddings and rerank (TEI), speech-to-text (speaches), each on its OpenAI-style endpoint. Rerank speaks the Cohere format that LiteLLM sends. |
| ✅ | **Route allowlist** | Only five endpoints reach a runtime, and only a model of the matching modality: `404` for anything else, `400` for an embedder on `/v1/chat/completions`. Runtime admin endpoints (vLLM's `/sleep`, speaches' model downloads) are unreachable. |
| ✅ | **Warm standby** | vLLM models with `standby_mib` sleep instead of unloading: eviction puts idle models to sleep first, `models standby` does it on demand, and the next request wakes the model in seconds instead of a cold load. |
| ✅ | **One GPU operation at a time** | Loads, unloads, sleeps and wakes run one after another, because vLLM sizes its KV cache from the memory it finds free while it starts. |
| ✅ | **API keys and limits** | LiteLLM virtual keys with per-key model allow-lists, RPM/TPM limits and budgets (charged at the catalog's per-model prices), usage logged in Postgres without prompts or responses. Its model list is rendered from the catalog (`vramgate litellm-config`), so a swap changes no LiteLLM config. |
| ✅ | **TLS edge and isolated networks** | Caddy terminates TLS and forwards only the eight API routes, with size limits, optionally only from allowed client addresses. Runtimes, LiteLLM and Postgres sit on internal networks without internet access, and the orchestrator reaches Docker only through a socket proxy that allows exactly the calls it makes. |
| ✅ | **Self-rotating internal mTLS** | Caddy → LiteLLM → orchestrator is mutual TLS with SPIFFE-style identities and a per-hop allow-list. The orchestrator runs its own CA and renews every certificate at two thirds of its 7-day life; sidecars give Caddy and LiteLLM mTLS and pick up new certificates without a restart or a dropped request (tested under load). `vramgate health` warns before anything expires. |
| ✅ | **Metrics, dashboards and alerts** | `/metrics` for Prometheus only (mTLS, per-path authorization), scraped by the Compose stack's Prometheus with a self-rotating client certificate; a provisioned Grafana dashboard behind a loopback-only listener; alert rules unit-tested with `promtool`, delivered by Alertmanager to a webhook (or any receiver it supports), with a watchdog for a dead man's switch. |
| ✅ | **Request tracing** | One OpenTelemetry trace per request: queue wait, the image pull, load or wake it waited for, the evictions made for it, and the runtime call up to its first byte. Spans go over mTLS to Grafana Tempo in the Compose stack, carry metadata from a fixed allowlist (never a prompt, response or key), and are dropped rather than slow a request when Tempo is down. |
| ✅ | **Hardening tested at runtime** | The compose test inspects every running container against the policy and shows that no component but the one-shot model download reaches the internet (TCP and DNS), Caddy's namespace on the edge network included. |
| ✅ | **Signed releases** | A tag builds static binaries and a multi-arch image with GoReleaser, each with an SBOM, a cosign keyless signature and SLSA build provenance ([verifying a release](SECURITY.md#verifying-a-release)). |
| ✅ | **Operator documentation** | A [threat model](docs/THREAT_MODEL.md), [runbooks](docs/runbooks/README.md) for every alert and routine task, and [ADRs](docs/adr/README.md) for the decisions that are expensive to reverse. |

## Architecture

vramgate is one static Go binary. Requests enter through an OpenAI-compatible reverse proxy. One event loop owns all scheduling state and runs it through a pure decision function, `Decide(state, now, event) → actions`. Background workers carry out the resulting actions against Docker.

```mermaid
flowchart LR
    client(["Clients<br/>OpenAI SDKs, curl, apps"])
    operator(["Operator<br/>vramgate models …"])

    subgraph gw["vramgate serve · one Go binary"]
        direction TB
        proxy["Reverse proxy<br/>OpenAI API · SSE passthrough"]
        loop["Manager event loop<br/>single owner of all state"]
        core["Pure scheduler core<br/>Decide(state, event) → actions"]
        recon["Reconciler<br/>adopt · detect crashes"]
        admin["Admin API<br/>Unix socket 0660 · audit log"]
        statefile[("state.json<br/>modes · aliases · learned VRAM")]
        proxy -- "Ensure(model) / Release" --> loop
        loop <--> core
        recon --> loop
        admin --> loop
        loop -- "atomic write" --> statefile
    end

    subgraph host["GPU host"]
        docker["Docker Engine"]
        smi["nvidia-smi"]
        rt1["llama.cpp runtime<br/>model A"]
        rt2["llama.cpp runtime<br/>model B"]
    end

    client -- "HTTP :8090" --> proxy
    operator --> admin
    loop -- "start · stop · inspect" --> docker
    loop -- "measure VRAM" --> smi
    docker --- rt1 & rt2
    proxy -- "127.0.0.1 only" --> rt1 & rt2
```

Deployed with Docker Compose ([`deploy/compose`](deploy/compose/README.md)), vramgate sits behind Caddy and LiteLLM, on the networks of [design §3.2](docs/design/2026-12-17-vramgate-design.md#32-networks):

```mermaid
flowchart LR
    client(["Clients<br/>API key"])
    admin(["Admin<br/>SSH tunnel"])

    subgraph edge["edge"]
        caddy["Caddy<br/>TLS · route allowlist · size limits"]
    end
    subgraph control["control (internal)"]
        litellm["LiteLLM<br/>keys · limits · budgets"]
        pg[("Postgres<br/>keys · spend logs")]
        vg["vramgate serve<br/>mTLS · CA · issues leaves"]
        prom["Prometheus<br/>scrape · alert rules"]
    end
    subgraph grafananet["grafana (internal)"]
        graf["Grafana<br/>dashboard"]
    end
    subgraph alerting["alerting (internal)"]
        am["Alertmanager<br/>webhook"]
    end
    subgraph runtime["runtime (internal)"]
        rts["runtime containers"]
    end
    subgraph dockerapi["docker-api (internal)"]
        sp["socket proxy<br/>allowlist"]
    end

    client -- "HTTPS :443" --> caddy
    admin -- "127.0.0.1:4001 · :13000" --> caddy
    caddy --> graf --> prom
    caddy == "mTLS (sidecars)" ==> litellm
    litellm == "mTLS (sidecar)" ==> vg
    litellm --> pg
    prom == "mTLS /metrics" ==> vg
    prom --> am -- "alert-egress" --> receiver(["alert receiver"])
    vg --> rts
    vg --> sp --> docker["Docker Engine"]
```

The hops behind the edge are mutual TLS: Caddy and LiteLLM each get a `vramgate sidecar` in their network namespace and speak plain HTTP only on their own loopback, and the orchestrator serves its API with mTLS itself: the data API to LiteLLM only, `/metrics` to Prometheus only ([design §6.2](docs/design/2026-12-17-vramgate-design.md#62-mtls-between-components)). Grafana is reached through Caddy on the host's loopback, like LiteLLM's admin API, on a network of its own that only Prometheus and Caddy share. The edge network does not masquerade and Caddy's namespace resolves no public names, so Caddy cannot reach the internet either: a connection out gets no answer (packets with its private source address still leave, one way: [Residual risks](deploy/compose/README.md#residual-risks)).

### How a request is served

A request for a model that isn't loaded yet waits in that model's queue while the scheduler makes room and starts the runtime. Later requests reuse the same load.

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant P as Proxy
    participant L as Event loop
    participant K as Core (Decide)
    participant D as Docker
    participant R as Runtime

    C->>P: POST /v1/chat/completions (model: chat)
    P->>L: Ensure("chat")
    L->>K: Request event
    K-->>L: Evict LRU idle model (if needed), Load model
    L->>D: start container (pinned image, read-only model mount)
    loop until healthy or load_timeout
        L->>R: GET /health
    end
    L->>L: measure VRAM, persist learned figure
    L->>K: Loaded event
    K-->>L: admit request (in-flight +1)
    L-->>P: endpoint
    P->>R: proxied request
    R-->>C: streamed tokens (SSE, unbuffered)
    P->>L: Release (in-flight −1)
```

### Model lifecycle

Each model moves through these phases. While any request is in flight, a model can't leave `ready`: eviction and swaps drain it first.

```mermaid
stateDiagram-v2
    direction LR
    [*] --> idle
    idle --> loading: first request · pinned · swap target
    loading --> ready: health check passes
    loading --> idle: load error (retry later)
    loading --> failed: breaker opens (3 failures in 5 min)
    ready --> draining: evict · swap away · deactivate
    draining --> unloading: in-flight reaches 0 or drain timeout
    unloading --> idle: container removed
    ready --> idle: runtime crashed or vanished
    failed --> idle: breaker window expires
    ready --> suspending: evict · models standby (vLLM, idle)
    suspending --> sleeping: asleep, holds standby_mib
    suspending --> unloading: sleep failed
    sleeping --> waking: request · pin · swap target
    waking --> ready: awake
    waking --> idle: wake failed (counts as a crash)
    waking --> failed: wake failure opens the breaker
    sleeping --> idle: runtime crashed while asleep
    ready --> failed: crash opens the breaker
    sleeping --> failed: crash opens the breaker
    sleeping --> unloading: evict · deactivate
```

Standby only applies to runtimes that can sleep (vLLM with `standby_mib` in the catalog). When the scheduler needs room it first puts idle on-demand models to sleep, least recently used first, then unloads sleeping models, then ready ones. Pinned models never sleep.

### Zero-downtime swap

`vramgate models swap chat qwen-1.5b qwen-0.5b` picks its strategy from the free VRAM. The alias moves only when the new model is ready, and a failed load leaves it on the old model.

```mermaid
sequenceDiagram
    participant O as Operator
    participant G as vramgate
    participant A as Model A (old)
    participant B as Model B (new)

    O->>G: models swap chat A B
    alt B fits next to A
        G->>B: load
        Note over A: keeps serving every request
        B-->>G: ready
        G->>G: flip alias chat → B (atomic)
        G->>A: drain, then unload
        Note over O,B: zero downtime
    else not enough VRAM
        G->>A: drain (new requests for chat are held)
        G->>A: unload
        G->>B: load
        B-->>G: ready
        G->>G: flip alias, release held requests
    end
    opt B fails to load
        G->>A: reload A, alias stays on A (rollback)
    end
```

### Scheduler invariants

The core is checked with property-based tests ([rapid](https://github.com/flyingmutant/rapid)). Each run starts by adopting a random set of running runtimes. It then generates a random sequence of events (requests, cancellations, completions, load, unload, sleep and wake results, crashes, mode changes, standby calls, swaps and clock ticks), and these invariants must hold after every step:

1. The sum of VRAM reservations never exceeds the budget. A sleeping model holds exactly its `standby_mib`, a waking one its full need.
2. Pinned models are never evicted.
3. A model with requests in flight is never evicted or put to sleep.
4. Requests are admitted only to ready models, and an alias changes only at a swap flip or a rollback.
5. Every failed load releases its reservation.
6. A model has at most one runtime operation (load, unload, sleep, wake) outstanding.

## Benchmarks

Every number below was measured on the development machine: a **GTX 1660 SUPER (6 GB)** with an **Intel i5-9400F** and llama.cpp `server-cuda` images, using the dev catalog's Q4_K_M models. Each row says how to reproduce it.

| Measurement | Result | How |
|---|---:|---|
| Gateway overhead per request | **≈ 0.14 ms** (216 µs vs. 77 µs direct) | `go test -run '^$' -bench GatewayOverhead -count 6 ./test/integration` |
| Restart `serve` → serving again | **≈ 70 ms, 0 reloads** | `make e2e-gpu`, "restart adopts the running runtime" |
| Cold load the same model would cost instead | 50–56 s | `make e2e-gpu`, `load_seconds` in the log |
| Alias flip to an already-resident model | **8 ms** | `make e2e-gpu`, `models swap` output |
| Requests dropped during a swap under load | **0** of all requests from 8 concurrent streaming clients | `go test -run SwapUnderLoad ./test/integration` |

**Measured VRAM footprint** (learned from the runtime's process tree, `--ctx-size 4096`):

| Model | Catalog estimate | Measured | Cold load |
|---|---:|---:|---:|
| Qwen2.5-0.5B-Instruct Q4_K_M | 1024 MiB | 540 MiB | 55.6 s |
| Qwen2.5-1.5B-Instruct Q4_K_M | 2048 MiB | 1198 MiB | 50.0 s |

Notes:
- **Overhead.** The gateway-overhead benchmark runs in-process against a fake runtime that answers instantly, so it isolates what vramgate adds: alias resolution, admission through the event loop, and one extra HTTP hop. Against a real model's response time of tens to thousands of milliseconds, 0.14 ms is noise.
- **Cold loads.** The 50–56 s cold loads on this card are dominated by runtime start-up, not by reading the weights. A fresh llama.cpp runtime's first request waits as well: measured against the runtime directly, without vramgate, Qwen2.5-0.5B sent its first token 58 s after `/health` turned ready (51 s after the start) and then paused 16 s mid-stream, while the second request answered in 27 ms. A likely cause is CUDA's kernel cache not surviving between containers (not confirmed). That cost is exactly what adoption avoids on every gateway restart.
- **Reservations stay conservative.** The scheduler reserves `max(estimate, learned)`, so a model that uses less than its estimate still reserves the estimate. Tighten `vram_estimate_mib` in the catalog to pack more models.

## Quickstart

**Requirements:** Go 1.27+, Docker with the NVIDIA Container Toolkit and CDI enabled (`docker info` lists `nvidia.com/gpu=all` under CDI devices).

```bash
make build
./bin/vramgate models pull --catalog catalog/dev.yaml --store .data/models --all
./bin/vramgate serve --catalog catalog/dev.yaml --store .data/models \
  --state .data/state.json --admin-socket .data/admin.sock
```

Then talk to it like any OpenAI endpoint. `chat` is an alias from the catalog; concrete model ids work too:

```bash
curl -s localhost:8090/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model":"chat","messages":[{"role":"user","content":"Hello"}]}'
```

```python
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8090/v1", api_key="unused")
for chunk in client.chat.completions.create(
    model="chat", messages=[{"role": "user", "content": "Hello"}], stream=True
):
    print(chunk.choices[0].delta.content or "", end="")
```

The other modalities use their own endpoints, with the dev catalog's aliases:

```bash
curl -s localhost:8090/v1/embeddings -H 'Content-Type: application/json' \
  -d '{"model":"embed","input":"hello"}'
curl -s localhost:8090/v1/rerank -H 'Content-Type: application/json' \
  -d '{"model":"rerank","query":"capital of France?","documents":["Berlin is in Germany.","Paris is in France."]}'
curl -s localhost:8090/v1/audio/transcriptions -F file=@speech.wav -F model=asr
```

OCR is a vision model behind `/v1/chat/completions` (`"model":"ocr"`, the image as an `image_url` content part). These are the only endpoints the gateway forwards:

| Endpoint | Serves | Body |
|---|---|---|
| `POST /v1/chat/completions` | chat, ocr | JSON |
| `POST /v1/completions` | chat | JSON |
| `POST /v1/embeddings` | embed | JSON |
| `POST /v1/rerank` | rerank | JSON (Cohere format) |
| `POST /v1/audio/transcriptions` | asr | multipart, up to `--max-upload-mib` (25) |

The first request for a model starts its runtime container. The very first request also pulls the runtime image (several GB) outside the model's load timeout, so it can take a while.

## Deployment

For a shared server, run the Docker Compose stack in [`deploy/compose`](deploy/compose/README.md): Caddy (TLS), LiteLLM (API keys, limits), Postgres, the orchestrator, mTLS sidecars, a Docker socket proxy, Prometheus and Grafana, every container non-root on a read-only root filesystem. In short:

```bash
make image                                  # the orchestrator image, vramgate:local
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin vramgate
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin vramgate-ca   # the CA tool
sudo install -d -o vramgate -g vramgate -m 0755 /srv/vramgate /srv/vramgate/models
sudo install -d -o vramgate -g vramgate -m 0700 /srv/vramgate/certs /srv/vramgate/certs/caddy /srv/vramgate/certs/litellm \
  /srv/vramgate/certs/prometheus /srv/vramgate-prometheus   # Prometheus' TSDB, outside the data directory
sudo install -d -o vramgate-ca -g vramgate -m 0750 /srv/vramgate/pki
sudo install -d -o vramgate-ca -g vramgate-ca -m 0700 /srv/vramgate-ca-root   # the root CA key, outside the data directory
sudo install -d -o vramgate -g vramgate -m 0750 /run/vramgate
cd deploy/compose
cp .env.example .env                        # then edit: data, root key and Prometheus directories, both accounts' uid/gid, Docker group, catalog
./init-secrets.sh && ./gen-dev-cert.sh      # or install the company certificate in tls/
docker compose --profile tools run --rm ca            # the internal CA, once
# then move /srv/vramgate-ca-root's contents and secrets/ca_root_passphrase off the machine (setup guide, step 6)
docker compose --profile tools run --rm pull --all    # every model of the configured catalog
docker compose up -d --wait
```

Keys are created through LiteLLM's key API on the admin listener (host loopback only, reached through an SSH tunnel):

```bash
MASTER_KEY=$(cat secrets/litellm_master_key)
curl -s http://127.0.0.1:4001/key/generate -H "Authorization: Bearer $MASTER_KEY" \
  -H 'Content-Type: application/json' -d '{"models":["chat","embed"],"rpm_limit":60}' | jq -r .key
```

Grafana is on `127.0.0.1:13000` the same way (user `admin`, password in `secrets/grafana_admin_password`). The setup guide covers certificates, the internal CA (the root key and its passphrase off the machine, renewing the intermediate, the permissive escape hatch), observability (Grafana, Prometheus, the alert rules), upgrading from M4 and M5, pulling models, key limits and budgets, adding catalog entries, secret rotation and the remaining risks.

### The catalog

Everything the gateway may run is declared in a versioned catalog. Weights are pinned to a commit and images to a digest:

```yaml
version: 1
aliases:
  chat: qwen2.5-1.5b-instruct          # stable role name → model id
models:
  - id: qwen2.5-1.5b-instruct
    modality: chat
    runtime: llamacpp
    image: ghcr.io/ggml-org/llama.cpp:server-cuda@sha256:bd2da299…
    source:
      repo: Qwen/Qwen2.5-1.5B-Instruct-GGUF
      revision: 91cad51170dc346986eccefdc2dd33a9da36ead9
      include: [qwen2.5-1.5b-instruct-q4_k_m.gguf]
    vram_estimate_mib: 2048
    args: [--ctx-size, "4096", --jinja] # --jinja: the chat template, for tool calls
    max_input_tokens: 3072              # optional: what clients may send and ask for,
    max_output_tokens: 1024             #   at most --ctx-size together
    load_timeout: 3m                    # queue_timeout defaults to load_timeout + 1m
    # memory_mib: 16384                 # optional container RAM limit (default 16 GiB)
    # price: {input_per_mtok: 0.10, output_per_mtok: 0.40}   # optional, for LiteLLM budgets
```

`memory_mib` caps the runtime container's host RAM. vLLM models with `standby_mib` need more than the default (see [Limitations](#limitations)). For vLLM the gateway rewrites `model` to the served name, so aliases work everywhere.

`max_input_tokens` and `max_output_tokens` go into LiteLLM's `model_info` with the runtime as `provider` and `region: on-premise`, which clients read from `/v1/model/info` to size their prompts (a client that finds none guesses, often more than the model takes); the catalog refuses sizes that add up to more than the context `--ctx-size` or `--max-model-len` sets. An alias gets the smallest sizes of its modality. `locked_aliases` lists aliases that a swap may not move and whose swap in the state file is ignored: `embed` in both catalogs, because another embedding model means re-indexing every document behind a search index. `allow_pickle: true` accepts pickle weights (`pytorch_model.bin`), which can run code when the runtime loads them; the prod catalog needs it for bge-m3, which has no safetensors weights, and the hash check against the pinned commit still applies.

`price` is what LiteLLM charges a virtual key for each request, in the unit of the keys' `max_budget`; without it a model costs 0 and budgets never run out. Chat and OCR models take `input_per_mtok` and `output_per_mtok` (per million tokens), embedding models `input_per_mtok`, rerank models `per_query`, ASR models `per_audio_second` (LiteLLM measures the upload). An alias costs, field by field, the most of any model of its modality, because a swap can point it at any of them without a new LiteLLM config.

See [`catalog/dev.yaml`](catalog/dev.yaml) for the complete development catalog, and [`catalog/prod.yaml`](catalog/prod.yaml) for a ~96 GB GPU (vLLM chat and OCR with standby, TEI, speaches large-v3).

## Operating the gateway

The running gateway is managed through its admin socket. Add `--admin-socket .data/admin.sock` right after the subcommand (`vramgate models swap --admin-socket .data/admin.sock chat a b`) when you run unprivileged, as in the quickstart:

| Command | Effect |
|---|---|
| `vramgate models status` | Per-model mode, phase (including the sleep phases `suspending`, `sleeping` and `waking`), reserved/needed/learned VRAM, the STANDBY column (VRAM a sleeping model keeps), in-flight and queued requests; alias table; budget use. |
| `vramgate models activate <id>…` | Pin models: load them now and never evict them. `--on-demand` makes them evictable instead. |
| `vramgate models swap <alias> <from> <to>` | Point an alias at another model, with zero downtime when both fit, and roll back on failure. |
| `vramgate models standby <id>…` | Put idle on-demand models to sleep now (vLLM, `standby_mib`). They keep only their standby VRAM; the next request wakes them. |
| `vramgate models deactivate <id>… \| --all` | Drain, unload and disable. Persistent: a disabled model isn't served, not even on demand, until it is activated again. |
| `vramgate models list` | Catalog models and whether they're pulled. |
| `vramgate models gc --catalog <file>` | Removes from the store (`--store`) what no model of that catalog references: old revisions, dropped models, their hub views, leftovers of interrupted pulls and crashed hub-view builds (nothing while a pull of that model runs). `--dry-run` only lists them. It reads the store, not the gateway: run it with the catalog the gateway serves. |
| `vramgate health` | Aggregate health (`ok`, `degraded` or `failing`) with reasons and certificate expiry; exits 0, 1 or 2. |
| `vramgate doctor` | Checks the host: NVIDIA driver, CUDA version, the container toolkit's CDI spec, Docker (`--docker-host`), free disk in `--store`, the CA (`--pki-dir`) and published leaves (`--mtls-certs-dir`), the catalog (`--catalog`), its runtime images present locally, and the running gateway's health (`--admin-socket`). The clock is compared with `--time-url` only with `--online`. Each check prints `ok`, `warn`, `fail` or `skip` with a fix; exits 0, 1 (a warning) or 2 (a failure). |
| `vramgate ca init\|status\|renew-intermediate` | mTLS CA: create the intermediate in `--pki-dir` and the root key in `--root-dir` (outside it, and outside `--data-dir` if given), each key with its own passphrase (`--passphrase-file`, `--root-passphrase-file`; files only), show expiry and where the root key is (exit 1 under 30 days or with the root key in `--pki-dir`), or issue a new intermediate with the root key. |
| `vramgate sidecar` | mTLS proxy for a component that can't do mTLS: `--server <listen>=<upstream>:<ids>` in front of it, `--client <listen>=<upstream>:<id>` (loopback) for its outbound calls; certificates from `--certs`, reloaded without restarts. |

Example `models status` from the smoke test:

```text
MODEL                  MODE       PHASE  RESERVED  NEED  LEARNED  STANDBY  IN-FLIGHT  QUEUED  REASON
qwen2.5-0.5b-instruct  on-demand  ready  1024      1024  540      -        0          0
qwen2.5-1.5b-instruct  on-demand  ready  2048      2048  1198     -        0          0

VRAM reserved 3072 of 5632 MiB
alias chat -> qwen2.5-1.5b-instruct
```

**Restarts and adoption.** Stopping `serve` leaves loaded runtimes running, and the next start adopts them. A vLLM runtime found asleep is adopted asleep, holding its `standby_mib`, and the next request wakes it (a pinned one is woken at once). Runtimes carry a `vramgate.spec` label: a hash of the container spec (image, args, env, mounts, port). On start, a running runtime whose spec no longer matches the catalog is removed and reloaded when next needed, not adopted. Runtimes from before this check carry no label and reload once. Runtimes are also labelled with `--instance`, so two gateways on one Docker daemon leave each other's containers alone. `models deactivate --all` is the full stop.

**Configuration notes.**
- Docker is reached via `DOCKER_HOST` or `--docker-host` (default `unix:///var/run/docker.sock`).
- The VRAM budget is the GPU total from `nvidia-smi` minus `--vram-margin-mib`, or set explicitly with `--vram-budget-mib`.
- The defaults (`/var/lib/vramgate/models`, `/var/lib/vramgate/state.json`, `/run/vramgate/admin.sock`) need root. Unprivileged users pass `--store`, `--state` and `--admin-socket`.
- Flags come before positional arguments, and stray arguments are rejected.
- Downloads honour `HTTPS_PROXY`, `NO_PROXY` and `SSL_CERT_FILE`. Runtime traffic never uses the proxy.

### Metrics

`GET /metrics` serves Prometheus metrics in the text format. With mTLS it is on the API listener for the identity `prometheus` only (the data API is for `litellm` only; anything else gets `403`); with `--mtls off` it is on the loopback health listener (`--health-listen`). Model labels are catalog ids.

| Metric | Labels |
|---|---|
| `vramgate_model_state` (1 for the current phase) | `model`, `state` |
| `vramgate_queue_depth` | `model` |
| `vramgate_vram_bytes` (totals have `model=""`) | `kind` (`budget`, `reserved`, `used`), `model` |
| `vramgate_requests_total` | `model`, `code`, `reason` (the OpenAI error code vramgate answered, `upstream_error` for a runtime's error status, `""` on success) |
| `vramgate_admissions_total` (requests that reached the scheduler) | `model`, `phase` (on arrival: `ready`, `idle` for a cold load, `sleeping` for a wake, `loading`, `waking`, …) |
| `vramgate_queue_wait_seconds` (arrival to admission, loads and wakes included) | `model` |
| `vramgate_model_exits_total` (unloads and sleeps; crashes are in `vramgate_runtime_restarts_total`) | `model`, `action` (`unload`, `sleep`), `reason` (`evicted`, `disabled`, `swap`, `standby`, `sleep_failed`, `startup`) |
| `vramgate_evictions_total` | `model` (evicted), `by` (the model whose load or wake needed the room) |
| `vramgate_model_mode` (1 for the current mode) | `model`, `mode` (`pinned`, `on-demand`, `disabled`) |
| `vramgate_build_info` (1) | `version`, `goversion` |
| `vramgate_trace_spans_dropped_total`, `vramgate_trace_export_failures_total` | |
| `vramgate_request_duration_seconds`, `vramgate_ttft_seconds` (streams) | `model` |
| `vramgate_model_load_seconds` | `model` |
| `vramgate_swap_seconds` | `alias` |
| `vramgate_runtime_restarts_total` | `model` |
| `vramgate_cert_expiry_seconds` (seconds left), `vramgate_cert_warning_seconds` (seconds left at which health turns `degraded`) | `service` |
| `vramgate_health_status` (1 for the current status) | `status` |
| `vramgate_gpu_utilization_ratio`, `vramgate_gpu_temperature_celsius`, `vramgate_gpu_power_watts` | |
| `vramgate_gpu_memory_bytes` | `kind` (`used`, `total`) |

### Observability

**Prometheus and Grafana.** The Compose stack runs both on internal networks, without internet access: Prometheus on the control network, where it scrapes the orchestrator, and Grafana on a network of its own (`vramgate-grafana`) that only Prometheus and Caddy share ([setup guide, Observability](deploy/compose/README.md#observability)). Prometheus scrapes `/metrics` every 15 s over mTLS with a leaf the orchestrator issues and renews like the sidecars'; it reads the files on every scrape, so rotation needs no restart (checked with one-minute leaves). Grafana's provisioned dashboard covers health, GPU and VRAM, models, requests, latency and time to first token, queues, the phase requests found on arrival, why models were unloaded or put to sleep, error reasons and certificates, and has every phone-home feature off. Prometheus keeps 400 days (or 10 GB): enough for trends over a year, such as how often a model is evicted or how many requests wait for a cold load. Neither publishes a port of its own: Grafana is reached through an SSH tunnel to Caddy's listener on the host's loopback, with the admin password from `secrets/grafana_admin_password`, and Prometheus through Grafana's Explore view.

```bash
ssh -N -L 13000:127.0.0.1:13000 gpu-host      # then http://localhost:13000, user admin
```

**Traces.** With `serve --otlp-endpoint` set (on by default in Compose), the orchestrator records a trace per API request and exports it over OTLP/HTTP (JSON) in batches ([ADR 0009](docs/adr/0009-hand-written-tracing-to-tempo.md)):

| Span | Parent | What it shows |
|---|---|---|
| `POST /v1/...` | the client's `traceparent`, or none | method, route, status, body size, model (the name asked for and the catalog id), `error.type` |
| `vramgate.admit` | the request | the phase the model was in on arrival; its duration is the queue wait |
| `vramgate.image_pull`, `vramgate.load`, `vramgate.wake` | the oldest request waiting for the model (a root span if none) | runtime, measured VRAM, the models evicted for it (`vramgate.evicted`) |
| `vramgate.unload`, `vramgate.sleep` | the request that needed the room (an eviction), else none | `vramgate.reason`, `vramgate.by` |
| `vramgate.runtime` | the request | the runtime's status, with a `first_byte` event; the runtime gets this span's `traceparent` |
| `vramgate.prefetch` | none | images pulled at startup, and how many failed |

Attributes come from a fixed allowlist: no prompt, response, upload, header value or key, and a model name only once the catalog knows it. Export never delays a request: a full queue or an unreachable Tempo drops spans and counts them (`vramgate_trace_spans_dropped_total`). In Compose, Grafana Tempo keeps 24 hours of traces in memory, on an internal network behind a sidecar that admits only the orchestrator; Grafana's Explore view queries it (data source *Tempo*). An incoming `traceparent` is continued, so a client's own trace includes vramgate's spans.

**Alerts.** The rules in [`deploy/compose/prometheus/rules.yml`](deploy/compose/prometheus/rules.yml) are unit-tested with `promtool test rules` (`make prometheus-check`), and each has a runbook ([alerts and runbooks](docs/runbooks/README.md#alerts-and-health-reasons)):

| Alert | Fires when |
|---|---|
| `VramgateCertificateExpiring` | a leaf has less left than where health turns `degraded`: 48 h, or a quarter of a lifetime of 6 days or less, for 1 minute |
| `VramgateIntermediateCAExpiring` | the intermediate CA has less than 30 days left |
| `VramgateModelFailed` | a model is `failed`: its load failed or the circuit breaker opened |
| `VramgateVRAMPressure` | reserved VRAM above 95 % of the budget while requests wait (one in the last 2 minutes), for 10 minutes |
| `VramgateRuntimeRestartLoop` | a model's runtime was lost twice or more within an hour |
| `VramgateDown` | Prometheus cannot scrape the orchestrator for 2 minutes |
| `VramgateNotReady` | the orchestrator's health is `failing` for 2 minutes |
| `VramgateWatchdog` | always: a heartbeat for a dead man's switch (routed to no receiver by default) |
| `VramgateAlertmanagerDown` | Prometheus cannot scrape Alertmanager for 5 minutes |
| `VramgateNotificationsFailing` | Alertmanager failed to deliver a notification in the last 15 minutes |

**Alerting.** Alertmanager, on an internal network shared only with Prometheus, posts the firing alerts as JSON to the URL in `secrets/alertmanager_webhook_url`, which `init-secrets.sh` leaves empty; write your receiver's URL into it, or point `VRAMGATE_ALERTMANAGER_CONFIG` at your own configuration for e-mail, Slack or a pager ([setup guide, Alerting](deploy/compose/README.md#alerting)). It is the one long-running container with a way out (`alert-egress`), for its notifications. `make compose-test` sends alerts through it to a test receiver. `vramgate health` from cron also catches what no alert covers, such as a root key left in the data directory.

**`vramgate health`** reads the running gateway's aggregate health through the admin socket: `ok`, `degraded` (a certificate close to expiry, mTLS permissive, a root CA key where the orchestrator can read it) or `failing` (a certificate expired or not issued), with the reasons and every certificate's expiry, and exits 0, 1 or 2:

```bash
vramgate health --admin-socket /run/vramgate/admin.sock
# /etc/cron.d/vramgate: daily, mail on a non-zero exit
0 7 * * * vramgate /path/to/bin/vramgate health --admin-socket /run/vramgate/admin.sock >/dev/null || echo "vramgate health: exit $?"
```

**`vramgate doctor`** checks the host before and after a deployment: the NVIDIA driver, CUDA, the container toolkit's CDI spec, Docker, free disk in the store, the CA and the published leaves, the catalog, its runtime images, the running gateway's health and, with `--online`, the clock. Each check prints `ok`, `warn`, `fail` or `skip` with a fix, and it exits 0, 1 (a warning) or 2 (a failure):

```bash
sudo ./bin/vramgate doctor --catalog catalog/prod.yaml --store /srv/vramgate/models \
  --pki-dir /srv/vramgate/pki --mtls-certs-dir /srv/vramgate/certs
```

## Security model

| Layer | Control |
|---|---|
| **Model supply chain** | Repos pinned to a commit. Every file checked against the SHA-256 (or git blob id) the hub publishes for that commit, so corruption and CDN or transport tampering are caught; the hub itself is trusted. https-only hub. A format allowlist: the extension decides the expected format (`.gguf`, `.safetensors`, CTranslate2 `.bin`, SentencePiece `.model`, UTF-8 text) and the content must match it; pickle weights (`.pt`, `.pkl`, PyTorch `.bin`, ...) are refused unless `allow_pickle`. Files appear in the store only when complete and verified. |
| **Runtime images** | Pinned by digest. Catalog `args` that override vramgate's flags or make llama-server fetch weights (`--hf-*`, `-hf*`, `*-url`) are rejected. Runtimes run offline (llama.cpp with `--offline`, TEI on a local directory, speaches and vLLM with `HF_HUB_OFFLINE=1`). |
| **Runtime containers** | Unprivileged user (uid 65534; speaches also gets the image's group so it can reach its interpreter, never gid 0), read-only root filesystem, all capabilities dropped, `no-new-privileges`, pids and memory limits (16 GiB by default, `memory_mib` raises it per model), read-only model mounts, GPU via CDI, ports on `127.0.0.1` only. |
| **Request path** | Only the five API endpoints are forwarded, each only to models of its modality; runtime admin endpoints are unreachable. `Authorization`, `Cookie` and API-key headers are stripped before requests reach runtimes. Gateway errors use the OpenAI error schema. Runtime errors pass through for chat, completions, embeddings and vLLM; rerank and transcription are rewritten routes, where non-2xx runtime responses are converted to the OpenAI format. |
| **Admin plane** | Unix socket only (`0660`); a second instance refuses to take over a live socket. Every action is audited with the caller's uid, and actions a client abandons are recorded as `pending`, not `error`. |
| **Edge and API keys** (Compose) | Caddy: TLS 1.2+, the eight API routes only, a client address allowlist, matched on the exact raw path (`404` in the OpenAI format for everything else, including LiteLLM's key API and UI), 10 MB JSON and 26 MB upload limits, security headers, spoofable headers and every client `X-Litellm-*` header stripped, LiteLLM's response headers removed, keys and query strings kept out of the access log. LiteLLM: a virtual key per team or app with a model allow-list, limits and budgets; the master key and key API only on the host's loopback. No prompts or responses are stored. |
| **Internal mTLS** (Compose) | Caddy → LiteLLM → orchestrator is mutual TLS 1.3 with SPIFFE-style identities (`spiffe://vramgate/<service>`) and an allow-list per listener: the orchestrator's API serves its data API only to `litellm` and `/metrics` only to `prometheus` (`403` otherwise), LiteLLM's sidecar accepts only `caddy`, and every client checks the server's identity. LiteLLM listens on its own loopback only. Caddy listens only on its edge address, not on the control network. Own CA (root 10 years, intermediate 1 year, name-constrained to `spiffe://vramgate/`), keys encrypted at rest; the orchestrator gets the intermediate and its passphrase only, the root key and its own passphrase stay with the `ca` tool and belong off the machine (health turns `degraded` if a root key is in the orchestrator's `pki/`). 7-day leaves renewed at two thirds of their life, loaded per handshake, so rotation drops nothing (tested under load with one-minute leaves). Health turns `degraded` 48 hours before a leaf or 30 days before the intermediate expires, and in the permissive escape-hatch mode. |
| **Networks and Docker access** (Compose) | Runtimes, LiteLLM, Postgres, the orchestrator, Prometheus, Grafana and Caddy have no internet access, TCP or DNS (tested from each network namespace); only the one-shot `pull` container does, and Alertmanager, on a network of its own, to deliver notifications. The orchestrator reaches Docker through a socket proxy that allows exactly its nine API calls and bind mounts only from the model store (both tested). The orchestrator runs as a dedicated system account, since it shares the host's PID namespace; Caddy, LiteLLM and the socket proxy run as uids of their own, so no host process of a shared uid reads their environment through `/proc`. Every container is non-root, read-only, without capabilities, with pids and memory limits; a test checks the Compose file, and the compose test inspects every running container and runtime. |

### Verifying a release

Releases are built by GitHub Actions from a tag: static binaries and a multi-arch image (`ghcr.io/cl3mi/vramgate`), each with an SBOM, signed with cosign keyless signing and with SLSA build provenance. [`SECURITY.md`](SECURITY.md#verifying-a-release) has the commands to check them, and how to report a vulnerability. Every change to the release files builds a snapshot of the same chain in CI, without publishing or signing ([release runbook](docs/runbooks/release.md)).

## Testing

The whole scheduler is testable without a GPU. CI runs everything except the real-GPU smoke test on every push.

| Layer | What it covers | Command |
|---|---|---|
| **Unit** | Catalog, store, backend, adapter, proxy, scheduler, admin and CLI under the race detector (over 400 test functions across all layers) | `make test` |
| **Property-based** | Random event sequences against the pure core, checking the six invariants after every step | `go test ./internal/scheduler -run TestCoreInvariants -rapid.checks=20000` |
| **Integration** | Real scheduler, proxy and admin wiring against in-process fake runtimes: swap under load, rollback, adoption, pinned crash recovery, OpenAI errors, learned VRAM, standby woken under load, sleep-first eviction, rerank translation, uploads and their limit, route and modality errors, certificate rotation under load through the sidecar chain (3-second leaves) | `go test -race ./test/integration` |
| **Compose** | The whole Docker Compose stack with fake runtimes, no GPU: one request per modality through Caddy and LiteLLM with a virtual key, `401`/`403`/`429`, the edge allowlist and limits, TLS 1.1 refused, the socket proxy's refusals, mTLS refusals (no certificate, wrong identity, LiteLLM unreachable except through its sidecar), over 70 s of requests across a certificate rotation with none failed, no prompts in Postgres; Prometheus' scrape (`promtool check metrics` on a live scrape, per-path `403`s, scraping on across its own rotation without a restart), Grafana behind its listener, a chat request's trace in Tempo with its load as a child of the request and no prompt, response or key in any trace, requests answered with Tempo stopped, alerts through Alertmanager to a webhook receiver (and a failed delivery without a URL), spend per modality at the catalog's prices and a spent budget refused, each sidecar restarted alone with its component following, the policy of every running container (with negative controls), no TCP or DNS to the internet from any component but `pull` and Alertmanager, Caddy's included | `make compose-test` |
| **End-to-end (GPU)** | Real Docker and real models: two models resident at once, alias streaming, learned VRAM, swap, restart adoption (same container id), one request per modality (embeddings, rerank, transcription of generated speech, OCR of a rendered image), route allowlist, full stop | `make e2e-gpu` |
| **Prod acceptance** | On the prod GPU with `catalog/prod.yaml`: every vLLM model with `standby_mib` loads, sleeps and frees at least half of its VRAM above `standby_mib`, and wakes faster than its cold load; all of them ready and answering at once; a report of the figures. The dry run does the same with fake vLLM runtimes on any NVIDIA GPU | `make e2e-prod-gpu` (prod hardware), `make e2e-prod-gpu-dryrun` |
| **Compose (GPU)** | The Compose stack as shipped (GPU device, host PID namespace, mTLS) with the dev catalog and real models: VRAM measured from inside the container, the GPU figures and learned VRAM in Prometheus, runtimes on the internal network, one request per modality through Caddy and LiteLLM with a virtual key, an alias swap through the host CLI while LiteLLM's config and container stay the same | `make e2e-compose-gpu` |

```bash
make test             # unit, property-based and integration tests (no GPU needed)
make lint             # golangci-lint
make prometheus-check # promtool and amtool: the Prometheus and Alertmanager configs, the alert rules and their unit tests (needs Docker)
make compose-test     # the Compose stack with fake runtimes (needs Docker, curl, jq, openssl)
make e2e-gpu          # real-GPU smoke test (pulls ~5 GB of models and ~7 GB of runtime images;
                      # needs curl, jq, Docker, ImageMagick and espeak-ng or pico2wave)
make e2e-compose-gpu  # the same models through the Compose stack (also needs openssl)
make e2e-prod-gpu     # on the prod GPU: vLLM sleep mode and several vLLM instances (pulls ~100 GB)
make e2e-prod-gpu-dryrun # the same script with fake vLLM runtimes, on any NVIDIA GPU
```

## Limitations

- One GPU per gateway. VRAM reservations are scheduling estimates: a runtime that outgrows its reservation is noticed (learned) only after it has loaded, so keep a margin.
- A forced drain (`--drain-timeout`, default 2 minutes) aborts requests still running on the model being unloaded.
- A model's first load pulls its runtime image if it is not local. `serve` prefetches the images of all pulled models in the background at startup (`--prefetch-images`, on by default), but a request that arrives before its image is there can still time out for the client (`504`) while the load carries on.
- When `serve` runs on the host without `--runtime-network` (development mode, as in the quickstart), runtime containers sit on Docker's default bridge and have network egress. In the Compose stack they are on the internal `runtime` network.
- Bind mounts are not SELinux-relabelled, so hosts with SELinux in enforcing mode are not supported yet.
- The prod profile has not run on prod hardware yet. `catalog/prod.yaml` is parsed and dry-run in CI, and vLLM is covered by adapter tests against a fake. Two assumptions stay open until it runs (design §13): vLLM sleep mode works for the chosen models in the pinned vLLM version, and several vLLM instances share one GPU with their computed `--gpu-memory-utilization`. `make e2e-prod-gpu` on that GPU checks both and writes the figures to `.data-prod/prod-acceptance.txt`; its dry run with fake vLLM runtimes passes on the GTX 1660.
- vLLM models need a real GPU reader: `--gpu none` with a vLLM model in the catalog is refused at startup.
- vLLM fetches remote `image_url` content from any host. Outside the Compose stack, runtimes on the default bridge network have egress, so this is a server-side request path there.
- speaches loads an ASR model on its first request, so the measurement at load finds next to nothing. A model measured below a tenth of its estimate is measured again after its first successful request (once per load); until then, and for the load in progress, the catalog estimate is reserved.
- Prod standby needs host RAM. A sleeping vLLM model keeps its weights in the container's CPU memory, so its catalog entry sets `memory_mib` (container RAM limit, default 16 GiB). The prod catalog sets 40 GiB for the chat model and 20 GiB for OCR, and the host needs that much free.
- A wake that is running when `serve` stops is aborted and its runtime removed; the model loads cold when next needed. Runtimes that are asleep when `serve` stops are adopted asleep by the next start.
- A failed sleep does not open the circuit breaker (the model still serves): the model is unloaded instead, and for the next 5 minutes eviction unloads it rather than trying to put it to sleep again. `models standby` still tries.
- Traces start at the orchestrator: Caddy and LiteLLM add no spans yet (an incoming `traceparent` is continued, so they can join later). Tempo keeps traces for 24 hours in memory; a restart of Tempo loses them.
- vLLM catalog `args` can't override vramgate's flags. Abbreviations of reserved flags are rejected, but unknown `*-url`/`*-endpoint` flags are blocked only by their full names.

## Connecting a client application

vramgate can be the OpenAI-compatible endpoint of an application with its own expectations: one base URL and one key, model names of its own (aliases), tool calls for its agents, context sizes on `/v1/model/info`, an embedding model that cannot change under its index (`locked_aliases`), and access limited to the application's server (`VRAMGATE_ALLOWED_CLIENTS`). The [runbook](docs/runbooks/connect-a-client.md) walks through it and lists what vramgate does not provide.

## Documentation

- [Design spec](docs/design/2026-12-17-vramgate-design.md): goals, architecture, scheduling, security, with "as built" notes per milestone.
- [Docker Compose setup guide](deploy/compose/README.md): deploying and operating the stack, its residual risks.
- [Threat model](docs/THREAT_MODEL.md): assets, trust boundaries, STRIDE per component, residual risks.
- [Runbooks](docs/runbooks/README.md): deploy, upgrade, add or swap a model, every alert, secret rotation, CA renewal, host reboot, API keys, connecting a client application.
- [Architecture decision records](docs/adr/README.md).
- [Roadmap](docs/ROADMAP.md): the milestones done and planned, each with the test that proves it.
- [`SECURITY.md`](SECURITY.md): reporting a vulnerability, supported versions, verifying a release.

## License

[Apache-2.0](LICENSE)
