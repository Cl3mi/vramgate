# Slow or failed request

**Trigger.** A user reports that a request was slow, timed out (`504`) or failed (`429`, `503`). Or the dashboard shows high *Queue wait p95* or *Time to first token p95*, or many requests in *Requests by phase on arrival* that found their model `idle` (a cold load) or `sleeping` (a wake).

**What it means.** A request's time is spent in four places: waiting in its model's queue, an image pull, a load or wake it waited for (and the evictions made for it), and the runtime itself. The trace of the request shows which ([reference, Observability](../reference.md#observability)). The metrics show whether it is one request or a pattern.

## Diagnose

**One request.** In Grafana (through the SSH tunnel, [Observability](../../deploy/compose/README.md#observability)), go to *Explore* → *Tempo* and search with TraceQL. Traces are kept for 24 hours.

```text
{resource.service.name="vramgate" && name="POST /v1/chat/completions" && span.http.response.status_code >= 500}
{resource.service.name="vramgate" && name="vramgate.admit"} > {name="vramgate.load"}     # requests that waited for a load
{resource.service.name="vramgate" && name="vramgate.admit" && duration > 10s}            # queued for more than 10 s
{resource.service.name="vramgate" && span.vramgate.reason="evicted"}                     # evictions, under the request that caused them
```

In the trace:

| Span | Long means |
|---|---|
| `vramgate.admit` | The request waited. Its `vramgate.phase` says for what: `idle` (a cold load), `sleeping` (a wake), `loading` or `waking` (one already under way), `ready` (the queue of a busy model). |
| `vramgate.image_pull` | The runtime image was not local. The prefetch at startup (`vramgate.prefetch`) pulls them; check its `vramgate.images.failed`. |
| `vramgate.load`, `vramgate.wake` | A cold load or a wake. `vramgate.evicted` lists the models pushed out for it. Their `vramgate.unload` or `vramgate.sleep` spans are in the same trace. |
| `vramgate.runtime` | The runtime itself: the time to its `first_byte` event is the prompt's processing, the rest is generation. |

A request whose client sent a `traceparent` header is in the client's trace (search by its trace id).

**A pattern.** In Prometheus (Grafana, *Explore* → *Prometheus*):

```promql
sum by (model, phase) (increase(vramgate_admissions_total[1h]))          # how requests found their model
histogram_quantile(0.95, sum by (le, model) (rate(vramgate_queue_wait_seconds_bucket[1h])))
sum by (model, by) (increase(vramgate_evictions_total[1h]))              # who evicts whom
sum by (model, reason) (increase(vramgate_requests_total{reason!=""}[1h]))
```

Two models evicting each other in turn (each appears as the other's `by`) means the budget does not hold both for the traffic they get.

## Fix

- **Cold loads of a model that is used all day.** Pin it (`./bin/vramgate models activate --pinned <id>`) if it fits beside the other pinned models, or give a vLLM model `standby_mib`, so that eviction puts it to sleep and a wake replaces the cold load.
- **Two models evicting each other.** See [VRAM pressure](vram-pressure.md): lower estimates the learned figures show to be generous, or move one model to a smaller variant.
- **Image pulls on the first request.** Check that the prefetch ran (`runtime images prefetched` in the orchestrator's log, or the `vramgate.prefetch` span) and that the images are reachable ([model failed](model-failed.md)).
- **The runtime is slow.** Long prompts, or a model too large for the GPU's throughput; vramgate does not change that. `queue_full` (`429`) means more parallel requests than `max_queue`: raise it in the catalog if the runtime keeps up, or add capacity.
- **`504` while waiting.** `queue_timeout` in the catalog is shorter than the model's cold load. Raise it, or avoid the cold load as above.

## Verify

The same TraceQL search finds no new slow traces. `vramgate_admissions_total{phase="idle"}` grows more slowly for the model, and *Queue wait p95* goes down.

## Roll back

`./bin/vramgate models activate --on-demand <id>` undoes a pin. A catalog change rolls back like any other ([add a model](add-a-model.md#roll-back)).
