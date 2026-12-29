# Connect a client application

**Trigger.** An application (an assistant platform, a search or document service, agents) should use this gateway as its OpenAI-compatible endpoint: one base URL, one key, the models behind it. Such applications usually expect a few things beyond plain chat: tool calls, an embedding model under a fixed name, context sizes per model, and a model list that does not change under them.

**What such a client expects, and where vramgate provides it.**

| The client expects | vramgate |
|---|---|
| `/v1/models`, `/v1/chat/completions` with streaming and tool calls, `/v1/embeddings` | The edge routes. Tool calls need the runtime's flags: `--jinja` for llama.cpp, `--enable-auto-tool-choice --tool-call-parser <parser>` for vLLM (both catalogs set them; the parser depends on the model, `hermes` for Qwen) |
| Model names of its own (a default chat model, an embedding model) | Aliases in your catalog, as many as the client needs, pointing at catalog models |
| An embedding model that never changes under its search index | `locked_aliases`: a locked alias refuses swaps, and a swap kept in the state file is ignored for it. Both catalogs lock `embed`; lock the client's embedding alias too. Prod embeds with bge-m3 (8 192 tokens, multilingual); dev with bge-small-en-v1.5 (512) |
| One API key, seen only by the client's server | A LiteLLM virtual key with a `key_alias` of its own ([API keys](api-keys.md)) |
| Context sizes, provider and region per model (`/model/info`) | `GET /v1/model/info` and `/model/info` at the edge, with `max_input_tokens` and `max_output_tokens` from the catalog. A client that finds none guesses, often more than the models take |
| A model list that does not lose models | `/v1/models` lists LiteLLM's configured models, loaded or not |
| Unknown request parameters ignored | `drop_params: true`: parameters a model's provider does not support are dropped |
| Access only from the client's server; HTTPS once traffic leaves the server segment | `VRAMGATE_ALLOWED_CLIENTS`, `VRAMGATE_HTTPS_PORT` on the internal address, the company certificate |

Not provided: upstreams outside the host behind LiteLLM (it has no way out of the stack, by design), LiteLLM's admin UI (off; the key API is on the admin listener), and transcription APIs other than OpenAI's `/v1/audio/transcriptions`.

## Prepare

**1. The names, and the embedding model, once.** Add the aliases the client expects to the catalog (a model id or alias name: lower-case letters, digits, `.`, `_`, `-`), lock its embedding alias, re-render the LiteLLM config and restart LiteLLM and the orchestrator ([add a model](add-a-model.md)):

```yaml
aliases:
  chat: qwen3-30b-a3b-instruct
  embed: bge-m3
  assistant-default: qwen3-30b-a3b-instruct
  assistant-embeddings: bge-m3
locked_aliases: [embed, assistant-embeddings]
```

Decide the embedding model before the client indexes its first document: another model later means re-processing every document. To change it, change the alias's target in the catalog and re-index in the client.

**2. Context sizes.** Every chat and embedding model the client uses needs `max_input_tokens` (and chat models `max_output_tokens`) in the catalog; together they must fit `--ctx-size` or `--max-model-len`, which the catalog checks. An alias gets the smallest sizes of its modality. Re-render the LiteLLM config after a change.

**3. Network.** Publish the API on the internal address only, and let only the client's server use it. In `.env`:

```bash
VRAMGATE_HTTPS_PORT=10.0.0.20:443            # the GPU server's internal address
VRAMGATE_ALLOWED_CLIENTS=10.0.0.10/32        # the client's server; space-separated CIDRs
```

`docker compose up -d --wait caddy caddy-sidecar`. Docker's published ports bypass `ufw` and `firewalld`, which is why the address matters; the allowlist answers other sources with `403` before anything reaches LiteLLM. Connections from the GPU server itself (for tests) arrive from the edge network's gateway, an address in `VRAMGATE_EDGE_SUBNET` (`10.231.88.0/24` by default), so add that subnet while testing on the host.

**4. Certificate.** Use the company certificate (`tls/cert.pem` with the full chain, with the Authority Key Identifier extension, which strict validators require); if an internal CA signed it, the client needs that CA. `gen-dev-cert.sh` is for development only.

**5. The key.** Through the admin listener (an SSH tunnel to `127.0.0.1:4001`):

```bash
curl -s http://127.0.0.1:4001/key/generate -H "Authorization: Bearer $MASTER_KEY" -H 'Content-Type: application/json' \
  -d '{"key_alias": "assistant", "models": ["assistant-default", "assistant-embeddings", "chat", "ocr", "rerank"]}' | jq -r .key
```

`models` is the key's allow-list: what the client sees in `/v1/models`. Hand the key over through a channel fit for a password.

## Verify

From the client's server:

```bash
K=sk-… GW=https://llm.example.com
curl -s $GW/v1/models -H "Authorization: Bearer $K" | jq -r '.data[].id'
curl -s $GW/v1/chat/completions -H "Authorization: Bearer $K" -H 'Content-Type: application/json' \
  -d '{"model":"assistant-default","max_tokens":200,"messages":[{"role":"user","content":"Say hello."}]}' | jq -r '.choices[0].message.content'
curl -s $GW/v1/embeddings -H "Authorization: Bearer $K" -H 'Content-Type: application/json' \
  -d '{"model":"assistant-embeddings","input":"Test"}' | jq '.data[0].embedding | length'
curl -s $GW/v1/model/info -H "Authorization: Bearer $K" | jq '.data[] | {model_name, max_input_tokens: .model_info.max_input_tokens}'
```

Expected: the client's names in the list, an answer, a vector length (1024 for bge-m3), and context sizes for each model. A tool call:

```bash
curl -s $GW/v1/chat/completions -H "Authorization: Bearer $K" -H 'Content-Type: application/json' -d '{"model":"assistant-default",
  "messages":[{"role":"user","content":"What is the weather in Vienna?"}], "tool_choice":"required",
  "tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]}' \
  | jq '.choices[0].message.tool_calls'
```

Point the client at the base URL `https://llm.example.com/v1` with the key and its default model name.

`make compose-test` checks tool calls (also streamed), `/v1/model/info` and `/model/info` (context sizes, the key's models only, no credentials) and the client allowlist; `make e2e-compose-gpu` sends a real tool call to llama.cpp, reads `/v1/model/info` and finds the locked `embed` refusing a swap.

## Roll back

Unset `VRAMGATE_ALLOWED_CLIENTS` (all sources again) and recreate Caddy. Delete the key (`key/delete`, [API keys](api-keys.md)) to cut the client off.
