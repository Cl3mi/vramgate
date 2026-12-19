# ADR 0001: One static Go binary for every vramgate role

- **Status:** Accepted
- **Date:** 2026-12-19

## Context

vramgate has several jobs: the orchestrator that schedules VRAM and proxies requests, the mTLS sidecar for components that cannot reload certificates, model downloads, the CA, the admin CLI, environment checks and the rendering of LiteLLM's model list (design §3.3). Each job could be its own program and image.

The deployment target is a single GPU server at a company that keeps inference data in-house. Every image is something to pin, scan, sign and update, and every dependency is supply-chain surface. The containers run read-only, without capabilities and as non-root (design §6.4), which favours a binary that needs nothing from its image.

## Decision

`cmd/vramgate` builds one static Go binary (`CGO_ENABLED=0`, `-trimpath`) with subcommands: `serve`, `sidecar`, `models`, `ca`, `doctor`, `litellm-config`, `healthcheck` and the admin commands (`cmd/vramgate/main.go`). The same binary is the host CLI and the only process in the image, which is distroless (`Dockerfile`, `build/release.Dockerfile`).

Dependencies stay minimal: `go.mod` requires only `gopkg.in/yaml.v3`. Everything else (the Docker Engine API client, TLS and the PKI, the Prometheus exposition, the reverse proxy) uses the standard library.

## Consequences

- One image (`ghcr.io/cl3mi/vramgate`) serves the orchestrator and the one-shot `pull` container in Compose, and from M5 on both sidecars and `ca init` as well. One SBOM, one signature, one Renovate update.
- The binary runs on the host and in a container without changes, which keeps `make e2e-gpu` (host mode) and the Compose stack on the same code.
- Writing our own Docker client, PKI and metrics costs code and tests that a library would provide (see ADR 0004 and ADR 0005). Each such component is kept to what vramgate uses, and the socket-proxy allowlist (ADR 0007) is checked against it.
- Every role carries the code of every other role. At about 9 MB stripped (linux/amd64) this does not matter.

## Alternatives considered

- **Separate binaries and images per role** (orchestrator, sidecar, CLI). Smaller images, but several release artifacts to sign and keep in step, for no gain in isolation: the roles run in separate containers either way.
- **The Docker SDK, client_golang and an NVML binding.** Less code to write, but dozens of transitive modules, and NVML needs cgo, which ends the static binary (ADR 0005).
- **A Python orchestrator next to LiteLLM.** One language with LiteLLM, but a large runtime image, no static binary, and weaker typing for the scheduler's invariants, which are tested property-based in Go (design §10).
