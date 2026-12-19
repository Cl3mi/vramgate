#!/usr/bin/env bash
# Real-GPU test of the compose stack (dev profile): deploy/compose/compose.yaml
# as shipped (GPU device, host PID namespace), the dev catalog and its rendered
# LiteLLM config, real runtime images. Checks that the orchestrator measures
# VRAM from inside its container, one request per modality through Caddy and
# LiteLLM with a virtual key, and an alias swap through the host CLI on the
# bind-mounted admin socket while LiteLLM's config and container stay the same.
# Everything it starts is removed on exit, also on failure.
#
# VRAMGATE_DATA (default: .data, as make e2e-gpu) holds the model store; the
# models are pulled with the host CLI if missing. The stack writes
# $VRAMGATE_DATA/state.json, so the test refuses to run if one exists.
set -euo pipefail
cd "$(dirname "$0")/../.."

for c in curl jq docker go openssl base64 magick; do command -v "$c" >/dev/null || { echo "missing: $c" >&2; exit 1; }; done
if command -v espeak-ng >/dev/null; then
  TTS=espeak-ng
elif command -v pico2wave >/dev/null; then
  TTS=pico2wave
else
  echo "missing: espeak-ng or pico2wave (generates the speech for the transcription check)" >&2
  exit 1
fi

BIN=./bin/vramgate
CATALOG=$PWD/catalog/dev.yaml
PROJECT=vramgate-e2e-$$
SMALL=qwen2.5-0.5b-instruct
LARGE=qwen2.5-1.5b-instruct
EMBED=bge-small-en-v1.5
RERANK=ms-marco-minilm-l6-v2
ASR=whisper-small
DOCKER_SOCKET=/var/run/docker.sock

VRAMGATE_DATA=$(realpath -m "${VRAMGATE_DATA:-.data}")
if [ -e "$VRAMGATE_DATA/state.json" ]; then
  echo "$VRAMGATE_DATA/state.json exists (a gateway's state); move it away or set VRAMGATE_DATA" >&2
  exit 1
fi
for net in vramgate-edge vramgate-control vramgate-runtime vramgate-docker-api vramgate-egress; do
  if docker network inspect "$net" >/dev/null 2>&1; then
    echo "network $net exists: a vramgate stack is deployed on this host; stop it first" >&2
    exit 1
  fi
done

TMP=$(mktemp -d)
export VRAMGATE_DATA VRAMGATE_RUN=$TMP/run
export VRAMGATE_HTTPS_PORT=${VRAMGATE_HTTPS_PORT:-18443}
export VRAMGATE_ADMIN_PORT=${VRAMGATE_ADMIN_PORT:-14001}
VRAMGATE_UID=$(id -u)
VRAMGATE_GID=$(id -g)
DOCKER_GID=$(stat -c %g "$DOCKER_SOCKET")
export VRAMGATE_UID VRAMGATE_GID DOCKER_GID DOCKER_SOCKET
export VRAMGATE_CATALOG=$CATALOG LITELLM_CONFIG=$PWD/deploy/compose/litellm/dev.yaml
export VRAMGATE_TLS_DIR=$TMP/tls VRAMGATE_SECRETS=$TMP/secrets
export VRAMGATE_IMAGE=vramgate:local VRAMGATE_INSTANCE=compose-gpu
EDGE=https://localhost:$VRAMGATE_HTTPS_PORT
ADMIN=http://127.0.0.1:$VRAMGATE_ADMIN_PORT
SOCK=$VRAMGATE_RUN/admin.sock

# --env-file /dev/null: an operator's deploy/compose/.env must not leak in.
compose() { docker compose --env-file /dev/null -p "$PROJECT" -f deploy/compose/compose.yaml "$@"; }
admin() { "$BIN" models "$1" --admin-socket "$SOCK" "${@:2}"; }
containers() { docker ps -q --filter "label=vramgate.instance=$VRAMGATE_INSTANCE" --filter "label=vramgate.model=$1"; }

