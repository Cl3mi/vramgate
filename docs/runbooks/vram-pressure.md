# VRAM pressure

**Trigger.** `VramgateVRAMPressure`: reserved VRAM above 95 % of the budget (`vramgate_vram_bytes{kind="reserved",model=""}` against `kind="budget"`) while requests wait in a queue (`vramgate_queue_depth` above 0 at some point in the last 2 minutes, so waits now and then count), for 10 minutes. A full budget without waiting requests does not alert: that is how on-demand models work. Or clients get `503` with `does not fit in the VRAM budget` (`<id> needs N MiB, at most M MiB can be freed`), or loads keep evicting each other.

**What it means.** The scheduler packs models into the budget (GPU total minus `--vram-margin-mib`, 512 MiB, unless `VRAMGATE_VRAM_BUDGET_MIB` sets it). A full budget with on-demand models is normal: an idle on-demand model is put to sleep or unloaded when another needs room. It is a problem when pinned models leave too little room for the rest, when requests fail because a model can never fit, or when two busy models keep evicting each other (every request pays a cold load). Each reservation is `max(vram_estimate_mib, learned)`; the learned figure is measured after each load ([design §4.5](../design/2026-12-17-vramgate-design.md#45-scheduler)).

## Diagnose

```bash
# repository root
./bin/vramgate models status
nvidia-smi
```

In `models status`:

- `VRAM reserved X of Y MiB`: the total and the budget.
- Per model, `MODE` (`pinned` models are never evicted), `PHASE`, `RESERVED`, `NEED` (what a load reserves) and `LEARNED`. A `LEARNED` well below the estimate means the estimate is generous; a `LEARNED` above it means the model uses more than the catalog says.
- `IN-FLIGHT` and `QUEUED`: a model with requests is never evicted.

In `nvidia-smi`, processes that are not vramgate's runtimes use VRAM that the budget does not know about. With metrics, `vramgate_vram_bytes{kind="used"}` against `kind="reserved"` per model shows the same as `LEARNED` against `RESERVED`, and a growing `vramgate_model_load_seconds_count` shows churn. `vramgate_evictions_total` says who evicts whom (`model` was pushed out for `by`): two models that appear as each other's `by` keep evicting each other. Their traces show it per request ([slow or failed request](slow-request.md)).

## Fix

Pick what fits the cause, from the least to the most invasive:

```bash
# repository root
./bin/vramgate models standby <id>…               # idle on-demand vLLM models with standby_mib: keep only standby_mib
./bin/vramgate models activate --on-demand <id>   # unpin: the model becomes evictable when idle
./bin/vramgate models deactivate <id>             # unload and disable until it is activated again
```

- **Estimates.** If `LEARNED` stays well below `vram_estimate_mib`, lower the estimate in the catalog and restart the orchestrator (`(cd deploy/compose && docker compose restart vramgate)`). For vLLM the estimate is part of the runtime's arguments (`--gpu-memory-utilization`), so that runtime is reloaded instead of adopted. Leave a margin: a runtime that grows beyond its reservation is noticed only after it has loaded.
- **Learned figures.** There is no command to reset one. Each load measures again and replaces it, so a too-high figure from a past load corrects itself at the next load.
- **The budget.** Set `VRAMGATE_VRAM_BUDGET_MIB` in `.env` and `docker compose up -d vramgate`. Never set it above what is free on the GPU: VRAM held by other processes is not subtracted.
- **Foreign processes.** Stop GPU processes on the host that are not vramgate's.

## Verify

```bash
# repository root
./bin/vramgate models status      # VRAM reserved below 95 % of the budget, or enough room for the models that need it
```

Requests for the models that failed with `does not fit` succeed. The alert clears once the reservation is below 95 %, or no request has waited for 2 minutes (it fires after 10 minutes of both).

## Roll back

```bash
# repository root
./bin/vramgate models activate <id>      # pin again (loads now)
```

Revert a catalog or `.env` change and restart the orchestrator. A model put to sleep wakes at its next request by itself.
