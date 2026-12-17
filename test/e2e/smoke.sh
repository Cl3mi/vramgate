#!/usr/bin/env bash
# Real-GPU smoke test for the dev profile: pulls the dev models, serves them,
# answers a chat completion with each (forcing an on-demand model switch) and
# checks that streaming responses arrive as server-sent events.
set -euo pipefail
cd "$(dirname "$0")/../.."

for c in curl jq docker; do command -v "$c" >/dev/null || { echo "missing: $c" >&2; exit 1; }; done

BIN=./bin/vramgate
CATALOG=catalog/dev.yaml
STORE=./.data/models
ADDR=127.0.0.1:18090

make build
"$BIN" models pull --catalog "$CATALOG" --store "$STORE" --all

"$BIN" serve --catalog "$CATALOG" --store "$STORE" --listen "$ADDR" &
PID=$!
trap 'kill "$PID" 2>/dev/null || true; wait "$PID" 2>/dev/null || true' EXIT

up=0
for _ in $(seq 1 50); do
  if curl -fsS "http://$ADDR/healthz" >/dev/null 2>&1; then up=1; break; fi
  sleep 0.2
done
[ "$up" = 1 ] || { echo "server did not come up on $ADDR" >&2; exit 1; }

chat() {
  curl -fsS --max-time 300 "http://$ADDR/v1/chat/completions" \
    -H 'Content-Type: application/json' \
    -d "{\"model\":\"$1\",\"messages\":[{\"role\":\"user\",\"content\":\"Reply with the single word: pong\"}],\"max_tokens\":8}"
}

for model in qwen2.5-0.5b-instruct qwen2.5-1.5b-instruct; do
  echo "--- chat: $model"
  chat "$model" | jq -e '.choices[0].message.content | length > 0'
done

echo "--- streaming"
curl -fsSN --max-time 120 "http://$ADDR/v1/chat/completions" \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen2.5-1.5b-instruct","stream":true,"messages":[{"role":"user","content":"Count to 3"}],"max_tokens":16}' \
  | grep -q '^data: \[DONE\]'

echo "--- unknown model is a 404"
code=$(curl -s -o /dev/null -w '%{http_code}' "http://$ADDR/v1/chat/completions" \
  -H 'Content-Type: application/json' -d '{"model":"nope","messages":[]}')
[ "$code" = 404 ]

echo "--- clean shutdown"
kill -TERM "$PID"; wait "$PID" || true
[ -z "$(docker ps -aq --filter label=vramgate.managed=true)" ] || { echo "leftover runtime containers" >&2; exit 1; }

echo "e2e smoke: OK"
