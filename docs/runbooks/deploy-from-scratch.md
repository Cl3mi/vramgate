# Deploy from scratch

**Trigger.** A new GPU host. The deploy README's [Setup](../../deploy/compose/README.md#setup) explains each step; this is the sequence to run, with a check after each part.

**Needs.** Docker Engine 28 or later with Compose v2.24 or later, the NVIDIA Container Toolkit with CDI (`docker info` lists `nvidia.com/gpu=all`), `openssl`, `jq`, Go 1.27, an offline place for the root CA key and another for its passphrase.

## Diagnose: is the host ready?

```bash
# repository root
make build
sudo ./bin/vramgate doctor --catalog catalog/prod.yaml --store /srv/vramgate/models
```

Before the setup, `clock` (without `--online`), `ca`, `certificates` and `gateway` print `skip`, `disk` measures the nearest existing parent of the store (it warns under 20 GiB free), and `images` warns that the runtime images are not local yet. `nvidia-driver`, `cuda`, `container-toolkit` and `docker` must be `ok`; each `fail` prints its fix. Add `--online` to compare the clock with `https://huggingface.co`.

## Fix: set up the stack

**1. Accounts and directories.** Two system accounts without a login; the uids of Caddy, LiteLLM, the socket proxy, Alertmanager and Tempo (64180-64184 by default) reserved with accounts of their own, or left free (`getent passwd 64180 64181 64182 64183 64184` prints nothing); the operator joins the `vramgate` group (log in again afterwards). Prometheus' storage lies outside the data directory.

```bash
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin vramgate
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin vramgate-ca
for a in caddy:64180 litellm:64181 docker-proxy:64182 alertmanager:64183 tempo:64184; do
  sudo groupadd --system --gid "${a#*:}" "vramgate-${a%%:*}"
  sudo useradd --system --uid "${a#*:}" --gid "${a#*:}" --no-create-home --shell /usr/sbin/nologin "vramgate-${a%%:*}"
done
sudo usermod -aG vramgate "$USER"
sudo install -d -o vramgate -g vramgate -m 0755 /srv/vramgate /srv/vramgate/models
sudo install -d -o vramgate-ca -g vramgate -m 0750 /srv/vramgate/pki
sudo install -d -o vramgate-ca -g vramgate-ca -m 0700 /srv/vramgate-ca-root
sudo install -d -o vramgate -g vramgate -m 0700 /srv/vramgate/certs /srv/vramgate/certs/caddy /srv/vramgate/certs/litellm \
  /srv/vramgate/certs/prometheus /srv/vramgate/certs/tempo /srv/vramgate-prometheus
sudo install -d -o vramgate -g vramgate -m 0750 /run/vramgate
echo "d /run/vramgate 0750 vramgate vramgate -" | sudo tee /etc/tmpfiles.d/vramgate.conf
```

**2. Image, settings, secrets, TLS.**

```bash
# repository root
make image
# deploy/compose/
cp .env.example .env
# Set VRAMGATE_DATA, VRAMGATE_CA_ROOT, VRAMGATE_PROMETHEUS_DATA (/srv/vramgate-prometheus),
# VRAMGATE_UID/GID (id -u vramgate; id -g vramgate), VRAMGATE_CA_UID/GID (id -u vramgate-ca; id -g vramgate-ca),
# DOCKER_GID (stat -c %g /var/run/docker.sock), VRAMGATE_CATALOG and LITELLM_CONFIG (the prod pair by default);
# VRAMGATE_CADDY_UID/GID, VRAMGATE_LITELLM_UID/GID, VRAMGATE_DOCKER_PROXY_UID/GID, VRAMGATE_ALERTMANAGER_UID/GID,
# VRAMGATE_TEMPO_UID/GID only if 64180-64184 are taken.
./init-secrets.sh
install -d -m 0700 tls
install -m 0644 /path/to/fullchain.pem tls/cert.pem
install -m 0644 /path/to/key.pem tls/key.pem        # or ./gen-dev-cert.sh for a test host
```

