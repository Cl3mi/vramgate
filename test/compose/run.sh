#!/usr/bin/env bash
# Compose test (no GPU): brings up deploy/compose/compose.yaml with the
# overrides of compose.test.yaml, the fake runtime image (pushed to a
# throwaway registry on 127.0.0.1:5000) and the test catalog, then checks
# virtual keys, model allow-lists, rate limits, the edge allowlist, network
# isolation, the socket proxy and that no prompt is stored. Everything it
# starts is removed on exit, also on failure.
set -euo pipefail
cd "$(dirname "$0")/../.."

for c in curl jq docker go openssl; do command -v "$c" >/dev/null || { echo "missing: $c" >&2; exit 1; }; done

REGISTRY_IMAGE=registry:3@sha256:5899cc96578f6bebce9d7cf8a910ced5f15b42ca5914544d2552ba8e89cfb92a
# A pinned image with a shell (busybox wget), for probes in the network
# namespaces of the distroless containers.
PROBE_IMAGE=caddy:2.11.9-alpine@sha256:003a97808e781aa9f7e75cc2f43d34d461099031faf5e20faefb9f61126836f0
PROJECT=vramgate-test-$$
REGISTRY=$PROJECT-registry
FAKE=127.0.0.1:5000/vramgate-fakeruntime:test
DOCKER_SOCKET=/var/run/docker.sock

TMP=$(mktemp -d)
# The runtimes (uid 65534) read the model store below it.
chmod 0755 "$TMP"
export VRAMGATE_HTTPS_PORT=${VRAMGATE_HTTPS_PORT:-18443}
export VRAMGATE_ADMIN_PORT=${VRAMGATE_ADMIN_PORT:-14001}
export VRAMGATE_DATA=$TMP/data VRAMGATE_RUN=$TMP/run
VRAMGATE_UID=$(id -u)
VRAMGATE_GID=$(id -g)
DOCKER_GID=$(stat -c %g "$DOCKER_SOCKET")
export VRAMGATE_UID VRAMGATE_GID DOCKER_GID DOCKER_SOCKET
export VRAMGATE_CATALOG=$TMP/catalog.yaml LITELLM_CONFIG=$TMP/litellm.yaml
export VRAMGATE_TLS_DIR=$TMP/tls VRAMGATE_SECRETS=$TMP/secrets
export VRAMGATE_IMAGE=vramgate:local VRAMGATE_INSTANCE=composetest
EDGE=https://localhost:$VRAMGATE_HTTPS_PORT
ADMIN=http://127.0.0.1:$VRAMGATE_ADMIN_PORT
PROMPT="vramgate-compose-test-prompt-$$"
CALL_ID="vramgate-compose-test-call-$$"
digest=

# --env-file /dev/null: an operator's deploy/compose/.env must not leak in.
compose() {
  docker compose --env-file /dev/null -p "$PROJECT" \
    -f deploy/compose/compose.yaml -f test/compose/compose.test.yaml "$@"
}

cleanup() {
  local status=$?
  if [ "$status" -ne 0 ]; then
    echo "--- logs (failed with status $status)"
    compose logs --no-color --tail 40 2>&1 || true
  fi
  echo "--- teardown"
  if [ -S "$VRAMGATE_RUN/admin.sock" ]; then
    "$TMP/vramgate" models deactivate --all --timeout 60s --admin-socket "$VRAMGATE_RUN/admin.sock" >/dev/null 2>&1 || true
  fi
  docker ps -aq --filter "label=vramgate.instance=$VRAMGATE_INSTANCE" | xargs -r docker rm -f >/dev/null || true
  compose down -v --remove-orphans >/dev/null 2>&1 || true
  docker rm -fv "$REGISTRY" >/dev/null 2>&1 || true
  docker image rm "$FAKE" ${digest:+"${FAKE%:*}@$digest"} >/dev/null 2>&1 || true
  rm -rf "$TMP"
  exit "$status"
}
trap cleanup EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
check() { echo "--- $*"; }

