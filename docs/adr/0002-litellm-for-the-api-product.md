# ADR 0002: LiteLLM provides the API product

- **Status:** Accepted
- **Date:** 2026-12-19

## Context

Clients need more than an OpenAI-compatible endpoint: a key per team or app, a model allow-list per key, RPM/TPM limits, budgets, and usage records (design §1.1, §6.1). That is a product of its own, with a key store, an admin API and accounting, and it has nothing to do with GPUs.

vramgate's own work is what existing gateways lack: VRAM-budget scheduling, the model lifecycle, swaps without dropped requests, self-rotating mTLS and verified model downloads (design §1). Building the API product as well would split the effort and repeat a solved problem.

## Decision

LiteLLM (`ghcr.io/berriai/litellm-non_root`, pinned by digest in `deploy/compose/compose.yaml`) with PostgreSQL owns the API product: virtual keys, allow-lists, limits, budgets and usage logging (design §3.1). The orchestrator owns everything GPU-related and has no notion of API keys.

- LiteLLM sees every catalog id and alias as a model whose upstream is the orchestrator. `vramgate litellm-config` renders that list from the catalog (`deploy/compose/litellm/dev.yaml`, `prod.yaml`), so aliases resolve in the orchestrator and a swap changes no LiteLLM configuration (design §4.3).
- Caddy in front of LiteLLM forwards only the six API routes; LiteLLM's key API and UI stay on the host's loopback (design §6.1, `deploy/compose/caddy/`).
- LiteLLM stores usage metadata, not prompt or response bodies (design §6.6). Its telemetry and callbacks are off, and it has no route to the internet (design §3.2).

## Consequences

- Keys, limits and budgets come from a widely used project instead of our own code. Rerank and transcription routing through LiteLLM was confirmed with real runtimes (design §13).
- LiteLLM adds a Python service and PostgreSQL to the stack, a large image to pin and scan, and a component that cannot enforce client certificates or reload them. The sidecar pattern (ADR 0003) covers that.
- Adding a catalog entry needs a re-render of the model list and a LiteLLM restart; swaps and aliases do not.
- LiteLLM's own vulnerabilities are outside vramgate's control; the edge allowlist in Caddy and the network isolation limit what reaches it.

## Alternatives considered

- **Keys and limits in the orchestrator.** One service fewer, but a second product to build and secure, and the orchestrator would hold secrets and per-key state it otherwise does not need.
- **An API gateway (Kong, Envoy with an auth service).** Strong routing and auth, but no OpenAI-aware token limits, budgets or usage per model without plugins we would write.
- **Ollama or llama-swap as the front.** They serve and swap models but have no per-key product, and they schedule without a VRAM budget across runtimes.
