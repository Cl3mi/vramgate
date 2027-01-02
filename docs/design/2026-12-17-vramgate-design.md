# vramgate — Design Spec

- **Date:** 2026-12-17
- **Status:** Approved, pending implementation plan
- **Repo:** https://github.com/Cl3mi/vramgate (public portfolio project)

## 1. Purpose

vramgate is a production-hardened gateway for running several local AI models on **one GPU server**. It covers chat LLMs, embedders/rerankers, speech-to-text (ASR) and OCR (via vision-language models). Clients see one OpenAI-compatible API.

The target is a company that must keep inference data in-house: **"offline inference, online management"**. The machine has internet access for downloading models and images, but **no prompt, document or response ever leaves the box**.

The project is also a portfolio piece. Its novel engineering is a **Go VRAM orchestrator** that LiteLLM lacks: VRAM-budget scheduling, model lifecycle, fast model switching, self-rotating mTLS, and a verified model supply chain.

### 1.1 Goals

- One OpenAI-compatible endpoint for chat, embeddings, rerank, transcription and OCR.
- Several models resident in VRAM at once. Switching one model for another is a single command and is invisible to clients (stable aliases).
- Fast switching: weights are pre-downloaded to local NVMe. vLLM models have an optional warm standby (sleep mode).
- Security by default: API keys at the edge, mTLS between components, no egress from inference components, hardened containers, verified downloads.
- Runs on the developer's 6 GB GTX 1660 SUPER (`dev` profile) and targets a single ~96 GB GPU server (`prod` profile).
- The whole system is testable in CI without a GPU.

### 1.2 Non-goals (v1)

- Multi-GPU or multi-node placement. The runtime backend sits behind an interface so a Kubernetes backend can come later, but v1 ships Docker only.
- End-user SSO/OIDC. v1 authenticates services by API key only.
- Fully air-gapped install (no internet at all). See the roadmap.
- Fine-tuning, training, prompt management, a chat UI.

## 2. Hardware and runtime profiles

| | `dev` profile | `prod` profile |
|---|---|---|
| GPU | GTX 1660 SUPER, 6 GB, Turing (CC 7.5) | single GPU, ~96 GB (e.g. RTX PRO 6000 Blackwell / H100 NVL class) |
| Chat LLM | llama.cpp server (small quantized GGUF) | vLLM |
| Embeddings + rerank | TEI (Turing image) | TEI |
| ASR | speaches (faster-whisper, small model) | speaches (large model) |
| OCR | llama.cpp multimodal, small VL model | vLLM with VL model (e.g. Qwen2.5-VL / olmOCR class) |
| Document OCR | Docling (docling-serve, CUDA 12.8) | the same image |
| Typical behaviour | frequent swapping, few models resident | VRAM-budget packing, ~3+ models resident |

OCR deliberately has **no dedicated endpoint**: it is a VL model behind `/v1/chat/completions` with image input. No extra runtime type is needed. *Superseded in M9 for documents* ([ADR 0010](../adr/0010-docling-for-document-ocr.md)): a VL model has no notion of a multi-page PDF, reading order or tables.

- **As built (M9).** `POST /v1/ocr` in Mistral's OCR format, for whole documents (PDF or image), served by the `docling` runtime (modality `document`; the VL `ocr` modality behind chat stays). LiteLLM routes it as `mistral/<name>` with `mode: ocr` and prices it per page (`price.per_page` → `ocr_cost_per_page`); Caddy has a matcher of its own with a 70 MiB body limit. The weights are in the digest-pinned image, so a `docling` entry has no `source` and its image digest is its revision. The adapter accepts only an inline `data:` document, refuses URLs, annotations and page images, checks the size (`--max-document-mib`, default 50) and sends `/v1/convert/file` fixed options: embedded text where a PDF has it, EasyOCR in German and English, accurate tables, Markdown and Docling's JSON with a page-break marker. docling-serve runs offline with remote services, plugins, custom model configurations, UI, API docs, management endpoints and artifact storage off, one worker, the page cap (`--max-document-pages`, default 1000), the size cap and the request timeout. The answer is Mistral's `pages[]` and `usage_info`, plus per page `tables` (Markdown and cells) and `blocks` (label, text, top-left box in points); a partial result is an error (504 for a timeout, 422 otherwise), and Docling's reasonless 500 (too many pages, a damaged file) is 422 `document_unprocessable`. `vramgate_document_pages_total{model}` and the span attribute `vramgate.pages` count pages. On the GTX 1660 SUPER it loads in about 22 s and converts the two-page test document (a born-digital page, a scanned table) in about 3 s. Its models reach the GPU on first use: the orchestrator measures about 660 MiB at load and learns that, while a conversion takes about 1.7 GB; a load reserves the larger of estimate and learned figure, so the catalog's `vram_estimate_mib` (2560) must cover the use under load. `make e2e-gpu` and `make e2e-compose-gpu` check that document's text and table cells; `make compose-test` the route through the edge with a fake Docling.

- **As built (M10).** Each profile is its own catalog, written for one GPU ([ADR 0011](../adr/0011-one-catalog-per-gpu-profile.md)). Its `gpu` block names the GPU (`compute`, `vram_mib`), and every entry's `compute` the compute capabilities its image and weights run on: dev 7.5 (TEI's Turing build exactly 7.5), prod 12.0 (TEI's Blackwell build exactly 12.0, the FP8 vLLM models 8.9 or later); Docling's CUDA 12.8 build runs on both (7.5-12.0). `vramgate catalog check` checks a catalog against its GPU or the host's before deploy; `doctor` and `serve` read the host's compute capability from nvidia-smi.

## 3. Architecture

```
 clients (apps, services)
     │  HTTPS (company CA cert), API key
     ▼
┌──────────────────┐  network: edge (only published port: 443)
│ Caddy + sidecar  │  TLS termination, body-size limits, security headers, access logs
└────────┬─────────┘
         │ mTLS (sidecar ⇄ sidecar)
┌────────▼─────────┐  network: control (internal)        ┌──────────┐
│ LiteLLM + sidecar│────────────────────────────────────▶│ Postgres │
└────────┬─────────┘  virtual keys, budgets, rate limits, └──────────┘
         │            per-key model allow-lists, usage logging
         │ mTLS (LiteLLM sidecar → orchestrator, native Go TLS)
┌────────▼──────────────────────────────────────────────┐
│ vramgate orchestrator (Go, distroless, non-root)      │
│  catalog · model store · scheduler · reconciler       │
│  reverse proxy + queues · internal CA · NVML metrics  │
│  admin API on Unix socket only · audit log            │
└──┬──────────────────────┬──────────────────────┬──────┘
   │ Docker API           │ network: runtime     │ network: egress
┌──▼──────────────┐  ┌────▼───────────────────┐  │ (one-shot `pull` container:
│ docker-socket-  │  │ runtime containers:    │  │  model downloads, proxy aware)
│ proxy (allowlist)│ │ vLLM · llama.cpp · TEI │  ▼
└─────────────────┘  │ · speaches (on demand) │  Hugging Face Hub
                     └────────────────────────┘
 Prometheus + Grafana on network: control (scrape via mTLS)
```

### 3.1 Components and responsibilities

| Component | Owns | Does not own |
|---|---|---|
| **Caddy** (edge) | TLS with the company certificate, request-size limits, header hygiene, access logs | auth, routing logic |
| **LiteLLM proxy** | API product: virtual keys, budgets, RPM/TPM limits, model allow-lists, usage/spend logging, OpenAI API surface | anything GPU-related |
| **Postgres** | LiteLLM keys, spend, usage | — |
| **vramgate orchestrator** | catalog, model store, VRAM scheduling, runtime lifecycle, request proxying to runtimes, internal CA, GPU metrics, admin API, audit | API keys and quotas |
| **vramgate sidecar** | mTLS for third-party components (Caddy, LiteLLM) that cannot hot-reload certificates | — |
| **docker-socket-proxy** | restricts the Docker API to `containers/*` and `images/*` | — |
| **Runtimes** | inference | networking beyond the `runtime` network |
| **Prometheus + Grafana** | metrics, dashboards, alert rules (all provisioned as code) | — |

### 3.2 Networks

| Network | Members | `internal` |
|---|---|---|
| `edge` | Caddy's sidecar, at a fixed address (`VRAMGATE_EDGE_IP` in `VRAMGATE_EDGE_SUBNET`), with Caddy in its namespace | no (publishes 443); does not masquerade |
| `control` | Caddy's and LiteLLM's sidecars (the latter as `litellm`), with Caddy and LiteLLM in their namespaces; Postgres, orchestrator, Prometheus | yes |
| `grafana` | Grafana, Prometheus, Caddy's sidecar (Caddy's `:13000` site) | yes |
| `runtime` | orchestrator, runtime containers | yes |
| `docker-api` | orchestrator, docker-socket-proxy | yes |
| `egress` | `pull` (one-shot container of the orchestrator image) | no |

