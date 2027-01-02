# Benchmarks

`vramgate bench` measures a running gateway on its own hardware, through the same paths production uses: the API URL clients call, with a key, and the admin socket for loads, swaps and sleeps. It writes a report as JSON and Markdown that records the host, the gateway URL, the catalog (file and SHA-256) and the exact command line, so two reports can be compared.

The committed report, [`dev-gtx1660s.json`](dev-gtx1660s.json), is from the development machine (GTX 1660 SUPER, 6 GB). The benchmark tables in the [README](../../README.md#benchmarks) and the [reference](../reference.md#benchmarks) are generated from it, and a test keeps them in sync. The prod GPU's report follows with the first prod run ([M8](../ROADMAP.md)).

## Running it

On the gateway's host, against `serve`'s listener (no key needed):

```sh
vramgate bench --url http://127.0.0.1:8090 --catalog catalog/dev.yaml --out ./bench
```

Against the [Compose](../../deploy/compose/README.md) edge, through Caddy and LiteLLM, with a virtual key that may call every model in the catalog:

```sh
vramgate bench --url https://gpu-host --key-file bench.key \
  --admin-socket /run/vramgate/admin.sock --catalog catalog/prod.yaml --out ./bench
```

With the self-signed development certificate (`gen-dev-cert.sh`), add `--ca-file deploy/compose/tls/cert.pem`.

The key comes from `--key-file` or `$VRAMGATE_BENCH_KEY`, never from a flag value, and it is never written to the report. `--models` picks ids or aliases (default: every alias target), `--runs` sets the requests per measurement (default 10, after one uncounted warm-up request). Without `--out` the Markdown goes to stdout, and progress goes to stderr.

`make bench` does all of this for the dev profile: it serves `catalog/dev.yaml` on a plain listener, runs the in-process overhead benchmark, then `vramgate bench --disruptive --yes`, copies the report to `docs/benchmarks/dev-gtx1660s.json` and regenerates the docs' tables.

## Default and disruptive mode

By default the bench **changes nothing**. It sends its fixed workloads only to models that are already loaded, and lists the others as "not loaded". That makes it safe to run against a deployment in use, although its requests compete with clients for the GPU.

`--disruptive` measures what needs the deployment changed, and asks for confirmation on a terminal (or takes `--yes`). The confirmation names the models it will unload and the aliases it will swap:

- **Cold load**: the model is unloaded and made on-demand, then the first request is timed to its first token or answer. This is what a client waits for when its model is not loaded. It runs `--cold-runs` times (default 3) per model, since each costs a full load.
- **Sleep and wake** (models with `standby_mib`): the time until the model is asleep, then the first request's time to its first token.
- **Alias swap**: for each unlocked alias with a second model of its modality, the swap to that model and back, each to a loaded model, `--cold-runs` rounds. Each swap unloads the model it leaves, so every round costs two loads.
- **Swap under load**: 8 clients send the workload to the alias during one swap there and one back. It counts the requests that failed or whose stream broke. 0 is the expected result.

Afterwards, and also after a failed measurement or Ctrl-C, the bench restores every model's mode and every alias, and sends one request to each model that was loaded before, so it is loaded again. A disruptive run makes clients of the measured models wait for cold loads. Run it in a maintenance window.

## What each figure means

Each figure is reported as p50, p95, min and max over its runs (nearest rank).

| Figure | Workload | Meaning |
|---|---|---|
| Time to first token (`ttft`) | chat: a fixed story prompt, streamed, `max_tokens: 128`, temperature 0. OCR: the same with a small image | from sending the request to the first content token |
| Decode (`decode`) | as above | tokens per second from the first to the last content token. Tokens come from the answer's `usage`, or are counted from the stream when the runtime sends none |
| Total time (`total`) | as above | the whole streamed answer |
| Latency (`latency`) | embed: 16 short texts. rerank: 1 query, 16 documents. asr: a 10 s WAV. document: the two-page test PDF | the whole request |
| Real-time factor (`rtf`) | asr | latency over the 10 s of audio; below 1 is faster than real time |
| Per page (`per_page`) | document | latency over the pages the gateway reports |
| Cold load to first byte (`cold_ttfb`) | the model's workload | see above |
| Standby, wake (`standby`, `wake_ttfb`) | | see above |
| Alias swap (`swap`) | | see above |
| Failed requests during a swap (`swap_failed_requests`) | | see above |
| Gateway overhead (`overhead_direct`, `overhead_gateway`) | `go test -run '^$' -bench GatewayOverhead -count 6 ./test/integration`, passed with `--overhead` | one non-streamed request straight to a fake runtime that answers instantly, and through the scheduler and the proxy, **in-process**. The difference is what vramgate adds per request. It is the only figure that isolates vramgate, and the only one not measured against the running deployment |

Measurements that could not run are listed with the reason: "not loaded", "no standby_mib", "locked alias", "no second model of its modality", or "failed:" with the error (for example a 403 when the key may not call the model). The exit status is 0 when everything was measured, 1 when something was skipped or failed, and 2 for usage errors.

## Comparing reports

A report's header says what it measured: the GPU, its compute capability, VRAM and driver, the CPU, the gateway URL and whether it was the edge (`https`) or `serve` directly, and the catalog's SHA-256. Compare reports only when these match, or when the difference is what you are measuring: a new runtime image, a driver update, a catalog change.

`vramgate bench report REPORT.json` renders a report's Markdown again. `vramgate bench report --update README.md --update docs/reference.md REPORT.json` regenerates the sections between `<!-- bench:NAME:begin -->` and `<!-- bench:NAME:end -->` in those files (`summary`, `models`). The prose around them is written by hand.

Restarting the gateway and adopting its runtimes is measured by `make e2e-gpu`, not by the bench, which cannot restart a gateway that systemd or Compose runs.
