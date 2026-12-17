#!/usr/bin/env bash
# Real-GPU smoke test for the dev profile: pulls the dev models, serves them,
# answers a chat completion with each (forcing an on-demand model switch) and
# checks that streaming responses arrive as server-sent events.
set -euo pipefail
cd "$(dirname "$0")/../.."

BIN=./bin/vramgate
CATALOG=catalog/dev.yaml
STORE=./.data/models
ADDR=127.0.0.1:18090

make build
"$BIN" models pull --catalog "$CATALOG" --store "$STORE" --all

"$BIN" serve --catalog "$CATALOG" --store "$STORE" --listen "$ADDR" &
PID=$!
trap 'kill "$PID" 2>/dev/null; wait "$PID" 2>/dev/null || true' EXIT

for _ in $(seq 1 50); do
  curl -fsS "http://$ADDR/healthz" >/dev/null 2>&1 && break
  sleep 0.2
done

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

echo "e2e smoke: OK"
