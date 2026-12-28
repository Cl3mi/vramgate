# Model failed, breaker open

**Trigger.** The model-failed alert (`vramgate_model_state{state="failed"} == 1`, *M6, in progress*); the orchestrator answers `503` with `"code":"model_unavailable"`, `model failed to load: <id>: <reason>` and `Retry-After: 30`, which LiteLLM relays to clients in its own error format; `models status` shows `PHASE failed` with a `REASON`.

**How the breaker works** ([`internal/scheduler/core.go`](../../internal/scheduler/core.go)). Each failed load and each crash of a loaded runtime counts. A pinned model reloads after 5 s, then 10 s. At the third failure without five minutes of `ready` in between, the model goes to `failed`: its reservation is released and requests are refused for 5 minutes. Then it tries once more, a pinned model at once and an on-demand model at its next request; one more failure opens the breaker again for 5 minutes. A failed unload also shows as `failed` (`unload failed: …`) and is retried every 10 seconds. `models activate` resets the breaker, and so does a restart of the orchestrator (failures are not saved). Health does not change for a failed model.

## Diagnose

```bash
# repository root
./bin/vramgate models status                      # PHASE failed, REASON: the last failure
# deploy/compose/
docker compose logs --no-log-prefix --since 2h vramgate | jq -cR 'fromjson? | select(.model == "<id>")'
```

The log events carry the cause; `runtime_logs` holds the runtime's last 30 lines:

| Event (`msg`) | Meaning | Usual fix |
|---|---|---|
| `pulling runtime image failed` | Docker could not pull the catalog image | the host's network or proxy for Docker, or the digest in the catalog; `docker pull <image>` by hand |
| `runtime failed to start` | Docker refused the container | the error says why: a missing model directory, the GPU device, the memory limit |
| `model did not become ready` (`context deadline exceeded`) | the runtime did not answer its health check within `load_timeout` | read `runtime_logs`: a CUDA out-of-memory error, wrong `args`, or a load that needs a longer `load_timeout` |
| `runtime crashed`, then `crashed runtime output` | a loaded runtime exited | see [runtime restart loop](runtime-restart-loop.md) |
| `waking model failed; removing its runtime` | a vLLM model did not wake from standby | counts as a crash; `runtime_logs` has vLLM's error |

Then look at the GPU and the host:

```bash
nvidia-smi                                         # processes outside vramgate holding VRAM
journalctl -k --since '2 hours ago' | grep -i -e oom -e xid   # kernel OOM kills (memory_mib), NVIDIA Xid errors
# repository root
sudo ./bin/vramgate doctor --catalog catalog/prod.yaml --store /srv/vramgate/models \
  --pki-dir /srv/vramgate/pki --mtls-certs-dir /srv/vramgate/certs
```

VRAM held by other processes is not part of vramgate's budget: a runtime that finds less free memory than its reservation runs out of memory while it loads.

## Fix

**1. Remove the cause.** For a catalog change (`args`, `load_timeout`, `memory_mib`, `vram_estimate_mib`), edit the catalog and restart the orchestrator, which reads the catalog at start: `(cd deploy/compose && docker compose restart vramgate)`. For VRAM held elsewhere, stop that process or lower the budget ([VRAM pressure](vram-pressure.md)).

**2. Reset the breaker** in the model's mode, from the `MODE` column of `models status`:

```bash
# repository root
./bin/vramgate models activate <id>                # MODE pinned: loads now
./bin/vramgate models activate --on-demand <id>    # MODE on-demand: loads at its next request
```

`activate` without `--on-demand` pins the model, so use the flag for an on-demand one.

## Verify

```bash
# repository root
./bin/vramgate models status      # pinned: loading, then ready; on-demand: idle until a request
```

Send one request for the model through the edge (`200`, not `503`). With metrics, `vramgate_model_state{model="<id>",state="failed"}` is 0 again and the alert clears.

## Roll back

If the model cannot be fixed now, stop it from retrying, or move its alias away:

```bash
# repository root
./bin/vramgate models deactivate <id>                     # disabled until activated: clients get 503 "model is disabled"
./bin/vramgate models swap <alias> <id> <other-id>        # the alias serves another model; allowed while <id> is failed
```