# edge METHOD PATH KEY [curl args]: a request through Caddy; prints the
# status code, the body goes to $TMP/body.
edge() {
  local method=$1 path=$2 key=$3
  shift 3
  local auth=()
  [ -n "$key" ] && auth=(-H "Authorization: Bearer $key")
  curl -sS --cacert "$VRAMGATE_TLS_DIR/cert.pem" --max-time 60 -o "$TMP/body" -w '%{http_code}' \
    -X "$method" "${auth[@]}" "$@" "$EDGE$path"
}
expect() { # expect WANT GOT WHAT
  [ "$2" = "$1" ] || fail "$3: status $2, want $1; body: $(head -c 300 "$TMP/body")"
}
chat_body() { jq -nc --arg p "$PROMPT" --argjson s "${2:-false}" '{model: $ARGS.positional[0], stream: $s, messages: [{role: "user", content: $p}]}' --args "$1"; }

check "build the images, start the registry, push the fake runtime"
make image >/dev/null
# BuildKit: the fake has its own ignore file (test/fakeruntime/Dockerfile.dockerignore).
docker buildx build -q --load -f test/fakeruntime/Dockerfile -t "$FAKE" . >/dev/null
docker run -d --name "$REGISTRY" -p 127.0.0.1:5000:5000 "$REGISTRY_IMAGE" >/dev/null
for _ in $(seq 1 50); do curl -fsS http://127.0.0.1:5000/v2/ >/dev/null 2>&1 && break; sleep 0.2; done
digest=$(docker push "$FAKE" | sed -n 's/.*digest: \(sha256:[0-9a-f]\{64\}\).*/\1/p')
[ -n "$digest" ] || fail "no digest from docker push $FAKE"

check "data directory, catalog, LiteLLM config, secrets, certificate"
mkdir -p "$VRAMGATE_DATA/models" "$VRAMGATE_RUN"
sed "s/@sha256:0\{64\}/@${digest}/" test/compose/catalog.yaml >"$VRAMGATE_CATALOG"
go run ./test/compose/seed --catalog "$VRAMGATE_CATALOG" --store "$VRAMGATE_DATA/models"
go build -o "$TMP/vramgate" ./cmd/vramgate
"$TMP/vramgate" litellm-config --catalog "$VRAMGATE_CATALOG" >"$LITELLM_CONFIG"
deploy/compose/init-secrets.sh "$VRAMGATE_SECRETS" >/dev/null
deploy/compose/gen-dev-cert.sh "$VRAMGATE_TLS_DIR" >/dev/null
MASTER=$(cat "$VRAMGATE_SECRETS/litellm_master_key")

check "compose up (project $PROJECT)"
compose up -d --wait --wait-timeout 300 --quiet-pull

check "admin listener is published on 127.0.0.1 only"
[ "$(compose port caddy 4001)" = "127.0.0.1:$VRAMGATE_ADMIN_PORT" ] || fail "caddy 4001 is published as $(compose port caddy 4001)"

# key MODELS [extra JSON]: a virtual key for the models (JSON array).
key() {
  local extra=${2:-'{}'}
  curl -fsS --max-time 30 "$ADMIN/key/generate" -H "Authorization: Bearer $MASTER" -H 'Content-Type: application/json' \
    -d "$(jq -nc --argjson m "$1" --argjson x "$extra" '{models: $m} + $x')" | jq -er .key
}
check "create keys through the admin listener"
KEY=$(key '["chat","embed","rerank","asr"]')
KEY_CHAT=$(key '["chat"]')
KEY_RPM=$(key '["chat"]' '{"rpm_limit":2}')

check "chat"
expect 200 "$(edge POST /v1/chat/completions "$KEY" -H 'Content-Type: application/json' -d "$(chat_body chat)")" chat
jq -e '.choices[0].message.content == "pong"' "$TMP/body" >/dev/null || fail "chat answer: $(cat "$TMP/body")"