cleanup() {
  local status=$?
  if [ "$status" -ne 0 ]; then
    echo "--- logs (failed with status $status)"
    compose logs --no-color --tail 60 2>&1 || true
  fi
  echo "--- teardown"
  if [ -S "$SOCK" ]; then
    admin deactivate --all --timeout 2m >/dev/null 2>&1 || true
  fi
  docker ps -aq --filter "label=vramgate.instance=$VRAMGATE_INSTANCE" | xargs -r docker rm -f >/dev/null || true
  compose down -v --remove-orphans >/dev/null 2>&1 || true
  rm -f "$VRAMGATE_DATA/state.json"
  rm -rf "$TMP"
  exit "$status"
}
trap cleanup EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
check() { echo "--- $*"; }

# edge PATH [curl args]: a POST through Caddy with the test key; prints the body.
edge() {
  local path=$1
  shift
  curl -fsS --cacert "$VRAMGATE_TLS_DIR/cert.pem" --max-time 600 -H "Authorization: Bearer $KEY" "$@" "$EDGE$path"
}
chat() {
  edge /v1/chat/completions -H 'Content-Type: application/json' \
    -d '{"model":"chat","messages":[{"role":"user","content":"Reply with the single word: pong"}],"max_tokens":8}'
}

check "images, models, secrets, certificate"
make build image >/dev/null
mkdir -p "$VRAMGATE_DATA/models" "$VRAMGATE_RUN"
"$BIN" models pull --catalog "$CATALOG" --store "$VRAMGATE_DATA/models" --all
# Pull the runtime images up front: a first request that has to wait for a
# multi-GB image pull can outlast its queue timeout.
sed -n 's/^ *image: *//p' "$CATALOG" | sort -u | xargs -n1 docker pull -q
"$BIN" litellm-config --catalog "$CATALOG" | cmp -s - "$LITELLM_CONFIG" ||
  fail "$LITELLM_CONFIG is not the rendering of $CATALOG"
deploy/compose/init-secrets.sh "$VRAMGATE_SECRETS" >/dev/null
deploy/compose/gen-dev-cert.sh "$VRAMGATE_TLS_DIR" >/dev/null
MASTER=$(cat "$VRAMGATE_SECRETS/litellm_master_key")

check "compose up (project $PROJECT, GPU, host PID namespace)"
compose up -d --wait --wait-timeout 300 --quiet-pull
compose exec -T vramgate nvidia-smi --query-gpu=name,memory.total --format=csv,noheader ||
  fail "nvidia-smi does not run in the vramgate container"

check "a virtual key for every alias"
KEY=$(curl -fsS --max-time 30 "$ADMIN/key/generate" -H "Authorization: Bearer $MASTER" -H 'Content-Type: application/json' \
  -d '{"models":["chat","embed","rerank","asr","ocr"]}' | jq -er .key)

check "chat ($LARGE) and streaming"
chat | jq -e '.choices[0].message.content | length > 0' >/dev/null || fail "chat answer"
edge /v1/chat/completions -N -H 'Content-Type: application/json' \
  -d '{"model":"chat","stream":true,"messages":[{"role":"user","content":"Count to 3"}],"max_tokens":16}' \
  | grep '^data: \[DONE\]' >/dev/null || fail "chat stream does not end with [DONE]"
[ -n "$(containers "$LARGE")" ] || fail "no runtime for $LARGE"
[ "$(docker inspect -f '{{.HostConfig.NetworkMode}}' "$(containers "$LARGE")")" = vramgate-runtime ] ||
  fail "the $LARGE runtime is not on the vramgate-runtime network"

check "learned VRAM: nvidia-smi in the container sees the runtime's processes"
admin status
learned=$(jq -r --arg k "$LARGE@" '.learned_mib | to_entries[] | select(.key | startswith($k)) | .value' "$VRAMGATE_DATA/state.json")
[ "${learned:-0}" -gt 0 ] || fail "no learned VRAM for $LARGE (pid: host or the CDI device not effective)"
echo "$LARGE uses $learned MiB"

