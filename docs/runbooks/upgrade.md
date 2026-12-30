# Upgrade

**Trigger.** A new vramgate version (a commit or a release), or a stack deployed at M4, M5 or M6 that should run the current one.

An upgrade recreates the services whose image or settings changed. The edge is unavailable while vramgate, the sidecars, LiteLLM and Caddy restart (LiteLLM can take up to two minutes). Runtimes keep running and are adopted, unless the new version builds a different container spec for them.

## Diagnose: what changes

```bash
# repository root
git fetch
git log --oneline HEAD..<new>                                   # <new>: a tag or a commit
git diff HEAD <new> -- deploy/compose/README.md deploy/compose/.env.example deploy/compose/compose.yaml
```

New settings in `.env.example`, new directories or secrets in the deploy README's Setup, and a section "Upgrading from …" are the steps this upgrade needs beyond the ones below.

## Fix

**1. Back up** what the upgrade could change: LiteLLM's database (a new LiteLLM image migrates it at start), the state file and the commit you run. This is the same dump as the [regular backup](backup.md), taken right before the change.

```bash
# deploy/compose/
install -d -m 0700 ~/vramgate-backup
docker compose exec -T postgres pg_dump -U litellm -d litellm > ~/vramgate-backup/litellm.sql
sudo cp -a /srv/vramgate/state.json ~/vramgate-backup/
git rev-parse HEAD > ~/vramgate-backup/commit
docker ps --filter label=vramgate.instance=compose --format '{{.ID}} {{.Names}}' > ~/vramgate-backup/runtimes
```

**2. Build or fetch the new version.** From source:

```bash
# repository root
git checkout <new>
make build image
```