check "chat streaming (SSE)"
expect 200 "$(edge POST /v1/chat/completions "$KEY" -N -H 'Content-Type: application/json' -d "$(chat_body chat true)")" "chat stream"
[ "$(grep -c '^data: {' "$TMP/body")" -ge 3 ] || fail "stream has fewer than 3 chunks: $(cat "$TMP/body")"
tail -n 2 "$TMP/body" | grep -q '^data: \[DONE\]' || fail "stream does not end with [DONE]"
[ "$(sed -n 's/^data: {/{/p' "$TMP/body" | jq -rj '.choices[0].delta.content // empty')" = pong ] || fail "stream content is not pong"

check "completions (reach the runtime as /v1/completions)"
expect 200 "$(edge POST /v1/completions "$KEY" -H 'Content-Type: application/json' -d "{\"model\":\"chat\",\"prompt\":\"$PROMPT\"}")" completions
jq -e '.choices[0].text == "pong"' "$TMP/body" >/dev/null || fail "completion: $(cat "$TMP/body")"
# LiteLLM could turn a completion into a chat completion upstream. The fake's
# /v1/completions never streams, its chat handler streams three chunks: a
# streamed completion that arrives in one chunk reached /v1/completions.
expect 200 "$(edge POST /v1/completions "$KEY" -N -H 'Content-Type: application/json' -d "{\"model\":\"chat\",\"prompt\":\"$PROMPT\",\"stream\":true}")" "completions stream"
[ "$(grep -c '^data: {' "$TMP/body")" = 1 ] || fail "the completion reached the runtime as a chat completion: $(cat "$TMP/body")"

check "embeddings"
expect 200 "$(edge POST /v1/embeddings "$KEY" -H 'Content-Type: application/json' -d "{\"model\":\"embed\",\"input\":\"$PROMPT\"}")" embeddings
jq -e '.data[0].embedding | length == 3' "$TMP/body" >/dev/null || fail "embeddings: $(cat "$TMP/body")"

check "rerank (hosted_vllm provider, Cohere body)"
expect 200 "$(edge POST /v1/rerank "$KEY" -H 'Content-Type: application/json' \
  -d '{"model":"rerank","query":"capital of france","documents":["Berlin is in Germany.","Paris is the capital of France."]}')" rerank
jq -e '.results[0].index == 1' "$TMP/body" >/dev/null || fail "rerank: $(cat "$TMP/body")"

check "transcription (multipart)"
head -c 2048 /dev/urandom >"$TMP/speech.wav"
expect 200 "$(edge POST /v1/audio/transcriptions "$KEY" -F "file=@$TMP/speech.wav" -F model=asr)" transcription
jq -e '.text | startswith("2048 bytes of ")' "$TMP/body" >/dev/null || fail "transcription: $(cat "$TMP/body")"

check "GET /v1/models lists only the key's models"
expect 200 "$(edge GET /v1/models "$KEY")" models
[ "$(jq -c '[.data[].id] | sort' "$TMP/body")" = '["asr","chat","embed","rerank"]' ] || fail "models: $(cat "$TMP/body")"

check "no key: 401"
expect 401 "$(edge POST /v1/chat/completions "" -H 'Content-Type: application/json' -d "$(chat_body chat)")" "no key"

check "a key without embed: 403 on embeddings"
expect 403 "$(edge POST /v1/embeddings "$KEY_CHAT" -H 'Content-Type: application/json' -d '{"model":"embed","input":"x"}')" "key without embed"

check "rpm_limit 2: a 429 within five quick requests, the first two pass"
codes=()
for _ in 1 2 3 4 5; do
  codes+=("$(edge POST /v1/chat/completions "$KEY_RPM" -H 'Content-Type: application/json' -d "$(chat_body chat)")")
