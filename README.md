# vramgate

Production-hardened gateway for serving local AI models (chat LLMs, embedders, speech-to-text, OCR) from one GPU server behind a single OpenAI-compatible API. Inference data never leaves the machine.

> **Status:** early development. Milestones M1–M2: models are pulled with verified checksums and served from hardened llama.cpp containers by a VRAM-budget scheduler (several models resident, LRU eviction, pinned models, aliases with zero-downtime swaps, adoption of running runtimes across restarts). The remaining runtimes, API keys, mTLS and observability follow. The design is in [`docs/design/2026-12-17-vramgate-design.md`](docs/design/2026-12-17-vramgate-design.md).

## Quickstart (development, NVIDIA GPU)

Requirements: Go 1.27+, Docker with the NVIDIA Container Toolkit and CDI enabled (`docker info` lists `nvidia.com/gpu=all` under CDI devices).

```bash
make build
./bin/vramgate models pull --catalog catalog/dev.yaml --store .data/models --all
./bin/vramgate serve --catalog catalog/dev.yaml --store .data/models \
  --state .data/state.json --admin-socket .data/admin.sock

curl -s localhost:8090/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model":"chat","messages":[{"role":"user","content":"Hello"}]}'
```

`chat` is an alias from the catalog; concrete model ids work too. In a second terminal, manage the running gateway through its admin socket:

```bash
./bin/vramgate models status --admin-socket .data/admin.sock
./bin/vramgate models activate --admin-socket .data/admin.sock qwen2.5-0.5b-instruct   # pin: keep loaded
./bin/vramgate models swap --admin-socket .data/admin.sock chat qwen2.5-1.5b-instruct qwen2.5-0.5b-instruct
./bin/vramgate models deactivate --admin-socket .data/admin.sock --all                 # unload everything and disable it
```

`deactivate` is persistent: a disabled model is not served, not even on demand, and stays disabled across restarts until `models activate <id>` is run (add `--admin-socket` as above).

Docker is reached via `DOCKER_HOST` or `--docker-host` (default `unix:///var/run/docker.sock`).

The first request for a model starts its runtime container. Models stay loaded while they fit into the VRAM budget (GPU total from `nvidia-smi` minus `--vram-margin-mib`, or `--vram-budget-mib`); when a new model needs room, the least recently used idle on-demand model is unloaded. Stopping `serve` leaves loaded runtimes running, and the next start adopts them. Runtimes carry a `vramgate.spec` label, a hash of the container spec (image, args, env, mounts, port); on start, a running runtime whose spec no longer matches the catalog is removed and reloaded when next needed, not adopted. Runtimes from before this check carry no label and reload once. On the very first request the runtime image (several GB) is pulled first, outside the model's load timeout, so that request can take a while.

The defaults (`/var/lib/vramgate/models`, `/var/lib/vramgate/state.json`, `/run/vramgate/admin.sock`) need root. Unprivileged users pass `--store`, `--state` and `--admin-socket`, as above. Flags must come before positional arguments (for example model names), and stray arguments are rejected.

## What works so far

- **Verified model supply chain:** catalog entries pin a Hugging Face commit and a container image digest. Every downloaded file is checked against the SHA-256 (or git blob id) the hub publishes for the pinned commit, so corruption and CDN or transport tampering are caught; the hub itself is trusted. The hub endpoint must be https. Pickle weights are refused by default. Pulls resume and appear in the store only when complete.
- **Hardened runtimes:** runtime containers run as an unprivileged user with a read-only root filesystem, all capabilities dropped, `no-new-privileges`, pids and memory (16 GiB) limits, read-only model mounts, and the GPU passed through via CDI. Ports are published on `127.0.0.1` only. Images are pinned by digest. Catalog `args` that override vramgate's flags or make llama-server fetch weights (any `--hf-*`/`-hf*` flag, `*-url` flags) are rejected, and runtimes start with `--offline`.
- **OpenAI-compatible proxy:** streaming (SSE) responses pass through unbuffered. Authorization, Cookie and API-key headers are stripped before requests reach runtimes. Gateway errors use the OpenAI error schema; runtime errors are passed through.
- **VRAM scheduler:** a pure, property-tested core decides loads and evictions against the VRAM budget: pinned models are never evicted, models with requests in flight are never evicted, and requests that can never fit fail fast with `503` and `Retry-After`. After each load the runtime's real VRAM use is measured with `nvidia-smi` and remembered, and later loads reserve the larger of that and the catalog estimate. Per-model `max_queue` (`429` when full) and `queue_timeout` (`504`) bound waiting requests.
- **Aliases and swaps:** `models swap <alias> <from> <to>` loads the new model beside the old one when both fit, flips the alias and drains the old one: no request is dropped. Without room it drains the old model first and holds new requests until the new one is ready. If the new model fails to load, the alias stays on (or returns to) the old model.
- **State and recovery:** modes, aliases and learned VRAM persist in an atomically written state file. Runtimes are labelled with `--instance`, so two gateways on one Docker daemon leave each other's containers alone. A reconciler notices crashed runtimes; pinned models are reloaded with backoff, and repeated load failures open a circuit breaker.
- **Admin plane:** admin operations go only through a Unix socket (mode `0660`); every action is logged as an audit event with the caller's uid.
- **Corporate networks:** downloads honour `HTTPS_PROXY`/`NO_PROXY` and `SSL_CERT_FILE`. Runtime traffic never uses the proxy.

## Limitations

- One GPU per gateway. VRAM reservations are scheduling estimates: a runtime that outgrows its reservation is noticed (learned) only after it loaded, so keep a margin.
- A forced drain (`--drain-timeout`, default 2 minutes) aborts requests still running on the model being unloaded.
- In development mode, runtime containers sit on Docker's default bridge and have network egress. The internal no-egress network arrives with the deployment milestone.
- Bind mounts are not SELinux-relabelled. Hosts with enforcing SELinux are not supported yet.

## Development

```bash
make test      # unit, property-based and integration tests (no GPU needed)
make lint      # golangci-lint
make e2e-gpu   # real-GPU smoke test (pulls ~1.6 GB of models)
```

`make e2e-gpu` needs `curl`, `jq` and Docker.

## License

Apache-2.0
