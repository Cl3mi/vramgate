# Roadmap

Where vramgate is and where it goes next. Each milestone is shippable on its own and ends with a test that proves it, not a feature list: **Done when** names the `make` target or test that has to pass. Decisions taken along the way go into an [ADR](adr/README.md); what was actually built goes into the [design spec](design/2026-12-17-vramgate-design.md) as an "as built" note.

The milestones are ordered, not dated.

| Status | Meaning |
|:-:|---|
| ✅ | Done and tested |
| ⏳ | In progress |
| ⬜ | Planned |

## Done

| Milestone | Scope | Status |
|---|---|:-:|
| **M1 Hello GPU** | Catalog, verified `models pull`, Docker backend, llama.cpp adapter, proxy, one on-demand model end to end | ✅ |
| **M2 Scheduler** | VRAM budget, pinned/on-demand, LRU eviction, aliases, swap with rollback, state, adoption, learned VRAM, integration harness | ✅ |
| **M3 All runtimes** | vLLM (warm standby via sleep mode), TEI embed + rerank, speaches ASR, VL OCR | ✅ |
| **M4 API product** | LiteLLM virtual keys, budgets, rate limits, Caddy TLS edge, isolated networks | ✅ |
| **M5 mTLS** | Internal CA, self-rotating certificates, sidecar, rotation under load | ✅ |
| **M6 Production polish** | Metrics, Prometheus, Grafana and alert rules, `doctor`, `models gc`, the runtime container-policy and egress-block tests, signed releases (SBOM, cosign, SLSA), threat model, runbooks, ADRs | ✅ |
| **After M6** | Catalog prices for LiteLLM budgets, Alertmanager with a webhook receiver and a watchdog, Caddy and LiteLLM following a restarted sidecar, the prod acceptance test (`make e2e-prod-gpu`, dry-run on the dev GPU), a snapshot of the release chain on every change to it, a real Hugging Face pull through the `pull` service in CI | ✅ |
| [**M7 Tracing**](#m7-tracing) | One OpenTelemetry trace per request, from queue wait through load or wake to the first byte, in Tempo behind mTLS; metrics for the phase on arrival, queue wait, exit reasons and error causes; 400 days of Prometheus | ✅ |
| [**M9 Document OCR**](#m9-document-ocr) | `/v1/ocr` in Mistral's OCR format: a PDF or image in, pages with Markdown, tables and layout blocks out, from a scheduled Docling runtime ([ADR 0010](adr/0010-docling-for-document-ocr.md)); priced per page | ✅ |
| [**M10 Hardware profiles**](#m10-hardware-profiles) | A catalog declares its GPU and each entry's compute capabilities; `vramgate catalog check`, `doctor` and `serve` refuse a catalog that cannot work on the GPU before a model starts ([ADR 0011](adr/0011-one-catalog-per-gpu-profile.md)) | ✅ |
| [**M11 Benchmark harness**](#m11-benchmark-harness) | `vramgate bench` measures a running deployment through its API and admin socket (time to first token, tokens/s, latency, cold loads, sleep and wake, swaps, a swap under load) and restores it; `make bench` on the dev GPU generates the README's and the reference's tables. The prod run is part of M8 | ✅ |

## Planned

| Milestone | Scope | Status |
|---|---|:-:|
| [**M8 Prod hardware and v0.1.0**](#m8-prod-hardware-and-v010) | The prod profile verified on a ~96 GB GPU; the first signed release | ⬜ |

### M7 Tracing

**Goal.** Explain a single slow or failed request: how long it queued, whether it waited for an image pull, a cold load or a wake, how long the runtime took, and when the first token came. Metrics show distributions (`vramgate_load_seconds`, the TTFT histograms) but cannot tie them to one request.

**Scope.**
- One trace per API request with spans for admission, the scheduler work the request waited for (image pull, load, wake), and the runtime call with the first byte as an event. A load is the child of the request that caused it; work nobody waited for (a pinned load at startup, a prefetch) is a root span.
- An incoming W3C `traceparent` is continued, so Caddy and LiteLLM can join the trace later without changes in vramgate.
- A hand-written tracer and OTLP/HTTP JSON exporter in `internal/trace`, like the hand-written metrics of [ADR 0004](adr/0004-hand-written-metrics.md): no new Go module dependency. Export is asynchronous and bounded; when the collector is slow or down, spans are dropped and counted, never a request delayed.
- Span attributes come from a fixed allowlist of keys; a key outside it fails the tests. No prompt, response, file, header value or key is ever an attribute.
- Grafana Tempo in the Compose stack on an internal network of its own, behind a sidecar (mTLS like every other hop), with a provisioned Grafana data source. Off unless `serve --otlp-endpoint` is set; on by default in Compose.
- Measurements that cannot be reconstructed later, recorded from now on: the phase a request found on arrival, queue wait, why a model left VRAM (evicted, swap, disabled, …) and which load evicted it, the error reason per request, build info.

**Out of scope.** Spans from Caddy and LiteLLM; logs or metrics over OTLP; tail sampling; traces that survive a Tempo restart.

**Done when.** Unit tests cover `traceparent` parsing, the OTLP/JSON encoding against a golden file, the exporter's batching, dropping and flushing, and the allowlist. `make compose-test` sends a chat request carrying a unique marker, finds its trace in Tempo with the request, admit, load and runtime spans, and finds the marker nowhere in the trace. ADR 0009 records the decision; the threat model covers Tempo as a data store.

### M8 Prod hardware and v0.1.0

**Goal.** Close the gap between "built" and "verified". The prod profile (vLLM, Blackwell builds) is tested only against fakes and a dry run on the 6 GB dev GPU. Before a release claims it, it has to run on the hardware it was designed for.

**Scope.**
- Run `make e2e-prod-gpu` on a ~96 GB GPU (RTX PRO 6000 Blackwell class): vLLM's sleep mode and wake, several vLLM instances sharing the GPU, and TEI's Blackwell build with bge-m3.
- Record the figures (load, sleep and wake times, measured VRAM per model, swap under load) in the design spec's assumptions (§13), and run `vramgate bench --disruptive` with `catalog/prod.yaml` through the edge: its report goes to `docs/benchmarks/` next to the dev GPU's ([guide](benchmarks/README.md)), and the README shows both.
- Fix what the run finds. An assumption that fails gets an ADR and a change, not a footnote.
- Tag v0.1.0 through the release chain ([runbook](runbooks/release.md)): binaries and image signed with cosign, SBOM, SLSA provenance, verified as [`SECURITY.md`](../SECURITY.md) describes.

**Out of scope.** New features. Anything that is not needed to make the prod profile pass goes to a later milestone.

**Done when.** `make e2e-prod-gpu` passes on the prod GPU and its report is in the design spec; the v0.1.0 release verifies with the commands in `SECURITY.md`; the README's status no longer says "not yet released".

### M9 Document OCR

**Goal.** OCR for documents, not only images. Today OCR is a vision-language model behind `/v1/chat/completions` (design §2): good for a photo or a single page, but it has no notion of a multi-page PDF, reading order, tables or layout. A client that needs a document as structured text currently has to split, render and reassemble it itself.

**Scope.**
- A `/v1/ocr` endpoint: a document in (PDF or image), text with its structure out (pages, blocks, tables; Markdown and JSON).
- A document runtime under the scheduler like any other: in the catalog, VRAM-budgeted, loaded on demand, hardened by the same container policy.
- Routed through LiteLLM with virtual keys, allow-lists and limits, and through Caddy with an upload limit of its own.
- The engine (Docling, PaddleOCR or another) chosen at the start of the milestone and recorded in an ADR, which also replaces design §2's "no dedicated endpoint" with the reason.

**Out of scope.** Handwriting, document classification, a pipeline that stores documents. The endpoint is stateless like the rest of the API.

**Done when.** `make e2e-gpu` and `make e2e-compose-gpu` OCR a multi-page test PDF with a table through the edge and check text that a model cannot guess (as the image OCR check already does), and the container-policy and egress tests cover the new runtime.

**As built.** Docling (docling-serve 1.39, CUDA 12.8, one image for both GPUs) as the runtime `docling` of the modality `document`, its weights in the digest-pinned image; Mistral's OCR format, which LiteLLM routes (`mistral/<name>`) and prices per page; inline documents only (a URL is refused, never fetched); EasyOCR in German and English for scans, embedded text for born-digital PDFs. The test document (`test/docpdf`) has a born-digital page and a scanned table; both GPU tests read its token, figure, cells and umlaut word on the GTX 1660 SUPER, and `make compose-test` covers the route, limits, spend, policy and egress with a fake Docling. The prod catalog's entry is validated and rendered, not yet run on the prod GPU (M8).

### M10 Hardware profiles

**Goal.** Bringing vramgate to a new GPU should be a catalog change with a check that fails before deploy, not a model that fails at its first load. Today the dev and prod catalogs pick image builds (TEI's Turing and Blackwell builds) and runtime flags by hand, and a catalog that does not fit the GPU is found when a model fails to load.

**Scope.**
- GPU detection at startup and in `doctor`: model, VRAM, compute capability, driver. A runtime image built for another compute capability is reported before it is started.
- `vramgate catalog check`: offline checks of a catalog against a host or a declared GPU. All pinned models fit together with the largest on-demand one; every image is pinned by digest and every model by revision; pickle weights are allowed only where the entry says so; aliases and locked aliases resolve.
- Hardware-specific settings (image build per compute capability, flags such as TEI's batch tokens or speaches' compute type) expressed in the catalog instead of known only from experience.

**Out of scope.** Several GPUs or hosts; non-NVIDIA GPUs.

**Done when.** `catalog check` has table tests for each rule and runs in CI against both shipped catalogs; `doctor` reports a mismatched image build in a test with a faked GPU; the [add-a-model runbook](runbooks/add-a-model.md) starts with `catalog check`.

**As built.** One catalog per GPU ([ADR 0011](adr/0011-one-catalog-per-gpu-profile.md)): an optional `gpu` block and a `compute` range per entry (`"7.5"`, `"7.5-12.0"`, `"8.9+"`). `vramgate catalog check` runs the validation, the runtimes' dry run, the compute, fit (with the pinned models of `--state`) and pickle rules against the declared GPU or with `--host` the host's; `make catalog-check` runs it in CI on both catalogs. `doctor` shows the compute capability and checks the catalog against the host GPU; `serve` logs the GPU and refuses to start on an image built for another one. On the GTX 1660 SUPER, `catalog check --host` passes the dev catalog and fails the prod one (FP8 and Blackwell TEI entries, the vLLM sizes). Chip-specific flags stay as commented `args` in their profile; image ranges are declared, not inspected.

### M11 Benchmark harness

**Goal.** Every deployment documents its own numbers. The README's benchmarks come from the dev GPU and the prod run; a new host should be able to produce the same table in one command.

**Scope.**
- `make bench` (or a `vramgate bench` command) against a running stack: cold load, sleep and wake, alias swap, time to first token and tokens per second per model, gateway overhead, requests dropped during a swap under load.
- A report in Markdown and JSON with the hardware, the catalog, the versions and the exact commands, so two runs can be compared.
- Numbers measured through the same paths production uses, not in-process shortcuts, except the gateway-overhead benchmark that exists to isolate vramgate.

**Out of scope.** Model quality evaluations; load testing of LiteLLM or Postgres.

**Done when.** The harness runs on the dev GPU in `make e2e-gpu`'s environment and on the prod GPU, and the README's benchmark tables are generated from its reports.

**As built.** `vramgate bench` in the binary ([guide](benchmarks/README.md)), against any OpenAI-compatible URL with a key from `--key-file` or `$VRAMGATE_BENCH_KEY`, and the admin socket. By default it measures only loaded models and changes nothing; `--disruptive` asks first and then measures cold loads (`--cold-runs`, default 3, since each costs a load), sleep and wake, alias swaps to a loaded model and back, and a swap under 8 clients. Afterwards, also after a failure or Ctrl-C, it restores modes and aliases and reloads what was loaded. `make bench` runs it on the dev GPU and regenerates the tables between `<!-- bench:… -->` markers from `docs/benchmarks/dev-gtx1660s.json`; `TestBenchTablesInSync` keeps them equal. Its first dev runs found that `models deactivate` returns before the runtime is gone (the bench now waits for it), and that a cold llama.cpp model's first token takes 89 s, not the 50–56 s the docs had: that was the time until the runtime reported ready. The gateway's version is not exposed and is reported as unknown. The prod GPU's report is part of [M8](#m8-prod-hardware-and-v010).