From a release, verify the image and the archive first ([`SECURITY.md`](../../SECURITY.md#verifying-a-release)), set `VRAMGATE_IMAGE=ghcr.io/cl3mi/vramgate@sha256:<digest>` in `.env`, and check out the same tag for `deploy/compose/` and the catalogs.

**3. Re-render a custom LiteLLM config.** The shipped `litellm/dev.yaml` and `litellm/prod.yaml` are rendered for each version (`TestLiteLLMConfigShippedFilesAreCurrent`). A config of your own is not:

```bash
# repository root
./bin/vramgate litellm-config --catalog <your catalog> > <your LITELLM_CONFIG>
```

**4. New secrets and directories.** `init-secrets.sh` adds secrets a version needs and keeps every existing file:

```bash
# deploy/compose/
./init-secrets.sh
```

**5. Start the new version.**

```bash
# deploy/compose/
docker compose up -d --wait
```

### From M4

M5 added mTLS and the CA. Follow the deploy README's [Upgrading from M4](../../deploy/compose/README.md#upgrading-from-m4) in order. In short: `./bin/vramgate models deactivate --all` and `docker compose down` first (the orchestrator must not run while the root key is created, and `down` lets the next `up` create the edge network with its fixed subnet); then the `vramgate-ca` account and the directories `pki/`, `certs/`, `certs/caddy`, `certs/litellm` and the root key directory; `VRAMGATE_CA_ROOT`, `VRAMGATE_CA_UID` and `VRAMGATE_CA_GID` in `.env`; `./init-secrets.sh`; the CA, with the root key and its passphrase moved off the machine; a re-rendered custom `LITELLM_CONFIG` (its `api_base` must be `http://127.0.0.1:18090/v1`, the sidecar); `docker compose up -d --wait`.

### From M6

Adds Alertmanager (an account of its own, uid 64183 by default, and the networks `alerting` and `alert-egress`), Caddy and LiteLLM under `follow-sidecar.sh`, and optional prices on catalog entries. Follow the deploy README's [Upgrading from M6](../../deploy/compose/README.md#upgrading-from-m6); before `docker compose up -d --wait`:

```bash
# the new uid: reserve it (deploy README, Setup step 1), or check it is free
getent passwd 64183; getent group 64183
# deploy/compose/
./init-secrets.sh            # adds an empty alertmanager_webhook_url; checks the accounts
printf '%s' 'https://alerts.example.com/hooks/vramgate' > secrets/alertmanager_webhook_url
```

`up` creates Alertmanager and its networks and recreates Prometheus, Caddy and LiteLLM; runtimes keep running and are adopted. Then send a test alert ([alerting](alerting.md#verify)).

### From M5

M6 adds Prometheus and Grafana, and runs Caddy, LiteLLM and the socket proxy as accounts of their own (uids 64180-64182 by default; they own no files, so nothing changes hands). Follow the deploy README's [Upgrading from M5](../../deploy/compose/README.md#upgrading-from-m5); before `docker compose up -d --wait`:

```bash
# Prometheus' certificate directory (in the data directory) and its storage (outside it)
sudo install -d -o vramgate -g vramgate -m 0700 /srv/vramgate/certs/prometheus /srv/vramgate-prometheus
# the service uids: reserve them (deploy README, Setup step 1), or check they are free
getent passwd 64180 64181 64182; getent group 64180 64181 64182
# deploy/compose/
echo 'VRAMGATE_PROMETHEUS_DATA=/srv/vramgate-prometheus' >> .env   # and VRAMGATE_GRAFANA_PORT if 13000 is taken
./init-secrets.sh            # adds grafana_admin_password; checks the accounts and the storage (check-ca-settings.sh)
```

Compose refuses to start a service whose bind-mount source is missing, so the directories come first. Grafana's listener is `127.0.0.1:${VRAMGATE_GRAFANA_PORT:-13000}`. `up` creates the new `vramgate-grafana` network and recreates the edge network with its new driver option (no masquerading), with Caddy and its sidecar; checked with Compose 5.8.1 and a throwaway project. Runtimes keep running and are adopted.

### To tracing (M7)

Adds Tempo and its sidecar (an account of its own, uid 64184 by default, the network `tracing` and the certificate directory `certs/tempo`), and Prometheus keeps 400 days instead of 30. Follow the deploy README's [Upgrading to tracing](../../deploy/compose/README.md#upgrading-to-tracing-m7); before `docker compose up -d --wait`:

```bash
# the new uid: reserve it (deploy README, Setup step 1), or check it is free
getent passwd 64184; getent group 64184
sudo install -d -o vramgate -g vramgate -m 0700 /srv/vramgate/certs/tempo
# deploy/compose/
./check-ca-settings.sh
```

Verify with one request through the edge, then Grafana's *Explore* → *Tempo*: `{resource.service.name="vramgate"}` lists its trace within a few seconds.

## Verify

```bash
# deploy/compose/
docker compose ps                                       # every service healthy
docker ps --filter label=vramgate.instance=compose --format '{{.ID}} {{.Names}}'   # compare with ~/vramgate-backup/runtimes
docker compose logs --no-log-prefix vramgate | jq -cR 'fromjson? | select(.msg == "adopting runtime" or .msg == "removing leftover runtime")'
docker compose exec vramgate /vramgate version          # the orchestrator's version
# repository root
./bin/vramgate version                                  # the host CLI's
./bin/vramgate health                                   # status: ok
./bin/vramgate models status                            # modes and aliases as before
```

A runtime the new version could not adopt is logged as `removing leftover runtime` with its reason (`spec changed`, for example). Pinned models load again at once, on-demand ones at their next request. Send one request through the edge with a key ([API keys](api-keys.md)).

## Roll back

```bash
# repository root
git checkout "$(cat ~/vramgate-backup/commit)"
make build image                  # or set VRAMGATE_IMAGE back to the previous digest
# deploy/compose/
docker compose up -d --wait
```

If the older orchestrator refuses the state file (`unsupported version`), stop it, put `~/vramgate-backup/state.json` back with its owner (`sudo cp -a`), and start it again.

If the new version changed LiteLLM's image, its migrations may have changed the database. Restore the dump into an empty database before you start the old LiteLLM (standard PostgreSQL commands, not exercised by the tests):

```bash
# deploy/compose/
docker compose stop caddy litellm
docker compose exec -T postgres psql -U litellm -d postgres -c 'DROP DATABASE litellm' -c 'CREATE DATABASE litellm OWNER litellm'
docker compose exec -T postgres psql -U litellm -d litellm < ~/vramgate-backup/litellm.sql
docker compose up -d --wait
```