`init-secrets.sh` writes the LiteLLM master key, the Postgres password, both CA passphrases and `grafana_admin_password`. It runs `check-ca-settings.sh` once `.env` sets `VRAMGATE_CA_ROOT`, and refuses to write anything if the root key directory or Prometheus' storage lies in the data directory, the `ca` account shares the orchestrator's uid or gid, or an account of Caddy, LiteLLM or the socket proxy is another's or a login of this host.

If `10.231.88.0/24` is taken on this host, set `VRAMGATE_EDGE_SUBNET` and `VRAMGATE_EDGE_IP` together.

**3. CA, then the root key off the machine.**

```bash
# deploy/compose/
./check-ca-settings.sh
docker compose --profile tools run --rm ca
sudo tar -C /srv -czf /media/offline/vramgate-ca-root.tgz vramgate-ca-root && sudo find /srv/vramgate-ca-root -mindepth 1 -delete
mv secrets/ca_root_passphrase /media/other-offline/vramgate-ca-root-passphrase
```

Keep a copy of `secrets/ca_passphrase` in a safe place too: without it the intermediate key cannot be decrypted.

**4. Models and runtime images.** `pull` is the only container with internet access and mounts only the model store.

```bash
# deploy/compose/
docker compose --profile tools run --rm pull --all
# repository root: the runtime images, so that no first request waits for a multi-GB pull
sudo ./bin/vramgate doctor --catalog catalog/prod.yaml --store /srv/vramgate/models   # the images check prints the docker pull commands
```

**5. Start.**

```bash
# deploy/compose/
docker compose up -d --wait
```

The first start runs LiteLLM's database migrations (up to a minute). Pin the models that must always be loaded:

```bash
# repository root
./bin/vramgate models activate <id>…
```

**6. Alerts and health.** Write the URL that receives the alerts (Alertmanager's webhook JSON) into the secret, in place, and send a test alert ([alerting](alerting.md)):

```bash
# deploy/compose/
printf '%s' 'https://alerts.example.com/hooks/vramgate' > secrets/alertmanager_webhook_url
docker compose exec alertmanager amtool --alertmanager.url=http://127.0.0.1:9093 alert add VramgateTestAlert severity=warning
```

Health also reports what no alert covers (a root key left in the data directory, permissive mode), so mail a non-zero `vramgate health` as well:

```bash
# /etc/cron.d/vramgate
0 7 * * * vramgate /path/to/bin/vramgate health --admin-socket /run/vramgate/admin.sock >/dev/null || echo "vramgate health: exit $?"
```

## Verify

```bash
# deploy/compose/
docker compose ps                                   # every service running and healthy
docker compose --profile tools run --rm ca status --pki-dir=/srv/vramgate/pki --root-dir=/srv/vramgate-ca-root
#   chain: ok, root key: not on this box, exit 0
# repository root
./bin/vramgate health                               # status: ok, exit 0
./bin/vramgate models status                        # pinned models ready; aliases as in the catalog
# from an admin machine: ssh -N -L 13000:127.0.0.1:13000 gpu-host, then http://localhost:13000
#   (user admin, secrets/grafana_admin_password): the vramgate dashboard, no firing alerts
sudo ./bin/vramgate doctor --catalog catalog/prod.yaml --store /srv/vramgate/models \
  --pki-dir /srv/vramgate/pki --mtls-certs-dir /srv/vramgate/certs   # exit 0
```

Then create a key ([API keys](api-keys.md)) and send one request through the edge:

```bash
curl -s https://gpu-host/v1/chat/completions -H "Authorization: Bearer sk-…" \
  -H 'Content-Type: application/json' -d '{"model":"chat","messages":[{"role":"user","content":"Hello"}]}'
```

## Roll back

Nothing serves yet, so roll back by removing the stack:

```bash
# repository root
./bin/vramgate models deactivate --all
# deploy/compose/
docker compose down          # add -v to delete the Postgres volume (keys and usage) as well
```

The data directory, the root key archive and `secrets/` stay; remove them by hand if the host is given up. Never leave a root key in `/srv/vramgate`: health reports one there as `degraded`.