check "swap chat: $LARGE -> $SMALL through the host CLI; LiteLLM unchanged"
config_before=$(sha256sum "$LITELLM_CONFIG")
litellm_before=$(docker inspect -f '{{.Id}} {{.State.StartedAt}}' "$(compose ps -q litellm)")
admin swap chat "$LARGE" "$SMALL"
chat | jq -e '.choices[0].message.content | length > 0' >/dev/null || fail "chat answer after the swap"
admin status | grep "^alias chat -> $SMALL\$" >/dev/null || fail "alias chat does not point at $SMALL"
for _ in $(seq 1 50); do [ -z "$(containers "$LARGE")" ] && break; sleep 0.2; done
[ -z "$(containers "$LARGE")" ] || fail "$LARGE still running after the swap"
[ -n "$(containers "$SMALL")" ] || fail "no runtime for $SMALL after the swap"
[ "$(sha256sum "$LITELLM_CONFIG")" = "$config_before" ] || fail "the LiteLLM config changed"
[ "$(docker inspect -f '{{.Id}} {{.State.StartedAt}}' "$(compose ps -q litellm)")" = "$litellm_before" ] ||
  fail "the LiteLLM container was recreated or restarted"

# Next to $SMALL (1024 MiB reserved) the checks below hold embed and rerank
# (1024 MiB each), then asr (1536 MiB), then ocr (4096 MiB): models are
# deactivated once checked, so the 5632 MiB budget of the 6 GB card is never
# short.
check "embeddings"
edge /v1/embeddings -H 'Content-Type: application/json' -d '{"model":"embed","input":"vramgate packs models into GPU memory"}' \
  | jq -e '.data[0].embedding | length == 384' >/dev/null || fail "embeddings"

check "rerank"
edge /v1/rerank -H 'Content-Type: application/json' \
  -d '{"model":"rerank","query":"What is the capital of France?","documents":["Berlin is the capital of Germany.","Paris is the capital of France.","Bananas are rich in potassium."]}' \
  | jq -e '.results[0].index == 1' >/dev/null || fail "rerank"
admin deactivate "$EMBED" "$RERANK"

check "transcription ($TTS)"
WAV=$TMP/speech.wav
if [ "$TTS" = espeak-ng ]; then
  espeak-ng -w "$WAV" "Hello world. The weather is nice today."
else
  pico2wave -w "$WAV" "Hello world. The weather is nice today."
fi
text=$(edge /v1/audio/transcriptions -F "file=@$WAV" -F model=asr -F response_format=json | jq -r .text)
echo "transcript: $text"
grep -qi weather <<<"$text" || fail "transcript lacks \"weather\""
admin deactivate "$ASR"

check "OCR"
PNG=$TMP/ocr.png
magick -size 640x160 xc:white -fill black -pointsize 48 -gravity center -annotate 0 'VRAMGATE OCR 4711' "$PNG"
jq -n --arg img "data:image/png;base64,$(base64 -w0 "$PNG")" '{model: "ocr", max_tokens: 32, messages: [{role: "user", content: [
  {type: "text", text: "Read the text in this image. Reply with the text only."},
  {type: "image_url", image_url: {url: $img}}]}]}' >"$TMP/ocr.json"
answer=$(edge /v1/chat/completions -H 'Content-Type: application/json' --data-binary "@$TMP/ocr.json" | jq -r '.choices[0].message.content')
echo "OCR answer: $answer"
grep -qi VRAMGATE <<<"$answer" && grep -q 4711 <<<"$answer" || fail "OCR answer lacks VRAMGATE or 4711"

check "full stop"
admin status
admin deactivate --all
for _ in $(seq 1 100); do
  [ -z "$(docker ps -aq --filter "label=vramgate.instance=$VRAMGATE_INSTANCE")" ] && break
  sleep 0.2
done
[ -z "$(docker ps -aq --filter "label=vramgate.instance=$VRAMGATE_INSTANCE")" ] || fail "leftover runtime containers"

echo "e2e compose-gpu: OK"
