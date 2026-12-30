# Back up and restore

**Trigger.** A new deployment, to set up the daily backup. Or a lost or damaged database, state file or host, to restore.

**What it means.** Most of the stack can be rebuilt from git and the model hub. What cannot be rebuilt:

| What | Where | Why it matters |
|---|---|---|
| LiteLLM's database | Postgres volume `pgdata` | the virtual keys and their limits and budgets, and the spend logs: the only record of who used which model, when and how much (no prompts) |
| The state file | `/srv/vramgate/state.json` | modes (pinned, disabled), swapped aliases, learned VRAM |
| Secrets and settings | `deploy/compose/secrets/`, `.env`, `tls/` | the master key, the database password, the CA passphrases, the edge certificate |
| The CA | `/srv/vramgate/pki/` (the intermediate); the root key off the machine | issuing leaves; without them, a new CA (and nothing outside the stack trusts it anyway) |

Not needed: the model store (pulled again, verified by hash), the certificates in `certs/` (issued again at start), Prometheus' data (metrics history, optional below), Tempo's traces (kept 24 hours by design) and Grafana's volume (its dashboards and data sources are provisioned from git; only the admin password lives there, and it is `secrets/grafana_admin_password`).

## Set up the daily backup

A dump of the database and a copy of the state file, kept for 30 days in a directory of the operator's, then copied off the host by whatever the site uses for backups.

vramgate ships no backup script. Write this one to `/usr/local/bin/vramgate-backup` and keep it with the host's configuration:

```bash
#!/bin/sh
# vramgate-backup DIR: run in deploy/compose/ as a user who may use Docker
# and read the state file (root, or the operator with sudo for the copy).
set -eu
dest=$1/$(date +%F)
install -d -m 0700 "$dest"
# A consistent dump while LiteLLM runs (pg_dump takes a snapshot).
docker compose exec -T postgres pg_dump -U litellm -d litellm --format=custom > "$dest/litellm.dump"
cp /srv/vramgate/state.json "$dest/"
git rev-parse HEAD > "$dest/commit"
find "$1" -mindepth 1 -maxdepth 1 -type d -mtime +30 -exec rm -rf {} +
```

```bash
# /etc/cron.d/vramgate-backup: daily at 03:15, as root
15 3 * * * root cd /path/to/vramgate/deploy/compose && /usr/local/bin/vramgate-backup /srv/backup/vramgate
```

The secrets, `.env`, `tls/` and `pki/` change rarely: back them up when they change ([rotate secrets](rotate-secrets.md)), encrypted, and not to the same place as the root key.

**Metrics history (optional).** Prometheus keeps 400 days in `VRAMGATE_PROMETHEUS_DATA`. Its admin API (snapshots) is off, so copy the directory while Prometheus is stopped, for a minute:

```bash
# deploy/compose/
docker compose stop prometheus && sudo tar -C /srv -czf /srv/backup/vramgate/prometheus-$(date +%F).tgz vramgate-prometheus; docker compose start prometheus
```

## Verify the backup

Restore the latest dump into a scratch Postgres now and then; a dump that has never been restored is a hope.

```bash
# as root; the scratch container (the stack's Postgres image) has no network and is removed afterwards
d=/srv/backup/vramgate/$(ls /srv/backup/vramgate | tail -n 1)
docker run -d --name vramgate-restore-check --network none -e POSTGRES_PASSWORD=check \
  postgres:17.12-alpine@sha256:84962f84a57fd2e6333de040999ad81cb6497e10bbf428579955fec06c5db325
until docker exec vramgate-restore-check pg_isready -U postgres -q; do sleep 1; done
docker exec -i vramgate-restore-check pg_restore -U postgres -d postgres --create --no-owner --no-privileges < "$d/litellm.dump"
docker exec vramgate-restore-check psql -U postgres -d litellm -Atc 'SELECT count(*) FROM "LiteLLM_SpendLogs"'
docker rm -f vramgate-restore-check
```

A row count close to the live database's means the dump is good.

## Restore

**The database.** Stop what writes to it, replace it, start again:

```bash
# deploy/compose/
docker compose stop caddy litellm
docker compose exec -T postgres psql -U litellm -d postgres -c 'DROP DATABASE litellm' -c 'CREATE DATABASE litellm OWNER litellm'
docker compose exec -T postgres pg_restore -U litellm -d litellm --no-owner --no-privileges < /srv/backup/vramgate/<date>/litellm.dump
docker compose up -d --wait
```

The keys work again at once; usage between the dump and the loss is gone.

**The state file.** Stop the orchestrator, put the file back with its owner, start it:

```bash
# deploy/compose/
docker compose stop vramgate
sudo install -o vramgate -g vramgate -m 0600 /srv/backup/vramgate/<date>/state.json /srv/vramgate/state.json
docker compose up -d --wait
```

**A new host.** [Deploy from scratch](deploy-from-scratch.md) with the backed-up `.env`, secrets, `tls/` and `pki/` (step 3 becomes "copy `pki/` back" instead of `ca init`), then restore the database and the state file as above, and pull the models.

## Roll back

A restore replaces the current database. Dump it first (`pg_dump … > before-restore.dump`) if any of it may still be needed.