As built (M5), each sidecar owns the network namespace: it joins the networks, and its component runs in it (`network_mode: service:<sidecar>`, §6.2). Caddy's namespace is the only one on both `edge` and `control`; Caddy binds only the fixed edge address, so nothing on `control` reaches its listeners.

The serving orchestrator is not on `egress`: model downloads run in a separate one-shot `pull` container (the same image, only the model store (`models/`) mounted, not the rest of the data directory with the CA and the leaf keys; no Docker access) or with the host CLI, and the Docker daemon pulls runtime images on the host's network (M4). Runtimes, LiteLLM, Postgres and the orchestrator have **no path to the internet**. LiteLLM telemetry and outbound callbacks are disabled.

As built (M6): Grafana is on a network of its own with Prometheus and Caddy's namespace, so the control network does not reach its login. `edge` cannot be internal (Docker publishes no ports from internal networks), so it does not masquerade (`com.docker.network.bridge.enable_ip_masquerade: "false"`): published ports work, while a connection from Caddy's namespace to the internet leaves with its private source address and gets no answer; the namespace's DNS server is its own loopback (`dns: ["127.0.0.1"]`), so Docker's embedded DNS still resolves the stack's containers but no public name. The compose test probes TCP and DNS from Caddy's namespace like the internal ones'. What remains is in the threat model (one-way packets with a private source).

### 3.3 Single binary

`cmd/vramgate` builds one static Go binary with these subcommands (as built; `vramgate help` lists them):

