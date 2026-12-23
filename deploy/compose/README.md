# vramgate with Docker Compose

This directory deploys vramgate as one Compose stack on the GPU host. Clients reach the models only through Caddy (TLS, route allowlist, size limits) and LiteLLM (virtual keys, per-key model allow-lists, rate limits, budgets, usage logging). Caddy → LiteLLM → orchestrator is mutual TLS (see [mTLS](#mtls)); LiteLLM → Postgres (on the internal `control` network, with a password), the orchestrator → socket proxy (`docker-api`, only those two) and the orchestrator → runtimes (`runtime`) are plain, as are Caddy's and LiteLLM's hops to their own sidecar on a shared loopback. The design is in [§3 of the design spec](../../docs/design/2026-12-17-vramgate-design.md#3-architecture).

| Service | Image | Does |
|---|---|---|
| `caddy` | `caddy:2.11.9-alpine` | TLS on `${VRAMGATE_HTTPS_PORT:-443}`, allows six API routes (exact paths), `404` for everything else. Also serves the admin listener on `127.0.0.1:${VRAMGATE_ADMIN_PORT:-4001}` (host loopback only). Runs in its sidecar's network namespace and listens only on the sidecar's fixed edge address; both sites proxy to the sidecar on `127.0.0.1:14000`. |
| `caddy-sidecar` | `vramgate:local` | `vramgate sidecar` that owns Caddy's network namespace (the edge address, the control network, the published ports): carries Caddy's requests over mTLS to the LiteLLM sidecar, which must present the identity `litellm`. |
| `litellm` | `litellm-non_root:v1.108.33` | Virtual keys, model allow-lists, RPM/TPM limits, budgets, spend logs without prompts or responses. Runs in its sidecar's network namespace and listens on `127.0.0.1:4000` only. |
| `litellm-sidecar` | `vramgate:local` | `vramgate sidecar` that owns LiteLLM's network namespace (`litellm` on the control network): accepts mTLS from `caddy` only on `:4443` and forwards to LiteLLM; LiteLLM's upstream `127.0.0.1:18090` goes over mTLS to `vramgate:8090`. |
| `postgres` | `postgres:17.12-alpine` | LiteLLM's keys and spend logs (named volume `pgdata`). |
| `vramgate` | `vramgate:local` (`make image`) | The orchestrator: scheduling, runtimes, the OpenAI API for LiteLLM (mTLS, identity `litellm` only). Issues and renews the sidecars' certificates. Has the GPU (`nvidia.com/gpu=all`) and the host PID namespace, so `nvidia-smi` sees which process holds VRAM. |
| `docker-proxy` | `wollomatic/socket-proxy:1.14.0` | The orchestrator's only way to Docker. Allows exactly the nine API calls vramgate makes, only from `vramgate`, and only bind mounts from the model store. |
| `pull` | `vramgate:local` | One-shot model download (profile `tools`). The only service with internet access; it mounts only the model store. |
| `ca` | `vramgate:local` | One-shot `vramgate ca` (profile `tools`, no network), as the `vramgate-ca` account: creates the CA, shows its status, renews the intermediate. The only service that mounts the root key directory (`VRAMGATE_CA_ROOT`) or gets the root passphrase. |

Every service runs as a non-root user with a read-only root filesystem, all capabilities dropped, `no-new-privileges`, and pids and memory limits. `compose_test.go` checks this, the networks, and the mTLS wiring (each security flag exactly once, the sidecar routes, who gets which secret and mounts which directory), with a table of weakened variants that must each fail:

| Network | Name | Internal | Members |
|---|---|:-:|---|
| `edge` | `vramgate-edge` (subnet `VRAMGATE_EDGE_SUBNET`, `10.231.88.0/24`) | no | caddy-sidecar at `VRAMGATE_EDGE_IP` (`10.231.88.10`), with Caddy in its namespace |
| `control` | `vramgate-control` | yes | caddy-sidecar, litellm-sidecar (as `litellm`), postgres, vramgate; Caddy and LiteLLM share their sidecars' namespaces |
| `runtime` | `vramgate-runtime` (`VRAMGATE_RUNTIME_NETWORK`) | yes | vramgate, the runtime containers |
| `docker-api` | `vramgate-docker-api` | yes | vramgate, docker-proxy |
| `egress` | `vramgate-egress` | no | pull |

Runtimes, LiteLLM, Postgres and the orchestrator have no path to the internet. The Docker daemon pulls runtime images on the host's network.

## Requirements

- Docker Engine 28 or later with Compose v2.24 or later, the NVIDIA Container Toolkit with CDI enabled (`docker info` lists `nvidia.com/gpu=all`). Before Engine 28, hosts on the LAN that route to a bridge network's subnet can reach published container ports directly, bypassing the `127.0.0.1` publish of the admin listener.
- `openssl`, and Go 1.27 for `make image` and the host CLI (`make build`).
- A dedicated system account (`vramgate` below) that owns the data directory. Its uid and gid run the `vramgate`, `pull` and sidecar containers. Do not use a personal login: the orchestrator shares the host's PID namespace, so it can read the files and environment of every process of its uid (see [Residual risks](#residual-risks)).
- A second system account (`vramgate-ca`) for the `ca` tool, which owns the root key directory and `pki/`. Its own uid keeps the root key and the `ca` container's secrets out of the orchestrator's reach, `/proc` included.

## Setup

All commands run in `deploy/compose/` unless noted.

**1. Accounts and directories.** A system account without a login runs the orchestrator and owns its files. Operators who use the host CLI join its group, which may use the admin socket (`0660`). A second one, `vramgate-ca`, runs the `ca` tool. The data directory holds the model store, `state.json`, the intermediate CA (`pki/`, written by `vramgate-ca` and read by the orchestrator through the `vramgate` group) and the certificates the orchestrator issues (`certs/`). It is mounted at the same absolute path inside the container, because the Docker daemon resolves the runtimes' model mounts on the host. The run directory holds the admin socket. The root key directory (`VRAMGATE_CA_ROOT`) lies outside the data directory and belongs to `vramgate-ca` alone: only the `ca` tool mounts it, and its contents leave the machine after step 6.

```bash
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin vramgate
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin vramgate-ca
sudo usermod -aG vramgate "$USER"       # for the host CLI; log in again
sudo install -d -o vramgate -g vramgate -m 0755 /srv/vramgate /srv/vramgate/models
sudo install -d -o vramgate-ca -g vramgate -m 0750 /srv/vramgate/pki
sudo install -d -o vramgate-ca -g vramgate-ca -m 0700 /srv/vramgate-ca-root
sudo install -d -o vramgate -g vramgate -m 0700 /srv/vramgate/certs /srv/vramgate/certs/caddy /srv/vramgate/certs/litellm
sudo install -d -o vramgate -g vramgate -m 0750 /run/vramgate
# /run is a tmpfs: recreate the run directory at boot.
echo "d /run/vramgate 0750 vramgate vramgate -" | sudo tee /etc/tmpfiles.d/vramgate.conf
```

The data directory must be readable by others (`0755`), because runtimes run as uid 65534 and read the store through their read-only mounts. `certs/` and the root key directory are their owner's only, also for the operators in the `vramgate` group. `pki/` is readable by the `vramgate` group: the `ca` tool runs in that group too and gives its files the directory's group (the intermediate key `0640`, encrypted; the certificates `0644`), so the orchestrator reads them, and so can the operators in the group. Compose refuses to start a service whose directories are missing (it never creates bind-mount sources). Nothing else of the operator's belongs to the `vramgate` uid: a compromised orchestrator can reach every process of its uid through `/proc` (see [Residual risks](#residual-risks)).

**2. Images.** Build the orchestrator image from the repository root. The other images are pinned by digest and pulled by `docker compose up`.

```bash
make image        # vramgate:local
```

**3. Secrets.** `init-secrets.sh` writes the LiteLLM master key, the Postgres password, the CA passphrase (`ca_passphrase`, for the intermediate key; the orchestrator gets it) and the root passphrase (`ca_root_passphrase`; only the `ca` tool gets it) into `secrets/` (gitignored). It keeps files that already exist, and writes `ca_root_passphrase` only together with a new `ca_passphrase`, so a later run does not replace the one you moved off the machine.

```bash
./init-secrets.sh
```

Compose mounts file secrets with the host file's owner and mode, so the files are `0644` (the container users 65534, 70 and `vramgate` must read them) inside a `0700` directory (other host users cannot). Keep a copy of `secrets/ca_passphrase` somewhere safe: without it, the intermediate key cannot be decrypted, and a lost passphrase means a new CA (`ca init` in an empty `pki/`) or a renewed intermediate.

**4. TLS certificate.** Caddy reads `tls/cert.pem` (the full chain) and `tls/key.pem`. For the company certificate:

```bash
install -d -m 0700 tls
install -m 0644 /path/to/fullchain.pem tls/cert.pem
install -m 0644 /path/to/key.pem tls/key.pem
```

For development, `./gen-dev-cert.sh` writes a self-signed ECDSA certificate for `localhost` and `127.0.0.1` instead. It never overwrites an existing pair. Clients then need `--cacert tls/cert.pem`.

**5. Settings.** Copy `.env.example` to `.env` and fill in at least:

```bash
cp .env.example .env
# VRAMGATE_DATA=/srv/vramgate
# VRAMGATE_CA_ROOT=/srv/vramgate-ca-root    (outside VRAMGATE_DATA)
# VRAMGATE_UID / VRAMGATE_GID:   id -u vramgate; id -g vramgate
# VRAMGATE_CA_UID / VRAMGATE_CA_GID: id -u vramgate-ca; id -g vramgate-ca
# DOCKER_GID:                    stat -c %g /var/run/docker.sock
# VRAMGATE_CATALOG / LITELLM_CONFIG: the prod pair by default; on the dev GPU
#   ../../catalog/dev.yaml and ./litellm/dev.yaml
```

If `10.231.88.0/24` is in use on this host (another Docker network or a route), set `VRAMGATE_EDGE_SUBNET` and `VRAMGATE_EDGE_IP` (an address in it) together.

The catalog and its LiteLLM config must belong together: `litellm/dev.yaml` and `litellm/prod.yaml` are rendered from `catalog/dev.yaml` and `catalog/prod.yaml`, and CI fails if they drift.

**6. CA.** Create the certificate authority once. It writes the intermediate (1 year) into `$VRAMGATE_DATA/pki`, its key encrypted with `secrets/ca_passphrase`, and the root (10 years) into `$VRAMGATE_CA_ROOT`, its key encrypted with `secrets/ca_root_passphrase` (`root.pem` is copied into `pki/`). It refuses to overwrite an existing CA, one passphrase for both keys, and a root key directory inside `pki/` or the data directory (`--data-dir`; both directories are mounted at their host paths). `check-ca-settings.sh` checks the same on the host, where symbolic links resolve as Docker resolves them, and that the `ca` tool's uid and gid are not the orchestrator's (`init-secrets.sh` runs it too, once `.env` sets `VRAMGATE_CA_ROOT`):

```bash
./check-ca-settings.sh
docker compose --profile tools run --rm ca
```

The host CLI does the same, from the repository root. It runs as root, which can read the operator's `0700` `secrets/`, and the files are then handed to `vramgate-ca`:

```bash
sudo ./bin/vramgate ca init --data-dir /srv/vramgate --pki-dir /srv/vramgate/pki --root-dir /srv/vramgate-ca-root \
  --passphrase-file deploy/compose/secrets/ca_passphrase --root-passphrase-file deploy/compose/secrets/ca_root_passphrase
sudo chown -R vramgate-ca:vramgate /srv/vramgate/pki && sudo chown -R vramgate-ca:vramgate-ca /srv/vramgate-ca-root
```

Then move the root key and its passphrase off the machine, to separate places (needed only to renew the intermediate, yearly; see [mTLS](#mtls)):

```bash
sudo tar -C /srv -czf /media/offline/vramgate-ca-root.tgz vramgate-ca-root && sudo find /srv/vramgate-ca-root -mindepth 1 -delete
mv secrets/ca_root_passphrase /media/other-offline/vramgate-ca-root-passphrase
```

**7. Models.** Pull the catalog's models into the store as the `vramgate` account, either with the host CLI (from the repository root, after `make build`):

```bash
sudo -u vramgate ./bin/vramgate models pull --catalog catalog/prod.yaml --store /srv/vramgate/models --all
```

or with the one-shot `pull` service, the only container with internet access:

```bash
docker compose --profile tools run --rm pull --all
docker compose --profile tools run --rm pull whisper-small    # single models
```

Both honour `HTTPS_PROXY` and `NO_PROXY` (set them in `.env` for the `pull` service).

**8. Start.**

```bash
docker compose up -d --wait
docker compose ps
```

The services start in this order: vramgate (healthy once it has issued the sidecars' certificates), the two sidecars (each owns a network namespace), LiteLLM in its sidecar's namespace, Caddy in its sidecar's namespace once LiteLLM is healthy. The first start runs LiteLLM's database migrations, which takes up to a minute. Runtime containers start on the first request for a model (or when pinned), named `vramgate-compose-<model>` and labelled `vramgate.instance=compose` (`VRAMGATE_INSTANCE`).

## API keys

Keys are managed through LiteLLM's key API on the admin listener, which Caddy publishes on the host's loopback only. From an admin machine, open a tunnel first:

```bash
ssh -N -L 4001:127.0.0.1:4001 gpu-host
MASTER_KEY=$(ssh gpu-host cat /path/to/vramgate/deploy/compose/secrets/litellm_master_key)
```

Create a key for a team or app. `models` is its allow-list (aliases and catalog ids, as in the catalog). Limits are optional:

```bash
curl -s http://127.0.0.1:4001/key/generate \
  -H "Authorization: Bearer $MASTER_KEY" -H 'Content-Type: application/json' \
  -d '{
        "key_alias": "search-team",
        "models": ["chat", "embed", "rerank"],
        "rpm_limit": 60,
        "tpm_limit": 100000,
        "max_budget": 50,
        "budget_duration": "30d"
      }' | jq -r .key
```

- `rpm_limit` and `tpm_limit` count requests and tokens per minute. Keep `tpm_limit` at 4096 or more: LiteLLM's documentation says that below that it may add a `max_tokens` to the requests of the key (not verified here).
- `max_budget` is in the currency of LiteLLM's cost map. The local models are not in it and cost 0, so a budget has no effect until per-model prices exist (`litellm-config` renders none in v1). Requests and tokens are still logged per key.
- The counters live in LiteLLM's memory (one worker, no Redis), so they restart from zero when LiteLLM restarts.

Look at, change or revoke a key. Keys go in request bodies, not in URLs (the access log drops query strings, but shell history and proxies keep them):

```bash
curl -s http://127.0.0.1:4001/v2/key/info -H "Authorization: Bearer $MASTER_KEY" \
  -H 'Content-Type: application/json' -d '{"keys": ["sk-…"]}'
curl -s http://127.0.0.1:4001/key/update -H "Authorization: Bearer $MASTER_KEY" \
  -H 'Content-Type: application/json' -d '{"key": "sk-…", "models": ["chat"], "rpm_limit": 10}'
curl -s http://127.0.0.1:4001/key/delete -H "Authorization: Bearer $MASTER_KEY" \
  -H 'Content-Type: application/json' -d '{"keys": ["sk-…"]}'
```

Clients use the key like an OpenAI key:

```bash
curl -s https://gpu-host/v1/chat/completions -H "Authorization: Bearer sk-…" \
  -H 'Content-Type: application/json' -d '{"model":"chat","messages":[{"role":"user","content":"Hello"}]}'
```

| Status | Meaning |
|---|---|
| `401` | No key or an unknown key. |
| `403` (`key_model_access_denied`) | The model is not in the key's allow-list. |
| `429` | The key's RPM/TPM limit (LiteLLM, with `Retry-After`) or the model's queue (vramgate). |
| `404` | Not one of the allowed routes (Caddy). |
| `413` | Body over 10 MB (JSON) or 26 MB (transcriptions). |

The edge forwards only `POST /v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, `/v1/rerank`, `/v1/audio/transcriptions` and `GET /v1/models`, compared with the path exactly as sent: `/v1//chat/completions`, `/V1/MODELS` or `/openai/../v1/models` are a `404`, too. LiteLLM's key API, UI, health and metrics endpoints are not reachable through it. Clients authenticate with `Authorization: Bearer`; the edge deletes every `X-Litellm-*` request header (LiteLLM would take per-request retries, timeouts, tags and spend-log metadata from them, and keys in `X-Litellm-Api-Key`).

## Operating

The host CLI reaches the orchestrator through the admin socket in the run directory:

```bash
./bin/vramgate models status --admin-socket /run/vramgate/admin.sock
./bin/vramgate models swap chat qwen2.5-1.5b-instruct qwen2.5-0.5b-instruct --admin-socket /run/vramgate/admin.sock
```

A swap changes no LiteLLM configuration: LiteLLM sends the alias, and the orchestrator resolves it.

**Adding a catalog entry.** Edit the catalog, pull the new model, re-render the LiteLLM config and restart both services. The orchestrator adopts its running runtimes on restart, so no model reloads.

```bash
sudo -u vramgate ./bin/vramgate models pull --catalog catalog/prod.yaml --store /srv/vramgate/models new-model-id
./bin/vramgate litellm-config --catalog catalog/prod.yaml > deploy/compose/litellm/prod.yaml
(cd deploy/compose && docker compose restart vramgate litellm)
```

**Logs.** Caddy writes a JSON access log to stdout. Bodies are never logged; the headers that carry keys (`Authorization`, `Api-Key`, `X-Api-Key`, `X-Goog-Api-Key`, `X-Litellm-Api-Key`, `Ocp-Apim-Subscription-Key`, cookies) and query strings are removed from it. Caddy sets `X-Litellm-Call-Id` to its request UUID, so an access-log line and LiteLLM's spend-log row (`litellm_call_id`) belong together. LiteLLM stores no prompts or responses (`store_prompts_in_spend_logs: false`, message logging off).

**Full stop.** `models deactivate --all` stops every runtime, then `docker compose down`. Runtime containers are not part of the Compose project. To keep them running (they are adopted on the next start), use `docker compose stop` instead: `down` would fail to remove the `vramgate-runtime` network while runtimes are attached to it ("has active endpoints") and exit non-zero.

## mTLS

Caddy → LiteLLM → orchestrator is mutual TLS with SPIFFE-style identities (`spiffe://vramgate/<service>`, design §6.2):

```
client ─TLS─▶ caddy ─▶ caddy-sidecar ══mTLS══▶ litellm-sidecar :4443 ─▶ litellm 127.0.0.1:4000
                                               litellm-sidecar 127.0.0.1:18090 ══mTLS══▶ vramgate :8090
```

`vramgate:8090` accepts only the identity `litellm` (and `prometheus`, for milestone M6); the LiteLLM sidecar's `:4443` accepts only `caddy`; each client side checks the identity of the server it reaches. Caddy and LiteLLM speak plain HTTP on their own loopback only and never see a certificate. Caddy's two sites listen only on the edge address (`VRAMGATE_EDGE_IP`), where Docker delivers the published ports, so its namespace's control interface has no listener. Nothing else on `vramgate-control` or `vramgate-runtime` can reach LiteLLM or call the orchestrator's API (`make compose-test` checks both from the control network).

**Network namespaces.** Each sidecar owns the namespace (it joins the networks; the Caddy sidecar holds the edge address and publishes the ports), and Caddy or LiteLLM runs in it (`network_mode: service:<sidecar>`). When Caddy or LiteLLM crashes, is OOM-killed or restarted, it rejoins the sidecar's namespace, and the edge works again once it is up (`make compose-test` restarts both with `docker restart`). The other way round does not recover by itself: a sidecar restarted outside Compose (by the restart policy after a crash) gets a new namespace, and its component stays in the old one, without networks. The component's healthcheck then fails, because it also probes its sidecar's `127.0.0.1:9901/healthz`, which no longer answers in the old namespace, and `docker compose ps` shows it `unhealthy` while the edge returns `502` (LiteLLM's sidecar also answers `503` on `/readyz`: it checks that LiteLLM accepts connections on `127.0.0.1:4000`); run `docker compose up -d`, which recreates the component. `docker compose restart <sidecar>` restarts the component too (`depends_on` with `restart: true`).

```bash
docker compose exec litellm-sidecar /vramgate healthcheck --url http://127.0.0.1:9901/readyz
```

**Certificates.** The orchestrator holds the intermediate CA. At start and then at two thirds of each leaf's lifetime (7 days, so every 4.7 days), it issues a new key and certificate for itself (in memory) and for each sidecar into `$VRAMGATE_DATA/certs/<service>/`:

| Path | Mode | |
|---|---|---|
| `certs/`, `certs/<service>/`, each `.v<time>/` | `0700` | Owned by `vramgate`. |
| `.v<time>/cert.pem`, `ca.pem` | `0644` | The leaf with the intermediate; the root. |
| `.v<time>/key.pem` | `0600` | The leaf's key. |
| `current` | symlink | Points at the newest version; swapped atomically, so a reader never sees a certificate with the wrong key. The previous version is kept. |

The sidecars run as the `vramgate` uid and gid, so they read their key as its owner; the operators in the `vramgate` group cannot, and no other container mounts the directory. Each sidecar mounts only its own `certs/<service>/`, read-only, and checks for a new `current` every 10 seconds; it uses the new certificate for the next handshake. Open connections are not interrupted and nothing restarts. `make compose-test` runs with one-minute leaves: requests through the edge never fail while they rotate, and once the first leaves have expired, new connections on every hop succeed with the rotated certificates while the expired ones are refused.

**Health.** `vramgate health` reports `ok`, `degraded` (mTLS permissive, a certificate with less than 48 hours left, the intermediate with less than 30 days, a root key anywhere in the data directory) or `failing` (a certificate expired, or issuing failed), with exit code 0, 1 or 2:

```bash
./bin/vramgate health --admin-socket /run/vramgate/admin.sock
```

The orchestrator's container healthcheck reads its plain health listener (`127.0.0.1:8091` inside the container): `/readyz`, with the aggregate status only, `503` when failing (`vramgate health` shows the reasons), so a failing orchestrator shows as `unhealthy` in `docker compose ps`. Each sidecar's healthcheck reads `127.0.0.1:9901/healthz`, which fails once a route stopped or its loaded certificate has expired; `/readyz` there reports whether the component behind it is reachable. Caddy's healthcheck (busybox `wget` and `nc`) and LiteLLM's (Python) probe their own listener and their sidecar's `/healthz`, reached in the shared namespace. Until alerting arrives (M6), run `vramgate health` from cron, so a coming intermediate or leaf expiry, a root key left in the data directory or permissive mode reaches someone:

```bash
# /etc/cron.d/vramgate: daily, mail on a non-zero exit
0 7 * * * vramgate /path/to/bin/vramgate health --admin-socket /run/vramgate/admin.sock >/dev/null || echo "vramgate health: exit $?"
```

**Root key off the machine.** `ca init` writes the root key only to `VRAMGATE_CA_ROOT`, encrypted with `ca_root_passphrase`; the orchestrator gets neither, so a compromised orchestrator holds one intermediate, not the root. Move both off the machine, to separate places (step 6). `ca status` says where the root key is, `not on this box` once it is gone, and exits 1 if a `root.key` is in `pki/`. Health is `degraded` while a root key is anywhere in the data directory, which the orchestrator mounts whole (a file named `root.key`, or a key file labelled as a root key under any name; the model store is not searched). The `ca` tool's commands take the directories at their host paths, here from `.env`:

```bash
set -a && . ./.env && set +a
docker compose --profile tools run --rm ca status --pki-dir="$VRAMGATE_DATA/pki" --root-dir="$VRAMGATE_CA_ROOT"
```

**Renewing the intermediate** (yearly; `ca status` exits 1 and health is `degraded` from 30 days before expiry). Stop the orchestrator, put the root key directory and the root passphrase back, renew with the `ca` tool, move both away again, then start the orchestrator. While they are back, they belong to `vramgate-ca` and the operator: the orchestrator never mounts them, and as another uid it cannot read them, or the `ca` container's secrets, through `/proc` either; it is stopped anyway, so that nothing of it runs while the root key is on the machine. The root stays the same, so the certificates already issued stay valid; the started orchestrator issues every leaf from the new intermediate at once, and the sidecars pick them up within 10 seconds (the edge answers `502` meanwhile).

```bash
set -a && . ./.env && set +a
docker compose stop vramgate
sudo tar -C /srv -xzf /media/offline/vramgate-ca-root.tgz
cp /media/other-offline/vramgate-ca-root-passphrase secrets/ca_root_passphrase && chmod 0644 secrets/ca_root_passphrase
./check-ca-settings.sh
docker compose --profile tools run --rm ca renew-intermediate --data-dir="$VRAMGATE_DATA" \
  --pki-dir="$VRAMGATE_DATA/pki" --root-dir="$VRAMGATE_CA_ROOT" \
  --passphrase-file=/run/secrets/ca_passphrase --root-passphrase-file=/run/secrets/ca_root_passphrase
sudo find /srv/vramgate-ca-root -mindepth 1 -delete && rm secrets/ca_root_passphrase
docker compose up -d --wait
```

**Permissive mode (escape hatch).** `--mtls=permissive` on `vramgate` (and `--mtls=permissive` on the LiteLLM sidecar) accepts clients without a valid certificate: each such connection is logged as `mtls_permissive_unauthenticated` with its address, and health is `degraded` for as long as the mode is on. Clients still present their certificates. Use it only to find out which client lacks a certificate, then go back to `required`: in permissive mode, anything on the internal networks can call the orchestrator again. Change the flag in `compose.yaml` (or an override file that repeats the whole `command`) and `docker compose up -d`; `compose_test.go` fails while it is in `compose.yaml`, on purpose.

## Rotating secrets

- **TLS certificate.** Replace `tls/cert.pem` and `tls/key.pem`, then `docker compose restart caddy` (Caddy's admin API is off, so it does not reload by itself).
- **Internal certificates.** They rotate by themselves (see [mTLS](#mtls)). To replace them all at once, e.g. after a suspected key leak, `docker compose restart vramgate`: it issues new leaves at start.
- **CA passphrases.** The keys are encrypted with them when they are written. To change `ca_passphrase`, renew the intermediate with the new one in `secrets/ca_passphrase` (the new key is encrypted with it), then restart the orchestrator. To change `ca_root_passphrase`, create a new CA: stop the stack, move `pki/` and the root key directory away, write both passphrases, `ca init`, start.
- **LiteLLM master key.** Write the new key to `secrets/litellm_master_key` (it must start with `sk-`), then `docker compose up -d --force-recreate litellm`. Virtual keys stay valid. The master key also encrypts credentials that LiteLLM stores in the database when `LITELLM_SALT_KEY` is unset; this stack stores none (the model list is the rendered file, with `api_key: none`).
- **Postgres password.** The password file is read only when the volume is first initialised. Change it in the database, then in the file, and recreate both services. It goes into LiteLLM's database URL unescaped, so it may only use `A-Z a-z 0-9 . _ ~ -` (LiteLLM's shim refuses anything else):

  ```bash
  NEW=$(openssl rand -hex 32)
  # On stdin, so the password is in no process's command line.
  printf "ALTER ROLE litellm PASSWORD '%s';\n" "$NEW" | docker compose exec -T postgres psql -U litellm -d litellm
  (umask 077; printf '%s' "$NEW" > secrets/postgres_password); chmod 0644 secrets/postgres_password
  docker compose up -d --force-recreate postgres litellm
  ```

## Residual risks

- **Docker access.** The socket proxy allows only the calls vramgate makes, but it does not inspect container-create bodies beyond bind-mount sources (`HostConfig.Binds` and `Mounts` outside the model store, including `..` and prefix siblings, are refused; `make compose-test` checks this): `Privileged`, host namespaces, added capabilities, devices and named volumes are not filtered, and `images/create` may pull any image. vramgate builds every create body with fixed hardening, so the risk is a compromised orchestrator: whoever controls it controls the host.
- **Host PID namespace.** The `vramgate` container sees the host's processes (needed by `nvidia-smi`). It has no capabilities, so it cannot signal or inspect processes of other users. For processes of its own uid it can do both: signal them, and read their files and environment through `/proc/<pid>/root` and `/proc/<pid>/environ`, which reaches everything that uid can read unless AppArmor or SELinux confines the container. Hence the dedicated `vramgate` account that owns nothing but the data and run directories: with a personal login as `VRAMGATE_UID`, a compromised orchestrator could read that user's SSH keys, cloud credentials and this directory's `secrets/`.
- **Orchestrator health listener.** Only on the container's loopback (`127.0.0.1:8091`); it shows certificate expiry, nothing secret.
- **Admin listener.** Plain HTTP on the host's loopback. Anyone with a shell on the GPU host can reach it; the master key is what protects it.
- **Certificates on the host.** The intermediate key is encrypted at rest, but the orchestrator holds it decrypted in memory, and the passphrase is a file next to the stack: a compromised orchestrator (or a host user who can read `secrets/`) can issue any identity until the intermediate is renewed. The root key and its passphrase are never given to the orchestrator and belong off the machine; while they are on it, a host user who can read both (root, or the `vramgate-ca` uid for the key plus the operator for `secrets/`) holds the root. There is no revocation list: a leaked leaf is valid until it expires (at most 7 days), so restart the orchestrator to replace them all.
- **A sidecar restarted alone** (its crash, outside Compose) leaves Caddy or LiteLLM in the old network namespace, without networks: the edge answers `502` until `docker compose up -d` recreates the component; the component shows `unhealthy` meanwhile, but nothing restarts it (see [Network namespaces](#mtls)). A crash of Caddy or LiteLLM itself recovers by itself.

## Upgrading from M4

First take the M4 stack down: `vramgate models deactivate --all`, then `docker compose down` (see [Full stop](#operating)). The orchestrator must not run while the root key is created (step 4), and `down` removes M4's edge network, so that the next `up` creates it with its fixed subnet (`VRAMGATE_EDGE_SUBNET`), which the Caddy sidecar's fixed address needs. (Compose 5.8.1 also recreates a network whose settings changed on a plain `up -d`, checked with a throwaway project; `down` does not depend on that.) Then the M5 stack needs:

1. The `vramgate-ca` account and the directories of Setup step 1: `pki/`, `certs/`, `certs/caddy`, `certs/litellm` and the root key directory (Compose does not create bind-mount sources and refuses to start without them).
2. `VRAMGATE_CA_ROOT`, `VRAMGATE_CA_UID` and `VRAMGATE_CA_GID` in `.env`.
3. `./init-secrets.sh` again: it checks the CA settings (`check-ca-settings.sh`), keeps the existing secrets and adds `ca_passphrase` and `ca_root_passphrase`.
4. The CA (Setup step 6), and the root key and its passphrase moved off the machine.
5. A re-rendered custom `LITELLM_CONFIG` (`vramgate litellm-config`): the old `api_base: http://vramgate:8090/v1` fails against the orchestrator's mTLS listener; the new one points at the sidecar (`http://127.0.0.1:18090/v1`). The shipped `litellm/dev.yaml` and `prod.yaml` are already rendered.
6. `docker compose up -d --wait`: Caddy and LiteLLM now run in their sidecars' network namespaces.

## Testing the stack

`make compose-test` (repository root) brings up this stack with fake runtimes and no GPU, running `compose.yaml`'s own commands (the test overlay only takes the GPU away; GPU, budget and leaf lifetime are variables of the command), and checks keys, allow-lists, rate limits, the edge allowlist (also with raw dot-segment and odd-case paths), that client `X-Litellm-*` headers have no effect and no key reaches the access log, network isolation, the socket proxy (including its bind-mount filter), mTLS (LiteLLM and Caddy unreachable on the control network except through the LiteLLM sidecar, the loopback-only listeners refused; `vramgate:8090` and the LiteLLM sidecar refuse connections without a certificate (`certificate_required`) or with the wrong identity (`bad_certificate`)), `vramgate health`, more than 70 seconds of requests through the edge across a certificate rotation without a failure, new handshakes on every hop after the first leaves expired (which are then refused), that no prompt is stored, and that the edge recovers after `docker restart` of LiteLLM and of Caddy. Each run uses its own project, networks, image tags and free ports, so it can run next to a deployed stack. CI runs it on every push. `make e2e-compose-gpu` runs this stack as shipped with the dev catalog and real models on the GPU: one request per modality through Caddy and LiteLLM with a virtual key, and an alias swap through the host CLI.
