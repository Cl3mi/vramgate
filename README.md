# vramgate

Production-hardened gateway for serving local AI models (chat LLMs, embedders, speech-to-text, OCR) from one GPU server behind a single OpenAI-compatible API. Inference data never leaves the machine.

> **Status:** early development. Milestone M1: models are pulled with verified checksums and served on demand from hardened llama.cpp containers, one model at a time. The VRAM scheduler, the remaining runtimes, API keys, mTLS and observability follow. The design is in [`docs/design/2026-12-17-vramgate-design.md`](docs/design/2026-12-17-vramgate-design.md).

## Quickstart (development, NVIDIA GPU)

Requirements: Go 1.27+, Docker with the NVIDIA Container Toolkit and CDI enabled (`docker info` lists `nvidia.com/gpu=all` under CDI devices).

```bash
make build
./bin/vramgate models pull --catalog catalog/dev.yaml --store .data/models --all
./bin/vramgate serve --catalog catalog/dev.yaml --store .data/models

curl -s localhost:8090/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model":"qwen2.5-0.5b-instruct","messages":[{"role":"user","content":"Hello"}]}'
```

Docker is reached via `DOCKER_HOST` or `--docker-host` (default `unix:///var/run/docker.sock`).

The first request for a model starts its runtime container; requesting another model swaps it. On the very first request the runtime image (several GB) is pulled first, outside the model's load timeout, so that request can take a while.

The default store, `/var/lib/vramgate/models`, needs root. Unprivileged users pass `--store`, as above. Flags must come before positional arguments (for example model names), and stray arguments are rejected.

## What M1 already does

- **Verified model supply chain:** catalog entries pin a Hugging Face commit and a container image digest. Every downloaded file is checked against the SHA-256 (or git blob id) the hub publishes for the pinned commit, so corruption and CDN or transport tampering are caught; the hub itself is trusted. The hub endpoint must be https. Pickle weights are refused by default. Pulls resume and appear in the store only when complete.
- **Hardened runtimes:** runtime containers run as an unprivileged user with a read-only root filesystem, all capabilities dropped, `no-new-privileges`, pids and memory (16 GiB) limits, read-only model mounts, and the GPU passed through via CDI. Ports are published on `127.0.0.1` only. Images are pinned by digest. Catalog `args` that override vramgate's flags or make llama-server fetch weights (any `--hf-*`/`-hf*` flag, `*-url` flags) are rejected, and runtimes start with `--offline`.
- **OpenAI-compatible proxy:** streaming (SSE) responses pass through unbuffered. Authorization, Cookie and API-key headers are stripped before requests reach runtimes. Gateway errors use the OpenAI error schema; runtime errors are passed through.
- **Corporate networks:** downloads honour `HTTPS_PROXY`/`NO_PROXY` and `SSL_CERT_FILE`. Runtime traffic never uses the proxy.

## Limitations in M1

- One model runs at a time. Switching models removes the running container immediately, so in-flight requests to the previous model, streaming ones included, are aborted. Draining comes with the M2 scheduler.
- In development mode, runtime containers sit on Docker's default bridge and have network egress. The internal no-egress network arrives with the deployment milestone.
- Bind mounts are not SELinux-relabelled. Hosts with enforcing SELinux are not supported yet.
- Requests wait for a model load without a queue limit (`max_queue` is enforced from M2).

## Development

```bash
make test      # unit tests with the race detector
make lint      # golangci-lint
make e2e-gpu   # real-GPU smoke test (pulls ~1.6 GB of models)
```

`make e2e-gpu` needs `curl`, `jq` and Docker.

## License

Apache-2.0