- `serve`: the orchestrator.
- `sidecar`: the mTLS sidecar.
- `models`: `pull | list | gc` work on the catalog and the model store; `status | activate | deactivate | swap | standby` talk to the running gateway through the admin socket.
- `ca`: `init | status | renew-intermediate`.
- `health`: the running gateway's aggregate health (§8), exit 0 `ok`, 1 `degraded`, 2 `failing`.
- `doctor`: environment checks (§9).
- `litellm-config`: renders the LiteLLM model list from the catalog.
- `healthcheck`: exits 0 if `--url` (default: the health listener's `/healthz`) answers `200`; the containers' healthcheck, since the distroless image has no curl.
- `version`.

Flags come before positional arguments; a flag after them is refused.

## 4. Model lifecycle and scheduling

### 4.1 Three layers

1. **Catalog** (`catalog/<profile>.yaml`, versioned in git). Every model the box *may* run. Each entry has:
   - `id`, `modality` (`chat | embed | rerank | asr | ocr`), `runtime` (`vllm | llamacpp | tei | speaches`)
   - runtime image **pinned by digest**
   - Hugging Face repo **pinned to a commit SHA**, plus an optional file include list
   - `vram_estimate_mib`, runtime args, per-model `load_timeout`, `request_timeout`, `max_queue`, `queue_timeout` (default `load_timeout` + 1m, must be >= `load_timeout`)
   - `memory_mib` (optional container RAM limit, default 16 GiB; needed for vLLM standby, because level-1 sleep keeps the weights in CPU memory)
   - `standby_mib` (vLLM only: the VRAM a model keeps while asleep; greater than 0 and less than `vram_estimate_mib`)
   - `allow_pickle` (default `false`)
   - top-level `aliases`: role name to model id (for example `chat`), the defaults for the alias mapping (§4.3). An alias name must be a valid id, must not shadow a model id and must name a catalog model.
2. **Model store** (`/var/lib/vramgate/models/<id>@<revision>/`, on local NVMe). Verified weights plus a `manifest.json` (file list, SHA-256, size, pull time). Runtimes mount their model directory **read-only**.
3. **Active set** (`/var/lib/vramgate/state.json`, written atomically: temp file + fsync + rename). Holds the desired state of each model and the alias mapping. A restart restores it.

### 4.2 States

```
              pull                activate(pinned)
  (catalog) ───────▶ stored ─────────────────────────▶ active ◀──┐
                       │  ▲    activate --on-demand              │ wake
                       │  │ deactivate                           │
                       ▼  │                                      │
                    on-demand ──(first request)──▶ loaded ──▶ standby (vLLM only)
                       │                            │ idle + VRAM needed
                       │                            ▼
                       │                         evicted ──▶ (back to on-demand)
                    disabled
  any loading state ──load error / OOM──▶ failed(reason)
```

- **active (pinned):** always loaded. Its VRAM is reserved first and it is never evicted.
- **on-demand:** loaded on its first request and evictable (LRU) when idle and VRAM is needed.
- **standby (vLLM only):** vLLM sleep mode (level 1). Weights are offloaded to host RAM, VRAM is mostly released, and the model wakes in seconds. This is an adapter capability (`adapter.Sleeper`); the catalog accepts `standby_mib` only for runtimes that have it. Standby is an eviction strategy plus an explicit command (`vramgate models standby <id>`), not a mode: modes stay pinned, on-demand and disabled. The scheduler phases are `suspending` (going to sleep; the full reservation is kept until the runtime is asleep), `sleeping` (holds exactly `standby_mib`) and `waking` (holds the full need). A request, a pin or a swap wakes a sleeping model. A failed sleep unloads the model; a failed wake counts as a crash (the runtime is removed, normal reload rules apply). Pinned models never sleep, and a runtime found asleep at startup is not adopted. *After M6:* a runtime found asleep at startup is adopted as `sleeping` when its model has `standby_mib` (`adapter.Sleeper.Asleep`: healthy and `/is_sleeping`); it holds `standby_mib` and wakes on the next request, a pinned one at once. Without `standby_mib`, or when even its standby does not fit, it is removed as before. *After M6:* after a failed sleep, eviction unloads the model instead of putting it to sleep for the breaker window (5 minutes); an explicit `models standby` still tries, and a successful sleep clears it.
- **failed:** the reservation is released and the reason is recorded. A circuit breaker blocks automatic retries until an operator acts or the backoff window expires.

### 4.3 Aliases

- Clients call stable role names (`chat`, `embed`, `rerank`, `asr`, `ocr`, plus any custom names). Each maps to exactly one concrete model id.
- Concrete ids remain addressable.
- **Who resolves aliases:** the orchestrator. LiteLLM's model list (rendered by `vramgate litellm-config`) holds aliases and catalog ids, all pointing at the orchestrator. A swap therefore changes **no LiteLLM config**. Only adding *new catalog entries* needs a re-render plus a restart of LiteLLM and the orchestrator (which adopts its running runtimes).
- **Per-key allow-lists** in LiteLLM refer to aliases and/or ids.

### 4.4 Swap semantics

`vramgate models swap <alias> <from-id> <to-id>`:

1. **Pre-check:** `<to-id>` is in the store with a valid manifest. If not, fail immediately and do not download implicitly.
2. **If `<to-id>` fits in the free budget:** load it alongside `<from-id>`, wait for readiness, flip the alias atomically, then drain and unload `<from-id>`. **Zero downtime.**
3. **If it does not fit:** mark `<from-id>` draining (no new requests; new requests for the alias wait in that alias's queue), wait for in-flight requests (bounded by `drain_timeout`), unload, load `<to-id>`, flip the alias, release the queue. Downtime equals the drain time plus the load time. The CLI does not announce which strategy it takes: it waits for the swap and prints the result (`<alias>: <from-id> -> <to-id> (<duration>)`, or the error); meanwhile `models status` shows `swap in progress`. The swap runbook shows how to tell the strategy in advance from `models status`.
4. If loading `<to-id>` fails, **roll back**: reload `<from-id>` and keep the alias unchanged.
5. Every step is recorded as an audit event.

### 4.5 Scheduler

- **Inputs:** total VRAM budget (configurable: total minus a safety margin), catalog entries, current reservations, learned VRAM figures, the queue of pending load requests.
- **Pure core:** `Decide(state, event) -> []Action`. It has no I/O, so it is testable in isolation. The surrounding loop executes the actions against the backend and feeds results back in as events.
- **Reservation order:** pinned models first, then on-demand models in request order.
- **Eviction:** LRU among models that are **idle (no in-flight requests), unpinned and not loading**. Standby is preferred over a full unload when supported: idle models that can sleep are put to sleep first, then sleeping models are unloaded, then ready ones. If sleeping alone cannot make enough room, models are unloaded instead.
- **One GPU operation at a time:** the Manager runs loads, unloads, sleeps and wakes through a single slot, because vLLM sizes its KV cache from the memory it finds free while it starts. Crash cleanup and log capture do not take the slot.
- **Image pulls** happen outside the slot and outside the load timeout. *After M6:* `serve` prefetches the runtime images of all pulled models in the background at startup (`--prefetch-images`, on by default; one at a time, each image once), so a model's first request does not wait for an image pull; a load that needs an image meanwhile pulls it itself.
- **Fails fast:** if a request cannot fit even after every possible eviction, return `503` with `Retry-After` and an OpenAI-format error. Never queue indefinitely.
- **Bounded queues:** per model `max_queue` and `queue_timeout`. Overflow → `429`/`503`.
- **Learned VRAM:** after each load, measure actual per-process usage via NVML and persist it. Later reservations use `max(estimate, learned)`.
- **vLLM:** `--gpu-memory-utilization` is computed as `vram_estimate_mib / total_vram_mib`, rounded down to 3 decimals. It uses the catalog estimate, not the learned figure, so the container spec (and with it adoption) stays stable. The total is the GPU's measured total, so vLLM models cannot run with `--gpu none` (`serve` refuses at startup). The gateway rewrites the request's `model` to the name vLLM serves, so aliases work.

**Invariants** (enforced by property-based tests):

1. The sum of reservations never exceeds the budget. A sleeping model holds exactly its `standby_mib`, a waking one its full need.
2. Pinned models are never evicted.
3. A model with requests in flight is never evicted or put to sleep.
4. An alias only ever points at a model in state `loaded`/`active`, or at a model whose queue is held during a swap.
5. Every load has a matching release when it fails.

## 5. Request path

1. Client → Caddy (TLS, size limits) → LiteLLM (key auth, limits, allow-list) → orchestrator over mTLS.
2. The orchestrator resolves the alias to a model id. If the model is loaded, it proxies the request. If not, it enqueues the request and triggers a load through the scheduler. Concurrent requests share one load.
3. The orchestrator proxies to the runtime over the `runtime` network (plain HTTP, isolated network):
   - **SSE streaming is passed through without buffering.**
   - A client disconnect cancels the upstream request.
4. Errors use the **OpenAI error schema**, with a correct HTTP status: `400`, `404` (unknown model), `429`, `503` + `Retry-After`, `504`.
5. **Transcription uploads** get a size limit configured separately (larger than for JSON bodies), enforced at Caddy and in the orchestrator (`--max-upload-mib`, default 25).
6. **Route allowlist.** The orchestrator forwards only these routes, each to the modalities it lists. Any other path gets `404`, and a model of another modality `400`, so runtime-specific endpoints (vLLM's dev-mode `/sleep` and `/collective_rpc`, speaches' model downloads) are unreachable through the gateway.

   | Route | Modalities | Body |
   |---|---|---|
   | `POST /v1/chat/completions` | chat, ocr | JSON |
   | `POST /v1/completions` | chat | JSON |
   | `POST /v1/embeddings` | embed | JSON |
   | `POST /v1/rerank` | rerank | JSON (Cohere format; translated to TEI's `/rerank`) |
   | `POST /v1/audio/transcriptions` | asr | multipart/form-data (the `model` field is rewritten to the repo id speaches knows) |

## 6. Security

### 6.1 Edge and API auth

- Caddy terminates TLS with the company's certificate (a self-signed certificate for `dev`), TLS 1.2+ only. It sets HSTS and security headers and strips hop-by-hop and spoofable headers (`X-Forwarded-*` are rewritten).
- LiteLLM virtual keys authenticate services: one key per team or app, with budgets, RPM/TPM limits and model allow-lists.
  - **As built (after M6), for client applications.** `drop_params: true` (parameters a provider does not support are dropped, not a `400`), a salt key of LiteLLM's own, catalog context sizes in `model_info` (`max_input_tokens`, `max_output_tokens`, checked against `--ctx-size`/`--max-model-len`; an alias gets the smallest of its modality) behind `GET /v1/model/info` and `/model/info` at the edge, `locked_aliases` (no swap, and a swap in the state file ignored) for `embed`, tool calls on in both catalogs, and `VRAMGATE_ALLOWED_CLIENTS` in Caddy (the peer address, `403` otherwise). docs/runbooks/connect-a-client.md walks through connecting an application.
  - **As built (after M6).** Budgets are charged at per-model prices from the catalog (`price`: per million input and output tokens, per rerank query, per second of audio), which `litellm-config` renders into each model's `model_info` as plain decimals (LiteLLM reads its config with PyYAML, whose floats need a dot). An alias gets the highest price of its modality, as it gets the longest timeout, because a swap re-points it without a new LiteLLM config. The compose test checks the spend of one request per modality and the `422` once a budget is spent.
- The LiteLLM master key and admin UI are **not reachable through Caddy**. Admins use an SSH tunnel.

### 6.2 mTLS between components

- **PKI:**
  - `vramgate ca init` creates a root CA (10 years, ECDSA P-256) and an intermediate CA (1 year) held by the orchestrator. The root key can be moved off the box after init.
  - Leaf certificates last **7 days**, renew at **2/3 of their lifetime**, and are backdated 5 minutes against clock skew.
  - Identities are SAN URIs: `spiffe://vramgate/<service>`.
- **Distribution:** the orchestrator writes each service's key and certificate into a per-service volume (`certs-<service>`, mounted read-only into its consumer). Consumers watch the files (fsnotify plus a periodic poll as fallback). **No network enrollment and no bootstrap tokens.**
- **Sidecar pattern:** Caddy and LiteLLM can't hot-reload certificates, and LiteLLM can't enforce client certificates. Each gets a `vramgate sidecar` sharing its network namespace (`network_mode: service:<name>`), and the component talks plain HTTP to `localhost`. Sidecars and the orchestrator load certificates per handshake (`GetCertificate` / `GetClientCertificate`), so **rotation never needs a restart or drops a connection**.
- **Authorization per hop:**

  | Endpoint | Allowed identities |
  |---|---|
  | orchestrator data API | `litellm`, `prometheus` |
  | LiteLLM ingress sidecar | `caddy` |
  | orchestrator metrics | `prometheus` |

- **Prometheus** scrapes with a client certificate from its own volume. Prometheus re-reads the certificate files itself (as built: on every scrape; reading the certificate and the key one after the other, it can fail the one scrape whose reads straddle a rotation, §13).
- **Runtimes:** no mTLS. They are protected by the isolated `runtime` network and have no published ports.
- **Mode:** `mtls.mode: required | permissive` (default `required`). `permissive` accepts connections without a valid client certificate, logs a warning per connection, and sets the health check to `degraded`. It exists **only** as a documented operator escape hatch.
- **Early warning:**
  - metric `vramgate_cert_expiry_seconds{service}`
  - health check `degraded` when any certificate has less than 48 h left
  - Prometheus alert rule
  - `vramgate doctor` checks the certificate chain and the clock
- **As built (M5).** Deviations from the above, each deliberate:
  - **Polling instead of fsnotify.** Consumers re-read `<service>/current` every 10 s (`--mtls-poll`) and once more when a handshake finds the cached certificate within a minute of expiry. Standard library only, no new dependency; 10 s is far below the renewal margin (a third of the lifetime).
  - **Directories instead of volumes.** The leaves go to `$VRAMGATE_DATA/certs/<service>/` (version directories behind an atomically swapped `current` symlink). Each sidecar bind-mounts only its own directory read-only and runs as the orchestrator's uid and gid (not `group_add`), so it reads its key as the owner: the key files are `0600` and the directories `0700`, and the operators in the `vramgate` group (for the admin socket) cannot read them. So every consumer of a certificate directory runs as the orchestrator's uid and gid; M6's Prometheus will too, reading its own `certs/prometheus/` key (`0600`) as the owner.
  - **Separate root custody.** `ca init --root-dir` writes the root key to a directory that must not hold, be or lie inside `--pki-dir`, nor (with `--data-dir`) lie inside the orchestrator's data directory, encrypted with `--root-passphrase-file`, which must differ from the CA passphrase; `root.pem` is copied into the pki dir. In Compose only the `ca` tool mounts that directory (`VRAMGATE_CA_ROOT`, outside the data directory; both mounted at their host paths, with `--data-dir`) and gets `ca_root_passphrase`; `check-ca-settings.sh` repeats the check on the host, where symbolic links resolve. The `ca` tool runs as an account of its own (`vramgate-ca`), in the orchestrator's group: the root key directory (`0700`) and key (`0600`) are its alone, and the pki files take the pki dir's group (intermediate key `0640`, certificates `0644`) so the orchestrator reads them. Sharing the orchestrator's uid would let the orchestrator, which runs in the host PID namespace, read the `ca` container's root key and passphrase through `/proc/<pid>/root`. The orchestrator gets the intermediate and `ca_passphrase` only, and is stopped while `ca init` (on upgrade) and `ca renew-intermediate` run. Health is `degraded` while a root key is anywhere in the data directory (the orchestrator mounts it whole): a walk to depth 4 that skips the model store and files over 1 MiB finds files named `root.key` and key files whose `Role` header says `root` (the label is not authenticated; it tells a renamed root key from an intermediate key without a passphrase). `ca status` exits 1 while a `root.key` is in the pki dir.
  - **`serve --mtls` defaults to `off`,** so host mode (`make e2e-gpu`, the development loop) keeps working without a CA. The Compose stack sets `required`.
  - **A separate health listener.** With mTLS on, the API listener needs a client certificate, so `/healthz` (liveness) and `/readyz` (the aggregate status of §8, `503` when failing) are served on a plain listener on the container's loopback (`--health-listen`, `127.0.0.1:8091`); the container healthcheck uses it. The listener is unauthenticated, so `/readyz` returns only the status; `vramgate health` reads the full report, with reasons, through the admin socket.
  - **`VerifyConnection` instead of `VerifyPeerCertificate`.** Peer checks (chain to the root, the role's extended key usage, exactly one `spiffe://vramgate/<service>` URI, the allow-list) run in `tls.Config.VerifyConnection`. Go calls it on every handshake, including TLS 1.3 session resumption, where `VerifyPeerCertificate` is skipped; a resumed session is therefore checked again against the current time and allow-list.
  - **One alert for every rejected certificate.** The server answers an expired certificate, one from an unknown CA and a wrong identity or usage alike, with the TLS alert `bad_certificate` (crypto/tls sends it for any `VerifyConnection` error; no certificate at all is `certificate_required`), so a client cannot tell them apart. The server's log has the reason: the sidecar's `mtls_handshake_failed` event, the orchestrator's net/http `TLS handshake error` line.
  - **A failed renewal degrades, it does not fail.** While the previous leaf is still valid, a failed issue makes health `degraded` (with the error); `failing` means a leaf has expired or was never issued.
  - **The 48 h warning scales with short lifetimes.** When 48 h is at least a third of the leaf lifetime (`--mtls-leaf-ttl` under 6 days), `degraded` starts at a quarter of the lifetime instead; otherwise every such leaf would always be degraded.
  - **Sidecar limits.** Each server route holds at most `--max-handshakes` (1024) connections in the TLS handshake and closes the rest at once. Accept errors are retried with backoff; a route that stops anyway ends the sidecar non-zero, and its `/healthz` answers `503` meanwhile. Established connections are not re-authenticated when the peer's certificate later expires (rotation never cuts a connection); TCP keep-alive reaps dead peers.
  - **The sidecar owns the namespace.** The reverse of `network_mode: service:<name>` above: each sidecar joins the networks (the Caddy sidecar also holds a fixed address on the edge network and publishes the ports), and Caddy and LiteLLM run with `network_mode: service:<sidecar>`. A crash, OOM kill or restart of Caddy or LiteLLM rejoins the live namespace; with the component owning it, a restarted component got a new namespace and stranded its sidecar in the old one while every healthcheck stayed green. The remaining case is a sidecar restarted outside Compose: its component stays in the old namespace (`depends_on … restart: true` covers only `docker compose restart`). As built after M6, the components' entrypoint `follow-sidecar.sh` closes it: it stops Caddy or LiteLLM once nothing has listened on the sidecar's `127.0.0.1:9901` for three checks 10 s apart (a TCP check, not the sidecar's health, so an expired certificate restarts nothing), and the restart policy starts the component in the new namespace; the compose test restarts each sidecar alone. The sidecar's healthcheck (`/healthz`) stays about its own listeners and certificate, since the sidecar starts before its component; `/readyz` reports whether the server routes' upstreams accept TCP. The components' healthchecks show that case: Caddy's and LiteLLM's also probe the sidecar's `127.0.0.1:9901/healthz`, which in the old namespace no longer answers (checked with `docker restart` of a namespace owner), so the stranded component turns `unhealthy`; Compose does not restart it.
  - **Start order.** vramgate (healthy once it has issued the leaves), the sidecars, LiteLLM, then Caddy once LiteLLM is healthy.
  - **Caddy binds the edge address only.** Caddy's namespace is on the control network too, so its sites bind the sidecar's fixed edge address (`VRAMGATE_EDGE_IP` in the subnet `VRAMGATE_EDGE_SUBNET`), where Docker delivers the published ports; from the control network, `:8443` and `:4001` have no listener. Otherwise any control member could reach LiteLLM's whole API in plain HTTP through Caddy's admin site and Caddy's sidecar, with the identity `caddy`.
  - **The Compose file is pinned.** `compose_test.go` checks each security flag once with its exact value (a later `--mtls=permissive` would win), the sidecar routes, the secrets and the data-directory mounts per service, and the compose test runs `compose.yaml`'s own commands (GPU, budget, runtime network and leaf lifetime are variables with production defaults).
  - **Plain hops that remain.** LiteLLM → Postgres on `control` (internal, but shared with the sidecars and the orchestrator; Postgres checks a password), the orchestrator → socket proxy on `docker-api` (those two only), the orchestrator → runtimes on `runtime` (the orchestrator and the runtimes), and Caddy → its sidecar and LiteLLM's sidecar ⇄ LiteLLM on the loopback of the namespace each pair shares.
  - The metric, the alert rule, `doctor` and Prometheus's certificate came with M6 (§9, As built (M6)).

### 6.3 Admin plane

- The admin API is served **only on a Unix socket** (`/run/vramgate/admin.sock`), mode `0660`. No network listener exists for admin operations.
- The socket's group is the server's (or its directory's, if that is setgid); it is not a setting. In the Compose stack the orchestrator runs as the `vramgate` account, so the socket and its run directory (`0750`) belong to group `vramgate`, and operators join that group. A caller without access is told the socket's group.
- The CLI talks to that socket.
- Every admin action emits a structured audit event (JSON, with actor uid from `SO_PEERCRED`, action, target and result).

### 6.4 Containers

- **Policy, enforced by an integration test that inspects running containers:**
  - non-root user
  - `read_only: true` root filesystem with explicit `tmpfs` for `/tmp`
  - `cap_drop: [ALL]`, `security_opt: no-new-privileges`
  - pids and memory limits
  - images referenced by digest
- Our own images are distroless and static.
- Runtime containers are created only by the orchestrator, only from catalog templates, with these security options hard-coded (the catalog cannot override them). GPU access is via CDI (`nvidia.com/gpu=all`).
- **Docker socket risk:** the socket proxy allows only the `containers` and `images` endpoints. The remaining risk (anyone who controls the orchestrator can create containers) is documented in `docs/THREAT_MODEL.md`.

### 6.5 Secrets

- Docker secrets (files) hold the LiteLLM master key, the Postgres password and the CA key passphrase.
- Components that only accept environment variables get them through a minimal entrypoint shim that reads the `_FILE` path.
- No secrets in compose files, images or logs.

### 6.6 Privacy

- LiteLLM stores usage metadata (key, model, tokens, latency) but **not prompt or response bodies** by default.
- Orchestrator logs never contain request bodies.

### 6.7 Egress and corporate proxies

- Only the `pull` path (the one-shot `pull` container or the host CLI) and the Docker daemon (for image pulls) reach the internet.
- The orchestrator honours `HTTPS_PROXY`/`NO_PROXY` and a custom CA bundle for TLS-intercepting corporate proxies.
- Optional host allowlist for downloads (default: `huggingface.co` plus its CDN hosts).

## 7. Supply chain

### 7.1 Models (`vramgate models pull <id>`)

- Resolves the pinned revision via the Hugging Face API and downloads the included files with resume support.
- **Checks every file** against the SHA-256 that Hugging Face publishes for it (LFS metadata). Non-LFS small files are checked against the git blob hash.
- Downloads to `<root>/.partial/<id>@<rev>/`, verifies, writes `manifest.json`, then **renames atomically**. A pull holds `<root>/.partial/<id>@<rev>.lock` (flock) from its start through the rename and the hub view's build; a second pull of the model fails at once. `.partial/` is `0700` (a pull or gc makes an existing one it owns so), since any user who could open a lock file could hold it forever; runtimes never read it.
- **Format allowlist.** The extension decides the expected format and the content must match it: `.gguf` GGUF magic, `.safetensors` a valid header, `.bin` a CTranslate2 model only, `.model` SentencePiece, `.json`/`.txt`/`.md`/`.jinja` UTF-8 text. Any other extension, or content that does not match, is refused unless `allow_pickle: true`. `.pt`/`.pth`/`.pkl`/`.pickle`/`.ckpt` are refused before the download starts.
- Supports HF tokens for gated models (Docker secret).
- `models gc --catalog <file>` removes the store entries that no model of that catalog references, by id and pinned revision: `<id>@<rev>/` with its `.hub` view, entries without a valid manifest, and `.partial/` leftovers (a hub view's build directory, which only a crash leaves, even of a referenced model). It removes every entry only while it holds that model's pull lock, so a running pull keeps its files, its finished entry and its hub view; the lock files stay. `--dry-run` only lists them, with their sizes, deciding as the real run does. Only real directories named as the store names them are candidates: links are removed, never followed, and other names are left alone. `--catalog` is required, and a catalog without models is refused: the default catalog would remove the served catalog's models. gc does not ask the gateway: it is safe while the gateway runs that catalog, which never uses what gc removes. After a catalog change, restart the gateway before gc, since one still running the old catalog may serve a model gc removes.

### 7.2 Our release chain

- GoReleaser: static binaries plus distroless multi-arch images.
- Syft SBOMs attached to each release.
- **cosign keyless signing** via GitHub OIDC, plus SLSA build provenance.
- CI runs `govulncheck`, Trivy (images and filesystem), hadolint and CodeQL.
- Renovate proposes Go module and image digest updates.
- All GitHub Actions are pinned by SHA with minimal `permissions:`, plus an OpenSSF Scorecard workflow and badge.

## 8. Reliability

- **Reconciler:** a control loop compares the desired state (`state.json`) with the actual state (Docker containers labelled `vramgate.managed=true`, `vramgate.model=<id>`, `vramgate.revision=<rev>`, `vramgate.spec=<hash>`). On startup it **adopts** healthy running runtimes rather than restarting them, so an orchestrator restart does not interrupt inference. The `spec` label is a hash of the container spec (image, args, env, mounts, port); a runtime whose spec no longer matches the catalog is removed and reloaded when next needed, not adopted.
- **Runtime crash:** the reconciler restarts the runtime with exponential backoff, and only that model returns `503`. The circuit breaker opens after N failures in a window, and the model moves to `failed`.
- **Load failure / OOM:** the reservation is released, the model is marked `failed(reason)`, and stderr from the container's last lines goes into the audit or log event.
- **Health:**
  - `/healthz`: liveness.
  - `/readyz`: the orchestrator can reach Docker and NVML and has loaded state.
  - Aggregate status `ok | degraded | failing` with reasons, exposed via the admin API and `doctor`.
- **Graceful shutdown:** stop accepting requests, drain in-flight requests (bounded), leave runtimes running (they are adopted on restart). A full stop is `vramgate models deactivate --all`.
- **Timeouts** are explicit everywhere: load, request, drain, queue wait, Docker API calls.

## 9. Observability

- **Metrics (Prometheus):**
  - `vramgate_model_state{model,state}`
  - `vramgate_model_load_seconds` (histogram)
  - `vramgate_swap_seconds`
  - `vramgate_queue_depth{model}`
  - `vramgate_vram_bytes{kind=used|reserved|budget}` (per model and total)
  - `vramgate_requests_total{model,code}`
  - `vramgate_request_duration_seconds`
  - `vramgate_ttft_seconds` (streaming)
  - `vramgate_cert_expiry_seconds{service}`
  - `vramgate_runtime_restarts_total{model}`
  - GPU utilization, temperature and power via NVML
- **Grafana:** a provisioned dashboard (GPU and VRAM, models, latency and TTFT, queues, certificates).
- **Alert rules** shipped as code: certificate expiry < 48 h, model `failed`, VRAM pressure (reserved > 95% of budget for 10 min), runtime restart loop, orchestrator not ready.
- **Logs:** structured JSON (`log/slog`) on stdout with correlation IDs propagated from LiteLLM.
- **`vramgate doctor`** checks: NVIDIA driver, CUDA, the NVIDIA container toolkit / CDI spec, Docker version, free disk in the model store, clock sanity, the certificate chain and expiry, catalog validity, and image digests present locally. Each failing check prints a concrete fix.
- **As built (M6).** Details the list above leaves open, and deviations:
  - **Who reads `/metrics`.** On the mTLS API listener, authorized per path: `/metrics` only for the identity `prometheus`, every other path (the data API) only for `litellm`; anything else gets `403` in the OpenAI format. The §6.2 table's "data API: `litellm`, `prometheus`" is the listener's handshake allow-list; `--mtls-allow` may list only those two. The identity is the one the TLS handshake verified, kept per connection. In permissive mode a client without a verified identity still reaches the data API (the escape hatch), never `/metrics`. With `--mtls off`, `/metrics` is on the loopback health listener instead.
  - **Labels.** `vramgate_model_load_seconds{model}`, `vramgate_swap_seconds{alias}` (finished swaps only), `vramgate_request_duration_seconds{model}`, `vramgate_ttft_seconds{model}` (from the request's arrival, queueing and loading included, to the first byte of an event stream). Every `model` is a catalog id: a request naming none counts with `model=""` and has no latency, and one whose client left before an answer counts as `code="499"`. `code` is the HTTP status the client got; a status outside 100–599 (net/http passes any upstream status up to 999 on) counts as `code="invalid"`.
  - **VRAM.** `kind="budget"`; `reserved` and `used` per model and as a total with `model=""`; `used` is the last measurement (learned VRAM) of each ready or draining model. One family holds both, so a query picks one: `vramgate_vram_bytes{model=""}` for the totals, `sum by (kind) (vramgate_vram_bytes{model!=""})` to add up the models; a sum over both counts `reserved` and `used` twice.
  - **State-like gauges.** `vramgate_model_state{model,state}` and `vramgate_health_status{status}` are 1 for the current value and 0 for the others. `vramgate_cert_expiry_seconds{service}` is the time left (negative once expired) of the issued leaves, the orchestrator's own (`vramgate`) and the intermediate (`intermediate-ca`); `vramgate_cert_warning_seconds{service}` the time left at which each turns health `degraded`, so the alert rules share health's thresholds. `vramgate_runtime_restarts_total{model}` starts at 0 for every catalog model and counts runtimes lost while loaded (a crash the reconciler finds, a failed wake).
  - **GPU.** `vramgate_gpu_utilization_ratio`, `vramgate_gpu_temperature_celsius`, `vramgate_gpu_power_watts` and `vramgate_gpu_memory_bytes{kind=used|total}` from `nvidia-smi` (ADR 0005), read at scrape time, cached for 5 s and bounded to 2 s per read; a `[N/A]` field is left out, and nothing is reported while `nvidia-smi` fails or with `--gpu none`.
  - **`doctor` (M10).** The nvidia-driver line shows each GPU's compute capability, and the catalog check runs `catalog check`'s rules against the host GPU (with `--state`, `--vram-margin-mib`, `--gpu-index`): an image built for another compute capability, models that do not fit, pickle weights without `allow_pickle`. A catalog without `compute` ranges is not a host problem; only `catalog check` warns about it.
  - **`doctor`.** Also checks the running gateway's health through the admin socket. Besides `ok`, `warn` and `fail` it prints `skip` for a check that does not apply (the clock without `--online`, no CA, no published leaves, no gateway); `skip` does not change the exit status. The clock is compared with the `Date` of `--time-url` (default `https://huggingface.co`, the one internet host vramgate talks to).
  - **Lazily loading runtimes.** A model measured below a tenth of its estimate at load (speaches loads its model on the first request) is measured again after its first successful (2xx) answer, once per load, if its runtime is still serving (ready or draining; a measurement that fails, or whose runtime no longer serves when it arrives, does not count, and a later answer measures again); a figure that arrives after the runtime has gone to sleep, been unloaded or been replaced is dropped. The figure replaces the learned one as at load, except that a reading below a tenth of the estimate, at load or after the first answer, never replaces a learned figure of a tenth or more: a load after a restart, or after a crash before the first answer, reserves the figure measured after an earlier first answer. An adopted runtime is not measured at adoption; it is measured after its first answer unless a figure of a tenth or more is learned.
  - **Prometheus in Compose.** `prom/prometheus:v3.17.0` on `control`, scraping `vramgate:8090/metrics` every 15 s with the leaf `--mtls-issue` publishes in `certs/prometheus/` (`server_name: vramgate`, the orchestrator's DNS SAN; TLS 1.3). Like the sidecars it runs as the orchestrator's uid and gid, to read its `0600` key as the owner. Its TSDB is a bind directory of that account outside the data directory (`VRAMGATE_PROMETHEUS_DATA`): the image's `/prometheus` belongs to `nobody`, which a named volume would copy, and outside the data directory the orchestrator neither mounts the TSDB nor walks it in the root-key scan. Retention is in `prometheus.yml` (`storage.tsdb.retention`, 30 days or 10 GB, 400 days from M7; the flags are deprecated in 3.17); no lifecycle, admin, remote-write or OTLP API (the command is pinned).
  - **Alert rules.** `deploy/compose/prometheus/rules.yml`, each with a `runbook_url`: `VramgateCertificateExpiring` (a leaf's `vramgate_cert_expiry_seconds` under its `vramgate_cert_warning_seconds`, the time left at which health turns `degraded`: 48 h, or a quarter of the lifetime when 48 h is a third of it or more, so short test lifetimes do not fire all the time; for 1 minute, so a renewal a few seconds late does not), `VramgateIntermediateCAExpiring` (the intermediate under its 30 days), `VramgateModelFailed`, `VramgateVRAMPressure` (the reserved total over 95 % of the budget, matched `ignoring(kind)`, so one pair per orchestrator, while requests wait in a queue, one in the last 2 minutes (`max_over_time`), so waits now and then hold it, for 10 minutes: a full budget alone is normal with on-demand models), `VramgateRuntimeRestartLoop` (2 or more in an hour: 3 failures within 5 minutes already open the breaker, which `VramgateModelFailed` reports), `VramgateDown` (`up == 0` for 2 minutes) and `VramgateNotReady` (health `failing` for 2 minutes), with `promtool test rules` unit tests. As built after M6, Alertmanager (v0.35.1, its own uid, a tmpfs for silences and the notification log, no cluster listener) receives them on an internal `alerting` network shared only with Prometheus, and posts them as webhook JSON to the URL in the secret `alertmanager_webhook_url` (empty until the operator sets it; every notification then fails, visibly) through `alert-egress`, the second network with a way out besides `pull`'s; operators with other receivers set `VRAMGATE_ALERTMANAGER_CONFIG`. Three rules watch alerting itself: `VramgateWatchdog` (always firing, routed to no receiver, for a dead man's switch), `VramgateAlertmanagerDown` and `VramgateNotificationsFailing` (from Alertmanager's own metrics, which Prometheus scrapes). The compose test sends a test alert and Prometheus' own `VramgateNotificationsFailing` through to a webhook receiver.
  - **Grafana in Compose.** `grafana/grafana:13.4.0` on `control`, as uid and gid 472 (the image's uid without its root group; not the orchestrator's uid), with a named volume, the admin password from a secret file, anonymous access, sign-up and every phone-home feature off (the keys of its `conf/defaults.ini`, listed in the setup guide), a provisioned datasource and dashboard. It is reached only through a Caddy site on the edge address, published on the host's loopback (`VRAMGATE_GRAFANA_PORT`, 13000), with `Referrer-Policy: same-origin` instead of the edge's `no-referrer` (which makes browsers send `Origin: null`, refused by Grafana's CSRF check). Grafana is on a network of its own (`grafana`, internal) with Prometheus and Caddy's namespace, not on `control`. Grafana → Prometheus is plain HTTP there; Prometheus' API is not in the §6.2 table and is also on `control`, for the scrape: every control member can read the metrics (a documented residual risk).
  - **Runtime checks.** The compose test feeds `docker inspect` of every container of the stack and every runtime to `test/compose/policy` (§6.4), with negative controls, and probes TCP to `1.1.1.1:443` and DNS of a public name from the network namespaces of LiteLLM, Postgres, the orchestrator, Prometheus, Grafana, Caddy and a runtime: both fail (Docker's embedded DNS answers `SERVFAIL` for public names on internal networks; in Caddy's namespace, on the edge network, it forwards them to the namespace's loopback, where nothing listens, and connections out get no answer without masquerading), while the same probe on the egress network succeeds (a failure, not a note, with `CI` or `ONLINE=1`). The negative controls break each rule on its own.

- **As built (M7).** Tracing and the measurements that cannot be reconstructed later ([ADR 0009](../adr/0009-hand-written-tracing-to-tempo.md)):
  - **Tracer.** `internal/trace`, written by hand: W3C `traceparent` version 00 (other versions, uppercase hex and all-zero ids are rejected, and the request starts a trace of its own), a nil-safe tracer and spans, attributes from an allowlist (a key outside it panics with `trace.SetStrict`, which the tests turn on, and is dropped otherwise), and a batch exporter posting OTLP/HTTP JSON to `<endpoint>/v1/traces`: a queue of 4096 spans, batches of up to 512 or every 5 s, 10 s per POST, no retry (the next batch is the retry), drops counted, and a flush of at most 5 s after the scheduler has stopped. `serve --otlp-endpoint` (empty: off) takes `https://` with the orchestrator's leaf (`pki.ClientConfig`, expecting `--otlp-identity`, default `tempo`), or `http://` to a loopback address only. Every request is sampled unless an incoming `traceparent` says not to.
  - **Spans.** The proxy opens `POST <route>` (server; from the client's `traceparent`), `vramgate.admit` around `Ensure` (with the phase on arrival, from the Manager's snapshot), and `vramgate.runtime` (client, with a `first_byte` event; the runtime gets its `traceparent`). The Manager keeps the span context of each waiting request by request id. A `Load` or `Wake` it carries out is a child of the oldest request in the model's queue, with `vramgate.image_pull` as the load's child; an `Unload` or `Sleep` with a `By` (an eviction) is a child of the oldest request waiting for `By`; anything else is a root span. The models evicted for a load or wake are its `vramgate.evicted`.
  - **Exit reasons in the core.** `Unload` and `Sleep` carry `Reason` (`evicted`, `disabled`, `swap`, `standby`, `sleep_failed`, `startup`; empty for the retry of a failed unload) and, for an eviction, `By`. A draining model keeps its reason until the unload. The property test checks that every unload but a retry has a reason, and that only evictions name a `By`.
  - **Metrics.** `vramgate_requests_total` gains `reason` (the OpenAI error code vramgate wrote, `upstream_error` for a runtime's error status); `vramgate_admissions_total{model,phase}` counts every request for a pulled model by the phase it found (admin activations are not counted); `vramgate_queue_wait_seconds{model}` is the time from arrival to admission; `vramgate_model_exits_total{model,action,reason}` and `vramgate_evictions_total{model,by}` come from the core's reasons; `vramgate_model_mode{model,mode}`, `vramgate_build_info{version,goversion}`, `vramgate_trace_spans_dropped_total` and `vramgate_trace_export_failures_total`. There is no idle timeout in the scheduler, so there is no `idle` exit reason: models stay loaded until evicted.
  - **Tempo in Compose.** `grafana/tempo:3.1.2`, single binary, on an internal `tracing` network with Grafana and `tempo-sidecar` (a vramgate sidecar, `traces` on `control`, admitting `vramgate` only), as uid 64184, with 24 h of retention on a 512 MiB tmpfs, rings in memory, gRPC on its loopback and usage reporting off. Grafana has a Tempo data source. The compose test finds a chat request's trace with its load in Tempo, finds the run's prompt, the response and the keys in none of the stored traces, refuses the sidecar without a certificate and with litellm's, and serves a request with Tempo stopped.

## 10. Testing

| Layer | What | Where |
|---|---|---|
| Unit | catalog parsing/validation, PKI, alias resolution, store manifest/verification, OpenAI error mapping | CI |
| Scheduler | table-driven plus **property-based** tests (`pgregory.net/rapid`) of invariants 1–5 in §4.5 | CI |
| Fuzz | Go native fuzzing of the catalog parser and request model extraction | CI (short), nightly (long) |
| Fakes | `gpu.Fake` (implements the GPU interface) and `test/fakeruntime` (OpenAI-compatible server with configurable load delay, simulated VRAM claim, failure injection, streaming) | used by the layers above and below |
| Integration (no GPU) | full compose stack with fake runtimes: swap under load drops **zero** requests; crash recovery; orchestrator restart adopts runtimes; **mTLS rotation with 2-minute certificates under load drops zero requests**; a runtime cannot reach the internet; the container hardening policy holds; LiteLLM key, allow-list and limits behave correctly | CI |
| E2E (real GPU) | `make e2e-gpu` with the `dev` profile on the GTX 1660: real llama.cpp, TEI, speaches and a small VL model; one request per modality; a swap | local, manual |
| Benchmark (real GPU, M11) | `make bench`: `vramgate bench --disruptive` against `serve` with the `dev` profile measures time to first token, decode speed and latency per model, cold loads, swaps and a swap under 8 clients, then restores modes and aliases. Its report is committed (`docs/benchmarks/dev-gtx1660s.json`) and the README's and the reference's tables are generated from it; a test keeps them in sync. Operators run `vramgate bench` against their own deployment ([guide](../benchmarks/README.md)) | local, manual |

Tests are written test-first per the project workflow.

## 11. Repository layout

```
cmd/vramgate/                 main + subcommands
internal/
  catalog/                    schema, load, validate
  store/                      pull, verify, manifest, gc
  scheduler/                  pure Decide() core + loop
  runtime/                    Adapter interface
    vllm/ llamacpp/ tei/ speaches/
  backend/                    Backend interface
    docker/                   Docker Engine API implementation (via socket proxy)
  proxy/                      reverse proxy, SSE, queues, OpenAI errors
  pki/                        CA, issuance, rotation, file watching
  sidecar/                    mTLS sidecar
  gpu/                        GPU interface
    nvml/ fake/
  state/                      atomic state persistence, aliases
  admin/                      Unix-socket admin API + client
  audit/                      audit events
  doctor/                     environment checks
deploy/compose/               compose.yaml, profiles dev/prod, caddy/, litellm/, prometheus/, grafana/
catalog/                      dev.yaml, prod.yaml
test/
  fakeruntime/ integration/ e2e/
docs/
  architecture.md  THREAT_MODEL.md  adr/  runbooks/  design/
SECURITY.md  README.md  Makefile  .goreleaser.yaml  .golangci.yml
```

Interfaces at the seams: `runtime.Adapter`, `backend.Backend`, `gpu.GPU`. Each can be swapped and faked independently.

## 12. Milestones

Each milestone is shippable and demoable. Implementation plans are written one milestone at a time.

1. **M1 Hello GPU.** Catalog, `models pull` with verification, Docker backend, llama.cpp adapter, proxy, one on-demand model end-to-end on the 1660. CI skeleton (lint, unit).
2. **M2 Scheduler.** VRAM budget, pinned/on-demand, LRU eviction, aliases, swap with rollback, state persistence, reconciler with adoption, NVML plus learned VRAM, fakeruntime, integration-test harness.
3. **M3 All runtimes.** vLLM adapter (including warm standby via sleep mode), TEI (embed + rerank), speaches (ASR), VL OCR via llama.cpp (dev) and vLLM (prod). `catalog/dev.yaml` and `catalog/prod.yaml`.
4. **M4 API product.** LiteLLM, Postgres, Caddy, `litellm-config` rendering, virtual keys, allow-lists, limits, networks per §3.2.
5. **M5 mTLS.** `ca init`, issuance and rotation, sidecar, per-hop authorization, permissive mode, rotation-under-load test.
6. **M6 Production polish.** Container-policy test, egress-block test, metrics and dashboards and alerts, `doctor`, the release chain (GoReleaser, SBOM, cosign, SLSA, Scorecard), THREAT_MODEL, SECURITY.md, ADRs, runbooks, README with demo GIF and a "prior art" section (llama-swap, LiteLLM, Ollama) explaining the differences.

## 13. Assumptions to verify during implementation

These are external behaviours the design relies on. Each must be confirmed (and an ADR written if it fails) in the milestone where it is used.

- **vLLM sleep mode** (`--enable-sleep-mode`, `/sleep` and `/wake_up` endpoints) works for the chosen prod models in the pinned vLLM version (M3). *Open after M3:* the adapter follows vLLM v0.35.0's API (`POST /sleep?level=1`, `POST /wake_up`, `GET /is_sleeping`, dev mode only) and is tested against a fake; no vLLM image has run. To be verified on prod hardware. *After M6:* `make e2e-prod-gpu` (`test/e2e/prod-gpu.sh`) is the acceptance test for it on the prod GPU and writes the figures to report here; its dry run with fake vLLM runtimes (`make e2e-prod-gpu-dryrun`) passes on the GTX 1660.
- **Several vLLM instances share one GPU** correctly when each has a computed `--gpu-memory-utilization` (M3). *Open after M3:* the one-operation-at-a-time rule keeps start-ups from overlapping; verified only on prod hardware. *After M6:* `make e2e-prod-gpu` (`test/e2e/prod-gpu.sh`) is the acceptance test for it on the prod GPU and writes the figures to report here; its dry run with fake vLLM runtimes (`make e2e-prod-gpu-dryrun`) passes on the GTX 1660.
- **A TEI Turing image** exists for the 1660 and serves both embed and rerank models (M3). *Confirmed* on the GTX 1660 by `make e2e-gpu` on 2026-12-18. TEI runs as non-root on a read-only root filesystem.
- **speaches** exposes `/v1/audio/transcriptions` compatible with LiteLLM's audio routing (M3). *Confirmed* on the GTX 1660 by `make e2e-gpu` on 2026-12-18. It needs the image's group 1000 (`/home/ubuntu` is `0750`) and, on the GTX 1660, `WHISPER__COMPUTE_TYPE=int8_float32`, because float16 gives NaN on TU116.
- **LiteLLM routes** `/v1/rerank` and `/v1/audio/transcriptions` to an OpenAI-compatible upstream with a custom `api_base` (M4). *Confirmed* by `make compose-test` on 2026-12-19 with LiteLLM v1.108.33 and `api_base: http://vramgate:8090/v1`: rerank with the `hosted_vllm/` provider (`POST {api_base}/rerank` with the Cohere body; `cohere/` would call `/v2/rerank`), transcription with the `openai/` provider (the multipart upload is passed through). LiteLLM strips the provider prefix, so the orchestrator receives the alias or id. Also confirmed with real runtimes on the GTX 1660 by `make e2e-compose-gpu` on 2026-12-19 (TEI rerank, speaches transcription, and streamed `/v1/completions` from llama.cpp through LiteLLM).
- **The Hugging Face API exposes LFS SHA-256** per file for pinned revisions (M1). *Confirmed* by `make e2e-gpu` since M1: every pull checks each file against the hash the hub lists for the pinned commit (LFS SHA-256, or the git blob id of a small file).
- **bge-m3's pickle weights load in TEI** from the read-only store (after M6, for 8192-token embeddings; the model has no safetensors weights, so its catalog entry sets `allow_pickle`). *Confirmed* on the GTX 1660 on 2026-12-29 with TEI 1.10.1's Turing build through `vramgate serve`: TEI reads `pytorch_model.bin` itself, 1024-dimensional vectors (German and English sentences on the same subject at cosine 0.82, an unrelated one at 0.33), 14 s load, 1264 MiB measured. Warm-up with full 8192-token sequences runs out of memory on 6 GB without flash attention, so it needed `--max-batch-tokens 2048` there; the prod GPU's Blackwell build is unverified.
- **Prometheus reloads** client-certificate files without a restart (M5). *Confirmed* by `make compose-test` on 2026-12-28 with Prometheus v3.17.0 (prometheus/common v0.74.0, `config/http_config.go`: `tlsRoundTripper.RoundTrip` reads and hashes the CA, certificate and key files on every request and, when they changed, builds a new transport and closes the idle connections; `TLSConfig.getClientCertificate` loads the certificate and key per handshake). With one-minute leaves, Prometheus dialed new connections to the orchestrator after its first leaf had expired, every scrape stayed `up == 1`, the orchestrator logged no refused handshake from it, and the container was neither restarted nor recreated. One limit: Prometheus reads the certificate and the key file one after the other, so a scrape whose reads straddle the swap of `current` gets a pair that does not match and fails; the next scrape reads both again. At most one scrape per rotation can fail that way (every 4.7 days with 7-day leaves), never two in a row; the compose test allows exactly that.

## 14. Roadmap (post-v1)

- Fully air-gapped install: `vramgate bundle` / `import` (signed bundles of images and weights), a local OCI registry, and a documented manual fallback runbook.
- End-user SSO (OIDC/JWT validation, IdP group → model mapping).
- Kubernetes backend (implements `backend.Backend`).
- Multi-GPU placement.
- OpenTelemetry tracing. *Done in M7* (§9); spans from Caddy and LiteLLM remain.
- Runtime metrics passed through the orchestrator (vLLM's and llama.cpp's own `/metrics`: tokens per second, KV-cache use, the runtime's queue), labelled by model: the capacity signal the gateway's metrics cannot give.
- Admin web UI.
- A dedicated `/v1/ocr` document endpoint (Docling/PaddleOCR). *Done in M9* (§2, [ADR 0010](../adr/0010-docling-for-document-ocr.md)).
