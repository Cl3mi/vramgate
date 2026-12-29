# Swap a model

**Trigger.** An alias (`chat`, `embed`, …) should serve another catalog model. A swap changes no LiteLLM configuration and restarts nothing: LiteLLM sends the alias, the orchestrator resolves it ([design §4.4](../design/2026-12-17-vramgate-design.md#44-swap-semantics)). The target must already be in the catalog and pulled ([add a model](add-a-model.md) otherwise). An alias in the catalog's `locked_aliases` cannot be swapped (`alias … is locked`): `embed` in both catalogs, whose model a search index depends on. Change its target in the catalog, and re-index in the applications that use it ([connect a client](connect-a-client.md)).

The orchestrator picks one of two strategies from the free VRAM:

- **Zero downtime**, if the target fits beside the old model: it loads the target, flips the alias once the target is ready, then drains and unloads the old model.
- **Drain**, if it does not fit: new requests for the alias wait in the target's queue; the old model finishes its requests (at most `--drain-timeout`, 2 minutes by default; requests still running then are aborted), unloads, the target loads, the alias flips and the queue is released. Downtime is the drain plus the load. Requests that wait longer than the target's `queue_timeout` get `504`; more than its `max_queue` get `429`.

The CLI does not say in advance which strategy it will take; check it below.

## Diagnose: which strategy

```bash
# repository root
./bin/vramgate models list --catalog catalog/prod.yaml --store /srv/vramgate/models   # the target is pulled
./bin/vramgate models status
```

From `models status`:

- `alias <alias> -> <from>`: the current target. The swap names it as `<from>` and fails if it is another model.
- **Room** = the budget minus `VRAM reserved` (the line under the table), plus the `RESERVED` of every on-demand model other than `<from>` that is `ready` or `sleeping` with `IN-FLIGHT` and `QUEUED` at 0 (these can be evicted).
- The swap is zero-downtime when the target's `NEED` minus its `RESERVED` is at most the room. The alias flips at once when the target is already `ready`, or when `<from>` is not (`idle`, `sleeping`, `failed`): nothing has to drain.
- If another alias also points at `<from>`, `<from>` stays loaded, and a target that does not fit beside it fails with `does not fit beside <from>, which alias <other> still uses`.

To get zero downtime when it does not fit, make room first: put an idle vLLM model to sleep (`models standby <id>`), make a pinned model evictable (`models activate --on-demand <id>`), or stop one (`models deactivate <id>`, which disables it until it is activated again).

## Fix

```bash
# repository root
./bin/vramgate models swap <alias> <from> <to>
# a large model may need more than the default 15 minutes:
./bin/vramgate models swap --timeout 30m <alias> <from> <to>
```

It prints `<alias>: <from> -> <to> (<duration>)` when the alias points at the target. While it runs, `models status` shows `swap in progress: …`; one swap runs at a time.

If `<from>` was pinned, the target becomes pinned and `<from>` on-demand, unless another alias still uses `<from>`.

## Verify

```bash
# repository root
./bin/vramgate models status          # alias <alias> -> <to>; <to> ready; <from> unloaded unless another alias uses it
# deploy/compose/
docker compose logs --no-log-prefix --since 1h vramgate | jq -cR 'fromjson? | select(.audit == true and .action == "swap")'
```

The audit event has the caller's uid and `"result":"ok"`. Send one request for the alias through the edge. With metrics, `vramgate_swap_seconds{alias="<alias>"}` counts the finished swap.

The swap persists in `state.json`; a restart keeps the alias on `<to>`. Editing the catalog's `aliases:` default does not undo a swap.

## Roll back

**Automatic.** If the target fails to load, the alias stays on (or returns to) `<from>`, which is reloaded if the swap had unloaded it. The command fails with `swap failed: <to> did not load; alias <alias> still points to <from>`. Find why in the log ([model failed](model-failed.md)).

**By hand.** Swap back, with the same strategy rules:

```bash
# repository root
./bin/vramgate models swap <alias> <to> <from>
```
