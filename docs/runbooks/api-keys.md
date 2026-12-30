# Create and revoke API keys

**Trigger.** A new team or app needs access; a key leaked, its owner left, or its limits or models change.

Keys are LiteLLM virtual keys. They are managed with LiteLLM's key API on the admin listener, which Caddy publishes on the host's loopback only (`127.0.0.1:4001`); the edge returns `404` for the key API. The master key authorizes every call. Keys go in request bodies, never in URLs: the access log drops query strings, but shell history and proxies keep them.

## Diagnose: open the admin listener

From an admin machine:

```bash
ssh -N -L 4001:127.0.0.1:4001 gpu-host &
MASTER_KEY=$(ssh gpu-host cat /path/to/vramgate/deploy/compose/secrets/litellm_master_key)
```

Look at a key (its models, limits, spend):

```bash
curl -s http://127.0.0.1:4001/v2/key/info -H "Authorization: Bearer $MASTER_KEY" \
  -H 'Content-Type: application/json' -d '{"keys": ["sk-…"]}'
```

## Fix

**Create** a key per team or app. `models` is its allow-list: aliases and catalog ids, as in the catalog. Limits are optional.

```bash
curl -s http://127.0.0.1:4001/key/generate \
  -H "Authorization: Bearer $MASTER_KEY" -H 'Content-Type: application/json' \
  -d '{
        "key_alias": "search-team",
        "models": ["chat", "embed", "rerank"],
        "rpm_limit": 60,
        "tpm_limit": 100000
      }' | jq -r .key
```

Hand the key over through a channel fit for a password. Record its `key_alias`: the lookup above takes the key itself.

- `rpm_limit` and `tpm_limit` count requests and tokens per minute. LiteLLM reserves an estimate of each request against the window before forwarding it (without `max_tokens`, up to 1024 output tokens, at least a quarter of `tpm_limit`), so keep `tpm_limit` well above the largest request.
- The counters live in LiteLLM's memory and restart from zero when LiteLLM restarts.
- `max_budget` is in the unit of the catalog's prices (`price` on each catalog entry, [reference](../reference.md#the-catalog)); unpriced models cost 0. A key whose spend reached its budget gets `422` ("Budget has been exceeded") until `budget_duration` resets the spend or `key/update` raises the budget. LiteLLM writes spend to Postgres every 10 s, so `v2/key/info` lags by that much.

**Change** models or limits, for example after [adding a model](add-a-model.md):

```bash
curl -s http://127.0.0.1:4001/key/update -H "Authorization: Bearer $MASTER_KEY" \
  -H 'Content-Type: application/json' -d '{"key": "sk-…", "models": ["chat", "new-model-id"], "rpm_limit": 10}'
```

**Revoke** a key:

```bash
curl -s http://127.0.0.1:4001/key/delete -H "Authorization: Bearer $MASTER_KEY" \
  -H 'Content-Type: application/json' -d '{"keys": ["sk-…"]}'
```

To replace a key without an outage, create the new one, switch the client over, then delete the old one. If the master key itself may have leaked, [rotate it](rotate-secrets.md#litellm-master-key); the virtual keys stay valid.

`make compose-test` exercises `key/generate`, `v2/key/info`, `key/update` (raising a spent key's budget) and `key/delete` (the key gets `401` at once). Check their effect as below.

## Verify

Through the edge, with the key:

```bash
curl -s -o /dev/null -w '%{http_code}\n' https://gpu-host/v1/chat/completions -H "Authorization: Bearer sk-…" \
  -H 'Content-Type: application/json' -d '{"model":"chat","messages":[{"role":"user","content":"Hello"}]}'
curl -s https://gpu-host/v1/models -H "Authorization: Bearer sk-…" | jq -r '.data[].id'
```

| Expect | After |
|---|---|
| `200`, and `/v1/models` lists exactly the key's models | create, update |
| `403` (`key_model_access_denied`) for a model outside the list | create, update |
| `401` | delete |
| `429` once the RPM or TPM limit is reached | limits |

If a deleted key still answers `200`, restart LiteLLM (`docker compose restart litellm` in `deploy/compose/`), which drops its in-memory state (and the rate-limit counters), and check again.

## Roll back

A deleted key cannot be restored: create a new one. A changed allow-list or limit is changed back with another `key/update`.
