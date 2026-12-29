# Restore after a host reboot

**Trigger.** The GPU host restarted, planned or not (also after a kernel or NVIDIA driver update).

**What happens by itself.**

- Docker starts the stack's services again (`restart: unless-stopped`); the one-shot `pull` and `ca` do not run.
- `/run` is a tmpfs, so the run directory exists again only through `/etc/tmpfiles.d/vramgate.conf` (deploy README, Setup step 1). Without it, the orchestrator's container cannot start: its bind-mount source is missing.
- Runtime containers have no restart policy, so they are stopped after the reboot. At its start the orchestrator removes them (`removing leftover runtime`, reason `not running`). Pinned models load again, one at a time; on-demand models load at their first request. Adoption, which keeps runtimes across an orchestrator restart, has nothing to adopt after a reboot.
- `state.json` restores the modes, the swapped aliases and the learned VRAM.
- The orchestrator issues every leaf at its start. If the host was down longer than the leaves' remaining life, the sidecars start with expired leaves and their `/healthz` fails until the new ones arrive (within 10 seconds of the orchestrator's start).
- Whatever order Docker starts them in, Caddy or LiteLLM left in a namespace its sidecar no longer owns is stopped by its entrypoint (`follow-sidecar.sh`) once three checks 10 s apart find nothing on the sidecar's port, and the restart policy starts it in the sidecar's namespace. `docker compose up -d --wait` repairs it at once.

## Diagnose

```bash
ls -ld /run/vramgate                       # drwxr-x--- vramgate vramgate
# deploy/compose/
docker compose ps                          # every service running and healthy
# repository root
./bin/vramgate health
./bin/vramgate models status               # pinned models loading or ready
sudo ./bin/vramgate doctor --catalog catalog/prod.yaml --store /srv/vramgate/models \
  --pki-dir /srv/vramgate/pki --mtls-certs-dir /srv/vramgate/certs
```

After a driver update, `doctor`'s `container-toolkit` check may find the CDI spec stale or missing; its fix is `sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml`.

## Fix

```bash
# only if /run/vramgate is missing
sudo systemd-tmpfiles --create /etc/tmpfiles.d/vramgate.conf
# deploy/compose/
docker compose up -d --wait
```

`up -d` creates what is missing and recreates a component left in an old network namespace. If the CDI spec had to be regenerated, recreate the orchestrator as well, so that its container gets the GPU from the new spec: `docker compose up -d --wait --force-recreate vramgate` (runtimes are created fresh at their next load anyway).

## Verify

```bash
# deploy/compose/
docker compose ps                          # every service healthy
# repository root
./bin/vramgate health                      # status: ok
./bin/vramgate models status               # pinned models ready; aliases as before the reboot
```

Send one request through the edge with a key; an on-demand model's first request pays its cold load.

## Roll back

Nothing to roll back. If the stack should not come back after a reboot, stop it with `docker compose stop` (`unless-stopped` keeps stopped services stopped), or fully with `./bin/vramgate models deactivate --all` and `docker compose down`.
