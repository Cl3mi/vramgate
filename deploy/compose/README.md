# vramgate with Docker Compose

This directory deploys vramgate as one Compose stack on the GPU host. Clients reach the models only through Caddy (TLS, route allowlist, size limits) and LiteLLM (virtual keys, per-key model allow-lists, rate limits, budgets, usage logging). Caddy → LiteLLM → orchestrator is mutual TLS (see [mTLS](#mtls)); LiteLLM → Postgres (on the internal `control` network, with a password), the orchestrator → socket proxy (`docker-api`, only those two) and the orchestrator → runtimes (`runtime`) are plain, as are Caddy's and LiteLLM's hops to their own sidecar on a shared loopback. The design is in [§3 of the design spec](../../docs/design/2026-12-17-vramgate-design.md#3-architecture).

| Service | Image | Does |
|---|---|---|
| `caddy` | `caddy:2.11.9-alpine` | TLS on `${VRAMGATE_HTTPS_PORT:-443}`, allows eight API routes (exact paths), `404` for everything else, and only sources in `VRAMGATE_ALLOWED_CLIENTS` (all by default; others `403`). Also serves the admin listener on `127.0.0.1:${VRAMGATE_ADMIN_PORT:-4001}` (host loopback only). Runs in its sidecar's network namespace and listens only on the sidecar's fixed edge address; both sites proxy to the sidecar on `127.0.0.1:14000`. |
| `caddy-sidecar` | `vramgate:local` | `vramgate sidecar` that owns Caddy's network namespace (the edge address, the control network, the published ports): carries Caddy's requests over mTLS to the LiteLLM sidecar, which must present the identity `litellm`. |
| `litellm` | `litellm-non_root:v1.108.33` | Virtual keys, model allow-lists, RPM/TPM limits, budgets, spend logs without prompts or responses. Runs in its sidecar's network namespace and listens on `127.0.0.1:4000` only. |
| `litellm-sidecar` | `vramgate:local` | `vramgate sidecar` that owns LiteLLM's network namespace (`litellm` on the control network): accepts mTLS from `caddy` only on `:4443` and forwards to LiteLLM; LiteLLM's upstream `127.0.0.1:18090` goes over mTLS to `vramgate:8090`. |
| `postgres` | `postgres:17.12-alpine` | LiteLLM's keys and spend logs (named volume `pgdata`). |
| `vramgate` | `vramgate:local` (`make image`) | The orchestrator: scheduling, runtimes, the OpenAI API for LiteLLM (mTLS, identity `litellm` only). Issues and renews the sidecars' certificates. Has the GPU (`nvidia.com/gpu=all`) and the host PID namespace, so `nvidia-smi` sees which process holds VRAM. |
| `prometheus` | `prom/prometheus:v3.17.0` | Scrapes the orchestrator's `/metrics` over mTLS as the identity `prometheus` and evaluates the alert rules (see [Observability](#observability)). Runs as the `vramgate` uid, so it reads its own certificate's key; stores its TSDB in `VRAMGATE_PROMETHEUS_DATA`. No lifecycle or admin API. |
| `alertmanager` | `prom/alertmanager:v0.35.1` | Delivers the alerts: posts them as JSON to the URL in `secrets/alertmanager_webhook_url`, or as its own configuration says (see [Alerting](#alerting)). As an account of its own; silences and the notification log in a tmpfs. Its only way out is the `alert-egress` network; no cluster listener. |
| `tempo` | `grafana/tempo:3.1.2` | Stores the orchestrator's traces for 24 hours in a tmpfs (see [Observability](#observability)). As an account of its own, on the internal `tracing` network only: OTLP over HTTP on `:4318` (from its sidecar), the query API on `:3200` (for Grafana). No usage reporting, no gossip listener. |
| `tempo-sidecar` | `vramgate:local` | `vramgate sidecar` in front of Tempo (`traces` on the control network): accepts mTLS from the orchestrator's identity `vramgate` only on `:4318` and forwards to `tempo:4318`. |
| `grafana` | `grafana/grafana:13.4.0` | The provisioned dashboard, on the Prometheus datasource, and the Tempo datasource for traces. Reached only through Caddy's listener on `127.0.0.1:${VRAMGATE_GRAFANA_PORT:-13000}` (host loopback only); its own port is not published. Every phone-home feature is off. |
| `docker-proxy` | `wollomatic/socket-proxy:1.14.0` | The orchestrator's only way to Docker. Allows exactly the nine API calls vramgate makes, only from `vramgate`, and only bind mounts from the model store. |
| `pull` | `vramgate:local` | One-shot model download (profile `tools`). The only service with internet access; it mounts only the model store. |
| `ca` | `vramgate:local` | One-shot `vramgate ca` (profile `tools`, no network), as the `vramgate-ca` account: creates the CA, shows its status, renews the intermediate. The only service that mounts the root key directory (`VRAMGATE_CA_ROOT`) or gets the root passphrase. |

Every service runs as a non-root user with a read-only root filesystem, all capabilities dropped, `no-new-privileges`, and pids and memory limits. Caddy, LiteLLM, the socket proxy, Alertmanager and Tempo run as accounts of their own (uid and gid 64180 to 64184 by default), not as uid 1000 or `nobody`, so that no host process of the same uid can read their environment or files through `/proc` (see [Residual risks](#residual-risks)). `compose_test.go` checks this, the networks, and the mTLS wiring (each security flag exactly once, the sidecar routes, who gets which secret and mounts which directory), with a table of weakened variants that must each fail:

| Network | Name | Internal | Members |
|---|---|:-:|---|
| `edge` | `vramgate-edge` (subnet `VRAMGATE_EDGE_SUBNET`, `10.231.88.0/24`; no IP masquerading) | no | caddy-sidecar at `VRAMGATE_EDGE_IP` (`10.231.88.10`), with Caddy in its namespace |
| `control` | `vramgate-control` | yes | caddy-sidecar, litellm-sidecar (as `litellm`), tempo-sidecar (as `traces`), postgres, vramgate, prometheus; Caddy and LiteLLM share their sidecars' namespaces |
| `grafana` | `vramgate-grafana` | yes | grafana, prometheus, caddy-sidecar (Caddy's Grafana site) |
| `runtime` | `vramgate-runtime` (`VRAMGATE_RUNTIME_NETWORK`) | yes | vramgate, the runtime containers |
| `docker-api` | `vramgate-docker-api` | yes | vramgate, docker-proxy |
| `egress` | `vramgate-egress` | no | pull |
| `alerting` | `vramgate-alerting` | yes | prometheus, alertmanager |
| `alert-egress` | `vramgate-alert-egress` | no | alertmanager (to the receiver of its notifications) |
| `tracing` | `vramgate-tracing` | yes | tempo, tempo-sidecar, grafana |

Runtimes, LiteLLM, Postgres, the orchestrator, Prometheus, Grafana, Tempo and Caddy have no path to the internet (Alertmanager has, through `alert-egress`, to deliver its notifications): from each of their network namespaces, a TCP connection to `1.1.1.1:443` and a DNS lookup of a public name fail (`make compose-test`). Caddy's namespace is on the edge network, which cannot be internal (Docker publishes no ports from internal networks); it does not masquerade, so connections out get no answer while the published ports work, and its DNS server is its own loopback, so public names do not resolve (see [Residual risks](#residual-risks)). The Docker daemon pulls runtime images on the host's network.

## Requirements

- Docker Engine 28 or later with Compose v2.24 or later, the NVIDIA Container Toolkit with CDI enabled (`docker info` lists `nvidia.com/gpu=all`). Before Engine 28, hosts on the LAN that route to a bridge network's subnet can reach published container ports directly, bypassing the `127.0.0.1` publish of the admin listener.
- `openssl`, and Go 1.27 for `make image` and the host CLI (`make build`).
- A dedicated system account (`vramgate` below) that owns the data directory. Its uid and gid run the `vramgate`, `pull`, sidecar and `prometheus` containers. Do not use a personal login: the orchestrator shares the host's PID namespace, so it can read the files and environment of every process of its uid (see [Residual risks](#residual-risks)).
- A second system account (`vramgate-ca`) for the `ca` tool, which owns the root key directory and `pki/`. Its own uid keeps the root key and the `ca` container's secrets out of the orchestrator's reach, `/proc` included.
- Five uids and gids that no other account or daemon of the host uses, for Caddy, LiteLLM, the socket proxy, Alertmanager and Tempo (`VRAMGATE_CADDY_UID`, `VRAMGATE_LITELLM_UID`, `VRAMGATE_DOCKER_PROXY_UID`, `VRAMGATE_ALERTMANAGER_UID`, `VRAMGATE_TEMPO_UID` and their `_GID`s; 64180 to 64184 by default). They own no files; reserve them with system accounts (Setup step 1), or keep the defaults if `getent passwd 64180 64181 64182 64183 64184` and `getent group 64180 64181 64182 64183 64184` print nothing.

## Setup

All commands run in `deploy/compose/` unless noted.

**1. Accounts and directories.** A system account without a login runs the orchestrator and owns its files. Operators who use the host CLI join its group, which may use the admin socket (`0660`). A second one, `vramgate-ca`, runs the `ca` tool. The data directory holds the model store, `state.json`, the intermediate CA (`pki/`, written by `vramgate-ca` and read by the orchestrator through the `vramgate` group) and the certificates the orchestrator issues (`certs/`). It is mounted at the same absolute path inside the container, because the Docker daemon resolves the runtimes' model mounts on the host. The run directory holds the admin socket. The root key directory (`VRAMGATE_CA_ROOT`) lies outside the data directory and belongs to `vramgate-ca` alone: only the `ca` tool mounts it, and its contents leave the machine after step 6. Prometheus' storage (`VRAMGATE_PROMETHEUS_DATA`) belongs to `vramgate` and lies outside the data directory too: the image's own `/prometheus` belongs to `nobody`, which a named volume would copy, while Prometheus runs as `vramgate` to read its key; outside the data directory, the orchestrator neither mounts the TSDB nor walks it when it looks for root keys.

```bash
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin vramgate
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin vramgate-ca
# Reserve the uids of Caddy, LiteLLM, the socket proxy, Alertmanager and Tempo (compose.yaml's defaults):
for a in caddy:64180 litellm:64181 docker-proxy:64182 alertmanager:64183 tempo:64184; do
  sudo groupadd --system --gid "${a#*:}" "vramgate-${a%%:*}"
  sudo useradd --system --uid "${a#*:}" --gid "${a#*:}" --no-create-home --shell /usr/sbin/nologin "vramgate-${a%%:*}"
done
sudo usermod -aG vramgate "$USER"       # for the host CLI; log in again
sudo install -d -o vramgate -g vramgate -m 0755 /srv/vramgate /srv/vramgate/models
sudo install -d -o vramgate-ca -g vramgate -m 0750 /srv/vramgate/pki
sudo install -d -o vramgate-ca -g vramgate-ca -m 0700 /srv/vramgate-ca-root
sudo install -d -o vramgate -g vramgate -m 0700 /srv/vramgate/certs /srv/vramgate/certs/caddy /srv/vramgate/certs/litellm \
  /srv/vramgate/certs/prometheus /srv/vramgate/certs/tempo /srv/vramgate-prometheus
sudo install -d -o vramgate -g vramgate -m 0750 /run/vramgate
# /run is a tmpfs: recreate the run directory at boot.
echo "d /run/vramgate 0750 vramgate vramgate -" | sudo tee /etc/tmpfiles.d/vramgate.conf
```

The data directory must be readable by others (`0755`), because runtimes run as uid 65534 and read the store through their read-only mounts. `certs/` and the root key directory are their owner's only, also for the operators in the `vramgate` group. `pki/` is readable by the `vramgate` group: the `ca` tool runs in that group too and gives its files the directory's group (the intermediate key `0640`, encrypted; the certificates `0644`), so the orchestrator reads them, and so can the operators in the group. Compose refuses to start a service whose directories are missing (it never creates bind-mount sources). Nothing else of the operator's belongs to the `vramgate` uid: a compromised orchestrator can reach every process of its uid through `/proc` (see [Residual risks](#residual-risks)).

**2. Images.** Build the orchestrator image from the repository root. The other images are pinned by digest and pulled by `docker compose up`.

```bash
make image        # vramgate:local
```

**3. Secrets.** `init-secrets.sh` writes the LiteLLM master key and salt key (`litellm_salt_key`: it encrypts what LiteLLM stores encrypted, and must never change once LiteLLM has started with it), the Postgres password, the CA passphrase (`ca_passphrase`, for the intermediate key; the orchestrator gets it), the root passphrase (`ca_root_passphrase`; only the `ca` tool gets it) and Grafana's admin password (`grafana_admin_password`) into `secrets/` (gitignored), and an empty `alertmanager_webhook_url` for the URL that receives the alerts ([Alerting](#alerting)). It keeps files that already exist, and writes `ca_root_passphrase` only together with a new `ca_passphrase`, so a later run does not replace the one you moved off the machine.

```bash
./init-secrets.sh
```

Compose mounts file secrets with the host file's owner and mode, so the files are `0644` (the container users of LiteLLM, Postgres (70), Grafana (472), Alertmanager and `vramgate` must read them) inside a `0700` directory (other host users cannot). Keep a copy of `secrets/ca_passphrase` somewhere safe: without it, the intermediate key cannot be decrypted, and a lost passphrase means a new CA (`ca init` in an empty `pki/`) or a renewed intermediate.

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
# VRAMGATE_PROMETHEUS_DATA=/srv/vramgate-prometheus  (outside VRAMGATE_DATA)
# VRAMGATE_UID / VRAMGATE_GID:   id -u vramgate; id -g vramgate
# VRAMGATE_CA_UID / VRAMGATE_CA_GID: id -u vramgate-ca; id -g vramgate-ca
# VRAMGATE_CADDY_UID/GID, VRAMGATE_LITELLM_UID/GID, VRAMGATE_DOCKER_PROXY_UID/GID,
# VRAMGATE_ALERTMANAGER_UID/GID, VRAMGATE_TEMPO_UID/GID: only if the defaults 64180-64184 are taken on this host
# DOCKER_GID:                    stat -c %g /var/run/docker.sock
# VRAMGATE_CATALOG / LITELLM_CONFIG: the prod pair by default; on the dev GPU
#   ../../catalog/dev.yaml and ./litellm/dev.yaml
```

If `10.231.88.0/24` is in use on this host (another Docker network or a route), set `VRAMGATE_EDGE_SUBNET` and `VRAMGATE_EDGE_IP` (an address in it) together.

The catalog and its LiteLLM config must belong together: `litellm/dev.yaml` and `litellm/prod.yaml` are rendered from `catalog/dev.yaml` and `catalog/prod.yaml`, and CI fails if they drift.

**6. CA.** Create the certificate authority once. It writes the intermediate (1 year) into `$VRAMGATE_DATA/pki`, its key encrypted with `secrets/ca_passphrase`, and the root (10 years) into `$VRAMGATE_CA_ROOT`, its key encrypted with `secrets/ca_root_passphrase` (`root.pem` is copied into `pki/`). It refuses to overwrite an existing CA, one passphrase for both keys, and a root key directory inside `pki/` or the data directory (`--data-dir`; both directories are mounted at their host paths). `check-ca-settings.sh` checks the same on the host, where symbolic links resolve as Docker resolves them, that Prometheus' storage (`VRAMGATE_PROMETHEUS_DATA`) lies outside the data directory and the root key directory, that the `ca` tool's uid and gid are not the orchestrator's, and that Caddy's, LiteLLM's and the socket proxy's accounts are their own: uids distinct from each other, the orchestrator's, the `ca` tool's, root, 70, 472 and 65534; gids distinct from each other, the orchestrator's, the `ca` tool's, root, 70, 472, 65534 and `DOCKER_GID`; and no account or group of the host with one of those uids or gids unless its name starts with `vramgate` (the `vramgate-caddy`, `vramgate-litellm` and `vramgate-docker-proxy` of step 1): a daemon without a login runs processes as its uid too. Uids and gids are compared as decimal numbers (`init-secrets.sh` runs it too, once `.env` sets `VRAMGATE_CA_ROOT`):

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

The services start in this order: vramgate (healthy once it has issued the certificates of the sidecars and Prometheus), the two sidecars (each owns a network namespace) and Prometheus, LiteLLM in its sidecar's namespace and Grafana once Prometheus is ready, Caddy in its sidecar's namespace once LiteLLM is healthy. The first start runs LiteLLM's database migrations, which takes up to a minute. Runtime containers start on the first request for a model (or when pinned), named `vramgate-compose-<model>` and labelled `vramgate.instance=compose` (`VRAMGATE_INSTANCE`).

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

- `rpm_limit` and `tpm_limit` count requests and tokens per minute. LiteLLM (v1.108.33) does not change a request for a small `tpm_limit`; before forwarding, it reserves an estimate against the window: the prompt's characters divided by 4 and, without `max_tokens`, as much again for the output, at least a quarter of `tpm_limit` and at most 1024 tokens. Keep `tpm_limit` well above the largest request.
- `max_budget` is in the unit of the catalog's prices (`price` per entry, rendered into LiteLLM's config by `litellm-config`; see the [catalog reference](../../README.md#the-catalog)). A model without a price costs 0, so a budget only counts priced models. Once a key's spend reaches its budget, LiteLLM refuses it with `422` and a "Budget has been exceeded" message until `budget_duration` resets the spend or the budget is raised (`key/update`). `make compose-test` checks spend per modality and the refusal. Requests and tokens are logged per key either way.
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
| `413` | Body over 10 MB (JSON), 26 MB (transcriptions) or 70 MiB (`/v1/ocr`, a document of up to 50 MiB as base64); a document over vramgate's `--max-document-mib`. |
| `422` | `/v1/ocr`: the document could not be converted (damaged, not a PDF or image, more pages than `--max-document-pages`, or a page Docling could not read). |

The edge forwards only `POST /v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, `/v1/rerank`, `/v1/audio/transcriptions`, `/v1/ocr` (document OCR in Mistral's format, [ADR 0010](../../docs/adr/0010-docling-for-document-ocr.md); not LiteLLM's `/ocr` alias) and `GET /v1/models`, `/v1/model/info` and `/model/info` (LiteLLM's model metadata: the key's models only, with the catalog's context sizes, the runtime as provider and the LiteLLM-internal `api_base`, without credentials), compared with the path exactly as sent: `/v1//chat/completions`, `/V1/MODELS` or `/openai/../v1/models` are a `404`, too. LiteLLM's key API, UI, health and metrics endpoints are not reachable through it. `VRAMGATE_ALLOWED_CLIENTS` in `.env` (CIDRs, separated by spaces) limits who may use the API at all: other source addresses get `403` before anything reaches LiteLLM. Caddy compares the peer address of the connection; clients on the host's own loopback arrive from the edge network's gateway, an address in `VRAMGATE_EDGE_SUBNET`. For a single client application, set its address ([connect a client](../../docs/runbooks/connect-a-client.md)), and publish the port on the internal address (`VRAMGATE_HTTPS_PORT=10.0.0.20:443`): Docker's published ports bypass `ufw` and `firewalld`. Clients authenticate with `Authorization: Bearer`; the edge deletes every `X-Litellm-*` request header (LiteLLM would take per-request retries, timeouts, tags and spend-log metadata from them, and keys in `X-Litellm-Api-Key`).

## Operating

The host CLI reaches the orchestrator through the admin socket in the run directory:

```bash
./bin/vramgate models status --admin-socket /run/vramgate/admin.sock
./bin/vramgate models swap --admin-socket /run/vramgate/admin.sock chat qwen2.5-1.5b-instruct qwen2.5-0.5b-instruct
```

Flags come before the positional arguments (`models swap --admin-socket … chat a b`); a flag after them is refused. `/run/vramgate/admin.sock` is the default, so `--admin-socket` can also be left out.

A swap changes no LiteLLM configuration: LiteLLM sends the alias, and the orchestrator resolves it.

**Adding a catalog entry.** Edit the catalog, pull the new model, re-render the LiteLLM config and restart both services. The orchestrator adopts its running runtimes on restart, so no model reloads.

```bash
sudo -u vramgate ./bin/vramgate models pull --catalog catalog/prod.yaml --store /srv/vramgate/models new-model-id
./bin/vramgate litellm-config --catalog catalog/prod.yaml > deploy/compose/litellm/prod.yaml
(cd deploy/compose && docker compose restart vramgate litellm)
```

**Removing old weights.** A changed revision or a dropped catalog entry leaves its weights in the store. Once the orchestrator runs the new catalog (restarted as above), `models gc` removes every store entry that catalog does not reference, with its hub view and the leftovers of interrupted pulls; `--dry-run` lists them first:

```bash
sudo -u vramgate ./bin/vramgate models gc --dry-run --catalog catalog/prod.yaml --store /srv/vramgate/models
sudo -u vramgate ./bin/vramgate models gc --catalog catalog/prod.yaml --store /srv/vramgate/models
```

**Logs.** Caddy writes a JSON access log to stdout. Bodies are never logged; the headers that carry keys (`Authorization`, `Api-Key`, `X-Api-Key`, `X-Goog-Api-Key`, `X-Litellm-Api-Key`, `Ocp-Apim-Subscription-Key`, cookies) and query strings are removed from it. Caddy sets `X-Litellm-Call-Id` to its request UUID, so an access-log line and LiteLLM's spend-log row (`litellm_call_id`) belong together. LiteLLM stores no prompts or responses (`store_prompts_in_spend_logs: false`, message logging off).

**Full stop.** `models deactivate --all` stops every runtime, then `docker compose down`. Runtime containers are not part of the Compose project. To keep them running (they are adopted on the next start), use `docker compose stop` instead: `down` would fail to remove the `vramgate-runtime` network while runtimes are attached to it ("has active endpoints") and exit non-zero.

## Observability

Prometheus scrapes the orchestrator every 15 seconds; Grafana shows the provisioned dashboard and the traces in Tempo; Prometheus evaluates the alert rules. Neither publishes a port: Grafana is reached through Caddy's listener on the host's loopback, like the admin listener, so from an admin machine through an SSH tunnel:

```bash
ssh -N -L 13000:127.0.0.1:13000 gpu-host
ssh gpu-host cat /path/to/vramgate/deploy/compose/secrets/grafana_admin_password
# then http://localhost:13000, user admin
```

**Grafana** (`grafana/`). The datasources (Prometheus on `http://prometheus:9090`, the default; Tempo on `http://tempo:3200`) and the `vramgate` dashboard (`grafana/dashboards/vramgate.json`: health, GPU and VRAM, models, requests, latency and time to first token, queues, the phase requests found on arrival, unloads and sleeps by reason, error reasons, certificates) are provisioned from files and cannot be changed in the UI; edit the JSON in git instead (Grafana reads it again within a minute). Its settings are environment variables in `compose.yaml`, with the keys of Grafana v13.4.0's `conf/defaults.ini`:

| Variable | Value | Why |
|---|---|---|
| `GF_LOG_MODE` | `console` | Logs to stdout (`docker compose logs grafana`), no log files on the read-only root. |
| `GF_SECURITY_ADMIN_PASSWORD__FILE` | `/run/secrets/grafana_admin_password` | The admin password from the secret, never in the environment. |
| `GF_AUTH_ANONYMOUS_ENABLED`, `GF_USERS_ALLOW_SIGN_UP` | `false` | Every request logs in; nobody signs up. |
| `GF_ANALYTICS_REPORTING_ENABLED` | `false` | No usage statistics to `stats.grafana.org`. |
| `GF_ANALYTICS_CHECK_FOR_UPDATES`, `GF_ANALYTICS_CHECK_FOR_PLUGIN_UPDATES` | `false` | No version checks against `grafana.com`. |
| `GF_ANALYTICS_FEEDBACK_LINKS_ENABLED` | `false` | No links to Grafana's feedback forms. |
| `GF_SECURITY_DISABLE_GRAVATAR` | `true` | No avatars from `gravatar.com`, which would get hashes of the users' e-mail addresses. |
| `GF_NEWS_NEWS_FEED_ENABLED` | `false` | No news feed from `grafana.com`. |
| `GF_PLUGINS_PREINSTALL_DISABLED` | `true` | No plugin downloads from `grafana.com` at start (Grafana preinstalls several by default). |
| `GF_PLUGINS_PLUGIN_ADMIN_ENABLED` | `false` | No plugin catalog: no installs or updates from the UI. |
| `GF_PLUGINS_PUBLIC_KEY_RETRIEVAL_DISABLED` | `true` | No download of the plugin-signing key every 10 days; the bundled key is used. |
| `GF_SNAPSHOTS_EXTERNAL_ENABLED` | `false` | No publishing of snapshots to `snapshots.raintank.io`. |
| `GF_PUBLIC_DASHBOARDS_ENABLED` | `false` | No public (unauthenticated) dashboard links. |
| `GF_CLOUD_MIGRATION_ENABLED` | `false` | No migration to Grafana Cloud. |

`compose_test.go` pins this list exactly. Grafana runs as its image's uid 472 with a group of the same number (not the image's root group, and not the `vramgate` uid: Grafana needs no certificate, and the orchestrator can reach the processes of its own uid through `/proc`); its database is the named volume `grafana-data`. Caddy's Grafana site sends `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff` and `Referrer-Policy: same-origin` (not the edge's `no-referrer`: with it, browsers send `Origin: null` on Grafana's POST requests, which Grafana's CSRF check refuses).

**The admin password** is read only when Grafana creates its admin user, on the first start of an empty `grafana-data`. To change it later, change it in Grafana (profile, or the CLI below), then write it to `secrets/grafana_admin_password`, so the file stays the password:

```bash
NEW=$(openssl rand -hex 24)
printf '%s\n' "$NEW" | docker compose exec -T grafana grafana cli admin reset-admin-password --password-from-stdin
(umask 077; printf '%s' "$NEW" > secrets/grafana_admin_password); chmod 0644 secrets/grafana_admin_password
```

**Prometheus** (`prometheus/prometheus.yml`). One scrape job, `vramgate`: `https://vramgate:8090/metrics` with the leaf from `certs/prometheus/` (CA, certificate and key files, the server name `vramgate`, TLS 1.3). It reads the three files again on every scrape and opens a new connection when they changed (prometheus/common v0.74.0, `config/http_config.go`: `tlsRoundTripper`), so a renewed leaf needs no restart. Retention is in the file, not in flags (deprecated in 3.17): `storage.tsdb.retention`, 400 days or 10 GB, whichever comes first (a year of trends: at today's few hundred series, a year takes a few GB); change it there and `docker compose restart prometheus`. The lifecycle and admin APIs are off (`compose_test.go` pins the command), so a changed `prometheus.yml` or `rules.yml` also needs that restart. Prometheus' UI and API are not published; Grafana's Explore view queries it. The metrics are listed in the [README](../../README.md#metrics).

**Tempo** (`tempo/tempo.yaml`). The orchestrator exports a trace per API request to `https://traces:4318` (`--otlp-endpoint`), through `tempo-sidecar`, which admits the orchestrator's identity only, to Tempo's OTLP HTTP receiver on the `tracing` network. The spans are listed in the [README](../../README.md#observability); they hold request metadata only, never a prompt, response or key. Tempo runs as a single binary (target `all`) with its rings in memory (no gossip listener) and gRPC on its loopback, and keeps 24 hours of traces in a 512 MiB tmpfs owned by its account, so a restart of Tempo loses them. In Grafana, *Explore* → *Tempo* searches them, for example `{resource.service.name="vramgate" && name="vramgate.load"}` for the requests that waited for a load. When Tempo or its sidecar is down, requests are served as before and the spans are dropped (`vramgate_trace_spans_dropped_total`). To turn tracing off, set `VRAMGATE_OTLP_ENDPOINT=` (empty) in `.env` and `docker compose up -d vramgate`.

**Alerts** (`prometheus/rules.yml`). Prometheus evaluates the rules and sends the firing ones to Alertmanager ([Alerting](#alerting)). They also show in Grafana (Alerting → Alert rules, the data-source-managed rules, and the dashboard's *Firing alerts* tile, which leaves out the watchdog).

| Alert | Fires when | Severity | Runbook |
|---|---|---|---|
| `VramgateCertificateExpiring` | A leaf (a sidecar's, Prometheus', the orchestrator's own) has less time left than where health turns `degraded` (`vramgate_cert_warning_seconds`): 48 hours, while 7-day leaves renew with 56 hours left, so renewals are failing. With a leaf lifetime of 6 days or less (`VRAMGATE_LEAF_TTL`) a leaf renews with under 48 hours left anyway, so health and the alert use a quarter of the lifetime instead. It fires after 1 minute under it: a renewal a few seconds late does not. | warning | [mtls-broken](../../docs/runbooks/mtls-broken.md) |
| `VramgateIntermediateCAExpiring` | The intermediate CA has less than 30 days left, where health turns `degraded` and `ca status` exits 1. | warning | [renew-intermediate-ca](../../docs/runbooks/renew-intermediate-ca.md) |
| `VramgateModelFailed` | A model is `failed` (its load failed, or the circuit breaker opened). | critical | [model-failed](../../docs/runbooks/model-failed.md) |
| `VramgateVRAMPressure` | Reserved VRAM is above 95 % of the budget while requests wait (`vramgate_queue_depth` above 0 at some point in the last 2 minutes), for 10 minutes. A full budget alone is normal with on-demand models. | warning | [vram-pressure](../../docs/runbooks/vram-pressure.md) |
| `VramgateRuntimeRestartLoop` | A model's runtime was lost twice or more within an hour. Three failures within 5 minutes open the circuit breaker (`VramgateModelFailed`); this catches the slower loop. | critical | [runtime-restart-loop](../../docs/runbooks/runtime-restart-loop.md) |
| `VramgateDown` | Prometheus cannot scrape the orchestrator for 2 minutes. | critical | [mtls-broken](../../docs/runbooks/mtls-broken.md#orchestrator-down-or-not-ready) |
| `VramgateNotReady` | The orchestrator's health is `failing` for 2 minutes. | critical | [mtls-broken](../../docs/runbooks/mtls-broken.md#orchestrator-down-or-not-ready) |
| `VramgateWatchdog` | Always: a heartbeat that shows the path from Prometheus through Alertmanager works. Routed to no receiver unless you point it at a dead man's switch. | none | [alerting](../../docs/runbooks/alerting.md#watchdog) |
| `VramgateAlertmanagerDown` | Prometheus cannot scrape Alertmanager for 5 minutes: no alert is delivered. | critical | [alerting](../../docs/runbooks/alerting.md#alertmanager-down) |
| `VramgateNotificationsFailing` | Alertmanager failed to deliver a notification in the last 15 minutes: no receiver URL, or the receiver unreachable or refusing. | critical | [alerting](../../docs/runbooks/alerting.md#notifications-failing) |

Each alert's `runbook_url` annotation links its runbook. `make prometheus-check` runs `promtool check config`, `check rules` and `test rules` (the alert unit tests in `prometheus/rules_test.yml`, one or more per rule, with the cases that must not fire) from the pinned image, without network; CI and `make compose-test` run it too. `make prometheus-check` also runs `amtool check-config` on `alertmanager/alertmanager.yml` from the pinned Alertmanager image. The compose test also checks, through Prometheus' rules API, that every rule is loaded and evaluated without error, that the watchdog fires and that no other alert is active (but `VramgateNotificationsFailing`, from its own alerting check).

## Alerting

Alertmanager ([`alertmanager/alertmanager.yml`](alertmanager/alertmanager.yml)) receives the firing alerts from Prometheus on the internal `alerting` network, groups them by alert, model and service, and after 30 seconds posts each group as JSON (Alertmanager's [webhook format](https://prometheus.io/docs/alerting/latest/configuration/#webhook_config), also when it resolves) to the URL in `secrets/alertmanager_webhook_url`; it resends every 4 hours while an alert fires. `VramgateWatchdog` goes to no receiver. `init-secrets.sh` leaves the URL empty, because only you know it: until it is set, every notification fails, Alertmanager logs `webhook URL is empty`, and `VramgateNotificationsFailing` fires in Prometheus. Set it in place, and Alertmanager uses it from the next notification on (it reads the file each time; an editor that replaces the file needs `docker compose restart alertmanager`):

```bash
printf '%s' 'https://alerts.example.com/hooks/vramgate' > secrets/alertmanager_webhook_url
docker compose exec alertmanager amtool --alertmanager.url=http://127.0.0.1:9093 alert add VramgateTestAlert severity=warning
```

For e-mail, Slack, Teams, PagerDuty or anything else Alertmanager supports, write your own configuration, keep its secrets in files under `secrets/` (`*_file` settings), and set `VRAMGATE_ALERTMANAGER_CONFIG` in `.env`. The [alerting runbook](../../docs/runbooks/alerting.md) covers that, routing the watchdog to a dead man's switch, and silences (`amtool silence add` in the container).

- **Its way out.** Alertmanager is on `alerting` (with Prometheus only) and `alert-egress`, a network of its own with internet access, which it needs to reach a receiver; it reaches neither the control network nor the orchestrator. Its API (`:9093`, unauthenticated) is reached from Prometheus' namespace and inside its own container, not published.
- **Its account.** It runs as `VRAMGATE_ALERTMANAGER_UID` (64183), not its image's `nobody`: the webhook URL may carry a token, which a host process of the same uid could read through `/proc`.
- **Its state.** Silences and the log of sent notifications are in a tmpfs: a restart of Alertmanager forgets the silences and sends the firing alerts again.
- **No gossip.** `--cluster.listen-address=` turns off the high-availability listener, which would otherwise listen on all addresses (`:9094`).

## mTLS

Caddy → LiteLLM → orchestrator is mutual TLS with SPIFFE-style identities (`spiffe://vramgate/<service>`, design §6.2):

```
client ─TLS─▶ caddy ─▶ caddy-sidecar ══mTLS══▶ litellm-sidecar :4443 ─▶ litellm 127.0.0.1:4000
                                               litellm-sidecar 127.0.0.1:18090 ══mTLS══▶ vramgate :8090
```

`vramgate:8090` serves its data API only to the identity `litellm` and `/metrics` only to `prometheus` (`403` otherwise); the LiteLLM sidecar's `:4443` accepts only `caddy`; each client side checks the identity of the server it reaches. Caddy and LiteLLM speak plain HTTP on their own loopback only and never see a certificate. Caddy's two sites listen only on the edge address (`VRAMGATE_EDGE_IP`), where Docker delivers the published ports, so its namespace's control interface has no listener. Nothing else on `vramgate-control` or `vramgate-runtime` can reach LiteLLM or call the orchestrator's API (`make compose-test` checks both from the control network).

**Network namespaces.** Each sidecar owns the namespace (it joins the networks; the Caddy sidecar holds the edge address and publishes the ports), and Caddy or LiteLLM runs in it (`network_mode: service:<sidecar>`). When Caddy or LiteLLM crashes, is OOM-killed or restarted, it rejoins the sidecar's namespace, and the edge works again once it is up (`make compose-test` restarts both with `docker restart`). The other way round, a sidecar restarted outside Compose (by the restart policy after a crash) gets a new namespace, and its component stays in the old one, without networks. The component's entrypoint, [`follow-sidecar.sh`](follow-sidecar.sh), checks every 10 seconds whether anything listens on the sidecar's `127.0.0.1:9901` in its namespace; after three misses it logs `follow-sidecar: nothing has listened on 127.0.0.1:9901 for 3 checks …` and stops Caddy or LiteLLM, and the restart policy starts it again in the sidecar's new namespace (`make compose-test` restarts each sidecar alone with `docker restart`). Until then, for about 30 seconds plus the component's start (LiteLLM's takes up to two minutes), the edge returns `502` and the component's healthcheck, which also probes `127.0.0.1:9901/healthz`, shows it `unhealthy`. It checks only that the port is open, not the sidecar's health, so an expired certificate does not restart Caddy or LiteLLM over and over. `docker compose restart <sidecar>` restarts the component at once (`depends_on` with `restart: true`).

```bash
docker compose exec litellm-sidecar /vramgate healthcheck --url http://127.0.0.1:9901/readyz
```

**Certificates.** The orchestrator holds the intermediate CA. At start and then at two thirds of each leaf's lifetime (7 days, so every 4.7 days), it issues a new key and certificate for itself (in memory) and for each sidecar (Caddy's, LiteLLM's, Tempo's) and Prometheus into `$VRAMGATE_DATA/certs/<service>/`:

| Path | Mode | |
|---|---|---|
| `certs/`, `certs/<service>/`, each `.v<time>/` | `0700` | Owned by `vramgate`. |
| `.v<time>/cert.pem`, `ca.pem` | `0644` | The leaf with the intermediate; the root. |
| `.v<time>/key.pem` | `0600` | The leaf's key. |
| `current` | symlink | Points at the newest version; swapped atomically, so a reader never sees a certificate with the wrong key. The previous version is kept. |

The sidecars and Prometheus run as the `vramgate` uid and gid, so they read their key as its owner; the operators in the `vramgate` group cannot, and no other container mounts the directory. Each sidecar mounts only its own `certs/<service>/`, read-only, and checks for a new `current` every 10 seconds; it uses the new certificate for the next handshake. Prometheus reads its files on every scrape. Open connections are not interrupted and nothing restarts. `make compose-test` runs with one-minute leaves: requests through the edge never fail while they rotate, and once the first leaves have expired, new connections on every hop succeed with the rotated certificates while the expired ones are refused; Prometheus scrapes on, over connections opened after its first leaf expired, without a restart.

**Health.** `vramgate health` reports `ok`, `degraded` (mTLS permissive, a certificate with less than 48 hours left, the intermediate with less than 30 days, a root key anywhere in the data directory) or `failing` (a certificate expired, or issuing failed), with exit code 0, 1 or 2:

```bash
./bin/vramgate health --admin-socket /run/vramgate/admin.sock
```

The orchestrator's container healthcheck reads its plain health listener (`127.0.0.1:8091` inside the container): `/readyz`, with the aggregate status only, `503` when failing (`vramgate health` shows the reasons), so a failing orchestrator shows as `unhealthy` in `docker compose ps`. Each sidecar's healthcheck reads `127.0.0.1:9901/healthz`, which fails once a route stopped or its loaded certificate has expired; `/readyz` there reports whether the component behind it is reachable. Caddy's healthcheck (busybox `wget` and `nc`) and LiteLLM's (Python) probe their own listener and their sidecar's `/healthz`, reached in the shared namespace. Prometheus' alert rules see a coming expiry and a failing orchestrator, and Alertmanager sends them once its receiver is set ([Alerting](#alerting)). Health also reports a root key left in the data directory and permissive mode, which no alert covers, so also run `vramgate health` from cron:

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
- **Grafana admin password.** Change it in Grafana and then in `secrets/grafana_admin_password` (see [Observability](#observability)): the file is read only when the admin user is created.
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
- **Container uids on the host.** A host process with a container's uid can read that container's environment and files through `/proc/<pid>/environ` and `/proc/<pid>/root`, as the orchestrator can for its own uid. Caddy, LiteLLM (whose environment holds the master key and the database password), the socket proxy (which holds the Docker socket's group) and Alertmanager (which reads the webhook URL) therefore run as accounts of their own; the defaults are safe only while no host account or daemon uses 64180-64183, which `check-ca-settings.sh` checks at setup (any account or group with them but vramgate's own is refused) but nothing checks later. Postgres (70) and Grafana (472) keep their images' uids, which own their named volumes. Runtimes run as 65534 (`nobody`), the uid of some host daemons: those can read a runtime's files and environment (the model and runtime settings, nothing secret), and with ptrace unrestricted (Yama `ptrace_scope` 0) its memory, which holds the prompts in flight.
- **Orchestrator health listener.** Only on the container's loopback (`127.0.0.1:8091`); it shows certificate expiry, nothing secret.
- **Admin listener.** Plain HTTP on the host's loopback. Anyone with a shell on the GPU host can reach it; the master key is what protects it.
- **Grafana listener.** The same: plain HTTP on the host's loopback, protected by Grafana's login (see Grafana's login below).
- **Prometheus on the control network.** Prometheus' API has no authentication, and it is on the control network for the scrape: every member (LiteLLM, Postgres, the sidecars, the orchestrator) can read the metrics, which hold model names, request counts and certificate expiry, nothing secret, and also its `/debug/pprof` and `/api/v1/status/*` pages (its flags, configuration, build), and can send it expensive queries that push it to its 1 GB memory limit (an OOM kill restarts it). Grafana → Prometheus is plain HTTP on the grafana network. Prometheus runs as the `vramgate` uid (to read its key), so a compromised orchestrator can reach it through `/proc` as it can the sidecars.
- **Tempo's query API.** Tempo's `:3200` has no authentication. Only Grafana and Tempo's sidecar share its network; through Grafana, every Grafana user can read the traces (request metadata: routes, statuses, catalog model ids, phases, timings, error codes; no prompts, responses or keys). A compromised Tempo sidecar could also write spans, which only pollutes the traces.
- **Grafana's login.** Grafana is on its own network with Prometheus and Caddy's namespace only, so of the containers only Caddy reaches its port; through Caddy's listener, anyone with a shell on the host does. Grafana's brute-force protection locks a user out after repeated failed logins, so such a user can lock `admin` out for a while; `grafana cli admin reset-admin-password` (Observability) works regardless.
- **Caddy's way out.** The edge network cannot be internal and so is not cut off like the others: it only does not masquerade, and Caddy's namespace has no DNS server for public names. Connections out get no answer, but a packet with the private source address still leaves through the host's uplink, which a compromised Caddy could use to send data one way (to a router that translates any source, or a peer on the LAN that routes back), and it reaches the host's own addresses. Host firewall rules for the edge subnet (`VRAMGATE_EDGE_SUBNET`) close that.
- **Certificates on the host.** The intermediate key is encrypted at rest, but the orchestrator holds it decrypted in memory, and the passphrase is a file next to the stack: a compromised orchestrator (or a host user who can read `secrets/`) can issue any identity until the intermediate is renewed. The root key and its passphrase are never given to the orchestrator and belong off the machine; while they are on it, a host user who can read both (root, or the `vramgate-ca` uid for the key plus the operator for `secrets/`) holds the root. There is no revocation list: a leaked leaf is valid until it expires (at most 7 days), so restart the orchestrator to replace them all.
- **Alertmanager's way out.** Alertmanager has internet access (`alert-egress`), which its receiver needs. It gets the alerts' labels and annotations (model ids, services, instance names; no prompts, no keys) and holds the webhook URL, which may carry a token; a compromised Alertmanager could send those anywhere. It shares a network only with Prometheus, so it reaches no other component; its API, without authentication, is reached only from Prometheus' namespace, where anyone could add or silence alerts.
- **A sidecar restarted alone** (its crash, outside Compose) leaves Caddy or LiteLLM in the old network namespace, without networks, until `follow-sidecar.sh` stops it and the restart policy starts it in the new one: the edge answers `502` for about 30 seconds plus the component's start (see [Network namespaces](#mtls)). A crash of Caddy or LiteLLM itself recovers at once.

## Upgrading to tracing (M7)

Tempo and its sidecar are new services, with a new network (`tracing`) and an account of its own; the orchestrator issues a leaf for `tempo` and exports spans to it; Prometheus keeps 400 days instead of 30. Before `docker compose up -d --wait`:

1. The uid 64184 free on the host, or reserved with a system account (Setup step 1: `vramgate-tempo`), or `VRAMGATE_TEMPO_UID`/`_GID` in `.env`. `./check-ca-settings.sh` checks it.
2. The certificate directory: `sudo install -d -o vramgate -g vramgate -m 0700 "$VRAMGATE_DATA/certs/tempo"`.
3. Room for 400 days of metrics in `VRAMGATE_PROMETHEUS_DATA`: the 10 GB cap still applies, and Prometheus drops the oldest blocks first once it is reached.

`up` creates the network, Tempo and its sidecar, and recreates the orchestrator (its command changed), Grafana (its network) and Prometheus (its configuration, after `docker compose restart prometheus` if it is not recreated). Spans exported before the sidecar is up are dropped. Without tracing, set `VRAMGATE_OTLP_ENDPOINT=` (empty) in `.env`; Tempo and its sidecar still start, idle.

## Upgrading from M6

Alertmanager is a new service, as an account of its own, with two new networks (`alerting`, `alert-egress`); Caddy and LiteLLM start under `follow-sidecar.sh`; catalog entries may carry prices. Before `docker compose up -d --wait`:

1. The uid 64183 free on the host, or reserved with a system account (Setup step 1: `vramgate-alertmanager`), or `VRAMGATE_ALERTMANAGER_UID`/`_GID` in `.env`.
2. `./init-secrets.sh` again: it keeps the existing secrets, adds an empty `alertmanager_webhook_url` and checks the accounts. Then write the receiver's URL into it ([Alerting](#alerting)).
3. To make budgets count, `price` on the catalog entries ([README, The catalog](../../README.md#the-catalog)), and a re-rendered LiteLLM config (`vramgate litellm-config`), as after [adding a catalog entry](#operating).
4. `./init-secrets.sh` also adds `litellm_salt_key`. The stack keeps no credentials in LiteLLM's database (models come from the config file, the UI is off), so a salt key added now finds nothing to re-encrypt.
5. A re-rendered custom LiteLLM config: `drop_params: true`, and `model_info` with the catalog's context sizes, `provider` and `region` (the shipped `litellm/dev.yaml` and `prod.yaml` are rendered).
6. The prod catalog's `embed` alias now points at `bge-m3`, no longer `multilingual-e5-large-instruct`, and both catalogs lock it (`locked_aliases`): pull it (`pull bge-m3`). A search index built with e5's vectors does not match bge-m3's; keep e5 in your catalog for it, or re-index.

`up` creates the two networks and Alertmanager, and recreates Prometheus (its networks changed), Caddy and LiteLLM (their entrypoints changed).

## Upgrading from M5

Prometheus and Grafana are new services, and Caddy, LiteLLM and the socket proxy run as accounts of their own (they own no files, so nothing changes hands). Before `docker compose up -d --wait`:

1. The directories `certs/prometheus` (in the data directory) and `VRAMGATE_PROMETHEUS_DATA` (outside it), owned by `vramgate`, `0700` (Setup step 1).
2. `VRAMGATE_PROMETHEUS_DATA` in `.env` (and `VRAMGATE_GRAFANA_PORT` if 13000 is taken on the host's loopback).
3. `./init-secrets.sh` again: it keeps the existing secrets, adds `grafana_admin_password` and checks the accounts (`check-ca-settings.sh`).
4. The uids 64180-64182 free on the host, or reserved with system accounts (Setup step 1), or other values in `.env`.

`up` creates the new `vramgate-grafana` network and recreates the edge network, whose driver options changed (no masquerading), with Caddy and its sidecar (Compose 5.8.1, checked with a throwaway project).

The orchestrator issues Prometheus' leaf when it restarts with the new `--mtls-issue`.

## Upgrading from M4

First take the M4 stack down: `vramgate models deactivate --all`, then `docker compose down` (see [Full stop](#operating)). The orchestrator must not run while the root key is created (step 4), and `down` removes M4's edge network, so that the next `up` creates it with its fixed subnet (`VRAMGATE_EDGE_SUBNET`), which the Caddy sidecar's fixed address needs. (Compose 5.8.1 also recreates a network whose settings changed on a plain `up -d`, checked with a throwaway project; `down` does not depend on that.) Then the M5 stack needs:

1. The `vramgate-ca` account and the directories of Setup step 1: `pki/`, `certs/`, `certs/caddy`, `certs/litellm` and the root key directory (Compose does not create bind-mount sources and refuses to start without them).
2. `VRAMGATE_CA_ROOT`, `VRAMGATE_CA_UID` and `VRAMGATE_CA_GID` in `.env`.
3. `./init-secrets.sh` again: it checks the CA settings (`check-ca-settings.sh`), keeps the existing secrets and adds `ca_passphrase` and `ca_root_passphrase`.
4. The CA (Setup step 6), and the root key and its passphrase moved off the machine.
5. A re-rendered custom `LITELLM_CONFIG` (`vramgate litellm-config`): the old `api_base: http://vramgate:8090/v1` fails against the orchestrator's mTLS listener; the new one points at the sidecar (`http://127.0.0.1:18090/v1`). The shipped `litellm/dev.yaml` and `prod.yaml` are already rendered.
6. `docker compose up -d --wait`: Caddy and LiteLLM now run in their sidecars' network namespaces.

## Testing the stack

`make compose-test` (repository root) brings up this stack with fake runtimes and no GPU, running `compose.yaml`'s own commands (the test overlay only takes the GPU away; GPU, budget and leaf lifetime are variables of the command), and checks keys, allow-lists, rate limits, the edge allowlist (also with raw dot-segment and odd-case paths), that client `X-Litellm-*` headers have no effect and no key reaches the access log, network isolation, the socket proxy (including its bind-mount filter), mTLS (LiteLLM and Caddy unreachable on the control network except through the LiteLLM sidecar, the loopback-only listeners refused; `vramgate:8090` and the LiteLLM sidecar refuse connections without a certificate (`certificate_required`) or with the wrong identity (`bad_certificate`)), `vramgate health`, more than 70 seconds of requests through the edge across a certificate rotation without a failure, new handshakes on every hop after the first leaves expired (which are then refused), that no prompt is stored, that the edge recovers after `docker restart` of LiteLLM and of Caddy, and of each sidecar alone (its component follows it through `follow-sidecar.sh`); that a key's spend is the catalog's prices times each request's usage (one request per modality), that a spent budget is refused with `422`, and that `key/update` and `key/delete` take effect. For observability it runs `make prometheus-check`, then checks that Prometheus scrapes the orchestrator (`up == 1`), that a scrape with Prometheus' certificate passes `promtool check metrics`, that the Prometheus certificate gets `403` on the data API and the LiteLLM certificate `403` on `/metrics`, that the alert rules are evaluated, that the lifecycle and admin APIs are off, and that Prometheus keeps scraping after its first leaf expired, over connections opened after the expiry, without a restart (at most one failed scrape per rotation of its leaf, never two in a row: Prometheus reads the certificate and the key one after the other); Grafana through its listener (health, the datasource and the dashboard, a query through Grafana, `401` without a login, no Server header, no phone-home in its log, which is weak evidence: the guarantee is its internal network, which the egress probe checks). For alerting: with the empty URL a notification fails and Alertmanager logs why; once the URL is written in place, a test alert and Prometheus' own `VramgateNotificationsFailing` (fired by that failure) reach a webhook receiver on `alert-egress`, the watchdog does not, Alertmanager has the watchdog from Prometheus, Prometheus scrapes Alertmanager, and Alertmanager reaches none of the orchestrator, LiteLLM and Postgres. It feeds `docker inspect` of every container of the stack and every runtime to the policy inspector (`test/compose/policy`: non-root user and group, read-only root, `CapDrop ALL` and no `CapAdd`, `no-new-privileges`, pids and memory limits, not privileged, no host network, the host PID namespace only for the orchestrator, images by digest or the local build by ID), which must pass, and must fail for a container with Docker's defaults (on each rule it breaks) and for the orchestrator's inspect output with each dangerous setting, each on its own rule (`privileged`, `cap-add`, `host-network`, `read-only`, and `host-pid` for another service in the host PID namespace). From the network namespaces of LiteLLM, Postgres, the orchestrator, Prometheus, Grafana, Caddy (its sidecar's) and a runtime, a TCP connection to `1.1.1.1:443` and a DNS lookup of `huggingface.co` must fail; the same probe on the egress network (`pull`'s) and from Alertmanager's namespace must succeed (the positive control; on a host without internet it is reported, not failed, unless `CI` or `ONLINE=1` is set). With internet access, the `pull` service then downloads a pinned half-megabyte model from Hugging Face through the egress network and verifies it (a git blob id and an LFS SHA-256). Each run uses its own project, networks, image tags and free ports, so it can run next to a deployed stack. CI runs it on every push. `make e2e-compose-gpu` runs this stack as shipped with the dev catalog and real models on the GPU: one request per modality through Caddy and LiteLLM with a virtual key, the GPU figures and the loaded model's learned VRAM in Prometheus, Grafana on its listener, and an alias swap through the host CLI.
