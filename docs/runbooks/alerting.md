# Alerting

**Trigger.** `VramgateNotificationsFailing`: Alertmanager failed to deliver a notification in the last 15 minutes. `VramgateAlertmanagerDown`: Prometheus could not scrape Alertmanager for 5 minutes. Or an alert shows on Prometheus' alerts page or in Grafana, but its notification never arrived. Or the heartbeat of `VramgateWatchdog` stopped arriving at your dead man's switch.

**How it normally works.** Prometheus evaluates [`rules.yml`](../../deploy/compose/prometheus/rules.yml) every 15 s and sends firing alerts to Alertmanager on the internal `alerting` network, which only the two share. Alertmanager ([`alertmanager.yml`](../../deploy/compose/alertmanager/alertmanager.yml)) groups them by alert, model and service, waits 30 s for more of a new group, and posts each group as JSON (Alertmanager's [webhook format](https://prometheus.io/docs/alerting/latest/configuration/#webhook_config)) to the URL in `secrets/alertmanager_webhook_url`. It resends every 4 hours while an alert fires, and once more when it resolves. Its only way out is the `alert-egress` network. `VramgateWatchdog` always fires and goes to no receiver unless you route it ([Watchdog](#watchdog)). Silences and the record of sent notifications live in a tmpfs, so a restart of Alertmanager forgets them: firing alerts are sent again, and silences must be set again.

## Diagnose

```bash
# deploy/compose/
docker compose ps alertmanager
docker compose logs --since 1h alertmanager | grep -i 'level=error'
docker compose exec alertmanager amtool --alertmanager.url=http://127.0.0.1:9093 alert query
docker compose exec alertmanager amtool --alertmanager.url=http://127.0.0.1:9093 silence query
```

- `Notify for alerts failed … webhook URL is empty`: no receiver is set ([Notifications failing](#notifications-failing)).
- `Notify for alerts failed … dial tcp …` or `… unexpected status code`: the receiver is unreachable from `alert-egress`, or refuses the request.
- `alert query` lists what Alertmanager has, `VramgateWatchdog` among it. Without the watchdog, Prometheus does not reach Alertmanager ([Alertmanager down](#alertmanager-down)).
- An alert that `alert query` lists but nobody received may be silenced (`silence query`).

## Fix

### Notifications failing

Write the receiver's URL into the secret, in place: the file is bind-mounted, and Alertmanager reads it again for every notification, so no restart is needed. An editor that replaces the file instead (a new inode) leaves the container with the old one; then run `docker compose restart alertmanager`.

```bash
# deploy/compose/
printf '%s' 'https://alerts.example.com/hooks/vramgate' > secrets/alertmanager_webhook_url
```

The receiver gets Alertmanager's JSON as it is: a workflow tool's webhook trigger, or an incident tool's "Prometheus Alertmanager" integration, takes it directly. For e-mail, Slack, Microsoft Teams, PagerDuty or Telegram, write your own Alertmanager configuration with that receiver, put any secret it needs in a file under `secrets/`, set `VRAMGATE_ALERTMANAGER_CONFIG` in `.env` and recreate the service. To check the file first:

```bash
# deploy/compose/
docker compose run --rm --no-deps --entrypoint amtool alertmanager check-config /etc/alertmanager/alertmanager.yml
docker compose up -d alertmanager
```

### Alertmanager down

```bash
# deploy/compose/
docker compose up -d --wait alertmanager
docker compose logs --since 10m alertmanager
```

A configuration error stops Alertmanager at its start, with the line in its log. Restore the shipped file (unset `VRAMGATE_ALERTMANAGER_CONFIG`) to get alerting back while you fix your own.

### Watchdog

`VramgateWatchdog` fires all the time, so that something outside the host notices when alerting stops: Prometheus or Alertmanager down, the host off, the network cut. Point it at a dead man's switch (a service that raises an alarm when a heartbeat stops, such as Healthchecks.io), in your own configuration (see above):

```yaml
route:
  # ...
  routes:
    - matchers: ['alertname="VramgateWatchdog"']
      receiver: heartbeat
      repeat_interval: 5m
receivers:
  - name: heartbeat
    webhook_configs:
      - url_file: /run/secrets/alertmanager_heartbeat_url
```

The secret file also needs an entry under `secrets:` in a Compose override file, listed in the service's `secrets`.

### Silence an alert

During maintenance, for example:

```bash
# deploy/compose/
docker compose exec alertmanager amtool --alertmanager.url=http://127.0.0.1:9093 \
  silence add alertname=VramgateModelFailed model=qwen2.5-vl-3b-instruct --duration=2h --comment='planned upgrade'
```

A restart of Alertmanager drops silences.

## Verify

Send a test alert and watch it arrive (after the 30 s group wait):

```bash
# deploy/compose/
docker compose exec alertmanager amtool --alertmanager.url=http://127.0.0.1:9093 \
  alert add VramgateTestAlert severity=warning --annotation=summary='test from the runbook'
```

Then `docker compose logs --since 2m alertmanager | grep -i error` is empty, and `VramgateNotificationsFailing` resolves within 15 minutes. `make compose-test` checks the whole path: a failed delivery with an empty URL, then a test alert and Prometheus' `VramgateNotificationsFailing` at a receiver, the watchdog not.

## Roll back

Empty the URL (`: > secrets/alertmanager_webhook_url`) to stop the notifications; the alerts stay on Prometheus' alerts page and in Grafana. Unset `VRAMGATE_ALERTMANAGER_CONFIG` to return to the shipped configuration.
