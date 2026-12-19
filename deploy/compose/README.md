# vramgate with Docker Compose

This directory deploys vramgate as one Compose stack on the GPU host. Clients reach the models only through Caddy (TLS, route allowlist, size limits) and LiteLLM (virtual keys, per-key model allow-lists, rate limits, budgets, usage logging). The design is in [§3 of the design spec](../../docs/design/2026-12-17-vramgate-design.md#3-architecture).

| Service | Image | Does |
|---|---|---|
| `caddy` | `caddy:2.11.9-alpine` | TLS on `${VRAMGATE_HTTPS_PORT:-443}`, allows six API routes (exact paths), `404` for everything else. Also serves the admin listener on `127.0.0.1:${VRAMGATE_ADMIN_PORT:-4001}` (host loopback only). |
| `litellm` | `litellm-non_root:v1.108.33` | Virtual keys, model allow-lists, RPM/TPM limits, budgets, spend logs without prompts or responses. |
| `postgres` | `postgres:17.12-alpine` | LiteLLM's keys and spend logs (named volume `pgdata`). |
| `vramgate` | `vramgate:local` (`make image`) | The orchestrator: scheduling, runtimes, the OpenAI API for LiteLLM. Has the GPU (`nvidia.com/gpu=all`) and the host PID namespace, so `nvidia-smi` sees which process holds VRAM. |
| `docker-proxy` | `wollomatic/socket-proxy:1.14.0` | The orchestrator's only way to Docker. Allows exactly the nine API calls vramgate makes, only from `vramgate`, and only bind mounts from the model store. |
| `pull` | `vramgate:local` | One-shot model download (profile `tools`). The only service with internet access. |

Every service runs as a non-root user with a read-only root filesystem, all capabilities dropped, `no-new-privileges`, and pids and memory limits. `compose_test.go` checks this and the networks:

| Network | Name | Internal | Members |
|---|---|:-:|---|
| `edge` | `vramgate-edge` | no | caddy |
| `control` | `vramgate-control` | yes | caddy, litellm, postgres, vramgate |
| `runtime` | `vramgate-runtime` | yes | vramgate, the runtime containers |
| `docker-api` | `vramgate-docker-api` | yes | vramgate, docker-proxy |
| `egress` | `vramgate-egress` | no | pull |

Runtimes, LiteLLM, Postgres and the orchestrator have no path to the internet. The Docker daemon pulls runtime images on the host's network.

## Requirements

- Docker Engine 28 or later with Compose v2.24 or later, the NVIDIA Container Toolkit with CDI enabled (`docker info` lists `nvidia.com/gpu=all`). Before Engine 28, hosts on the LAN that route to a bridge network's subnet can reach published container ports directly, bypassing the `127.0.0.1` publish of the admin listener.
- `openssl`, and Go 1.27 for `make image` and the host CLI (`make build`).
- A dedicated system account (`vramgate` below) that owns the data directory. Its uid and gid run the `vramgate` and `pull` containers. Do not use a personal login: the orchestrator shares the host's PID namespace, so it can read the files and environment of every process of its uid (see [Residual risks](#residual-risks)).

## Setup

All commands run in `deploy/compose/` unless noted.

**1. Account and directories.** A system account without a login runs the orchestrator and owns its files. Operators who use the host CLI join its group, which may use the admin socket (`0660`). The data directory holds the model store and `state.json`. It is mounted at the same absolute path inside the container, because the Docker daemon resolves the runtimes' model mounts on the host. The run directory holds the admin socket.

```bash
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin vramgate
sudo usermod -aG vramgate "$USER"       # for the host CLI; log in again
sudo install -d -o vramgate -g vramgate -m 0755 /srv/vramgate /srv/vramgate/models
sudo install -d -o vramgate -g vramgate -m 0750 /run/vramgate
# /run is a tmpfs: recreate the run directory at boot.
echo "d /run/vramgate 0750 vramgate vramgate -" | sudo tee /etc/tmpfiles.d/vramgate.conf
```

The data directory must be readable by others (`0755`), because runtimes run as uid 65534 and read the store through their read-only mounts. Nothing else of the operator's belongs to the `vramgate` uid: a compromised orchestrator can reach every process of its uid through `/proc` (see [Residual risks](#residual-risks)).

**2. Images.** Build the orchestrator image from the repository root. The other images are pinned by digest and pulled by `docker compose up`.

```bash
make image        # vramgate:local
```

**3. Secrets.** `init-secrets.sh` writes the LiteLLM master key and the Postgres password into `secrets/` (gitignored). It keeps files that already exist.

```bash
./init-secrets.sh
```

Compose mounts file secrets with the host file's owner and mode, so the files are `0644` (the container users 65534 and 70 must read them) inside a `0700` directory (other host users cannot).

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
# VRAMGATE_UID / VRAMGATE_GID:   id -u vramgate; id -g vramgate
# DOCKER_GID:                    stat -c %g /var/run/docker.sock
# VRAMGATE_CATALOG / LITELLM_CONFIG: the prod pair by default; on the dev GPU
#   ../../catalog/dev.yaml and ./litellm/dev.yaml
```

The catalog and its LiteLLM config must belong together: `litellm/dev.yaml` and `litellm/prod.yaml` are rendered from `catalog/dev.yaml` and `catalog/prod.yaml`, and CI fails if they drift.

**6. Models.** Pull the catalog's models into the store as the `vramgate` account, either with the host CLI (from the repository root, after `make build`):

```bash
sudo -u vramgate ./bin/vramgate models pull --catalog catalog/prod.yaml --store /srv/vramgate/models --all
```

or with the one-shot `pull` service, the only container with internet access:

```bash
docker compose --profile tools run --rm pull --all
docker compose --profile tools run --rm pull whisper-small    # single models
```

Both honour `HTTPS_PROXY` and `NO_PROXY` (set them in `.env` for the `pull` service).

**7. Start.**

```bash
docker compose up -d --wait
docker compose ps
```

The first start runs LiteLLM's database migrations, which takes up to a minute. Runtime containers start on the first request for a model (or when pinned), named `vramgate-compose-<model>` and labelled `vramgate.instance=compose` (`VRAMGATE_INSTANCE`).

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

## Rotating secrets

- **TLS certificate.** Replace `tls/cert.pem` and `tls/key.pem`, then `docker compose restart caddy` (Caddy's admin API is off, so it does not reload by itself).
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
- **Orchestrator API on the runtime network.** vramgate serves its OpenAI API without authentication on `vramgate-control` and `vramgate-runtime` (port 8090), so a compromised runtime container can send requests to any model and cause loads and evictions. Authentication between the internal hops comes with mTLS (milestone M5).
- **Admin listener.** Plain HTTP on the host's loopback. Anyone with a shell on the GPU host can reach it; the master key is what protects it.
- **Internal hops.** Caddy → LiteLLM → vramgate is plain HTTP on internal networks until mTLS (milestone M5).

## Testing the stack

`make compose-test` (repository root) brings up this stack with fake runtimes and no GPU, and checks keys, allow-lists, rate limits, the edge allowlist (also with raw dot-segment and odd-case paths), that client `X-Litellm-*` headers have no effect and no key reaches the access log, network isolation, the socket proxy (including its bind-mount filter) and that no prompt is stored. Each run uses its own project, networks, image tags and free ports, so it can run next to a deployed stack. CI runs it on every push. `make e2e-compose-gpu` runs this stack as shipped with the dev catalog and real models on the GPU: one request per modality through Caddy and LiteLLM with a virtual key, and an alias swap through the host CLI.
