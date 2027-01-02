# vramgate bench, 2027-01-02 10:00 UTC

| | |
|---|---|
| Host | NVIDIA GeForce GTX 1660 SUPER, 6144 MiB, compute 7.5, driver 620.85.02; Intel(R) Core(TM) i5-9400F CPU @ 2.90GHz |
| Gateway | http://127.0.0.1:8090 (direct), vramgate v0.1.0-dev |
| Catalog | catalog/dev.yaml, sha256 5d41402abc4b |
| Command | `vramgate bench --disruptive --yes --overhead .data/bench/overhead.txt --out .data/bench` |

## Models

| Model | Runtime | VRAM estimate | Learned | Loaded | Decode | Cold load |
|---|---|---:|---:|---:|---:|---:|
| qwen2.5-1.5b-instruct-q4 | llamacpp | 2048 MiB | 1198 MiB | 41.2 ms to first token | 63.4 tok/s | 50.4 s |
| bge-small-en-v1.5 | tei | 512 MiB | – | 8.12 ms | – | 6.2 s |

## Loaded models

| Measurement | Model | Runs | p50 | p95 | Min | Max | Note |
|---|---|---:|---:|---:|---:|---:|---|
| Time to first token | qwen2.5-1.5b-instruct-q4 | 10 | 41.2 ms | 48.9 ms | 39.5 ms | 48.9 ms |  |
| Decode | qwen2.5-1.5b-instruct-q4 | 10 | 63.4 tok/s | 64.1 tok/s | 60 tok/s | 64.1 tok/s |  |
| Total time | qwen2.5-1.5b-instruct-q4 | 10 | 2056 ms | 2101 ms | 2011 ms | 2101 ms |  |
| Latency | bge-small-en-v1.5 | 10 | 8.12 ms | 9.5 ms | 7.9 ms | 9.5 ms |  |

## Cold loads and sleep

| Measurement | Model | Runs | p50 | p95 | Min | Max | Note |
|---|---|---:|---:|---:|---:|---:|---|
| Cold load to first byte | qwen2.5-1.5b-instruct-q4 | 10 | 50.4 s | 55.6 s | 49.9 s | 55.6 s |  |
| Cold load to first byte | bge-small-en-v1.5 | 10 | 6.2 s | 7.1 s | 5.9 s | 7.1 s |  |

## Alias swaps

| Measurement | Model | Runs | p50 | p95 | Min | Max | Note |
|---|---|---:|---:|---:|---:|---:|---|
| Alias swap | chat | 10 | 8 ms | 11 ms | 7 ms | 11 ms | to qwen2.5-0.5b-instruct-q4 and back |
| Failed requests during a swap | chat | 1 | 0 | 0 | 0 | 0 | 8 streaming clients |

## Gateway overhead (in-process)

| Measurement | Model | Runs | p50 | p95 | Min | Max | Note |
|---|---|---:|---:|---:|---:|---:|---|
| Straight to the runtime |  | 6 | 77 µs | 80 µs | 70 µs | 80 µs | in-process |
| Through the gateway |  | 6 | 216 µs | 220 µs | 210 µs | 220 µs | in-process |

## Skipped

- Standby: no standby_mib
- Alias swap, embed: locked alias
