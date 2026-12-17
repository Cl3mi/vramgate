#!/usr/bin/env bash
# Real-GPU smoke test for the dev profile: pulls the dev models, serves them
# side by side within the VRAM budget, checks streaming, learned VRAM, an
# alias swap, adoption of running runtimes across a restart, and a full stop.
set -euo pipefail
cd "$(dirname "$0")/../.."

for c in curl jq docker; do command -v "$c" >/dev/null || { echo "missing: $c" >&2; exit 1; }; done

BIN=./bin/vramgate
CATALOG=catalog/dev.yaml
DATA=./.data
STORE=$DATA/models
STATE=$DATA/smoke-state.json
SOCK=$DATA/admin.sock
ADDR=127.0.0.1:18090
INSTANCE=smoke
SMALL=qwen2.5-0.5b-instruct
LARGE=qwen2.5-1.5b-instruct
PID=

make build
"$BIN" models pull --catalog "$CATALOG" --store "$STORE" --all
rm -f "$STATE"

admin() { "$BIN" models "$1" --admin-socket "$SOCK" "${@:2}"; }
containers() { docker ps -q --filter "label=vramgate.instance=$INSTANCE" --filter "label=vramgate.model=$1"; }

start_server() {
  "$BIN" serve --catalog "$CATALOG" --store "$STORE" --state "$STATE" --admin-socket "$SOCK" \
    --instance "$INSTANCE" --listen "$ADDR" &
  PID=$!
  for _ in $(seq 1 100); do
    if curl -fsS "http://$ADDR/healthz" >/dev/null 2>&1; then return 0; fi
    sleep 0.2
  done
  echo "server did not come up on $ADDR" >&2
  exit 1
}

stop_server() { kill -TERM "$PID"; wait "$PID" || true; PID=; }

cleanup() {
  if [ -n "$PID" ]; then
    admin deactivate --all >/dev/null 2>&1 || true
    sleep 2
    kill "$PID" 2>/dev/null || true
    wait "$PID" 2>/dev/null || true
  fi
}
trap cleanup EXIT

chat() {
  curl -fsS --max-time 300 "http://$ADDR/v1/chat/completions" \
    -H 'Content-Type: application/json' \
    -d "{\"model\":\"$1\",\"messages\":[{\"role\":\"user\",\"content\":\"Reply with the single word: pong\"}],\"max_tokens\":8}"
}

start_server

echo "--- both models resident at once"
for model in "$SMALL" "$LARGE"; do
  chat "$model" | jq -e '.choices[0].message.content | length > 0' >/dev/null
done
[ -n "$(containers "$SMALL")" ] && [ -n "$(containers "$LARGE")" ] || { echo "expected both runtimes running" >&2; exit 1; }

echo "--- alias and streaming"
curl -fsSN --max-time 120 "http://$ADDR/v1/chat/completions" \
  -H 'Content-Type: application/json' \
  -d '{"model":"chat","stream":true,"messages":[{"role":"user","content":"Count to 3"}],"max_tokens":16}' \
  | grep -q '^data: \[DONE\]'

echo "--- learned VRAM"
admin status
for model in "$SMALL" "$LARGE"; do
  learned=$(jq -r --arg k "$model@" '.learned_mib | to_entries[] | select(.key | startswith($k)) | .value' "$STATE")
  [ "${learned:-0}" -gt 0 ] || { echo "no learned VRAM for $model" >&2; exit 1; }
done

echo "--- swap chat: $LARGE -> $SMALL"
admin swap chat "$LARGE" "$SMALL"
chat chat | jq -e '.choices[0].message.content | length > 0' >/dev/null
for _ in $(seq 1 50); do [ -z "$(containers "$LARGE")" ] && break; sleep 0.2; done
[ -z "$(containers "$LARGE")" ] || { echo "$LARGE still running after the swap" >&2; exit 1; }

echo "--- restart adopts the running runtime"
before=$(containers "$SMALL")
stop_server
[ "$(containers "$SMALL")" = "$before" ] || { echo "runtime did not survive the restart" >&2; exit 1; }
start_server
chat chat | jq -e '.choices[0].message.content | length > 0' >/dev/null
[ "$(containers "$SMALL")" = "$before" ] || { echo "runtime was restarted instead of adopted" >&2; exit 1; }

echo "--- unknown model is a 404"
code=$(curl -s -o /dev/null -w '%{http_code}' "http://$ADDR/v1/chat/completions" \
  -H 'Content-Type: application/json' -d '{"model":"nope","messages":[]}')
[ "$code" = 404 ]

echo "--- full stop"
admin deactivate --all
for _ in $(seq 1 100); do
  [ -z "$(docker ps -aq --filter "label=vramgate.instance=$INSTANCE")" ] && break
  sleep 0.2
done
stop_server
[ -z "$(docker ps -aq --filter "label=vramgate.instance=$INSTANCE")" ] || { echo "leftover runtime containers" >&2; exit 1; }
rm -f "$STATE"

echo "e2e smoke: OK"
