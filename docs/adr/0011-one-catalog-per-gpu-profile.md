# ADR 0011: One catalog per GPU profile, checked against its GPU

- **Status:** Accepted
- **Date:** 2026-12-31

## Context

A runtime image is built for certain GPUs: TEI ships one build per compute capability (Turing 7.5, Hopper 9.0, Blackwell 12.0), FP8 weights need compute 8.9 or later, and pinned models must leave room for the largest on-demand one. Until now this knowledge lived in catalog comments and in the operator's head, and a catalog that did not fit its GPU was found when a model failed at its first load: after the deploy, with a client waiting.

The two shipped catalogs each target one GPU and differ in their models, not only in their images: a 1.5B chat model on 6 GB, a 30B one on 96 GB.

## Decision

- **A catalog is written for one GPU.** An optional `gpu` block names it (`name`, `compute`, `vram_mib`), and each entry's optional `compute` says which compute capabilities its image and weights run on: `"7.5"`, `"7.5-12.0"` or `"8.9+"`, compared numerically.
- **`vramgate catalog check`** checks a catalog offline, against its `gpu` block or with `--host` against this host's GPU: the existing validation, the runtimes' dry run with the target's VRAM, the compute ranges, the fit (each model within the budget; the pinned models from serve's state file together with the largest on-demand model), and pickle weights without `allow_pickle`. Output and exit status are doctor's. CI runs it on both shipped catalogs (`make catalog-check`).
- **`doctor` and `serve` read the GPU** through nvidia-smi (`name, compute_cap, memory.total, driver_version`). `doctor` checks the catalog against it; `serve` logs it and refuses to start when an entry's compute range excludes it, as it refuses a catalog that fails the dry run. Without a compute capability to read, both warn and go on.
- Runtime flags that depend on the chip rather than its compute capability (speaches' compute type on the TU116, which lacks tensor cores) stay as `args` in the profile's catalog, with the comment that explains them.

## Consequences

- Moving to a new GPU is a new catalog (or a copy with other images and `compute`), and `catalog check --host` says before the deploy whether it can work there.
- A catalog without `gpu` and `compute` still loads and serves; `catalog check` warns about the missing ranges, `doctor` and `serve` do not.
- The ranges are declarations, not inspections: a wrong range admits a GPU the image fails on, and that model's first load fails as it did before. The shipped ranges cite where they come from, and a range only measured on the dev GPU says so.
- An entry's revision stays independent of the host: the image is the same wherever the catalog runs, so learned VRAM, adoption and container labels need no notion of GPU.

## Alternatives considered

- **One catalog with image variants per compute capability**, picked by `serve` at startup. One file for every GPU, but the model sets differ by VRAM anyway, and an entry's image (for Docling also its revision) would depend on the host, which the scheduler, adoption and learned VRAM would all have to carry. Not worth it while every deployment has one GPU.
- **A table in the binary from image tags to compute capabilities.** No catalog change, but knowledge that goes stale with every image release, and nothing for a third-party image.
- **Inspecting the image** (the CUDA architectures in its libraries). Exact, but it needs the image locally, tooling the images do not ship, and PTX makes the answer "this and newer, probably".
