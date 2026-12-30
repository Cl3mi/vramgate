# Runbooks

Procedures for operating the Docker Compose deployment ([`deploy/compose`](../../deploy/compose/README.md)). Each one starts with what triggers it (an alert, a health reason, a request), then how to diagnose, fix, verify and roll back. The deploy README explains the stack; the [threat model](../THREAT_MODEL.md) explains why the controls these procedures touch exist.

| Runbook | Trigger |
|---|---|
| [Deploy from scratch](deploy-from-scratch.md) | a new GPU host |
| [Upgrade](upgrade.md) | a new vramgate version, or a stack from M4, M5, M6 or before tracing (M7) |
| [Add a model](add-a-model.md) | a model the catalog does not have yet |
| [Swap a model](swap-a-model.md) | an alias should serve another model |
| [Model failed, breaker open](model-failed.md) | `VramgateModelFailed`; `503 model_unavailable`; `failed` in `models status` |
| [Certificate expiry, mTLS broken](mtls-broken.md) | `VramgateCertificateExpiring`, `VramgateDown`, `VramgateNotReady`; health reasons about certificates or permissive mode; edge `502` |
| [Renew the intermediate CA](renew-intermediate-ca.md) | `VramgateIntermediateCAExpiring`; `intermediate CA expires in N days`; `ca status` exits 1 |
| [Rotate secrets](rotate-secrets.md) | a leaked or due secret: master key, Postgres password, Grafana admin, CA passphrases, TLS certificate |
| [VRAM pressure](vram-pressure.md) | `VramgateVRAMPressure`; `503` "does not fit in the VRAM budget" |
| [Runtime restart loop](runtime-restart-loop.md) | `VramgateRuntimeRestartLoop`; `runtime exited` in `models status` |
| [Remove old weights](add-a-model.md#roll-back) | a disk filling with revisions the catalog no longer pins (`vramgate models gc`) |
| [Restore after a host reboot](host-reboot.md) | the host restarted |
| [Create and revoke API keys](api-keys.md) | a new team or app; a leaked or unused key |
| [Cut a release](release.md) | a version to publish (binaries, image, signatures, provenance) |
| [Connect a client application](connect-a-client.md) | an application should use this gateway as its OpenAI-compatible endpoint |
| [Back up and restore](backup.md) | a new deployment (set up the daily backup); a lost or damaged database or state file |
| [Slow or failed request](slow-request.md) | a user reports a slow or failed request; `vramgate_queue_wait_seconds` or time to first token high |
| [Alerting](alerting.md) | `VramgateNotificationsFailing`, `VramgateAlertmanagerDown`; a missed notification; a receiver to set up; a silence |

## Conventions

- Paths are the deploy README's: the data directory `/srv/vramgate`, the root key directory `/srv/vramgate-ca-root`, the run directory `/run/vramgate`. Use the values of your `.env`.
- Each code block says where it runs. `docker compose` runs in `deploy/compose/`. The host CLI runs from the repository root as `./bin/vramgate` (`make build`), as an operator in the `vramgate` group.
- The host CLI's `--admin-socket` defaults to `/run/vramgate/admin.sock`, the stack's socket. Flags go before positional arguments: `./bin/vramgate models swap --timeout 30m chat a b`, never `models swap chat a b --timeout 30m` (refused: "looks like a flag").
- The orchestrator logs JSON lines. To see one model's events:

  ```bash
  # deploy/compose/
  docker compose logs --no-log-prefix --since 1h vramgate | jq -cR 'fromjson? | select(.model == "<id>")'
  ```

- `vramgate doctor` checks the host. Run as root, it can read everything it checks; as an operator, the `certificates` check reports `warn` because `certs/` belongs to the `vramgate` account:

  ```bash
  # repository root
  sudo ./bin/vramgate doctor --catalog catalog/prod.yaml --store /srv/vramgate/models \
    --pki-dir /srv/vramgate/pki --mtls-certs-dir /srv/vramgate/certs
  ```

## Alerts and health reasons

The alert rules are in [`deploy/compose/prometheus/rules.yml`](../../deploy/compose/prometheus/rules.yml); each one's `runbook_url` annotation links the runbook below. They fire in Prometheus, show in Grafana, and Alertmanager posts them to the URL in `secrets/alertmanager_webhook_url` ([alerting](alerting.md)); while that file is empty, nothing is sent and `VramgateNotificationsFailing` fires at the first alert.

| Alert | Fires when | Runbook |
|---|---|---|
| `VramgateCertificateExpiring` | a leaf has less left than where health turns `degraded` (`vramgate_cert_expiry_seconds < vramgate_cert_warning_seconds`: 48 h, or a quarter of a leaf lifetime of 6 days or less), for 1 min | [mtls-broken](mtls-broken.md) |
| `VramgateIntermediateCAExpiring` | the intermediate CA has less than 30 days left | [renew-intermediate-ca](renew-intermediate-ca.md) |
| `VramgateModelFailed` | a model is `failed` (`vramgate_model_state{state="failed"}`) | [model-failed](model-failed.md) |
| `VramgateVRAMPressure` | reserved VRAM above 95 % of the budget while requests wait (`vramgate_queue_depth` above 0 in the last 2 min), for 10 min | [vram-pressure](vram-pressure.md) |
| `VramgateRuntimeRestartLoop` | a model's runtime lost twice or more in an hour (`vramgate_runtime_restarts_total`) | [runtime-restart-loop](runtime-restart-loop.md) |
| `VramgateDown` | Prometheus cannot scrape the orchestrator, for 2 min | [mtls-broken](mtls-broken.md#orchestrator-down-or-not-ready) |
| `VramgateNotReady` | health `failing`, for 2 min | [mtls-broken](mtls-broken.md#orchestrator-down-or-not-ready) |
| `VramgateWatchdog` | always (a heartbeat for a dead man's switch; routed to no receiver by default) | [alerting](alerting.md#watchdog) |
| `VramgateAlertmanagerDown` | Prometheus cannot scrape Alertmanager, for 5 min | [alerting](alerting.md#alertmanager-down) |
| `VramgateNotificationsFailing` | Alertmanager failed to deliver a notification in the last 15 min | [alerting](alerting.md#notifications-failing) |

`vramgate health` (and `/readyz`, and `vramgate_health_status`) reports these reasons. `degraded` exits 1, `failing` exits 2 and makes `/readyz` answer `503`.

| Reason | Status | Runbook |
|---|---|---|
| `certificate <service> expires in …` | degraded | [mtls-broken](mtls-broken.md) |
| `certificate <service>: renewal failed (valid until …, retrying): …` | degraded | [mtls-broken](mtls-broken.md) |
| `certificate <service> expired at …` | failing | [mtls-broken](mtls-broken.md) |
| `certificate <service>: issue failed: …` or `not issued yet` | failing | [mtls-broken](mtls-broken.md) |
| `mTLS is permissive: …` | degraded | [mtls-broken](mtls-broken.md#permissive-mode-the-escape-hatch) |
| `intermediate CA expires in N days (run vramgate ca renew-intermediate)` | degraded | [renew-intermediate-ca](renew-intermediate-ca.md) |
| `intermediate CA expired at …` | failing | [renew-intermediate-ca](renew-intermediate-ca.md) |
| `a root CA key … is where the orchestrator can read it …` | degraded | [renew-intermediate-ca](renew-intermediate-ca.md#a-root-key-in-the-data-directory) |

Health covers the certificates and the mTLS mode only. A failed model does not change it; `models status` and the model-failed alert show that.
