# ADR 0008: Alertmanager delivers the alerts, through a webhook and a network of its own

- **Status:** Accepted
- **Date:** 2026-12-29

## Context

M6 shipped alert rules that fire in Prometheus and show in Grafana, but reach nobody: there was no Alertmanager, and operators were told to run `vramgate health` from cron. An alert that nobody sees is a log line.

Delivering a notification needs a way out of the host's internal networks: every long-running component of the Compose stack is on an internal network, and the egress-block test proves that none reaches the internet. Only the one-shot `pull` container has a path out (`egress`). The receiver is the operator's choice (a webhook, e-mail, a chat tool, a pager), so it is unknown to vramgate, and its address often carries a token.

## Decision

- **Alertmanager v0.35.1** (pinned by digest) runs in the stack. Prometheus sends it the firing alerts on a new internal network, `alerting`, that only the two share, and scrapes its metrics there.
- **One way out of its own.** Alertmanager is also on `alert-egress`, a network with internet access that no other service joins. It reaches no other component: not the control network, not the orchestrator.
- **A webhook by default.** The shipped `alertmanager.yml` posts every alert group as Alertmanager's webhook JSON to the URL in the secret `alertmanager_webhook_url`, read for every notification (`url_file`). `init-secrets.sh` creates it empty, because only the operator knows it. Other receivers need the operator's own configuration (`VRAMGATE_ALERTMANAGER_CONFIG`), with their secrets in files.
- **Alerting watches itself.** `VramgateWatchdog` always fires and goes to no receiver by default, ready for a dead man's switch. `VramgateAlertmanagerDown` (`up{job="alertmanager"} == 0` for 5 minutes) and `VramgateNotificationsFailing` (any increase of `alertmanager_notifications_failed_total` in 15 minutes) fire when delivery breaks, including while the URL is empty.
- **Hardened like the rest.** Its own account (`VRAMGATE_ALERTMANAGER_UID`, 64183), because the URL may carry a token and a host process of the same uid could read it through `/proc`. A read-only root, no capabilities, pids and memory limits. Its storage (silences, the notification log) is a tmpfs owned by that account, since the image's `/alertmanager` belongs to `nobody`. No cluster (gossip) listener, which by default listens on all addresses.

## Consequences

- Alerts reach a person once the operator writes one URL, without a restart. `make compose-test` sends a failed delivery (empty URL), then a test alert and Prometheus' own `VramgateNotificationsFailing`, through to a webhook receiver.
- A second long-running container can reach the internet. It holds the alerts (labels and annotations, no prompts or keys) and the URL. A compromised Alertmanager could send them anywhere (threat model, residual risk 12). Its API has no authentication and is reachable only from Prometheus' namespace.
- An empty URL makes every notification fail, loudly: Alertmanager's log, the failure counter, and an alert that shows in Prometheus and Grafana. A missing receiver cannot pass for a quiet system.
- A restart of Alertmanager forgets silences and resends firing alerts. A single-host gateway rarely silences, and a host directory for two small files would mean one more setup step and one more owner to get right.
- `vramgate health` from cron stays documented for what no rule covers (a root key left in the data directory, permissive mode).

## Alternatives considered

- **No Alertmanager, Grafana contact points instead.** Grafana would need a way out too, and Grafana is the component with the most phone-home features. Keeping it on an internal network is what lets the stack turn them all off without trusting the settings.
- **Alertmanager on the existing `egress` network.** That network is for `pull`, which runs once and mounts the model store. Sharing it would let the two reach each other, for no benefit.
- **Alertmanager on `control`, with a proxy for egress.** A filtering proxy limits where it can connect, but adds a component and a configuration that has to name the receiver anyway; the receiver's URL is already the operator's own setting.
- **A null receiver by default.** Quiet, and wrong: alerts would be dropped without a trace. The empty URL fails visibly instead.
- **A Compose profile that runs Alertmanager only when asked.** Prometheus would then send to a name that does not resolve, and the pipeline would be untested in the default stack.
