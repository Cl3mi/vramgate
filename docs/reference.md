# Reference

The details behind the [README](../README.md): the catalog format, the CLI, metrics, traces and alerts, the security controls layer by layer, the test suites and the known limitations.

- [The catalog](#the-catalog)
- [Operating the gateway](#operating-the-gateway)
- [Metrics](#metrics) · [Observability](#observability)
- [Security model](#security-model)
- [Testing](#testing) · [Benchmarks](#benchmarks)
- [Limitations](#limitations)
- [Connecting a client application](#connecting-a-client-application)

## The catalog

Everything the gateway may run is declared in a versioned catalog. Weights are pinned to a commit and images to a digest:

```yaml
version: 1
gpu: {name: NVIDIA GeForce GTX 1660 SUPER, compute: "7.5", vram_mib: 6144}   # the GPU this catalog is for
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
    compute: "7.5+"                     # compute capabilities the image and weights run on
    args: [--ctx-size, "4096", --jinja] # --jinja: the chat template, for tool calls
    max_input_tokens: 3072              # optional: what clients may send and ask for,
    max_output_tokens: 1024             #   at most --ctx-size together
    load_timeout: 3m                    # queue_timeout defaults to load_timeout + 1m
    # memory_mib: 16384                 # optional container RAM limit (default 16 GiB)
    # price: {input_per_mtok: 0.10, output_per_mtok: 0.40}   # optional, for LiteLLM budgets
```

`memory_mib` caps the runtime container's host RAM. vLLM models with `standby_mib` need more than the default (see [Limitations](#limitations)). For vLLM the gateway rewrites `model` to the served name, so aliases work everywhere.

`max_input_tokens` and `max_output_tokens` go into LiteLLM's `model_info` with the runtime as `provider` and `region: on-premise`, which clients read from `/v1/model/info` to size their prompts (a client that finds none guesses, often more than the model takes); the catalog refuses sizes that add up to more than the context `--ctx-size` or `--max-model-len` sets. An alias gets the smallest sizes of its modality. `locked_aliases` lists aliases that a swap may not move and whose swap in the state file is ignored: `embed` in both catalogs, because another embedding model means re-indexing every document behind a search index. `allow_pickle: true` accepts pickle weights (`pytorch_model.bin`), which can run code when the runtime loads them; the prod catalog needs it for bge-m3, which has no safetensors weights, and the hash check against the pinned commit still applies.

A `docling` entry (document OCR, `/v1/ocr`) has no `source`: Docling's layout, table and OCR models are in its image, pinned by the image's digest, which is also the entry's revision. `models pull` has nothing to fetch for it, and `models list` shows it as `in image`. Its `args` take only docling-serve's tuning settings (`DOCLING_SERVE_ENG_LOC_NUM_WORKERS=…`, the batch sizes, `QUEUE_MAX_SIZE`); vramgate fixes everything else ([ADR 0010](adr/0010-docling-for-document-ocr.md)).

`gpu` names the GPU a catalog is written for, and `compute` per entry the compute capabilities its image and weights run on: `"7.5"` (one), `"7.5-12.0"` (a range) or `"8.9+"` (a minimum, as FP8 weights need). Both are optional. `vramgate catalog check` checks a catalog against its `gpu` block, or with `--host` against this host's GPU: the validation, the runtimes' dry run, the compute ranges, the fit (every model within the budget, and the pinned models of `--state` together with the largest on-demand one), and pickle weights without `allow_pickle`; it warns about entries without `compute`. `serve` refuses to start when an entry's range excludes the GPU. One catalog serves one GPU: moving to another is another catalog ([ADR 0011](adr/0011-one-catalog-per-gpu-profile.md)).

`price` is what LiteLLM charges a virtual key for each request, in the unit of the keys' `max_budget`; without it a model costs 0 and budgets never run out. Chat and OCR models take `input_per_mtok` and `output_per_mtok` (per million tokens), embedding models `input_per_mtok`, rerank models `per_query`, ASR models `per_audio_second` (LiteLLM measures the upload), document models `per_page`. An alias costs, field by field, the most of any model of its modality, because a swap can point it at any of them without a new LiteLLM config.

See [`catalog/dev.yaml`](../catalog/dev.yaml) for the complete development catalog, and [`catalog/prod.yaml`](../catalog/prod.yaml) for a ~96 GB GPU (vLLM chat and OCR with standby, TEI, speaches large-v3, Docling).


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
| `vramgate catalog check` | Checks a catalog (`--catalog`) offline against the GPU it declares, or this host's (`--host`): compute capabilities, fit with the pinned models (`--state`), pickle weights, the runtimes' dry run. Output and exit status as `doctor`'s. CI runs it on both shipped catalogs (`make catalog-check`). |
| `vramgate bench` | Measures a running gateway through its API (`--url`, with `--key-file` or `$VRAMGATE_BENCH_KEY`, `--ca-file` for the edge) and admin socket: time to first token, decode tokens/s and latency per model, `--runs` requests each after a warm-up. By default it measures only loaded models and changes nothing. `--disruptive` (asks first, or `--yes`) also measures cold loads, sleep and wake, alias swaps and a swap under 8 clients, then restores every mode and alias and reloads the models that were loaded, also after a failure or Ctrl-C. Writes JSON and Markdown (`--out`); exits 0, 1 (something skipped or failed) or 2. `vramgate bench report [--update FILE] REPORT.json` renders a report or regenerates the tables in docs. [Guide](benchmarks/README.md) |
| `vramgate doctor` | Checks the host: NVIDIA driver and the GPU's compute capability, CUDA version, the container toolkit's CDI spec, Docker (`--docker-host`), free disk in `--store`, the CA (`--pki-dir`) and published leaves (`--mtls-certs-dir`), the catalog (`--catalog`) against the GPU (`--state`, `--gpu-index`), its runtime images present locally, and the running gateway's health (`--admin-socket`). The clock is compared with `--time-url` only with `--online`. Each check prints `ok`, `warn`, `fail` or `skip` with a fix; exits 0, 1 (a warning) or 2 (a failure). |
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
- `serve --max-document-mib` (default 50) and `--max-document-pages` (default 1000) bound one `/v1/ocr` document: a larger one is `413`, a longer one `422`. Caddy's limit for `/v1/ocr` is 70 MiB, room for the base64 encoding of a 50 MiB document.
- Flags come before positional arguments, and stray arguments are rejected.
- Downloads honour `HTTPS_PROXY`, `NO_PROXY` and `SSL_CERT_FILE`. Runtime traffic never uses the proxy.


## Metrics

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
| `vramgate_document_pages_total` (pages of `/v1/ocr` documents converted) | `model` |
| `vramgate_swap_seconds` | `alias` |
| `vramgate_runtime_restarts_total` | `model` |
| `vramgate_cert_expiry_seconds` (seconds left), `vramgate_cert_warning_seconds` (seconds left at which health turns `degraded`) | `service` |
| `vramgate_health_status` (1 for the current status) | `status` |
| `vramgate_gpu_utilization_ratio`, `vramgate_gpu_temperature_celsius`, `vramgate_gpu_power_watts` | |
| `vramgate_gpu_memory_bytes` | `kind` (`used`, `total`) |

## Observability

**Prometheus and Grafana.** The Compose stack runs both on internal networks, without internet access: Prometheus on the control network, where it scrapes the orchestrator, and Grafana on a network of its own (`vramgate-grafana`) that only Prometheus and Caddy share ([setup guide, Observability](../deploy/compose/README.md#observability)). Prometheus scrapes `/metrics` every 15 s over mTLS with a leaf the orchestrator issues and renews like the sidecars'; it reads the files on every scrape, so rotation needs no restart (checked with one-minute leaves). Grafana's provisioned dashboard covers health, GPU and VRAM, models, requests, latency and time to first token, queues, the phase requests found on arrival, why models were unloaded or put to sleep, error reasons and certificates, and has every phone-home feature off. Prometheus keeps 400 days (or 10 GB): enough for trends over a year, such as how often a model is evicted or how many requests wait for a cold load. Neither publishes a port of its own: Grafana is reached through an SSH tunnel to Caddy's listener on the host's loopback, with the admin password from `secrets/grafana_admin_password`, and Prometheus through Grafana's Explore view.

```bash
ssh -N -L 13000:127.0.0.1:13000 gpu-host      # then http://localhost:13000, user admin
```

**Traces.** With `serve --otlp-endpoint` set (on by default in Compose), the orchestrator records a trace per API request and exports it over OTLP/HTTP (JSON) in batches ([ADR 0009](adr/0009-hand-written-tracing-to-tempo.md)):

| Span | Parent | What it shows |
|---|---|---|
| `POST /v1/...` | the client's `traceparent`, or none | method, route, status, body size, model (the name asked for and the catalog id), `error.type` |
| `vramgate.admit` | the request | the phase the model was in on arrival; its duration is the queue wait |
| `vramgate.image_pull`, `vramgate.load`, `vramgate.wake` | the oldest request waiting for the model (a root span if none) | runtime, measured VRAM, the models evicted for it (`vramgate.evicted`) |
| `vramgate.unload`, `vramgate.sleep` | the request that needed the room (an eviction), else none | `vramgate.reason`, `vramgate.by` |
| `vramgate.runtime` | the request | the runtime's status, with a `first_byte` event; the runtime gets this span's `traceparent` |
| `vramgate.prefetch` | none | images pulled at startup, and how many failed |

Attributes come from a fixed allowlist: no prompt, response, upload, header value or key, and a model name only once the catalog knows it. Export never delays a request: a full queue or an unreachable Tempo drops spans and counts them (`vramgate_trace_spans_dropped_total`). In Compose, Grafana Tempo keeps 24 hours of traces in memory, on an internal network behind a sidecar that admits only the orchestrator; Grafana's Explore view queries it (data source *Tempo*). An incoming `traceparent` is continued, so a client's own trace includes vramgate's spans.

**Alerts.** The rules in [`deploy/compose/prometheus/rules.yml`](../deploy/compose/prometheus/rules.yml) are unit-tested with `promtool test rules` (`make prometheus-check`), and each has a runbook ([alerts and runbooks](runbooks/README.md#alerts-and-health-reasons)):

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

**Alerting.** Alertmanager, on an internal network shared only with Prometheus, posts the firing alerts as JSON to the URL in `secrets/alertmanager_webhook_url`, which `init-secrets.sh` leaves empty; write your receiver's URL into it, or point `VRAMGATE_ALERTMANAGER_CONFIG` at your own configuration for e-mail, Slack or a pager ([setup guide, Alerting](../deploy/compose/README.md#alerting)). It is the one long-running container with a way out (`alert-egress`), for its notifications. `make compose-test` sends alerts through it to a test receiver. `vramgate health` from cron also catches what no alert covers, such as a root key left in the data directory.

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
| **Runtime images** | Pinned by digest. Catalog `args` that override vramgate's flags or make llama-server fetch weights (`--hf-*`, `-hf*`, `*-url`) are rejected. Runtimes run offline (llama.cpp with `--offline`, TEI on a local directory, speaches, vLLM and Docling with `HF_HUB_OFFLINE=1`; Docling also with its remote services, plugins and custom model configurations off). |
| **Runtime containers** | Unprivileged user (uid 65534; speaches also gets the image's group so it can reach its interpreter, never gid 0), read-only root filesystem, all capabilities dropped, `no-new-privileges`, pids and memory limits (16 GiB by default, `memory_mib` raises it per model), read-only model mounts, GPU via CDI, ports on `127.0.0.1` only. |
| **Request path** | Only the six API endpoints are forwarded, each only to models of its modality; runtime admin endpoints are unreachable. `Authorization`, `Cookie` and API-key headers are stripped before requests reach runtimes. Gateway errors use the OpenAI error schema. Runtime errors pass through for chat, completions, embeddings and vLLM; rerank, transcription and document OCR are rewritten routes, where non-2xx runtime responses are converted to the OpenAI format. |
| **Admin plane** | Unix socket only (`0660`); a second instance refuses to take over a live socket. Every action is audited with the caller's uid, and actions a client abandons are recorded as `pending`, not `error`. |
| **Edge and API keys** (Compose) | Caddy: TLS 1.2+, the nine API routes only, a client address allowlist, matched on the exact raw path (`404` in the OpenAI format for everything else, including LiteLLM's key API and UI), 10 MB JSON, 26 MB upload and 70 MiB document limits, security headers, spoofable headers and every client `X-Litellm-*` header stripped, LiteLLM's response headers removed, keys and query strings kept out of the access log. LiteLLM: a virtual key per team or app with a model allow-list, limits and budgets; the master key and key API only on the host's loopback. No prompts or responses are stored. |
| **Internal mTLS** (Compose) | Caddy → LiteLLM → orchestrator is mutual TLS 1.3 with SPIFFE-style identities (`spiffe://vramgate/<service>`) and an allow-list per listener: the orchestrator's API serves its data API only to `litellm` and `/metrics` only to `prometheus` (`403` otherwise), LiteLLM's sidecar accepts only `caddy`, and every client checks the server's identity. LiteLLM listens on its own loopback only. Caddy listens only on its edge address, not on the control network. Own CA (root 10 years, intermediate 1 year, name-constrained to `spiffe://vramgate/`), keys encrypted at rest; the orchestrator gets the intermediate and its passphrase only, the root key and its own passphrase stay with the `ca` tool and belong off the machine (health turns `degraded` if a root key is in the orchestrator's `pki/`). 7-day leaves renewed at two thirds of their life, loaded per handshake, so rotation drops nothing (tested under load with one-minute leaves). Health turns `degraded` 48 hours before a leaf or 30 days before the intermediate expires, and in the permissive escape-hatch mode. |
| **Networks and Docker access** (Compose) | Runtimes, LiteLLM, Postgres, the orchestrator, Prometheus, Grafana and Caddy have no internet access, TCP or DNS (tested from each network namespace); only the one-shot `pull` container does, and Alertmanager, on a network of its own, to deliver notifications. The orchestrator reaches Docker through a socket proxy that allows exactly its nine API calls and bind mounts only from the model store (both tested). The orchestrator runs as a dedicated system account, since it shares the host's PID namespace; Caddy, LiteLLM and the socket proxy run as uids of their own, so no host process of a shared uid reads their environment through `/proc`. Every container is non-root, read-only, without capabilities, with pids and memory limits; a test checks the Compose file, and the compose test inspects every running container and runtime. |

### Verifying a release

Releases are built by GitHub Actions from a tag: static binaries and a multi-arch image (`ghcr.io/cl3mi/vramgate`), each with an SBOM, signed with cosign keyless signing and with SLSA build provenance. [`SECURITY.md`](../SECURITY.md#verifying-a-release) has the commands to check them, and how to report a vulnerability. Every change to the release files builds a snapshot of the same chain in CI, without publishing or signing ([release runbook](runbooks/release.md)).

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

## Benchmarks

Every number below was measured on the development machine, a **GTX 1660 SUPER (6 GB)** with an **Intel i5-9400F**, with the dev catalog, by `make bench`. It runs `vramgate bench --disruptive` against `serve` on its plain listener, so the figures leave out Caddy and LiteLLM. The tables are generated from [its report](benchmarks/dev-gtx1660s.json), and the [benchmarks guide](benchmarks/README.md) explains how to run the same bench on another host and what each figure means.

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

**Per model.** Learned VRAM is read from the runtime's process tree; "Loaded" is the median time to first token (chat, OCR) or request latency with the model loaded; "Cold load" is the median time from the request that starts the runtime to its first token or answer.

<!-- bench:models:begin -->
| Model | Runtime | VRAM estimate | Learned | Loaded | Decode | Cold load |
|---|---|---:|---:|---:|---:|---:|
| qwen2.5-0.5b-instruct | llamacpp | 1024 MiB | 540 MiB | – | – | – |
| qwen2.5-1.5b-instruct | llamacpp | 2048 MiB | 1198 MiB | 7.65 ms to first token | 150 tok/s | 88.9 s |
| bge-small-en-v1.5 | tei | 1024 MiB | 176 MiB | 94.3 ms | – | 8.95 s |
| ms-marco-minilm-l6-v2 | tei | 1024 MiB | 176 MiB | 47.6 ms | – | 8.55 s |
| whisper-small | speaches | 1536 MiB | 452 MiB | 376 ms | – | 5.16 s |
| qwen2.5-vl-3b-instruct | llamacpp | 4096 MiB | 3564 MiB | 14.1 ms to first token | 93.6 tok/s | 119 s |
| docling-1.39 | docling | 2560 MiB | 662 MiB | 2020 ms | – | 16.5 s |
<!-- bench:models:end -->

A restarted `serve` serves again in **≈ 70 ms with 0 reloads**, adopting its running runtimes (`make e2e-gpu`, "restart adopts the running runtime"). This is not a bench figure: the bench cannot restart a gateway that systemd or Compose runs.

Notes:
- **Overhead.** The gateway-overhead benchmark runs in-process against a fake runtime that answers instantly, so it isolates what vramgate adds: alias resolution, admission through the event loop, and one extra HTTP hop. Against a real model's response time of tens to thousands of milliseconds, 0.14 ms is noise.
- **Cold loads.** A cold llama.cpp model sends its first token 89 s (Qwen2.5-1.5B) to 119 s (Qwen2.5-VL-3B) after the request that starts it on this card: 48–55 s until the runtime reports ready (`load_seconds` in serve's log), then 35–65 s until the first request's first token. Both are runtime start-up, not reading the weights. Measured against the runtime directly, without vramgate, Qwen2.5-0.5B sent its first token 58 s after `/health` turned ready (51 s after the start) and then paused 16 s mid-stream, while the second request answered in 27 ms. A likely cause is CUDA's kernel cache not surviving between containers (not confirmed). That cost is exactly what adoption avoids on every gateway restart.
- **Reservations stay conservative.** The scheduler reserves `max(estimate, learned)`, so a model that uses less than its estimate still reserves the estimate. Tighten `vram_estimate_mib` in the catalog to pack more models.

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

vramgate can be the OpenAI-compatible endpoint of an application with its own expectations: one base URL and one key, model names of its own (aliases), tool calls for its agents, context sizes on `/v1/model/info`, an embedding model that cannot change under its index (`locked_aliases`), and access limited to the application's server (`VRAMGATE_ALLOWED_CLIENTS`). The [runbook](runbooks/connect-a-client.md) walks through it and lists what vramgate does not provide.

