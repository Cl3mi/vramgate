# Certificate expiry, mTLS broken

**Trigger.** One of:

- `VramgateCertificateExpiring`: a leaf with less time left than where health turns `degraded` (48 hours; a quarter of the lifetime for leaves of 6 days or less) for 1 minute, so its renewal is overdue;
- `VramgateDown` (Prometheus cannot scrape the orchestrator) or `VramgateNotReady` (health `failing`), each for 2 minutes;
- `vramgate health` (or the cron mail) reports a certificate reason or permissive mode ([reasons](README.md#alerts-and-health-reasons));
- the edge answers `502 upstream unavailable`, or `docker compose ps` shows a sidecar, Caddy or LiteLLM `unhealthy`.

**How it normally works.** The orchestrator issues every leaf at its start and renews each at two thirds of its lifetime (7 days, so every 4.7 days), into `/srv/vramgate/certs/<service>/`. A failed issue is retried every minute. The sidecars look for a new `current` every 10 seconds and use it for the next handshake. Leaves are backdated 5 minutes against clock skew. Health is `degraded` from 48 hours before a leaf expires and `failing` once one has expired or could not be issued at all ([deploy README, mTLS](../../deploy/compose/README.md#mtls)).

## Diagnose

```bash
# repository root
./bin/vramgate health                               # status, mtls mode, reasons, every certificate with NOT AFTER and LEFT
# deploy/compose/
docker compose ps                                   # which container is unhealthy
docker compose exec caddy-sidecar /vramgate healthcheck --url http://127.0.0.1:9901/healthz
docker compose exec litellm-sidecar /vramgate healthcheck --url http://127.0.0.1:9901/healthz
docker compose exec litellm-sidecar /vramgate healthcheck --url http://127.0.0.1:9901/readyz   # LiteLLM reachable in its namespace
```

A sidecar's `/healthz` fails once a route stopped or its loaded certificate has expired; `/readyz` fails while the component behind it does not accept connections.

The logs say what failed:

```bash
# deploy/compose/
docker compose logs --no-log-prefix --since 2h vramgate | jq -cR 'fromjson? | select((.msg // "") | startswith("mtls_"))'
docker compose logs --since 2h vramgate | grep 'TLS handshake error'
docker compose logs --no-log-prefix --since 2h caddy-sidecar litellm-sidecar | jq -cR 'fromjson? | select((.msg // "") | startswith("mtls_"))'
```

| Event | Meaning |
|---|---|
| `mtls_certificate_issued` | the orchestrator issued a leaf (`service`, `serial`, `not_after`) |
| `mtls_issue_failed` | an issue failed (`service`, `err`, `retry_at`) |
| `mtls_certificate_loaded` | a sidecar loaded a new leaf |
| `mtls_reload_failed` | a sidecar could not load the new files and keeps the last good ones |
| `mtls_handshake_failed` | a sidecar refused or failed a handshake (`remote`, `err`, the reason) |
| `http: TLS handshake error from …` | the orchestrator's API refused a handshake (plain text line) |

A refused peer only sees the TLS alert `bad_certificate` (or `certificate_required` without a certificate), whatever the reason; the server's log has the reason.

Check the files and the clock:

```bash
# repository root
sudo ./bin/vramgate doctor --online --catalog catalog/prod.yaml --store /srv/vramgate/models \
  --pki-dir /srv/vramgate/pki --mtls-certs-dir /srv/vramgate/certs
# deploy/compose/
docker compose --profile tools run --rm ca status --pki-dir=/srv/vramgate/pki --root-dir=/srv/vramgate-ca-root
```

`doctor`'s `ca` check verifies the intermediate, its `certificates` check every published leaf against the CA, and `--online` its `clock` check against `https://huggingface.co`.

## Fix

**A leaf expires soon, or its renewal failed** (`degraded`, `expires in …` or `renewal failed …`). The previous leaf still serves. Read `mtls_issue_failed`'s `err` and fix the cause:

- the intermediate expired or is about to: [renew it](renew-intermediate-ca.md);
- the orchestrator cannot write `certs/<service>/`: it must belong to `vramgate`, mode `0700` (`sudo chown vramgate:vramgate /srv/vramgate/certs/<service> && sudo chmod 0700 /srv/vramgate/certs/<service>`);
- the disk is full.

The issuer retries every minute, so no restart is needed once the cause is gone. Do not restart the orchestrator before: it refuses to start while any leaf cannot be issued.

**A leaf expired or was never issued** (`failing`). The same causes. While it lasts, the hop of that service refuses new connections and the edge answers `502`. Fix the cause; the next retry issues the leaf, and the sidecar loads it within 10 seconds. To replace every leaf at once (also after a suspected key leak): `docker compose restart vramgate`.

**`doctor`: a leaf `does not chain`.** A leaf from an earlier CA, for example after a new `ca init`. `docker compose restart vramgate` issues new ones from the current CA.

**A sidecar is healthy but its component is `unhealthy`, and the edge answers `502`.** The sidecar was restarted outside Compose (its own crash), and Caddy or LiteLLM stayed in the old network namespace without networks. Its entrypoint, `follow-sidecar.sh`, stops it within about 30 seconds (`docker compose logs caddy litellm | grep follow-sidecar`), and the restart policy starts it in the sidecar's new namespace; LiteLLM then needs up to two minutes to be healthy. If it stays `unhealthy` longer, or the sidecar keeps restarting (`docker compose ps` shows its uptime), recreate both and read the sidecar's log:

```bash
# deploy/compose/
docker compose up -d --wait
docker compose logs --since 10m caddy-sidecar litellm-sidecar
```

**The clock is off** (`doctor` `clock` warns over a minute, fails beyond the 5-minute backdate). Synchronise it (`timedatectl set-ntp true`, or chrony). Leaves issued while the clock was wrong may be refused by peers until they are renewed: `docker compose restart vramgate` once the clock is right.

### Orchestrator down or not ready

`/readyz` answers `503` only while health is `failing`, so a not-ready orchestrator has a failing certificate reason above, or it is not running:

```bash
# deploy/compose/
docker compose ps vramgate
docker compose logs --tail 50 vramgate
```

At start it loads the CA before it binds anything: a wrong `ca_passphrase`, a missing `pki/` or an expired intermediate stops it with that error, and Compose restarts it in a loop. A missing bind-mount source (`/run/vramgate` after a reboot, a `certs/` directory) keeps the container from being created: see [host reboot](host-reboot.md).

If the orchestrator is healthy but Prometheus cannot scrape it (`VramgateDown`), check Prometheus' own leaf: `certs/prometheus/` must exist, belong to `vramgate`, and be in `--mtls-issue` (`compose.yaml`). The targets page in Grafana's Explore view (or `up{job="vramgate"}`) and `docker compose logs prometheus` show the scrape error. A single failed scrape right at a rotation of Prometheus' leaf is expected (it reads the certificate and the key one after the other); `VramgateDown` needs 2 minutes of failures.

### Permissive mode: the escape hatch

Use it only to find out which client lacks a valid certificate. In permissive mode the orchestrator's data API, and the LiteLLM sidecar, accept clients without a certificate: anything on the internal networks can call the orchestrator again. `/metrics` still needs `prometheus`.

1. In `compose.yaml`, change the orchestrator's `--mtls=required` to `--mtls=permissive`, and add `--mtls=permissive` to the `litellm-sidecar` command if the failing hop is Caddy → LiteLLM. An override file must repeat the whole `command`.
2. `docker compose up -d --wait`. Health is `degraded` (`mTLS is permissive: …`) for as long as it is on, and `compose_test.go` fails while it is in `compose.yaml`, on purpose.
3. Find the client:

   ```bash
   # deploy/compose/
   docker compose logs --no-log-prefix --since 1h vramgate litellm-sidecar | jq -cR 'fromjson? | select(.msg == "mtls_permissive_unauthenticated")'
   docker network inspect vramgate-control --format '{{range .Containers}}{{.Name}} {{.IPv4Address}}{{"\n"}}{{end}}'
   ```

   Each event has the client's `remote` address and the `err` its certificate failed with.

4. Fix that client's certificate (its `certs/<service>/` directory, its mount, the clock), then leave permissive mode at once:

   ```bash
   # repository root
   git diff deploy/compose/compose.yaml        # only the --mtls change
   git checkout -- deploy/compose/compose.yaml
   (cd deploy/compose && docker compose up -d --wait)
   go test ./deploy/compose/                    # passes again
   ./bin/vramgate health                        # mtls: required, status: ok
   ```

## Verify

```bash
# repository root
./bin/vramgate health          # status: ok; every certificate's LEFT above 48 h, the intermediate above 30 days
# deploy/compose/
docker compose ps              # every service healthy
```

Then one request through the edge with a key. With metrics, `vramgate_cert_expiry_seconds` is above `vramgate_cert_warning_seconds` for every service and the alert clears.

## Roll back

The fixes above replace certificates or restart services and need no rollback. Permissive mode is the one change to undo: step 4 above.
