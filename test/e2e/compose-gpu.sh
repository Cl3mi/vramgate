#!/usr/bin/env bash
# Real-GPU test of the compose stack (dev profile): deploy/compose/compose.yaml
# as shipped (GPU device, host PID namespace, mTLS behind the edge), the dev
# catalog and its rendered LiteLLM config, real runtime images. Checks that the
# orchestrator measures VRAM from inside its container, one request per
# modality through Caddy and LiteLLM with a virtual key, and an alias swap
# through the host CLI on the bind-mounted admin socket while LiteLLM's config
# and container stay the same. Prometheus must have scraped the GPU's
# figures and the loaded model's learned VRAM, and Grafana must answer on
# its loopback listener with a working datasource.
# Everything it starts is removed on exit, also on failure.
#
# VRAMGATE_DATA (default: .data, as make e2e-gpu) holds the model store; the
# models are pulled with the host CLI if missing. The stack writes
# $VRAMGATE_DATA/state.json and the run's CA and leaves ($VRAMGATE_DATA/pki,
# $VRAMGATE_DATA/certs), so the test refuses to run if one exists; the root
# key goes to a temporary directory (VRAMGATE_CA_ROOT). It uses the shipped
# network names and edge subnet (VRAMGATE_EDGE_SUBNET and VRAMGATE_EDGE_IP in
# the environment move the latter), so it also refuses to run next to a deployed stack; its image tag and
# published ports (free ports on 127.0.0.1) are its own.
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
# Caddy's pinned image (busybox), for the chown of the ca tool's directories
# (test/compose/ca-account.sh) and the Prometheus queries.
PROBE_IMAGE=caddy:2.11.9-alpine@sha256:003a97808e781aa9f7e75cc2f43d34d461099031faf5e20faefb9f61126836f0
CATALOG=$PWD/catalog/dev.yaml
RUN_ID=$(openssl rand -hex 4)
PROJECT=vramgate-e2e-$RUN_ID
SMALL=qwen2.5-0.5b-instruct
LARGE=qwen2.5-1.5b-instruct
EMBED=bge-small-en-v1.5
RERANK=ms-marco-minilm-l6-v2
ASR=whisper-small
VL=qwen2.5-vl-3b-instruct
DOC=docling-1.39
# The socket the docker CLI uses (DOCKER_HOST=unix://…), for its group.
DOCKER_SOCKET=/var/run/docker.sock
[[ ${DOCKER_HOST:-} == unix://* ]] && DOCKER_SOCKET=${DOCKER_HOST#unix://}

VRAMGATE_DATA=$(realpath -m "${VRAMGATE_DATA:-.data}")
for f in state.json pki certs; do
  if [ -e "$VRAMGATE_DATA/$f" ]; then
    echo "$VRAMGATE_DATA/$f exists (a gateway's state or CA); move it away or set VRAMGATE_DATA" >&2
    exit 1
  fi
done
for net in vramgate-edge vramgate-control vramgate-runtime vramgate-docker-api vramgate-egress vramgate-grafana \
  vramgate-alerting vramgate-alert-egress; do
  if docker network inspect "$net" >/dev/null 2>&1; then
    echo "network $net exists: a vramgate stack is deployed on this host; stop it first" >&2
    exit 1
  fi
done

TMP=$(mktemp -d)
export VRAMGATE_DATA VRAMGATE_RUN=$TMP/run VRAMGATE_CA_ROOT=$TMP/ca-root VRAMGATE_PROMETHEUS_DATA=$TMP/prometheus
# Port 0: Docker picks free ports, read back after compose up.
export VRAMGATE_HTTPS_PORT=127.0.0.1:0 VRAMGATE_ADMIN_PORT=0 VRAMGATE_GRAFANA_PORT=0
VRAMGATE_UID=$(id -u)
VRAMGATE_GID=$(id -g)
DOCKER_GID=$(stat -c %g "$DOCKER_SOCKET")
export VRAMGATE_UID VRAMGATE_GID DOCKER_GID DOCKER_SOCKET
# The ca tool's own uid and gid.
. test/compose/ca-account.sh
ca_account
export VRAMGATE_CATALOG=$CATALOG LITELLM_CONFIG=$PWD/deploy/compose/litellm/dev.yaml
export VRAMGATE_TLS_DIR=$TMP/tls VRAMGATE_SECRETS=$TMP/secrets
# Never vramgate:local: a deployed stack recreates its containers from it.
export VRAMGATE_IMAGE=vramgate:e2e-$RUN_ID VRAMGATE_INSTANCE=compose-gpu-$RUN_ID
EDGE= ADMIN= # once compose up has published the ports
SOCK=$VRAMGATE_RUN/admin.sock

# --env-file /dev/null: an operator's deploy/compose/.env must not leak in.
compose() { docker compose --env-file /dev/null -p "$PROJECT" -f deploy/compose/compose.yaml "$@"; }
admin() { "$BIN" models "$1" --admin-socket "$SOCK" "${@:2}"; }
containers() { docker ps -q --filter "label=vramgate.instance=$VRAMGATE_INSTANCE" --filter "label=vramgate.model=$1"; }
# Set once compose up may have written $VRAMGATE_DATA/state.json, and once
# this run has created $VRAMGATE_DATA/pki and certs: only then are they this
# run's to delete.
stack_started=
ca_created=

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
  if [ -n "$stack_started" ]; then
    rm -f "$VRAMGATE_DATA/state.json"
  fi
  if [ -n "$ca_created" ]; then
    ca_dirs_return || true
    rm -rf "$VRAMGATE_DATA/pki" "$VRAMGATE_DATA/certs"
  fi
  docker image rm "$VRAMGATE_IMAGE" >/dev/null 2>&1 || true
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

check "images, models, secrets, certificate, CA"
make build image IMAGE="$VRAMGATE_IMAGE" >/dev/null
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
deploy/compose/check-ca-settings.sh
# The bind-mount sources of the ca service and the sidecars (deploy/compose/README.md, Setup).
ca_created=1
ca_dirs_create
install -d -m 0700 "$VRAMGATE_DATA/certs" "$VRAMGATE_DATA/certs/caddy" "$VRAMGATE_DATA/certs/litellm" "$VRAMGATE_DATA/certs/prometheus" \
  "$VRAMGATE_DATA/certs/tempo" "$VRAMGATE_PROMETHEUS_DATA"
compose --profile tools run --rm -q ca >/dev/null
# The orchestrator's uid (this script's) cannot read the root key directory.
[ ! -e "$VRAMGATE_DATA/pki/root.key" ] && ! ls "$VRAMGATE_CA_ROOT" >/dev/null 2>&1 ||
  fail "the orchestrator's uid can read the root key directory, or a root key is in the pki dir"
compose --profile tools run --rm -q ca status --pki-dir="$VRAMGATE_DATA/pki" --root-dir="$VRAMGATE_CA_ROOT" >"$TMP/ca-status" ||
  fail "ca status: $(cat "$TMP/ca-status")"
grep -qxF "root key: $VRAMGATE_CA_ROOT/root.key" "$TMP/ca-status" || fail "ca init did not keep the root key apart: $(cat "$TMP/ca-status")"

check "compose up (project $PROJECT, GPU, host PID namespace)"
stack_started=1
compose up -d --wait --wait-timeout 300 --quiet-pull
admin_addr=$(compose port caddy-sidecar 4001)
[[ $admin_addr == 127.0.0.1:* ]] || fail "caddy 4001 is published as $admin_addr"
ADMIN=http://$admin_addr
EDGE=https://localhost:$(compose port caddy-sidecar 8443 | sed 's/.*://')
compose exec -T vramgate nvidia-smi --query-gpu=name,memory.total --format=csv,noheader ||
  fail "nvidia-smi does not run in the vramgate container"
"$BIN" health --admin-socket "$SOCK" || fail "vramgate health is not ok (mTLS required)"

check "a virtual key for every alias"
KEY=$(curl -fsS --max-time 30 "$ADMIN/key/generate" -H "Authorization: Bearer $MASTER" -H 'Content-Type: application/json' \
  -d '{"models":["chat","embed","rerank","asr","ocr","document"]}' | jq -er .key)

check "chat ($LARGE) and streaming"
chat | jq -e '.choices[0].message.content | length > 0' >/dev/null || fail "chat answer"
edge /v1/chat/completions -N -H 'Content-Type: application/json' \
  -d '{"model":"chat","stream":true,"messages":[{"role":"user","content":"Count to 3"}],"max_tokens":16}' \
  | grep '^data: \[DONE\]' >/dev/null || fail "chat stream does not end with [DONE]"
[ "$(containers "$LARGE" | wc -l)" = 1 ] || fail "not exactly one runtime for $LARGE: $(containers "$LARGE" | xargs)"
[ "$(docker inspect -f '{{.HostConfig.NetworkMode}}' "$(containers "$LARGE")")" = vramgate-runtime ] ||
  fail "the $LARGE runtime is not on the vramgate-runtime network"

check "streamed completion ($LARGE, llama.cpp)"
# LiteLLM drops the text of a streamed /v1/completions whose upstream
# answers in one chunk; llama.cpp streams token by token.
text=$(edge /v1/completions -N -H 'Content-Type: application/json' \
  -d '{"model":"chat","prompt":"The capital of France is","max_tokens":8,"stream":true}' \
  | sed -n 's/^data: {/{/p' | jq -rj '.choices[0].text // empty')
echo "completion: $text"
[ -n "$text" ] || fail "the streamed completion has no text"

check "tool call ($LARGE, llama.cpp --jinja): the model calls the tool it is offered"
# The small model sometimes writes a sentence before the call, which
# tool_choice does not stop: room for it, and three attempts. What is
# checked is that a call is parsed and passes Caddy and LiteLLM.
tool_req='{"model":"chat","max_tokens":256,"tool_choice":"required",
  "messages":[{"role":"system","content":"Answer only with tool calls."},{"role":"user","content":"What is the weather in Vienna?"}],
  "tools":[{"type":"function","function":{"name":"get_weather","description":"Current weather of a city",
    "parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]}'
for attempt in 1 2 3; do
  edge /v1/chat/completions -H 'Content-Type: application/json' -d "$tool_req" >"$TMP/tool.json" || fail "tool call request"
  jq -e '.choices[0].message.tool_calls[0].function | .name == "get_weather" and (.arguments | fromjson | .city | test("vienna|wien"; "i"))' \
    "$TMP/tool.json" >/dev/null && break
  echo "attempt $attempt: no tool call ($(jq -c '.choices[0] | {finish_reason, content: (.message.content // "" | .[0:80])}' "$TMP/tool.json"))"
  [ "$attempt" = 3 ] && fail "no get_weather call for Vienna in 3 attempts: $(head -c 400 "$TMP/tool.json")"
done
jq -c '.choices[0].message.tool_calls' "$TMP/tool.json"

check "/v1/model/info has the context sizes; the locked alias embed refuses a swap"
edge /v1/model/info >"$TMP/model-info.json" || fail "GET /v1/model/info"
jq -e '[.data[] | select(.model_name == "chat")][0].model_info | .max_input_tokens == 3072 and .max_output_tokens == 1024' \
  "$TMP/model-info.json" >/dev/null || fail "chat model_info: $(jq -c '[.data[] | select(.model_name == "chat")][0].model_info' "$TMP/model-info.json")"
if out=$("$BIN" models swap --admin-socket "$SOCK" embed bge-small-en-v1.5 bge-small-en-v1.5 2>&1); then
  fail "the locked alias embed was swapped"
fi
grep -q "alias embed is locked" <<<"$out" || fail "swap of the locked alias: $out"

check "learned VRAM: nvidia-smi in the container sees the runtime's processes"
admin status
learned=$(jq -r --arg k "$LARGE@" '.learned_mib // {} | to_entries[] | select(.key | startswith($k)) | .value' "$VRAMGATE_DATA/state.json")
[ "${learned:-0}" -gt 0 ] || fail "no learned VRAM for $LARGE (pid: host or the CDI device not effective)"
echo "$LARGE uses $learned MiB"

check "metrics: Prometheus has scraped the GPU and the learned VRAM of $LARGE"
# promq QUERY: the result of an instant query, from a probe on the control network.
promq() {
  docker run --rm --network vramgate-control --user 65534:65534 --read-only --cap-drop ALL --security-opt no-new-privileges \
    --entrypoint /bin/sh "$PROBE_IMAGE" \
    -c "wget -q -T 10 -O - 'http://prometheus:9090/api/v1/query?query=$(jq -rn --arg q "$1" '$q | @uri')'" | jq -c '.data.result'
}
# Scraped every 15 s; the model's used VRAM is its learned figure while ready.
used_query="vramgate_vram_bytes{kind=\"used\",model=\"$LARGE\"} > 0"
for _ in $(seq 1 60); do
  [ "$(promq "$used_query" | jq length)" = 1 ] && break
  sleep 1
done
[ "$(promq 'up{job="vramgate"}' | jq -r '.[0].value[1] // empty')" = 1 ] || fail "Prometheus does not scrape vramgate: $(promq up)"
[ "$(promq 'vramgate_gpu_memory_bytes{kind="total"} > 0' | jq length)" = 1 ] ||
  fail "no GPU memory total in Prometheus: $(promq vramgate_gpu_memory_bytes)"
[ "$(promq "$used_query" | jq length)" = 1 ] || fail "no used VRAM for $LARGE in Prometheus: $(promq 'vramgate_vram_bytes{kind="used"}')"
[ "$(promq 'vramgate_vram_bytes{kind="used",model=""} > 0' | jq length)" = 1 ] || fail "no used VRAM total in Prometheus"
for m in vramgate_gpu_utilization_ratio vramgate_gpu_temperature_celsius vramgate_gpu_power_watts; do
  [ "$(promq "$m" | jq length)" = 1 ] || fail "no $m in Prometheus (nvidia-smi reports it on this GPU?)"
done
echo "GPU memory total $(promq 'vramgate_gpu_memory_bytes{kind="total"}' | jq -r '.[0].value[1]') bytes, $LARGE uses $(promq "$used_query" | jq -r '.[0].value[1]') bytes (state.json: $learned MiB)"

check "Grafana answers on its loopback listener and queries Prometheus"
grafana_addr=$(compose port caddy-sidecar 13000)
[[ $grafana_addr == 127.0.0.1:* ]] || fail "caddy 13000 is published as $grafana_addr"
curl -fsS --max-time 30 "http://$grafana_addr/api/health" | jq -e '.database == "ok"' >/dev/null || fail "Grafana /api/health"
curl -fsS --max-time 30 -u "admin:$(cat "$VRAMGATE_SECRETS/grafana_admin_password")" \
  "http://$grafana_addr/api/datasources/uid/prometheus/health" | jq -e '.status == "OK"' >/dev/null || fail "Grafana cannot query Prometheus"

check "alerting: Prometheus scrapes Alertmanager, which has the watchdog"
[ "$(promq 'up{job="alertmanager"}' | jq -r '.[0].value[1] // empty')" = 1 ] || fail "Prometheus does not scrape Alertmanager: $(promq up)"
for _ in $(seq 1 60); do
  compose exec -T alertmanager wget -q -T 5 -O - 'http://127.0.0.1:9093/api/v2/alerts?filter=alertname%3D%22VramgateWatchdog%22' |
    jq -e 'length == 1' >/dev/null && break
  sleep 1
done
compose exec -T alertmanager wget -q -T 5 -O - 'http://127.0.0.1:9093/api/v2/alerts?filter=alertname%3D%22VramgateWatchdog%22' |
  jq -e 'length == 1' >/dev/null || fail "Alertmanager has no VramgateWatchdog from Prometheus"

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
# (1024 MiB each), then asr (1536 MiB), then ocr (4096 MiB), then document
# (2560 MiB): models are deactivated once checked, so the 5632 MiB budget of
# the 6 GB card is never short.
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
# The small VL model misreads the made-up word now and then ("V RAMGATE",
# "Vramidgate"): the number and "OCR", which it cannot guess, show that it
# read the image; the word is only reported.
flat=$(tr -d '[:space:]' <<<"$answer")
grep -q 4711 <<<"$flat" && grep -qi OCR <<<"$flat" || fail "OCR answer lacks 4711 or OCR"
grep -qi VRAMGATE <<<"$flat" || echo "note: the model misread VRAMGATE"
admin deactivate "$VL"

check "document OCR (Docling) through the edge: a born-digital page and a scanned table"
test/docpdf/request.sh "$TMP" document
edge /v1/ocr --max-time 900 -H 'Content-Type: application/json' --data-binary "@$TMP/ocr.json" >"$TMP/doc.json" ||
  fail "document OCR: $(head -c 300 "$TMP/doc.json")"
test/docpdf/verify.sh "$TMP/doc.json" || fail "document OCR"
# The same document as an upload, which LiteLLM sends on inline.
jq -r '.document.document_url | sub("^data:application/pdf;base64,"; "")' "$TMP/ocr.json" | base64 -d >"$TMP/doc.pdf"
edge /v1/ocr --max-time 900 -F model=document -F "file=@$TMP/doc.pdf;type=application/pdf" >"$TMP/doc.json" ||
  fail "document OCR (upload): $(head -c 300 "$TMP/doc.json")"
test/docpdf/verify.sh "$TMP/doc.json" || fail "document OCR (upload)"
admin deactivate "$DOC"

check "full stop"
admin status
admin deactivate --all
for _ in $(seq 1 100); do
  [ -z "$(docker ps -aq --filter "label=vramgate.instance=$VRAMGATE_INSTANCE")" ] && break
  sleep 0.2
done
[ -z "$(docker ps -aq --filter "label=vramgate.instance=$VRAMGATE_INSTANCE")" ] || fail "leftover runtime containers"

echo "e2e compose-gpu: OK"
