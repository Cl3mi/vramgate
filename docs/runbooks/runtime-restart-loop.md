# Runtime restart loop

**Trigger.** `VramgateRuntimeRestartLoop`: a model's runtime lost twice or more within an hour (`increase(vramgate_runtime_restarts_total[1h]) >= 2`). Three failures within 5 minutes open the circuit breaker instead, and `VramgateModelFailed` fires ([model failed](model-failed.md)); this alert catches a runtime that keeps getting lost more slowly than that. Or `runtime exited` / `wake failed: …` as the `REASON` in `models status`, and `runtime crashed` in the log.

**What counts.** `vramgate_runtime_restarts_total` counts runtimes lost while loaded: a runtime the reconciler finds gone or stopped (it checks every 10 s, `--reconcile-interval`), and a vLLM model that failed to wake. A load that never got ready is not a restart; that is [model failed](model-failed.md). Each loss also counts toward the circuit breaker: at the third failure without five minutes of `ready` in between, the model goes to `failed` for 5 minutes.

When a runtime is lost, the orchestrator logs its last 30 lines and removes the container. A pinned model reloads after 5 s, then 10 s; an on-demand model at its next request.

## Diagnose

```bash
# repository root
./bin/vramgate models status
# deploy/compose/
docker compose logs --no-log-prefix --since 1h vramgate | jq -cR 'fromjson? | select(.model == "<id>" and (.msg == "runtime crashed" or .msg == "crashed runtime output" or .msg == "waking model failed; removing its runtime"))'
docker ps -a --filter label=vramgate.instance=compose --filter label=vramgate.model=<id>
```

`runtime_logs` in `crashed runtime output` is the runtime's own last output. The container itself is usually gone already.

Then the host side of a crash:

```bash
journalctl -k --since '1 hour ago' | grep -i -e oom -e xid   # a kernel OOM kill (the container's memory limit), NVIDIA Xid errors (driver or GPU)
nvidia-smi
```

| Cause | Sign | Fix |
|---|---|---|
| Host memory limit | kernel OOM kill of the runtime's process | raise `memory_mib` in the catalog (default 16 GiB). A sleeping vLLM model keeps its weights in container RAM, so standby needs room for them |
| VRAM | CUDA out-of-memory in `runtime_logs` | VRAM held outside the budget, or an estimate that is too low: [VRAM pressure](vram-pressure.md) |
| One kind of request | crashes line up with certain requests in Caddy's access log (same time, same route) | the runtime's bug; keep the model off until the image is updated |
| Driver or GPU | Xid errors in the kernel log | the host's NVIDIA driver; `doctor` checks it |
| Arguments | the same error at every start | the catalog's `args` for the runtime |

## Fix

Remove the cause. A catalog change (`memory_mib`, `args`, `image`) takes effect when the orchestrator restarts: `(cd deploy/compose && docker compose restart vramgate)`. The changed spec means that runtime is reloaded, not adopted.

To stop the loop while you work on it, keep the model from loading, or move its alias:

```bash
# repository root
./bin/vramgate models deactivate <id>                   # disabled until activated again
./bin/vramgate models swap <alias> <id> <other-id>      # clients of the alias get another model meanwhile
```

When it is fixed, activate it in its mode, which also resets the breaker:

```bash
# repository root
./bin/vramgate models activate <id>                  # pinned
./bin/vramgate models activate --on-demand <id>      # on-demand
```

## Verify

`models status` shows the model `ready` (or `idle` for on-demand until a request), and it stays there: `vramgate_runtime_restarts_total{model="<id>"}` stops growing, and no new `runtime crashed` appears in the log. Send requests of the kind that crashed it before.

## Roll back

Revert the catalog change and restart the orchestrator, or swap the alias back once the model is stable.