done
# Two windows at most (a minute boundary): one of them sees three requests.
[ "${codes[0]}" = 200 ] && [ "${codes[1]}" = 200 ] && [[ " ${codes[*]:2} " == *" 429 "* ]] || fail "rpm_limit 2: statuses ${codes[*]}"

check "edge allowlist: other paths and methods are a JSON 404"
for req in "POST /key/generate" "GET /ui/" "GET /health" "GET /metrics" "GET /v1/chat/completions" "GET /v1/models/" "POST /v1/models"; do
  # shellcheck disable=SC2086 # method and path
  code=$(edge ${req% *} "${req#* }" "$MASTER")
  [ "$code" = 404 ] && jq -e '.error.code == "404"' "$TMP/body" >/dev/null || fail "$req: status $code, body $(head -c 200 "$TMP/body")"
done

check "edge: an 11 MB JSON body is a 413, with the security headers"
head -c $((11 << 20)) /dev/zero | tr '\0' a >"$TMP/big.json"
expect 413 "$(edge POST /v1/embeddings "$KEY" -D "$TMP/headers" -H 'Content-Type: application/json' --data-binary "@$TMP/big.json")" "11 MB body"
jq -e '.error.code == "413"' "$TMP/body" >/dev/null || fail "413 body: $(cat "$TMP/body")"
grep -qi '^strict-transport-security:' "$TMP/headers" || fail "413 without the security headers"
grep -qi '^server:' "$TMP/headers" && fail "413 with a Server header"

check "edge: no x-litellm-* response headers (LiteLLM sends them, see the admin listener), security headers set"
headers=$(curl -sS --max-time 30 -D - -o /dev/null "$ADMIN/v1/chat/completions" \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d "$(chat_body chat)")
grep -qi '^x-litellm-version:' <<<"$headers" || fail "LiteLLM sent no x-litellm-version header to the admin listener"
# The client's call id is overwritten at the edge (checked in the spend logs below).
headers=$(curl -sS --cacert "$VRAMGATE_TLS_DIR/cert.pem" --max-time 30 -D - -o /dev/null "$EDGE/v1/chat/completions" \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -H "X-Litellm-Call-Id: $CALL_ID-edge" -d "$(chat_body chat)")
grep -qi '^x-litellm-' <<<"$headers" && fail "x-litellm-* headers leak: $(grep -i '^x-litellm-' <<<"$headers")"
grep -qi '^strict-transport-security:' <<<"$headers" || fail "no HSTS header"
grep -qi '^server:\|^via:' <<<"$headers" && fail "Server or Via header present"
# The admin listener passes a call id through: the positive control.
curl -fsS --max-time 30 -o /dev/null "$ADMIN/v1/chat/completions" -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' -H "X-Litellm-Call-Id: $CALL_ID-admin" -d "$(chat_body chat)"

check "edge: TLS 1.1 is refused, TLS 1.2 accepted"
openssl s_client -connect "127.0.0.1:$VRAMGATE_HTTPS_PORT" -tls1_2 </dev/null >/dev/null 2>&1 || fail "TLS 1.2 handshake failed"
if openssl s_client -connect "127.0.0.1:$VRAMGATE_HTTPS_PORT" -tls1_1 -cipher 'DEFAULT@SECLEVEL=0' </dev/null >"$TMP/tls11" 2>&1; then
  fail "TLS 1.1 handshake succeeded"
fi
grep -q 'alert protocol version' "$TMP/tls11" || fail "TLS 1.1 failed without the server's protocol_version alert: $(tail -n 3 "$TMP/tls11")"

