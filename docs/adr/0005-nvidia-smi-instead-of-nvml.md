# ADR 0005: GPU figures from `nvidia-smi`, not NVML through cgo

- **Status:** Accepted
- **Date:** 2026-12-19

## Context

The scheduler needs the GPU's total memory and, after each load, the memory a runtime actually uses (learned VRAM, design §4.5). Metrics add utilization, temperature and power (design §9). The design names NVML as the source.

NVML is a C library. The Go bindings (`github.com/NVIDIA/go-nvml`) load `libnvidia-ml.so` through cgo, so the binary would need `CGO_ENABLED=1`, a C toolchain at build time and a glibc of a compatible version at run time. That ends the static binary of ADR 0001 and complicates the arm64 cross build. `nvidia-smi` ships with every driver and wraps the same library.

## Decision

`internal/gpu` defines the `GPU` interface (`TotalMiB`, `ProcessMiB`). `gpu.NvidiaSMI` implements it by running `nvidia-smi -i <index> --format=csv,noheader,nounits` with `--query-gpu=memory.total` and `--query-compute-apps=pid,used_memory` (`internal/gpu/gpu.go`). Each call has a 10 s timeout, since the tool can hang on a wedged GPU. `gpu.Fake` implements the same interface for tests.

In Compose the CDI device `nvidia.com/gpu=all` injects `nvidia-smi` and NVML into the orchestrator container. That is why the image uses distroless `base` (with glibc) rather than `static`, although the binary itself is static (`Dockerfile`).

M6 extends the same approach to the GPU metrics: one `--query-gpu=utilization.gpu,temperature.gpu,power.draw,memory.used,memory.total` call per poll interval, values parsed as floats, and a `[N/A]` field omits the metric instead of reporting 0.

## Consequences

- The binary stays static and cross-compiles for arm64 without a C toolchain.
- Each query starts a process (tens of milliseconds). The scheduler queries after loads and on a poll interval, never per request, so this does not matter.
- The CSV output is an interface we parse: field formats differ between drivers (the 620 driver prints temperatures with decimals), so the parsers accept floats and are unit-tested (`internal/gpu/gpu_test.go`).
- Per-process figures from `nvidia-smi` carry host PIDs, which leads to ADR 0006.
- Hosts without NVIDIA hardware run with `--gpu none` or the fake; AMD or Intel GPUs would need another implementation of the interface.

## Alternatives considered

- **go-nvml with cgo.** Direct and fast, no process per query, but a dynamic binary tied to the build host's glibc, and cgo in every build and test.
- **Loading NVML without cgo** (for example through `purego`). Keeps `CGO_ENABLED=0`, but adds a dependency that resolves C symbols at run time; a mismatch fails at run time instead of in a parseable error message.
- **DCGM exporter.** Rich GPU metrics for Prometheus, but a separate privileged container, and it does not answer the scheduler's per-process question.
