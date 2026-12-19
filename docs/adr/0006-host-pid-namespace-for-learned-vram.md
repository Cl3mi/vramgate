# ADR 0006: The orchestrator shares the host's PID namespace to learn VRAM use

- **Status:** Accepted
- **Date:** 2026-12-19

## Context

Catalog estimates of a model's VRAM are guesses. After each load the scheduler measures what the runtime really uses and reserves `max(estimate, learned)` from then on (design §4.5, `internal/scheduler/core.go`). Without that, an underestimated model can push the GPU out of memory when another one loads.

`nvidia-smi --query-compute-apps` reports memory per process, by host PID (ADR 0005). A runtime container's main process is often an init that starts the actual server, so the orchestrator needs the container's PID (from the Docker API) and its descendants, which it reads from `/proc/<pid>/task/*/children` (`internal/gpu/gpu.go`). Inside a container's own PID namespace, neither the host PIDs nor the runtime's processes are visible.

## Decision

The `vramgate` service in Compose runs with `pid: host` (`deploy/compose/compose.yaml`). It keeps every other restriction: a non-root uid, a read-only root filesystem, no capabilities, `no-new-privileges`, pids and memory limits.

Because of the shared PID namespace, it runs as a dedicated system account that owns only the data and run directories, not as a personal login (`deploy/compose/README.md`, "Residual risks").

## Consequences

- Learned VRAM works in Compose as it does on the host, and the scheduler's reservations reflect what runtimes really use.
- The orchestrator sees every process on the host. Without capabilities it cannot signal or trace processes of other users. Processes of its own uid it can signal, and it can read their environment and files through `/proc/<pid>/environ` and `/proc/<pid>/root`, unless AppArmor or SELinux confines the container. The dedicated account is what makes this acceptable: its processes are vramgate's own.
- This is a documented residual risk, in the deploy README and in the threat model. The static policy test of the Compose file allows `pid: host` for this one service only (`deploy/compose/compose_test.go`).
- The runtime containers keep their own PID namespaces.

## Alternatives considered

- **Total GPU memory before and after a load.** Works without host PIDs, but only while nothing else changes on the GPU; concurrent loads, a runtime growing its cache or another tenant make the figure wrong.
- **Only the catalog estimate.** No extra privilege, but no protection against estimates that are too low, which is the reason learned VRAM exists.
- **A small privileged helper with `pid: host`** that answers "VRAM of container X". Isolates the privilege, but adds a component and an API, and the helper's compromise would be no better contained than the orchestrator's.
- **NVML's per-process accounting inside the container.** Reports the same host PIDs, so it needs the same namespace.