# probe CONTAINER CMD: runs a shell command in the container's network
# namespace (a hardened throwaway container from PROBE_IMAGE).
probe() {
  docker run --rm --network "container:$1" --user 65534:65534 --read-only --cap-drop ALL \
    --security-opt no-new-privileges --entrypoint /bin/sh "$PROBE_IMAGE" -c "$2"
}
VRAMGATE_CID=$(compose ps -q vramgate)
RUNTIME_CID=$(docker ps -q --filter "label=vramgate.instance=$VRAMGATE_INSTANCE" --filter label=vramgate.model=fake-chat)
[ -n "$RUNTIME_CID" ] || fail "no runtime container for fake-chat"

check "isolation: LiteLLM has no internet access (but reaches vramgate)"
compose exec -T litellm python3 -c "import urllib.request; urllib.request.urlopen('http://vramgate:8090/healthz', timeout=5)" ||
  fail "litellm cannot reach vramgate:8090"
if compose exec -T litellm python3 -c "import urllib.request; urllib.request.urlopen('http://1.1.1.1/', timeout=5)" >/dev/null 2>&1; then
  fail "litellm reached 1.1.1.1"
fi

check "isolation: vramgate and a runtime have no internet access"
for cid in "$VRAMGATE_CID" "$RUNTIME_CID"; do
  if probe "$cid" 'wget -q -T 5 -O /dev/null http://1.1.1.1/' >/dev/null 2>&1; then
    fail "container $cid reached 1.1.1.1"
  fi
done
probe "$RUNTIME_CID" 'wget -q -T 5 -O /dev/null http://vramgate:8090/healthz' || fail "probe could not reach vramgate from the runtime network"

check "socket proxy: the allowed calls pass, exec and info are refused"
probe "$VRAMGATE_CID" 'wget -q -T 5 -O /dev/null http://docker-proxy:2375/v1.45/containers/json' || fail "GET /containers/json refused"
if probe "$VRAMGATE_CID" "wget -q -T 5 -O /dev/null http://docker-proxy:2375/v1.45/info" >/dev/null 2>&1; then
  fail "GET /info was allowed"
fi
if probe "$VRAMGATE_CID" "wget -q -T 5 -O /dev/null --post-data '{\"Cmd\":[\"id\"]}' --header 'Content-Type: application/json' http://docker-proxy:2375/v1.45/containers/$RUNTIME_CID/exec" >/dev/null 2>&1; then
  fail "POST /containers/{id}/exec was allowed"
fi

check "privacy: spend logs hold no prompts or responses"
psql() { compose exec -T postgres psql -U litellm -d litellm -Atc "$1"; }
# LiteLLM writes spend logs in batches; the request with the admin call id
# was the last one.
for _ in $(seq 1 60); do
  [ "$(psql "SELECT count(*) FROM \"LiteLLM_SpendLogs\" WHERE litellm_call_id = '$CALL_ID-admin'")" = 1 ] && break
  sleep 1
done
[ "$(psql "SELECT count(*) FROM \"LiteLLM_SpendLogs\" WHERE litellm_call_id = '$CALL_ID-admin'")" = 1 ] ||
  fail "no spend log row with the call id sent through the admin listener after 60 s"
[ "$(psql "SELECT count(*) FROM \"LiteLLM_SpendLogs\" WHERE litellm_call_id = '$CALL_ID-edge'")" = 0 ] ||
  fail "the edge passed the client's X-Litellm-Call-Id through"
rows=$(psql 'SELECT count(*) FROM "LiteLLM_SpendLogs"')
stored=$(psql "SELECT count(*) FROM \"LiteLLM_SpendLogs\" WHERE $(
  for col in messages response proxy_server_request; do
    printf "coalesce(%s::text, '{}') NOT IN ('{}', 'null', '\"\"', '[]') OR " "$col"
  done) false")
[ "$stored" = 0 ] || fail "$stored spend log rows store messages, responses or requests"
compose exec -T postgres pg_dump -U litellm -d litellm --data-only >"$TMP/dump.sql"
grep -q "$PROMPT" "$TMP/dump.sql" && fail "the prompt text is stored in the database"
echo "$rows spend log rows, no prompt or response stored"

echo "compose test: OK"
