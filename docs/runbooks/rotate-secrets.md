# Rotate secrets

**Trigger.** A secret may have leaked (a lost laptop, a former operator, a compromised component), or it is due. The [threat model's assets](../THREAT_MODEL.md#2-assets) say who can read each one. The secrets live in `deploy/compose/secrets/` (`0700`, the operator's), each file `0644` so that the container users can read it.

Keep the old value until the new one is verified: every rollback below puts it back from `~/vramgate-backup/` (`install -d -m 0700 ~/vramgate-backup` once). Write new values with a `077` umask, then `chmod 0644`, as `init-secrets.sh` does. Each section is a fix, a check and a rollback.

## Edge TLS certificate

```bash
# deploy/compose/
install -m 0644 /path/to/fullchain.pem tls/cert.pem
install -m 0644 /path/to/key.pem tls/key.pem
docker compose restart caddy           # Caddy's admin API is off: it does not reload by itself
```

**Verify:** `openssl s_client -connect gpu-host:443 -servername gpu-host </dev/null 2>/dev/null | openssl x509 -noout -subject -dates` shows the new certificate. **Roll back:** install the old pair and restart Caddy again.

## Internal leaf certificates

They rotate by themselves every 4.7 days. To replace them all at once, for example after a suspected key leak:

```bash
# deploy/compose/
docker compose restart vramgate        # issues every leaf at its start; sidecars load them within 10 s
```

**Verify:** `./bin/vramgate health` lists new `NOT AFTER` times, 7 days out. There is no revocation list: a leaked leaf stays valid until its own expiry (at most 7 days). If the intermediate key itself may have leaked, renew the intermediate as well (below). **Roll back:** none needed.

## LiteLLM master key

It must start with `sk-`. Virtual keys stay valid. What LiteLLM stores encrypted in the database is encrypted with the salt key (`secrets/litellm_salt_key`), not the master key, so the master key can change.

## LiteLLM salt key

Do not rotate it. `secrets/litellm_salt_key` encrypts what LiteLLM stores encrypted in Postgres, and a new one makes that unreadable (LiteLLM has no re-encryption). This stack keeps its models in the config file and has no admin UI, so little or nothing is stored that way, but keep the file in the backup with the other secrets. Should it leak, an attacker also needs the database to use it.

```bash
# deploy/compose/
cp -a secrets/litellm_master_key ~/vramgate-backup/litellm_master_key.old
(umask 077; printf 'sk-%s' "$(openssl rand -hex 32)" > secrets/litellm_master_key); chmod 0644 secrets/litellm_master_key
docker compose up -d --force-recreate litellm
```

**Verify** through the admin listener (an SSH tunnel from an admin machine, [API keys](api-keys.md)), with a key you know:

```bash
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:4001/v2/key/info -H "Authorization: Bearer $NEW_MASTER_KEY" \
  -H 'Content-Type: application/json' -d '{"keys": ["sk-…"]}'     # 200
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:4001/v2/key/info -H "Authorization: Bearer $OLD_MASTER_KEY" \
  -H 'Content-Type: application/json' -d '{"keys": ["sk-…"]}'     # 401
```

**Roll back:** copy the old file back and recreate LiteLLM the same way.

## Postgres password

The password file is read only when the volume is first initialised, so change the role first, then the file, then recreate both services. It goes into LiteLLM's database URL unescaped and may use only `A-Z a-z 0-9 . _ ~ -` (LiteLLM's shim refuses anything else).

```bash
# deploy/compose/
cp -a secrets/postgres_password ~/vramgate-backup/postgres_password.old
NEW=$(openssl rand -hex 32)
# On stdin, so the password is in no process's command line.
printf "ALTER ROLE litellm PASSWORD '%s';\n" "$NEW" | docker compose exec -T postgres psql -U litellm -d litellm
(umask 077; printf '%s' "$NEW" > secrets/postgres_password); chmod 0644 secrets/postgres_password
docker compose up -d --force-recreate postgres litellm
```

**Verify:** `docker compose ps` shows LiteLLM healthy, and a request through the edge with a key succeeds (LiteLLM checks keys in the database). **Roll back:** the same steps with the old value from the backup.

## Grafana admin password

Grafana uses `GF_SECURITY_ADMIN_PASSWORD__FILE` (the secret `grafana_admin_password`) only when it creates the admin user, on its first start with an empty `/var/lib/grafana` volume. Changing the file later changes nothing by itself.

1. Open Grafana through an SSH tunnel (`ssh -N -L 13000:127.0.0.1:13000 gpu-host`, then `http://127.0.0.1:13000`), log in as `admin`, and change the password in the user profile.
2. Write the same value to the secret, so that a re-created volume gets it: `(umask 077; printf '%s' "$NEW" > secrets/grafana_admin_password); chmod 0644 secrets/grafana_admin_password`.

**Verify:** log in again with the new password. **Roll back:** change it back in the profile and restore the file.

## CA passphrases

The keys are encrypted with their passphrase when they are written, so a new passphrase needs a new key.

**`ca_passphrase`** (the intermediate key; the orchestrator gets it). Renew the intermediate with the new passphrase in place:

```bash
# deploy/compose/
cp -a secrets/ca_passphrase ~/vramgate-backup/ca_passphrase.old
(umask 077; printf '%s' "$(openssl rand -hex 32)" > secrets/ca_passphrase); chmod 0644 secrets/ca_passphrase
```

Then follow [Renew the intermediate CA](renew-intermediate-ca.md) from its backup step on. It stops the orchestrator first, so the orchestrator never runs with a passphrase that does not open its key, and starts it with the new one at the end. Keep a copy of the new passphrase in a safe place: without it, the intermediate key cannot be decrypted.

**Verify:** `./bin/vramgate health` is `ok` after the start. **Roll back:** stop the orchestrator, restore the `pki/` backup and `ca_passphrase.old`, start it.

**`ca_root_passphrase`** (the root key, off the machine). A new root passphrase means a new CA: a new root, a new intermediate, new leaves for everyone. Do the same if the root key may have leaked.

```bash
# deploy/compose/
docker compose stop                                   # runtimes keep running and are adopted later
sudo mv /srv/vramgate/pki /srv/vramgate-pki.old       # outside the data directory
sudo install -d -o vramgate-ca -g vramgate -m 0750 /srv/vramgate/pki
mv secrets/ca_passphrase ~/vramgate-backup/ca_passphrase.old
./init-secrets.sh                                     # writes a new ca_passphrase and ca_root_passphrase
./check-ca-settings.sh
docker compose --profile tools run --rm ca
sudo tar -C /srv -czf /media/offline/vramgate-ca-root.tgz vramgate-ca-root && sudo find /srv/vramgate-ca-root -mindepth 1 -delete
mv secrets/ca_root_passphrase /media/other-offline/vramgate-ca-root-passphrase
docker compose up -d --wait
```

The root key directory must be empty for `ca init`; it is, once the old root key is off the machine. The orchestrator issues every leaf from the new CA at its start, before the sidecars start. Destroy the old root archive and its passphrase once the new CA works, and `/srv/vramgate-pki.old`.

**Verify:** `ca status` (see [renew](renew-intermediate-ca.md#verify)) shows a new root, `root key: not on this box` and `chain: ok`; `./bin/vramgate health` is `ok`; a request through the edge succeeds. **Roll back:** `docker compose stop`, put `/srv/vramgate-pki.old` back as `pki/` and `ca_passphrase.old` back as `secrets/ca_passphrase`, `docker compose up -d --wait`.
