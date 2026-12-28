# Renew the intermediate CA

**Trigger.** The intermediate lasts one year. From 30 days before it expires, health is `degraded` with `intermediate CA expires in N days (run vramgate ca renew-intermediate)`, `ca status` exits 1 and `doctor`'s `ca` check warns. Once it has expired, health is `failing`, no leaf can be issued, and every mTLS hop fails as the leaves run out. `VramgateIntermediateCAExpiring` fires from the same 30 days (`vramgate_cert_expiry_seconds{service="intermediate-ca"}` below its `vramgate_cert_warning_seconds`): fetching the root key from offline storage takes time, so act on it then.

**Custody.** Renewal needs the root key and its passphrase, which live off the machine (deploy README, [Setup step 6](../../deploy/compose/README.md#setup)). Only the `ca` tool, as the `vramgate-ca` account, mounts the root key directory and gets `ca_root_passphrase`. The orchestrator never does, and it is stopped while the root key is on the machine, so that nothing of it runs then ([design §6.2](../design/2026-12-17-vramgate-design.md#62-mtls-between-components)).

**Effect.** The root stays the same, so leaves already issued stay valid. The orchestrator loads the CA at its start, then issues every leaf from the new intermediate; the sidecars pick them up within 10 seconds. The edge answers `502` from the stop until then. Runtimes keep running and are adopted.

## Diagnose

```bash
# deploy/compose/
set -a && . ./.env && set +a
docker compose --profile tools run --rm ca status --pki-dir="$VRAMGATE_DATA/pki" --root-dir="$VRAMGATE_CA_ROOT"
# repository root
./bin/vramgate health
```

`ca status` lists the root and the intermediate with `NOT AFTER` and `DAYS LEFT`, where the root key is (`not on this box` is right), and whether the chain verifies.

## Fix

Back up `pki/` first, outside the data directory; it holds no root key:

```bash
sudo tar -C /srv/vramgate -czf /root/vramgate-pki-$(date +%F).tgz pki
```

Then stop the orchestrator, bring the root key directory and the root passphrase back, renew, take both away again, and start:

```bash
# deploy/compose/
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

The archive keeps the files' owner (`vramgate-ca`) when root extracts it. The new intermediate key is encrypted with `secrets/ca_passphrase`; to change that passphrase, write the new one there before the renewal ([rotate secrets](rotate-secrets.md#ca-passphrases)).

If the renewal stops with `intermediate.key.new exists: another renewal is running, or one was interrupted …`, make sure no other `ca` container runs (`docker ps --filter label=com.docker.compose.service=ca`), remove the two `.new` files it names, and run it again. The current intermediate is unchanged in that case. An interruption after the key was renamed is finished by the next renewal or the next orchestrator start.

## Verify

```bash
# deploy/compose/
docker compose --profile tools run --rm ca status --pki-dir="$VRAMGATE_DATA/pki" --root-dir="$VRAMGATE_CA_ROOT"
#   intermediate about 365 days left, root key: not on this box, chain: ok, exit 0
docker compose ps                    # every service healthy
# repository root
./bin/vramgate health                # status: ok; intermediate-ca a year out; new leaves for vramgate, caddy, litellm
```

Send one request through the edge with a key.

## Roll back

The old intermediate is still valid until its own expiry. To go back to it, stop the orchestrator, restore the backup and start:

```bash
# deploy/compose/
docker compose stop vramgate
sudo rm -rf /srv/vramgate/pki && sudo tar -C /srv/vramgate -xzf /root/vramgate-pki-YYYY-MM-DD.tgz
docker compose up -d --wait
```

The orchestrator issues new leaves from the restored intermediate at its start.

## A root key in the data directory

Health reports `a root CA key <path> is where the orchestrator can read it: move it off this machine (vramgate ca status)` while a root key is anywhere in the data directory (a file named `root.key`, or a key file labelled as a root key under any name; the model store is not searched), and `ca status` exits 1 while a `root.key` is in `pki/`. The orchestrator mounts the data directory whole, so it can read that key.

Treat the root key as exposed for as long as it was there with the orchestrator running. Move it into the root key directory's archive off the machine (as in the custody steps above) and delete the file. If the orchestrator, or anyone else who could read the data directory, may have been compromised meanwhile, create a new CA ([rotate secrets](rotate-secrets.md#ca-passphrases), `ca_root_passphrase`).
