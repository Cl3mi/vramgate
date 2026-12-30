#!/usr/bin/env bash
# Compose test (no GPU): brings up deploy/compose/compose.yaml with the
# overrides of compose.test.yaml, the fake runtime image (pushed to a
# throwaway registry on a free loopback port) and the test catalog, then
# checks virtual keys, model allow-lists, rate limits, the edge allowlist and
# header handling, the access log, network isolation, the socket proxy, mTLS
# on Caddy → LiteLLM → orchestrator (with leaves rotating under load, and
# new handshakes on every hop after the first leaves expired), that no
# prompt is stored, and that Caddy and LiteLLM recover from a restart outside
# compose; Prometheus' scrape over mTLS (promtool on the configuration, the
# rules and a live scrape; new handshakes after its first leaf expired,
# without a restart) and Grafana behind its loopback listener; the container
# policy of every running container (test/compose/policy) and that no
# internal component reaches the internet. vramgate runs compose.yaml's own
# command; compose.test.yaml only takes its GPU away. Everything it starts is removed on exit, also on
# failure.
#
# ONLINE=1 (or CI set) makes the egress positive control a failure on a host
# without internet access, instead of a note.
#
# Every run has its own id: the compose project, the networks, the runtime
# label, the image tags, the registry and the published ports (free ports on
# 127.0.0.1) are its own, so runs can overlap each other and a deployed stack.
set -euo pipefail
cd "$(dirname "$0")/../.."

for c in curl jq docker go openssl; do command -v "$c" >/dev/null || { echo "missing: $c" >&2; exit 1; }; done

REGISTRY_IMAGE=registry:3@sha256:5899cc96578f6bebce9d7cf8a910ced5f15b42ca5914544d2552ba8e89cfb92a
# A pinned image with a shell (busybox wget), for probes in the network
# namespaces of the distroless containers.
PROBE_IMAGE=caddy:2.11.9-alpine@sha256:003a97808e781aa9f7e75cc2f43d34d461099031faf5e20faefb9f61126836f0
RUN_ID=$(openssl rand -hex 4)
PROJECT=vramgate-test-$RUN_ID
REGISTRY=$PROJECT-registry
# The receiver of Alertmanager's webhook (test/compose/alert-receiver.py), on
# the alert-egress network.
RECEIVER=$PROJECT-alert-receiver
FAKE= # 127.0.0.1:<registry port>/vramgate-fakeruntime:test-$RUN_ID, once the registry runs
# The socket the docker CLI uses (DOCKER_HOST=unix://…), for its group.
DOCKER_SOCKET=/var/run/docker.sock
[[ ${DOCKER_HOST:-} == unix://* ]] && DOCKER_SOCKET=${DOCKER_HOST#unix://}

TMP=$(mktemp -d)
# The runtimes (uid 65534) read the model store below it.
chmod 0755 "$TMP"
# Port 0: Docker picks free ports, read back after compose up.
export VRAMGATE_HTTPS_PORT=127.0.0.1:0 VRAMGATE_ADMIN_PORT=0 VRAMGATE_GRAFANA_PORT=0
export VRAMGATE_DATA=$TMP/data VRAMGATE_RUN=$TMP/run VRAMGATE_CA_ROOT=$TMP/ca-root VRAMGATE_PROMETHEUS_DATA=$TMP/prometheus
VRAMGATE_UID=$(id -u)
VRAMGATE_GID=$(id -g)
DOCKER_GID=$(stat -c %g "$DOCKER_SOCKET")
export VRAMGATE_UID VRAMGATE_GID DOCKER_GID DOCKER_SOCKET
# The ca tool's own uid and gid (test/compose/ca-account.sh).
. test/compose/ca-account.sh
ca_account
export VRAMGATE_CATALOG=$TMP/catalog.yaml LITELLM_CONFIG=$TMP/litellm.yaml
export VRAMGATE_TLS_DIR=$TMP/tls VRAMGATE_SECRETS=$TMP/secrets
# Never vramgate:local: a deployed stack recreates its containers from it.
export VRAMGATE_IMAGE=vramgate:test-$RUN_ID VRAMGATE_INSTANCE=composetest-$RUN_ID
# The network names of compose.test.yaml, and the runtime network's.
export VRAMGATE_TEST_ID=$RUN_ID VRAMGATE_RUNTIME_NETWORK=vramgate-test-$RUN_ID-runtime
# The variables of vramgate's command in compose.yaml: no GPU, a fixed VRAM
# budget, fake runtimes without the GPU, leaves of one minute (renewed every
# 40 s).
export VRAMGATE_GPU=none VRAMGATE_VRAM_BUDGET_MIB=8192 VRAMGATE_RUNTIME_GPU=false VRAMGATE_LEAF_TTL=1m
# An edge subnet of its own (10.231.X.0/24), not taken by another Docker
# network or a route of this host.
taken=$( (docker network ls -q | xargs -r docker network inspect -f '{{range .IPAM.Config}}{{.Subnet}} {{end}}'; ip -4 route 2>/dev/null || true) | tr ' ' '\n')
EDGE_NET=
for _ in $(seq 1 50); do
  n=$((RANDOM % 256))
  grep -q "^10\.231\.$n\." <<<"$taken" || { EDGE_NET=10.231.$n; break; }
done
[ -n "$EDGE_NET" ] || { echo "no free edge subnet in 10.231.0.0/16" >&2; exit 1; }
export VRAMGATE_EDGE_SUBNET=$EDGE_NET.0/24 VRAMGATE_EDGE_IP=$EDGE_NET.10
EDGE= ADMIN= # once compose up has published the ports
PROMPT="vramgate-compose-test-prompt-$RUN_ID"
CALL_ID="vramgate-compose-test-call-$RUN_ID"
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
  touch "$TMP/load.stop"
  wait
  if [ -S "$VRAMGATE_RUN/admin.sock" ]; then
    "$TMP/vramgate" models deactivate --all --timeout 60s --admin-socket "$VRAMGATE_RUN/admin.sock" >/dev/null 2>&1 || true
  fi
  docker ps -aq --filter "label=vramgate.instance=$VRAMGATE_INSTANCE" | xargs -r docker rm -f >/dev/null || true
  # Before down: it holds the alert-egress network.
  docker rm -f "$RECEIVER" >/dev/null 2>&1 || true
  # --profile tools: also the egress network, created for the positive control.
  compose --profile tools down -v --remove-orphans >/dev/null 2>&1 || true
  docker rm -fv "$REGISTRY" >/dev/null 2>&1 || true
  if [ -n "$FAKE" ]; then
    docker image rm "$FAKE" ${digest:+"${FAKE%:*}@$digest"} >/dev/null 2>&1 || true
  fi
  docker image rm "$VRAMGATE_IMAGE" >/dev/null 2>&1 || true
  ca_dirs_return || true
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

check "promtool: the Prometheus configuration, the alert rules and their unit tests"
test/compose/promtool.sh >/dev/null

check "build the images, start the registry, push the fake runtime"
make image IMAGE="$VRAMGATE_IMAGE" >/dev/null
docker run -d --name "$REGISTRY" -p 127.0.0.1::5000 "$REGISTRY_IMAGE" >/dev/null
REGISTRY_ADDR=$(docker port "$REGISTRY" 5000/tcp | grep -m1 '^127\.0\.0\.1:') || fail "registry port not published"
FAKE=$REGISTRY_ADDR/vramgate-fakeruntime:test-$RUN_ID
# BuildKit: the fake has its own ignore file (test/fakeruntime/Dockerfile.dockerignore).
docker buildx build -q --load -f test/fakeruntime/Dockerfile -t "$FAKE" . >/dev/null
for _ in $(seq 1 50); do curl -fsS "http://$REGISTRY_ADDR/v2/" >/dev/null 2>&1 && break; sleep 0.2; done
digest=$(docker push "$FAKE" | sed -n 's/.*digest: \(sha256:[0-9a-f]\{64\}\).*/\1/p')
[ -n "$digest" ] || fail "no digest from docker push $FAKE"

check "data directory, catalog, LiteLLM config, secrets, certificate, CA"
mkdir -p "$VRAMGATE_DATA/models" "$VRAMGATE_RUN"
# The settings check refuses a root key directory in the data directory,
# also through a link.
deploy/compose/check-ca-settings.sh
ln -s "$VRAMGATE_DATA/ca-root" "$TMP/ca-root-link"
if VRAMGATE_CA_ROOT=$TMP/ca-root-link deploy/compose/check-ca-settings.sh 2>/dev/null; then
  fail "check-ca-settings.sh accepted a VRAMGATE_CA_ROOT that resolves into VRAMGATE_DATA"
fi
# ... and Prometheus' storage in the data directory, or a service account
# that is another's.
if VRAMGATE_PROMETHEUS_DATA=$VRAMGATE_DATA/prometheus deploy/compose/check-ca-settings.sh 2>/dev/null; then
  fail "check-ca-settings.sh accepted a VRAMGATE_PROMETHEUS_DATA inside VRAMGATE_DATA"
fi
if VRAMGATE_LITELLM_UID=$VRAMGATE_UID deploy/compose/check-ca-settings.sh 2>/dev/null; then
  fail "check-ca-settings.sh accepted LiteLLM as the orchestrator's uid"
fi
# The bind-mount sources of the ca service and the sidecars (README.md, Setup).
ca_dirs_create
install -d -m 0700 "$VRAMGATE_DATA/certs" "$VRAMGATE_DATA/certs/caddy" "$VRAMGATE_DATA/certs/litellm" "$VRAMGATE_DATA/certs/prometheus" \
  "$VRAMGATE_DATA/certs/tempo" "$VRAMGATE_PROMETHEUS_DATA"
sed -e "s|127\.0\.0\.1:5000/|$REGISTRY_ADDR/|" -e "s/@sha256:0\{64\}/@${digest}/" test/compose/catalog.yaml >"$VRAMGATE_CATALOG"
go run ./test/compose/seed --catalog "$VRAMGATE_CATALOG" --store "$VRAMGATE_DATA/models"
go build -o "$TMP/vramgate" ./cmd/vramgate
"$TMP/vramgate" litellm-config --catalog "$VRAMGATE_CATALOG" >"$LITELLM_CONFIG"
deploy/compose/init-secrets.sh "$VRAMGATE_SECRETS" >/dev/null
deploy/compose/gen-dev-cert.sh "$VRAMGATE_TLS_DIR" >/dev/null
MASTER=$(cat "$VRAMGATE_SECRETS/litellm_master_key")
# The ca tool refuses a root key directory in the data directory by itself.
install -d -m 0700 "$VRAMGATE_DATA/ca-root"
if out=$(VRAMGATE_CA_ROOT=$VRAMGATE_DATA/ca-root compose --profile tools run --rm -q ca 2>&1); then
  fail "ca init accepted a root key directory in the data directory"
fi
grep -q "inside the data directory" <<<"$out" || fail "ca init in the data directory: $out"
rmdir "$VRAMGATE_DATA/ca-root"
compose --profile tools run --rm -q ca >/dev/null
[ -f "$VRAMGATE_DATA/pki/intermediate.key" ] || fail "ca init wrote no intermediate key"
# The orchestrator's uid (this script's) reads the pki through its group
# and cannot read the root key directory.
head -c 1 "$VRAMGATE_DATA/pki/intermediate.key" >/dev/null || fail "the orchestrator's uid cannot read the intermediate key"
[ ! -e "$VRAMGATE_DATA/pki/root.key" ] && ! ls "$VRAMGATE_CA_ROOT" >/dev/null 2>&1 ||
  fail "the orchestrator's uid can read the root key directory, or a root key is in the pki dir"
compose --profile tools run --rm -q ca status --pki-dir="$VRAMGATE_DATA/pki" --root-dir="$VRAMGATE_CA_ROOT" >"$TMP/ca-status" ||
  fail "ca status: $(cat "$TMP/ca-status")"
grep -qxF "root key: $VRAMGATE_CA_ROOT/root.key" "$TMP/ca-status" || fail "ca init did not keep the root key apart: $(cat "$TMP/ca-status")"

check "compose up (project $PROJECT)"
compose up -d --wait --wait-timeout 300 --quiet-pull

check "admin listener is published on 127.0.0.1 only"
admin_addr=$(compose port caddy-sidecar 4001)
[[ $admin_addr == 127.0.0.1:* ]] || fail "caddy 4001 is published as $admin_addr"
ADMIN=http://$admin_addr
HTTPS_PORT=$(compose port caddy-sidecar 8443 | sed 's/.*://')
EDGE=https://localhost:$HTTPS_PORT

check "Grafana's listener is published on 127.0.0.1 only, Grafana's own port not at all"
grafana_addr=$(compose port caddy-sidecar 13000)
[[ $grafana_addr == 127.0.0.1:* ]] || fail "caddy 13000 is published as $grafana_addr"
GRAFANA=http://$grafana_addr
for svc in grafana prometheus; do
  published=$(docker port "$(compose ps -q "$svc")")
  [ -z "$published" ] || fail "$svc publishes $published"
done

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
KEY_LOAD=$(key '["chat"]')

# tlsprobe ARGS...: test/compose/tlsprobe.py in a hardened throwaway
# container (the LiteLLM image, for Python) on the control network (or
# TLSPROBE_NET), with the root certificate at /ca.pem and only the
# certificate directories the case needs (TLSPROBE_CERTS: service names,
# mounted read-only at /certs/<name>; first-<name> is the kept first leaf).
LITELLM_IMAGE=$(docker inspect -f '{{.Config.Image}}' "$(compose ps -q litellm)")
tlsprobe() {
  local mounts=(-v "$PWD/test/compose/tlsprobe.py:/tlsprobe.py:ro" -v "$VRAMGATE_DATA/pki/root.pem:/ca.pem:ro")
  for svc in ${TLSPROBE_CERTS:-}; do
    case $svc in
    first-*) mounts+=(-v "$TMP/first/${svc#first-}:/certs/$svc:ro") ;;
    *) mounts+=(-v "$VRAMGATE_DATA/certs/$svc:/certs/$svc:ro") ;;
    esac
  done
  docker run --rm --network "vramgate-test-$RUN_ID-${TLSPROBE_NET:-control}" --user "$VRAMGATE_UID:$VRAMGATE_GID" --read-only --cap-drop ALL \
    --security-opt no-new-privileges -e TLSPROBE_NAME="${TLSPROBE_NAME:-}" "${mounts[@]}" --entrypoint python3 "$LITELLM_IMAGE" /tlsprobe.py "$@"
}

check "alerting: with no receiver URL a notification fails; then the receiver gets one"
# amtool in Alertmanager's container posts an alert as Prometheus does.
am() { compose exec -T alertmanager "$@"; }
am_alert() { am amtool --alertmanager.url=http://127.0.0.1:9093 alert add "$1" severity=warning "run=$RUN_ID" >/dev/null; }
am_failed() { am wget -q -T 5 -O - http://127.0.0.1:9093/metrics | awk '/^alertmanager_notifications_failed_total\{integration="webhook"/ { n += $2 } END { print n + 0 }'; }
docker run -d --name "$RECEIVER" --network "vramgate-test-$RUN_ID-alert-egress" --user 65534:65534 --read-only --cap-drop ALL \
  --security-opt no-new-privileges -v "$PWD/test/compose/alert-receiver.py:/alert-receiver.py:ro" \
  --entrypoint python3 "$LITELLM_IMAGE" -I /alert-receiver.py >/dev/null
[ ! -s "$VRAMGATE_SECRETS/alertmanager_webhook_url" ] || fail "init-secrets.sh wrote a webhook URL"
am_alert VramgateComposeTestNoURL
# The group waits 30 s (group_wait) before its first notification.
for _ in $(seq 1 90); do
  [ "$(am_failed)" -ge 1 ] && break
  sleep 1
done
[ "$(am_failed)" -ge 1 ] || fail "no failed webhook notification within 90 s of an alert with an empty URL"
compose logs alertmanager >"$TMP/alertmanager.log" 2>&1
grep -q "webhook URL is empty" "$TMP/alertmanager.log" || fail "Alertmanager's log does not say the URL is empty: $(tail -c 600 "$TMP/alertmanager.log")"
# Written in place, as the deploy README says: the bind-mounted secret is
# the same file, and Alertmanager reads it for each notification.
printf 'http://%s:8080/hook' "$RECEIVER" >"$VRAMGATE_SECRETS/alertmanager_webhook_url"
am_alert VramgateComposeTest
# Checked before the restarts below: the receiver must get this alert and
# Prometheus' VramgateNotificationsFailing (fired by the failure above).

# Continuous load through the whole chain while the other checks run: two
# loops, each request on a new connection to the edge. Leaves live 1 min
# (VRAMGATE_LEAF_TTL) and are renewed every 40 s; the check before teardown
# requires a rotation during the load and no failed request.
leaf_serial() { openssl x509 -noout -serial -in "$VRAMGATE_DATA/certs/litellm/current/cert.pem" | sed 's/^serial=//'; }
LOAD_SERIAL=$(leaf_serial)
LOAD_START=$(date +%s)
# The first leaves of caddy, litellm and prometheus, kept to check that they
# are refused once expired (cert.pem holds the leaf first) and that
# Prometheus scrapes on with the rotated ones.
for svc in caddy litellm prometheus; do
  install -d -m 0700 "$TMP/first/$svc/current"
  cp "$VRAMGATE_DATA/certs/$svc/current/cert.pem" "$VRAMGATE_DATA/certs/$svc/current/key.pem" "$TMP/first/$svc/current/"
done
# The first serial of vramgate's own leaf (it is not published), and the
# positive control for the expiry check below: the kept first leaves are
# accepted while they are valid.
VRAMGATE_SERIAL=$(TLSPROBE_CERTS=litellm tlsprobe serial vramgate 8090 /certs/litellm)
[[ $VRAMGATE_SERIAL =~ ^[0-9A-Fa-f]+$ ]] || fail "vramgate:8090 serial: $VRAMGATE_SERIAL"
got=$(TLSPROBE_CERTS=first-litellm tlsprobe http vramgate 8090 /certs/first-litellm)
[ "$got" = "HTTP/1.1 200 OK" ] || fail "vramgate:8090 with the first litellm certificate: $got"
got=$(TLSPROBE_CERTS=first-caddy tlsprobe http litellm 4443 /certs/first-caddy)
[ "$got" = "HTTP/1.1 401 Unauthorized" ] || fail "litellm:4443 with the first caddy certificate: $got"
load_pids=()
for i in 1 2; do
  (
    body=$(chat_body chat)
    while [ ! -e "$TMP/load.stop" ]; do
      curl -sS --cacert "$VRAMGATE_TLS_DIR/cert.pem" --max-time 30 -o /dev/null -w '%{http_code}\n' \
        -H "Authorization: Bearer $KEY_LOAD" -H 'Content-Type: application/json' -d "$body" \
        "$EDGE/v1/chat/completions" 2>>"$TMP/load.$i.err" || true
      sleep 0.1
    done >"$TMP/load.$i"
  ) &
  load_pids+=("$!")
done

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

check "document OCR (/v1/ocr): JSON and multipart through the edge, URLs and other keys refused"
KEY_DOC=$(key '["document"]')
printf '%%PDF-1.4 vramgate compose test\n' >"$TMP/doc.pdf"
# ocr_json FILE: Mistral's OCR body for FILE as an inline PDF.
ocr_json() { jq -nc --rawfile d <(printf 'data:application/pdf;base64,'; base64 -w0 "$1") '{model: "document", document: {type: "document_url", document_url: $d}}'; }
ocr_ok() { jq -e '(.pages | length) == 2 and .pages[0].markdown == "fake page 1" and .pages[1].tables[0].rows[1][1] == "42" and .usage_info.pages_processed == 2' "$TMP/body" >/dev/null || fail "$1: $(head -c 300 "$TMP/body")"; }
ocr_json "$TMP/doc.pdf" >"$TMP/ocr.json"
expect 200 "$(edge POST /v1/ocr "$KEY_DOC" -H 'Content-Type: application/json' --data-binary "@$TMP/ocr.json")" "OCR (JSON)"
ocr_ok "OCR (JSON)"
# LiteLLM turns an upload into an inline document.
expect 200 "$(edge POST /v1/ocr "$KEY_DOC" -F model=document -F "file=@$TMP/doc.pdf;type=application/pdf")" "OCR (multipart)"
ocr_ok "OCR (multipart)"
# Over the 10 MB of the other JSON routes: /v1/ocr has a limit of its own.
{ printf '%%PDF-1.4\n'; head -c $((10 << 20)) /dev/urandom; } >"$TMP/big.pdf"
ocr_json "$TMP/big.pdf" >"$TMP/big.json"
expect 200 "$(edge POST /v1/ocr "$KEY_DOC" -H 'Content-Type: application/json' --data-binary "@$TMP/big.json")" "OCR of a 10 MiB document"
# LiteLLM passes a URL on; vramgate never fetches one.
expect 400 "$(edge POST /v1/ocr "$KEY_DOC" -H 'Content-Type: application/json' \
  -d '{"model":"document","document":{"type":"document_url","document_url":"http://169.254.169.254/latest/meta-data/"}}')" "OCR of a URL"
jq -e '.error.message | test("inline data: URI")' "$TMP/body" >/dev/null || fail "OCR of a URL: $(head -c 300 "$TMP/body")"
expect 403 "$(edge POST /v1/ocr "$KEY" -H 'Content-Type: application/json' --data-binary "@$TMP/ocr.json")" "OCR with a key without document"
expect 404 "$(edge POST /ocr "$KEY_DOC" -H 'Content-Type: application/json' --data-binary "@$TMP/ocr.json")" "LiteLLM's /ocr alias"
rm -f "$TMP/big.pdf" "$TMP/big.json"

check "GET /v1/models lists only the key's models"
expect 200 "$(edge GET /v1/models "$KEY")" models
[ "$(jq -c '[.data[].id] | sort' "$TMP/body")" = '["asr","chat","embed","rerank"]' ] || fail "models: $(cat "$TMP/body")"

check "tool calls: tools reach the runtime, tool_calls come back (also streamed)"
tools='[{"type":"function","function":{"name":"get_weather","description":"Weather of a city","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]'
tool_body() { jq -nc --argjson t "$tools" --argjson s "$1" '{model: "chat", stream: $s, tools: $t, messages: [{role: "user", content: "Weather in Vienna?"}]}'; }
expect 200 "$(edge POST /v1/chat/completions "$KEY" -H 'Content-Type: application/json' -d "$(tool_body false)")" "tool call"
jq -e '.choices[0].finish_reason == "tool_calls" and .choices[0].message.tool_calls[0].function.name == "get_weather"
  and (.choices[0].message.tool_calls[0].function.arguments | fromjson | .city == "Vienna")' "$TMP/body" >/dev/null ||
  fail "tool call: $(head -c 400 "$TMP/body")"
expect 200 "$(edge POST /v1/chat/completions "$KEY" -N -H 'Content-Type: application/json' -d "$(tool_body true)")" "streamed tool call"
sed -n 's/^data: {/{/p' "$TMP/body" | jq -s -e '([.[].choices[0].delta.tool_calls[]?.function.name // empty] | join("")) == "get_weather"
  and ([.[].choices[0].delta.tool_calls[]?.function.arguments // empty] | join("") | fromjson | .city == "Vienna")
  and ([.[].choices[0].finish_reason // empty] | index("tool_calls") != null)' >/dev/null ||
  fail "streamed tool call: $(head -c 600 "$TMP/body")"

check "model info: context sizes and provider through the edge, only the key's models, no credentials"
for path in /v1/model/info /model/info; do
  expect 200 "$(edge GET "$path" "$KEY_CHAT")" "GET $path"
  jq -e '[.data[].model_name] == ["chat"]' "$TMP/body" >/dev/null || fail "GET $path lists $(jq -c '[.data[].model_name]' "$TMP/body")"
  jq -e '.data[0].model_info | .max_input_tokens == 3072 and .max_output_tokens == 1024 and .provider == "llamacpp" and .region == "on-premise"' \
    "$TMP/body" >/dev/null || fail "GET $path model_info: $(jq -c '.data[0].model_info' "$TMP/body" | head -c 400)"
  ! grep -q '"api_key"' "$TMP/body" || fail "GET $path shows an api_key"
done
expect 401 "$(edge GET /v1/model/info "")" "model info without a key"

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

# wav SECONDS: a silent 16 kHz mono 16-bit PCM WAV file on stdout.
wav() {
  local data=$(($1 * 32000))
  le32() { printf '%08x' "$1" | sed -E 's/(..)(..)(..)(..)/\\x\4\\x\3\\x\2\\x\1/'; }
  # shellcheck disable=SC2059 # the escapes are the format
  printf "RIFF$(le32 $((36 + data)))WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00$(le32 16000)$(le32 32000)\x02\x00\x10\x00data$(le32 "$data")"
  head -c "$data" /dev/zero
}
# key_info KEY: the key's row from the admin API into $TMP/keyinfo.
key_info() {
  curl -fsS --max-time 30 -o "$TMP/keyinfo" "$ADMIN/v2/key/info" -H "Authorization: Bearer $MASTER" \
    -H 'Content-Type: application/json' -d "$(jq -nc --arg k "$1" '{keys: [$k]}')"
}
# admin_post PATH JSON: a call to the admin API; prints the status code.
admin_post() {
  curl -sS --max-time 30 -o "$TMP/body" -w '%{http_code}' "$ADMIN$1" -H "Authorization: Bearer $MASTER" \
    -H 'Content-Type: application/json' -d "$2"
}

check "prices: a key's spend is the catalog's prices times what each request used"
KEY_SPEND=$(key '["chat","embed","rerank","asr","document"]')
expect 200 "$(edge POST /v1/chat/completions "$KEY_SPEND" -H 'Content-Type: application/json' -d "$(chat_body chat)")" "priced chat"
expect 200 "$(edge POST /v1/embeddings "$KEY_SPEND" -H 'Content-Type: application/json' -d "{\"model\":\"embed\",\"input\":\"$PROMPT\"}")" "priced embeddings"
expect 200 "$(edge POST /v1/rerank "$KEY_SPEND" -H 'Content-Type: application/json' -d '{"model":"rerank","query":"q","documents":["a","b"]}')" "priced rerank"
wav 1 >"$TMP/second.wav"
expect 200 "$(edge POST /v1/audio/transcriptions "$KEY_SPEND" -F "file=@$TMP/second.wav;type=audio/wav" -F model=asr)" "priced transcription"
expect 200 "$(edge POST /v1/ocr "$KEY_SPEND" -H 'Content-Type: application/json' --data-binary "@$TMP/ocr.json")" "priced OCR"
# 0.002 + 0.001 + 0.003 + 1 s × 0.004 + 2 pages × 0.005
# (test/compose/catalog.yaml). LiteLLM writes spend to the database in
# batches (every 10 s).
spend=
for _ in $(seq 1 60); do
  key_info "$KEY_SPEND"
  spend=$(jq -r '.info[0].spend' "$TMP/keyinfo")
  jq -e '(.info[0].spend - 0.020) | fabs < 1e-9' "$TMP/keyinfo" >/dev/null && break
  sleep 1
done
jq -e '(.info[0].spend - 0.020) | fabs < 1e-9' "$TMP/keyinfo" >/dev/null || fail "spend of one priced request per modality: $spend, want 0.020"

check "max_budget: a key is refused once its spend reaches the budget, key/update and key/delete take effect"
# A chat completion costs 0.002: the first two start under 0.003.
KEY_BUDGET=$(key '["chat"]' '{"max_budget":0.003}')
codes=()
for _ in $(seq 1 10); do
  codes+=("$(edge POST /v1/chat/completions "$KEY_BUDGET" -H 'Content-Type: application/json' -d "$(chat_body chat)")")
  [ "${codes[-1]}" = 200 ] || break
  sleep 0.5
done
[ "${codes[0]}" = 200 ] && [ "${codes[1]}" = 200 ] && [ "${codes[-1]}" = 422 ] && [ "${#codes[@]}" -le 4 ] ||
  fail "max_budget 0.003: statuses ${codes[*]}; body: $(head -c 300 "$TMP/body")"
jq -e '.error.message | test("budget"; "i")' "$TMP/body" >/dev/null || fail "budget refusal: $(head -c 300 "$TMP/body")"
expect 200 "$(admin_post /key/update "$(jq -nc --arg k "$KEY_BUDGET" '{key: $k, max_budget: 1}')")" "key/update"
expect 200 "$(edge POST /v1/chat/completions "$KEY_BUDGET" -H 'Content-Type: application/json' -d "$(chat_body chat)")" "chat after the budget was raised"
expect 200 "$(admin_post /key/delete "$(jq -nc --arg k "$KEY_BUDGET" '{keys: [$k]}')")" "key/delete"
expect 401 "$(edge POST /v1/chat/completions "$KEY_BUDGET" -H 'Content-Type: application/json' -d "$(chat_body chat)")" "chat with a deleted key"

check "edge allowlist: other paths and methods are Caddy's JSON 404"
# The raw path is forwarded as sent (--path-as-is): dot segments, encoded
# dots, other case and empty segments would reach LiteLLM's catch-all
# routes (/openai/{endpoint:path}) if the matchers cleaned the path.
for req in "POST /key/generate" "GET /ui/" "GET /health" "GET /metrics" "GET /v1/chat/completions" "GET /v1/models/" "POST /v1/models" \
  "POST /openai/../v1/chat/completions" "POST /openai/%2e%2e/v1/chat/completions" "POST /V1/CHAT/COMPLETIONS" \
  "POST /v1//chat/completions" "POST /v1/./chat/completions" "POST /key/generate/../../v1/chat/completions" \
  "GET /key/x/../../v1/models" "POST /model/info" "GET /model/info/../key/list" "GET /v1/model/info/" "GET /v2/model/info"; do
  # shellcheck disable=SC2086 # method and path
  code=$(edge ${req% *} "${req#* }" "$MASTER" --path-as-is -H 'Content-Type: application/json' -d "$(chat_body chat)")
  [ "$code" = 404 ] && jq -e '.error == {message: "not found", type: "invalid_request_error", param: null, code: "404"}' "$TMP/body" >/dev/null ||
    fail "$req: status $code, body $(head -c 200 "$TMP/body")"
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
# The client's call id is overwritten and its other X-Litellm-* request
# headers are dropped at the edge (checked in the spend logs below).
headers=$(curl -sS --cacert "$VRAMGATE_TLS_DIR/cert.pem" --max-time 30 -D - -o /dev/null "$EDGE/v1/chat/completions" \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -H "X-Litellm-Call-Id: $CALL_ID-edge" \
  -H "X-Litellm-Spend-Logs-Metadata: {\"marker\":\"$CALL_ID-meta-edge\"}" -d "$(chat_body chat)")
grep -qi '^x-litellm-' <<<"$headers" && fail "x-litellm-* headers leak: $(grep -i '^x-litellm-' <<<"$headers")"
grep -qi '^strict-transport-security:' <<<"$headers" || fail "no HSTS header"
grep -qi '^server:\|^via:' <<<"$headers" && fail "Server or Via header present"
# The admin listener passes them through: the positive control.
curl -fsS --max-time 30 -o /dev/null "$ADMIN/v1/chat/completions" -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' -H "X-Litellm-Call-Id: $CALL_ID-admin" \
  -H "X-Litellm-Spend-Logs-Metadata: {\"marker\":\"$CALL_ID-meta-admin\"}" -d "$(chat_body chat)"

check "access log: no key in the headers LiteLLM accepts or in the query string"
UA="vramgate-compose-test-ua-$RUN_ID"
for h in X-Api-Key Api-Key X-Goog-Api-Key X-Litellm-Api-Key Ocp-Apim-Subscription-Key; do
  edge GET /v1/models "" -A "$UA" -H "$h: $KEY_CHAT" >/dev/null
done
curl -sS --max-time 30 -o /dev/null -A "$UA" "$ADMIN/key/info?key=$KEY_CHAT" -H "Authorization: Bearer $MASTER" -H "X-Api-Key: $KEY_CHAT"
# The documented lookup: the key in the body.
curl -fsS --max-time 30 -o "$TMP/body" "$ADMIN/v2/key/info" -H "Authorization: Bearer $MASTER" \
  -H 'Content-Type: application/json' -d "$(jq -nc --arg k "$KEY_CHAT" '{keys: [$k]}')"
jq -e '.info | length == 1' "$TMP/body" >/dev/null || fail "POST /v2/key/info: $(head -c 300 "$TMP/body")"
compose logs --no-color caddy >"$TMP/caddy.log" 2>&1
[ "$(grep -c "$UA" "$TMP/caddy.log")" -ge 6 ] || fail "the access log lacks the requests with the test user agent"
for secret in "$KEY_CHAT" "$KEY" "$MASTER"; do
  grep -qF "$secret" "$TMP/caddy.log" && fail "a key is in the Caddy access log: $(grep -F "$secret" "$TMP/caddy.log" | head -c 300)"
done
grep -q '/key/info?REDACTED' "$TMP/caddy.log" || fail "the access log lacks the redacted /key/info request"

check "edge: TLS 1.1 is refused, TLS 1.2 accepted"
openssl s_client -connect "127.0.0.1:$HTTPS_PORT" -tls1_2 </dev/null >/dev/null 2>&1 || fail "TLS 1.2 handshake failed"
if openssl s_client -connect "127.0.0.1:$HTTPS_PORT" -tls1_1 -cipher 'DEFAULT@SECLEVEL=0' </dev/null >"$TMP/tls11" 2>&1; then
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
# The document runtime too: it is started by a request, so make one now.
expect 200 "$(edge POST /v1/ocr "$KEY_DOC" -H 'Content-Type: application/json' --data-binary "@$TMP/ocr.json")" "OCR before the isolation checks"
DOC_RUNTIME_CID=$(docker ps -q --filter "label=vramgate.instance=$VRAMGATE_INSTANCE" --filter label=vramgate.model=fake-document)
[ -n "$DOC_RUNTIME_CID" ] || fail "no runtime container for fake-document"

check "isolation: LiteLLM has no internet access (but reaches vramgate through its sidecar)"
compose exec -T litellm python3 -c "import urllib.request; urllib.request.urlopen('http://127.0.0.1:18090/v1/models', timeout=5)" ||
  fail "litellm cannot reach vramgate through 127.0.0.1:18090"
if compose exec -T litellm python3 -c "import urllib.request; urllib.request.urlopen('http://vramgate:8090/v1/models', timeout=5)" >/dev/null 2>&1; then
  fail "litellm reached vramgate:8090 without TLS"
fi
if compose exec -T litellm python3 -c "import urllib.request; urllib.request.urlopen('http://1.1.1.1/', timeout=5)" >/dev/null 2>&1; then
  fail "litellm reached 1.1.1.1"
fi

check "egress: nothing but pull and Alertmanager reaches the internet (TCP to 1.1.1.1:443, DNS of a public name)"
# The positive control first: the same probe on the egress network (pull's,
# created for this without starting pull) connects, if this host has
# internet access.
egress='nc -z -w 5 1.1.1.1 443 && echo tcp; nslookup huggingface.co >/dev/null 2>&1 && echo dns; true'
compose --profile tools create pull >/dev/null 2>&1 || fail "could not create the pull service (for its egress network)"
got=$(docker run --rm --network "vramgate-test-$RUN_ID-egress" --user 65534:65534 --read-only --cap-drop ALL \
  --security-opt no-new-privileges --entrypoint /bin/sh "$PROBE_IMAGE" -c "$egress" | xargs)
compose --profile tools rm -f pull >/dev/null 2>&1 || true
ONLINE_HOST=
if [ "$got" = "tcp dns" ]; then
  ONLINE_HOST=1
  echo "positive control: the probe on the egress network reaches 1.1.1.1:443 and resolves huggingface.co"
elif [ -n "${CI:-}" ] || [ "${ONLINE:-}" = 1 ]; then
  # CI runners and ONLINE=1 hosts have internet access: without it the
  # blocks below would pass for the wrong reason.
  fail "positive control: the probe on the egress network got '$got', not 'tcp dns' (CI or ONLINE=1 is set)"
else
  echo "NOTE: the probe on the egress network got '$got', not 'tcp dns': this host has no internet access, so the blocks below are not shown against a reachable target (ONLINE=1 makes this a failure)"
fi
# Alertmanager's namespace is the other way out, for its notifications
# (alert-egress); reported like the positive control.
got=$(probe "$(compose ps -q alertmanager)" "$egress" | xargs)
if [ "$got" != "tcp dns" ] && { [ -n "${CI:-}" ] || [ "${ONLINE:-}" = 1 ]; }; then
  fail "Alertmanager's namespace got '$got', not 'tcp dns' (CI or ONLINE=1 is set)"
fi
# In each component's network namespace (a probe shares it: vramgate and the
# runtime are distroless). The caddy sidecar's is Caddy's: on the edge
# network, which publishes ports but does not masquerade, without a DNS
# server for public names.
for svc in litellm postgres vramgate prometheus grafana caddy-sidecar tempo tempo-sidecar runtime document-runtime; do
  case $svc in
    runtime) cid=$RUNTIME_CID ;;
    document-runtime) cid=$DOC_RUNTIME_CID ;;
    *) cid=$(compose ps -q "$svc") ;;
  esac
  got=$(probe "$cid" "$egress" | xargs)
  [ -z "$got" ] || fail "$svc reaches the internet: $got"
done
# The positive control: the probe reaches a runtime from vramgate's netns.
runtime_url=$(docker inspect -f '{{slice .Name 1}}:{{index .Config.Labels "vramgate.port"}}' "$RUNTIME_CID")
probe "$VRAMGATE_CID" "wget -q -T 5 -O /dev/null http://$runtime_url/health" || fail "probe could not reach the runtime $runtime_url"

check "pull: the pull service downloads and verifies a model from Hugging Face (with internet access only)"
# A real hub repo of half a megabyte, pinned: config.json is checked by its
# git blob id, model.safetensors (LFS) by its SHA-256.
if [ -n "$ONLINE_HOST" ]; then
  cat >"$TMP/pull-catalog.yaml" <<EOF
version: 1
models:
  - id: tiny-random-bert
    modality: embed
    runtime: tei
    image: ${FAKE%:*}@$digest
    source:
      repo: hf-internal-testing/tiny-random-bert-safetensors
      revision: bd292ab7ea2501a25911efc4bbc2408792a6152d
      include: [config.json, model.safetensors]
    vram_estimate_mib: 256
EOF
  VRAMGATE_CATALOG=$TMP/pull-catalog.yaml compose --profile tools run --rm -q pull --all >"$TMP/pull.log" 2>&1 ||
    fail "pull from Hugging Face: $(tail -c 600 "$TMP/pull.log")"
  entry=$VRAMGATE_DATA/models/tiny-random-bert@bd292ab7ea2501a25911efc4bbc2408792a6152d
  [ -s "$entry/manifest.json" ] && [ -s "$entry/model.safetensors" ] || fail "no verified store entry at $entry: $(ls -la "$entry" 2>&1)"
  echo "pulled and verified hf-internal-testing/tiny-random-bert-safetensors through the egress network"
else
  echo "NOTE: this host has no internet access, so the pull from Hugging Face is skipped"
fi

check "socket proxy: the allowed calls pass, exec and info are refused"
probe "$VRAMGATE_CID" 'wget -q -T 5 -O /dev/null http://docker-proxy:2375/v1.45/containers/json' || fail "GET /containers/json refused"
if probe "$VRAMGATE_CID" "wget -q -T 5 -O /dev/null http://docker-proxy:2375/v1.45/info" >/dev/null 2>&1; then
  fail "GET /info was allowed"
fi
if probe "$VRAMGATE_CID" "wget -q -T 5 -O /dev/null --post-data '{\"Cmd\":[\"id\"]}' --header 'Content-Type: application/json' http://docker-proxy:2375/v1.45/containers/$RUNTIME_CID/exec" >/dev/null 2>&1; then
  fail "POST /containers/{id}/exec was allowed"
fi

check "socket proxy: bind mounts only from the model store"
# create HOSTCONFIG: POST containers/create as vramgate (from its netns, the
# only caller -allowfrom admits); prints the HTTP status. The containers are
# never started and carry the run's label, so teardown removes any that the
# proxy let through.
create() {
  local body
  body=$(jq -nc --arg img "$PROBE_IMAGE" --arg inst "$VRAMGATE_INSTANCE" --argjson hc "$1" \
    '{Image: $img, Labels: {"vramgate.instance": $inst}, HostConfig: $hc}')
  { probe "$VRAMGATE_CID" "wget -S -q -T 10 -O /dev/null --header 'Content-Type: application/json' --post-data '$body' \
    http://docker-proxy:2375/v1.45/containers/create 2>&1" || true; } | sed -n 's|^ *HTTP/1\.[01] \([0-9]*\).*|\1|p' | tail -n 1
}
STORE=$VRAMGATE_DATA/models
# Each source exists, so the daemon would accept every create the proxy passes.
mkdir -p "$STORE-evil"
model_dir=$(find "$STORE" -mindepth 1 -maxdepth 1 -type d | head -n 1)
[ -n "$model_dir" ] || fail "no directory in the model store"
for src in "$STORE" "$model_dir"; do
  for hc in "{\"Mounts\":[{\"Type\":\"bind\",\"Source\":\"$src\",\"Target\":\"/m\",\"ReadOnly\":true}]}" "{\"Binds\":[\"$src:/m:ro\"]}"; do
    code=$(create "$hc")
    [ "$code" = 201 ] || fail "create with $hc: status $code, want 201"
  done
done
for src in /etc "$STORE/../.." "$model_dir/../../.." "$STORE-evil" "$VRAMGATE_DATA" /; do
  for hc in "{\"Mounts\":[{\"Type\":\"bind\",\"Source\":\"$src\",\"Target\":\"/m\",\"ReadOnly\":true}]}" "{\"Binds\":[\"$src:/m:ro\"]}"; do
    code=$(create "$hc")
    [ "$code" = 403 ] || fail "create with $hc: status $code, want 403 from the socket proxy"
  done
done
docker ps -aq --filter "label=vramgate.instance=$VRAMGATE_INSTANCE" --filter status=created | xargs -r docker rm -f >/dev/null


check "mTLS: LiteLLM listens on its loopback only; the control network reaches its sidecar"
got=$(tlsprobe tcp litellm 4000)
[[ $got == error:* ]] || fail "litellm:4000 is reachable from the control network: $got"
[ "$(tlsprobe tcp litellm 4443)" = open ] || fail "litellm:4443 (the sidecar) is not reachable from the control network"

check "edge: Caddy is unreachable from the control network, reachable on the edge network and the published ports"
CADDY_CONTROL_IP=$(docker inspect -f "{{(index .NetworkSettings.Networks \"vramgate-test-$RUN_ID-control\").IPAddress}}" "$(compose ps -q caddy-sidecar)")
[ -n "$CADDY_CONTROL_IP" ] || fail "the caddy sidecar has no address on the control network"
# Refused, not timed out: the address answers, nothing listens there. The
# loopback-only listeners of each namespace are refused the same way.
for target in "$CADDY_CONTROL_IP 8443" "$CADDY_CONTROL_IP 4001" "$CADDY_CONTROL_IP 14000" "$CADDY_CONTROL_IP 9901" \
  "litellm 18090" "litellm 9901" "vramgate 8091"; do
  # shellcheck disable=SC2086 # host and port
  got=$(tlsprobe tcp $target)
  [[ $got == "error: ConnectionRefusedError"* ]] || fail "$target from the control network: $got, want connection refused"
done
for port in 8443 4001; do
  [ "$(TLSPROBE_NET=edge tlsprobe tcp "$VRAMGATE_EDGE_IP" "$port")" = open ] || fail "$VRAMGATE_EDGE_IP:$port is not open on the edge network"
done
# Grafana is on its own network (with Prometheus and Caddy's namespace):
# the control network does not reach its login.
got=$(tlsprobe tcp grafana 3000)
[[ $got == error:* ]] || fail "grafana:3000 is reachable from the control network: $got"
[ "$(TLSPROBE_NET=grafana tlsprobe tcp grafana 3000)" = open ] || fail "grafana:3000 is not reachable on its own network (the positive control)"
curl -fsS --max-time 30 -o /dev/null "$ADMIN/v1/models" -H "Authorization: Bearer $KEY" || fail "the published admin port does not answer"
expect 200 "$(edge GET /v1/models "$KEY")" "the published HTTPS port"

# refused WHAT ALERT OUTPUT: a refusal is the server's TLS alert ALERT, not
# any error (an unreadable key file or an unknown CA would be one too).
refused() {
  [[ $3 == "error: SSLError"*"$2"* ]] || fail "$1: $3, want the alert $2"
  echo "$1: ${3#error: }"
}

check "mTLS: vramgate:8090 refuses no certificate and the wrong identity, accepts litellm"
refused "vramgate:8090 without a client certificate" CERTIFICATE_REQUIRED "$(tlsprobe http vramgate 8090)"
refused "vramgate:8090 with the caddy certificate" BAD_CERTIFICATE "$(TLSPROBE_CERTS=caddy tlsprobe http vramgate 8090 /certs/caddy)"
got=$(TLSPROBE_CERTS=litellm tlsprobe http vramgate 8090 /certs/litellm)
[ "$got" = "HTTP/1.1 200 OK" ] || fail "vramgate:8090 with the litellm certificate: $got"

check "mTLS: the litellm sidecar refuses no certificate and the wrong identity"
refused "litellm:4443 without a client certificate" CERTIFICATE_REQUIRED "$(tlsprobe http litellm 4443)"
refused "litellm:4443 with the litellm certificate" BAD_CERTIFICATE "$(TLSPROBE_CERTS=litellm tlsprobe http litellm 4443 /certs/litellm)"

# promq QUERY: the result array of an instant query to Prometheus' API, from
# a probe on the control network.
PROM_IMAGE=$(docker inspect -f '{{.Config.Image}}' "$(compose ps -q prometheus)")
PROM_CID=$(compose ps -q prometheus)
promq() {
  docker run --rm --network "vramgate-test-$RUN_ID-control" --user 65534:65534 --read-only --cap-drop ALL \
    --security-opt no-new-privileges --entrypoint /bin/sh "$PROBE_IMAGE" \
    -c "wget -q -T 10 -O - 'http://prometheus:9090/api/v1/query?query=$(jq -rn --arg q "$1" '$q | @uri')'" | jq -c '.data.result'
}
# prom_rules: the rules API (alert rules, their health and state).
prom_rules() {
  docker run --rm --network "vramgate-test-$RUN_ID-control" --user 65534:65534 --read-only --cap-drop ALL \
    --security-opt no-new-privileges --entrypoint /bin/sh "$PROBE_IMAGE" -c 'wget -q -T 10 -O - http://prometheus:9090/api/v1/rules?type=alert'
}
# prom_dials: TCP connections Prometheus has dialed to vramgate (its own
# metric, from the same probe).
prom_dials() {
  docker run --rm --network "vramgate-test-$RUN_ID-control" --user 65534:65534 --read-only --cap-drop ALL \
    --security-opt no-new-privileges --entrypoint /bin/sh "$PROBE_IMAGE" -c 'wget -q -T 10 -O - http://prometheus:9090/metrics' |
    sed -n 's/^net_conntrack_dialer_conn_established_total{dialer_name="vramgate"} \([0-9]*\)$/\1/p'
}
# promtool ARGS...: promtool of the pinned image, no network, stdin passed.
promtool() {
  docker run --rm -i --network none --user 65534:65534 --read-only --cap-drop ALL --security-opt no-new-privileges \
    --entrypoint promtool "$PROM_IMAGE" "$@"
}
PROM_STATE=$(docker inspect -f '{{.State.StartedAt}} {{.RestartCount}}' "$PROM_CID")

check "metrics: Prometheus scrapes vramgate over mTLS as prometheus"
for _ in $(seq 1 60); do
  [ "$(promq 'up{job="vramgate"}' | jq -r '.[0].value[1] // empty')" = 1 ] && break
  sleep 1
done
got=$(promq 'up{job="vramgate"}')
[ "$(jq -r '.[0].value[1] // empty' <<<"$got")" = 1 ] || fail "up{job=\"vramgate\"}: $got, want 1"
# The scrape carries the requests above (by catalog id).
[ "$(promq 'sum(vramgate_requests_total{model="fake-chat",code="200"}) > 0' | jq length)" = 1 ] ||
  fail "Prometheus has no vramgate_requests_total for fake-chat: $(promq 'vramgate_requests_total')"

check "metrics: the scrape with the prometheus certificate passes promtool check metrics"
TLSPROBE_CERTS=prometheus tlsprobe get vramgate 8090 /metrics /certs/prometheus >"$TMP/scrape"
[ "$(head -n 1 "$TMP/scrape")" = "HTTP/1.1 200 OK" ] || fail "GET /metrics with the prometheus certificate: $(head -c 300 "$TMP/scrape")"
tail -n +2 "$TMP/scrape" >"$TMP/metrics"
grep -q '^vramgate_request_duration_seconds_bucket{model="fake-chat",le="+Inf"} ' "$TMP/metrics" ||
  fail "the scrape has no request histogram for fake-chat"
promtool check metrics <"$TMP/metrics" || fail "promtool check metrics: $(promtool check metrics <"$TMP/metrics" 2>&1 | head -c 500)"
# The negative control: promtool refuses a broken exposition.
if { cat "$TMP/metrics"; printf 'vramgate_broken{model="x" 1\n'; } | promtool check metrics >/dev/null 2>&1; then
  fail "promtool check metrics accepted a broken line"
fi

check "metrics: /metrics is prometheus' only, the data API litellm's only"
got=$(TLSPROBE_CERTS=prometheus tlsprobe http vramgate 8090 /certs/prometheus)
[ "$got" = "HTTP/1.1 403 Forbidden" ] || fail "GET /v1/models with the prometheus certificate: $got, want 403"
got=$(TLSPROBE_CERTS=litellm tlsprobe get vramgate 8090 /metrics /certs/litellm | head -n 1)
[ "$got" = "HTTP/1.1 403 Forbidden" ] || fail "GET /metrics with the litellm certificate: $got, want 403"
refused "vramgate:8090/metrics without a client certificate" CERTIFICATE_REQUIRED "$(tlsprobe get vramgate 8090 /metrics)"

check "metrics: the alert rules are loaded and evaluated; no lifecycle or admin API"
# Every rule of rules.yml, evaluated without error; none active but the
# watchdog (always firing) and VramgateNotificationsFailing (the failed
# notification of the alerting check), the
# certificate alerts included: one-minute leaves warn at a quarter of their
# lifetime (vramgate_cert_warning_seconds, 15 s), and they renew with 20 s
# left. A renewal a few seconds late can leave a leaf under 15 s at one
# evaluation (pending, for: 1m): a pending rule gets 45 s, three
# evaluations, to turn inactive; a firing one fails at once.
want_rules=$(sed -n 's/^ *- alert: //p' deploy/compose/prometheus/rules.yml | LC_ALL=C sort | tr '\n' ' ')
for _ in $(seq 1 60); do
  prom_rules >"$TMP/rules"
  [ "$(jq -r '[.data.groups[].rules[] | select(.health == "ok" and (.lastEvaluation | startswith("0001") | not)) | .name] | sort | join(" ")' "$TMP/rules") " = "$want_rules" ] && break
  sleep 1
done
[ "$(jq -r '[.data.groups[].rules[] | select(.health == "ok" and (.lastEvaluation | startswith("0001") | not)) | .name] | sort | join(" ")' "$TMP/rules") " = "$want_rules" ] ||
  fail "not every alert rule is loaded and evaluated ($want_rules): $(jq -c '[.data.groups[].rules[] | {name, health, lastEvaluation, lastError}]' "$TMP/rules" | head -c 600)"
expected='["VramgateNotificationsFailing", "VramgateWatchdog"]'
others() { jq --argjson x "$expected" '[.data.groups[].rules[] | select(.name as $n | $x | index($n) | not)]' "$TMP/rules"; }
active() { others | jq '[.[] | select(.state != "inactive")] | length'; }
deadline=$((SECONDS + 45))
until [ "$(active)" = 0 ] || [ "$SECONDS" -ge "$deadline" ] ||
  [ "$(others | jq '[.[] | select(.state == "firing")] | length')" != 0 ]; do
  sleep 1
  prom_rules >"$TMP/rules"
done
[ "$(active)" = 0 ] ||
  fail "alerts are active: $(others | jq -c '[.[] | select(.state != "inactive") | {name, state, alerts}]' | head -c 600)"
jq -e '[.data.groups[].rules[] | select(.name == "VramgateWatchdog" and .state == "firing")] | length == 1' "$TMP/rules" >/dev/null ||
  fail "VramgateWatchdog is not firing: $(jq -c '[.data.groups[].rules[] | select(.name == "VramgateWatchdog")]' "$TMP/rules" | head -c 300)"
# The certificate rules compare two series that both arrive.
[ "$(promq 'vramgate_cert_expiry_seconds{service="litellm"} - vramgate_cert_warning_seconds{service="litellm"}' | jq length)" = 1 ] ||
  fail "no vramgate_cert_warning_seconds for litellm: $(promq 'vramgate_cert_warning_seconds')"
probe "$PROM_CID" 'wget -q -T 5 -O - http://127.0.0.1:9090/api/v1/status/flags' >"$TMP/flags"
jq -e '.data["web.enable-lifecycle"] == "false" and .data["web.enable-admin-api"] == "false"' "$TMP/flags" >/dev/null ||
  fail "Prometheus' lifecycle or admin API is on: $(jq -c '.data' "$TMP/flags" | head -c 300)"
if probe "$PROM_CID" 'wget -q -T 5 -O /dev/null --post-data "" http://127.0.0.1:9090/-/reload' >/dev/null 2>&1; then
  fail "POST /-/reload was accepted"
fi

check "Grafana: healthy behind its listener, the datasource and the dashboard provisioned, no anonymous access"
GRAFANA_PW=$(cat "$VRAMGATE_SECRETS/grafana_admin_password")
gapi() { curl -sS --max-time 30 -o "$TMP/body" -w '%{http_code}' "$@"; }
expect 200 "$(gapi -D "$TMP/headers" "$GRAFANA/api/health")" "Grafana /api/health"
jq -e '.database == "ok"' "$TMP/body" >/dev/null || fail "Grafana health: $(cat "$TMP/body")"
grep -qi '^x-frame-options: deny' "$TMP/headers" && grep -qi '^x-content-type-options: nosniff' "$TMP/headers" ||
  fail "Grafana's listener lacks the security headers: $(cat "$TMP/headers")"
grep -qi '^server:\|^via:' "$TMP/headers" && fail "Grafana's listener sends a Server or Via header"
for path in /api/dashboards/uid/vramgate /api/search /api/datasources; do
  expect 401 "$(gapi "$GRAFANA$path")" "anonymous GET $path"
done
expect 401 "$(gapi -u "admin:wrong-$RUN_ID" "$GRAFANA/api/search")" "Grafana with a wrong password"
expect 200 "$(gapi -u "admin:$GRAFANA_PW" "$GRAFANA/api/datasources/uid/prometheus")" "the provisioned datasource"
jq -e '.type == "prometheus" and .url == "http://prometheus:9090" and .isDefault' "$TMP/body" >/dev/null ||
  fail "datasource: $(cat "$TMP/body")"
expect 200 "$(gapi -u "admin:$GRAFANA_PW" "$GRAFANA/api/datasources/uid/prometheus/health")" "the datasource's health"
jq -e '.status == "OK"' "$TMP/body" >/dev/null || fail "Grafana cannot query Prometheus: $(cat "$TMP/body")"
expect 200 "$(gapi -u "admin:$GRAFANA_PW" "$GRAFANA/api/dashboards/uid/vramgate")" "the provisioned dashboard"
jq -e '.meta.provisioned and .dashboard.title == "vramgate" and (.dashboard.panels | length) > 20' "$TMP/body" >/dev/null ||
  fail "dashboard: $(head -c 300 "$TMP/body")"
# A query of the dashboard's kind, through Grafana and Prometheus.
expect 200 "$(gapi -u "admin:$GRAFANA_PW" -H 'Content-Type: application/json' "$GRAFANA/api/ds/query" \
  -d '{"from":"now-5m","to":"now","queries":[{"refId":"A","datasource":{"uid":"prometheus"},"expr":"sum(vramgate_requests_total)","instant":true}]}')" \
  "a query through Grafana"
jq -e '[.results.A.frames[0].data.values[1][0]] | .[0] > 0' "$TMP/body" >/dev/null || fail "query through Grafana: $(head -c 300 "$TMP/body")"
# No phone-home attempt in its log (it would fail: Grafana is on an
# internal network), e.g. a plugin install or an update check. Weak
# evidence: Grafana need not log every attempt. The guarantee is the
# internal network, which the egress check below shows from Grafana's
# namespace; the GF_* settings (compose_test.go) are the intent.
compose logs --no-color grafana >"$TMP/grafana.log" 2>&1
phone_home='[a-z0-9.-]*(grafana\.com|grafana\.net|gravatar\.com|raintank\.io)'
grep -iE "$phone_home" "$TMP/grafana.log" &&
  fail "Grafana tried to reach the internet: $(grep -iE "$phone_home" "$TMP/grafana.log" | head -c 300)"

check "health: vramgate health through the admin socket is ok"
# One-minute leaves are degraded 15 s before their renewal is overdue: a
# renewal a few seconds late may show as degraded once.
for i in 1 2 3 4 5; do
  "$TMP/vramgate" health --admin-socket "$VRAMGATE_RUN/admin.sock" >"$TMP/health" 2>&1 && break
  [ "$i" -lt 5 ] || fail "vramgate health is not ok: $(cat "$TMP/health")"
  sleep 3
done

check "health: a root key in the data directory degrades it"
# A root key file under another name, as far as the scan reads it: its role
# label.
install -d -m 0700 "$VRAMGATE_DATA/backup"
printf -- '-----BEGIN VRAMGATE ENCRYPTED PRIVATE KEY-----\nRole: root\n\nAAAA\n-----END VRAMGATE ENCRYPTED PRIVATE KEY-----\n' >"$VRAMGATE_DATA/backup/ca.key"
if "$TMP/vramgate" health --admin-socket "$VRAMGATE_RUN/admin.sock" >"$TMP/health" 2>&1; then
  fail "vramgate health is ok with a root key in the data directory"
fi
grep -qF "$VRAMGATE_DATA/backup/ca.key" "$TMP/health" || fail "vramgate health does not name the root key: $(cat "$TMP/health")"
rm -r "$VRAMGATE_DATA/backup"

check "mTLS: leaves rotate under load without a failed request"
# At least 70 s of load and a new litellm leaf since the load started, then
# the litellm sidecar must present the leaf that is current on disk (it
# polls every 10 s).
deadline=$((LOAD_START + 150))
while [ "$(date +%s)" -lt $((LOAD_START + 70)) ] || [ "$(leaf_serial)" = "$LOAD_SERIAL" ]; do
  [ "$(date +%s)" -lt "$deadline" ] || fail "no litellm leaf rotation within 150 s (serial still $LOAD_SERIAL)"
  sleep 1
done
for _ in $(seq 1 30); do
  served=$(TLSPROBE_CERTS=caddy tlsprobe serial litellm 4443 /certs/caddy)
  [ "${served^^}" = "$(leaf_serial)" ] && [ "${served^^}" != "$LOAD_SERIAL" ] && break
  sleep 1
done
# leaf_serial differs from LOAD_SERIAL here (the wait above), so served
# matching it means the sidecar serves a rotated leaf.
[ "${served^^}" = "$(leaf_serial)" ] || fail "the litellm sidecar presents serial $served, the current leaf is $(leaf_serial)"

check "mTLS: after the first leaves expired, new handshakes on every hop use the rotated certificates"
# Open connections outlive a rotation (TLS checks expiry at the handshake
# only), so the load alone does not show it. Each check below opens a new
# TCP connection and so a new handshake on its hop.
expired=0
for svc in caddy litellm prometheus; do
  end=$(date -d "$(openssl x509 -noout -enddate -in "$TMP/first/$svc/current/cert.pem" | sed 's/^notAfter=//')" +%s)
  [ "$end" -gt "$expired" ] && expired=$end
done
while [ "$(date +%s)" -le $((expired + 1)) ]; do sleep 1; done
# LiteLLM's sidecar (client: its current litellm leaf) -> vramgate.
compose exec -T litellm python3 -c "import urllib.request; urllib.request.urlopen('http://127.0.0.1:18090/v1/models', timeout=10)" ||
  fail "litellm -> vramgate over a new connection failed"
# Caddy's sidecar (client: its current caddy leaf) -> LiteLLM's sidecar
# (server): LiteLLM answers 401 without a key, so the handshake passed.
got=$(compose exec -T caddy wget -S -q -T 10 -O /dev/null http://127.0.0.1:14000/v1/models 2>&1 || true)
grep -q 'HTTP/1.1 401' <<<"$got" || fail "caddy -> litellm over a new connection did not reach LiteLLM: $got"
# The same hops directly, with the certificates on disk now.
got=$(TLSPROBE_CERTS=caddy tlsprobe http litellm 4443 /certs/caddy)
[ "$got" = "HTTP/1.1 401 Unauthorized" ] || fail "litellm:4443 with the current caddy certificate: $got"
got=$(TLSPROBE_CERTS=litellm tlsprobe http vramgate 8090 /certs/litellm)
[ "$got" = "HTTP/1.1 200 OK" ] || fail "vramgate:8090 with the current litellm certificate: $got"
# vramgate rotated its own leaf as well.
served=$(TLSPROBE_CERTS=litellm tlsprobe serial vramgate 8090 /certs/litellm)
[[ $served =~ ^[0-9A-Fa-f]+$ ]] && [ "$served" != "$VRAMGATE_SERIAL" ] || fail "vramgate:8090 still presents its first leaf ($served)"
# The first leaves, accepted before (the positive control at the start of
# the load), are refused now that they expired.
refused "litellm:4443 with the expired first caddy certificate" BAD_CERTIFICATE "$(TLSPROBE_CERTS=first-caddy tlsprobe http litellm 4443 /certs/first-caddy)"
refused "vramgate:8090 with the expired first litellm certificate" BAD_CERTIFICATE "$(TLSPROBE_CERTS=first-litellm tlsprobe http vramgate 8090 /certs/first-litellm)"
refused "vramgate:8090/metrics with the expired first prometheus certificate" BAD_CERTIFICATE \
  "$(TLSPROBE_CERTS=first-prometheus tlsprobe get vramgate 8090 /metrics /certs/first-prometheus)"
# Prometheus' connections so far; the check before the end needs one dialed
# after now, when its first leaf has expired.
PROM_DIALS=$(prom_dials)
[[ $PROM_DIALS =~ ^[0-9]+$ ]] || fail "no net_conntrack_dialer_conn_established_total for vramgate in Prometheus' metrics"
touch "$TMP/load.stop"
wait "${load_pids[@]}"
total=$(cat "$TMP/load.1" "$TMP/load.2" | wc -l)
failed=$(cat "$TMP/load.1" "$TMP/load.2" | grep -cvx 200 || true)
[ "$total" -ge 100 ] || fail "only $total load requests"
[ "$failed" = 0 ] || fail "$failed of $total load requests failed: $(sort "$TMP/load.1" "$TMP/load.2" | uniq -c | xargs) $(head -c 300 "$TMP/load.1.err" "$TMP/load.2.err")"
echo "$total requests in $(($(date +%s) - LOAD_START)) s, 0 failed; litellm leaf $LOAD_SERIAL -> $(leaf_serial)"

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
[ "$(psql "SELECT count(*) FROM \"LiteLLM_SpendLogs\" WHERE metadata::text LIKE '%$CALL_ID-meta-admin%'")" = 1 ] ||
  fail "LiteLLM ignored X-Litellm-Spend-Logs-Metadata on the admin listener (the positive control)"
[ "$(psql "SELECT count(*) FROM \"LiteLLM_SpendLogs\" WHERE metadata::text LIKE '%$CALL_ID-meta-edge%'")" = 0 ] ||
  fail "the edge passed the client's X-Litellm-Spend-Logs-Metadata through"
rows=$(psql 'SELECT count(*) FROM "LiteLLM_SpendLogs"')
stored=$(psql "SELECT count(*) FROM \"LiteLLM_SpendLogs\" WHERE $(
  for col in messages response proxy_server_request; do
    printf "coalesce(%s::text, '{}') NOT IN ('{}', 'null', '\"\"', '[]') OR " "$col"
  done) false")
[ "$stored" = 0 ] || fail "$stored spend log rows store messages, responses or requests"
compose exec -T postgres pg_dump -U litellm -d litellm --data-only >"$TMP/dump.sql"
grep -q "$PROMPT" "$TMP/dump.sql" && fail "the prompt text is stored in the database"
echo "$rows spend log rows, no prompt or response stored"

check "tracing: a chat request's trace in Tempo (request, admit, load, runtime), no prompt or key in any trace"
# tempo_get PATH: a GET of Tempo's query API from the tracing network, which
# only Tempo, its sidecar and Grafana share.
tempo_get() {
  docker run --rm --network "vramgate-test-$RUN_ID-tracing" --user 65534:65534 --read-only --cap-drop ALL \
    --security-opt no-new-privileges --entrypoint /bin/sh "$PROBE_IMAGE" -c "wget -q -T 10 -O - 'http://tempo:3200$1'"
}
# A chat request that loaded its model (a pinned model's load at startup
# is a trace of its own). Spans leave the orchestrator at least every 5 s.
q=$(jq -rn --arg q '{resource.service.name="vramgate" && name="POST /v1/chat/completions"} >> {name="vramgate.load"}' '$q | @uri')
q_any=$(jq -rn --arg q '{resource.service.name="vramgate"}' '$q | @uri')
trace_id=
for _ in $(seq 1 30); do
  trace_id=$(tempo_get "/api/search?q=$q&limit=1&start=$(($(date +%s) - 3600))&end=$(($(date +%s) + 60))" 2>/dev/null | jq -r '.traces[0].traceID // empty')
  [ -n "$trace_id" ] && break
  sleep 1
done
[ -n "$trace_id" ] || fail "no trace of a chat request that loaded its model in Tempo after 30 s: $(compose logs --no-color tempo-sidecar vramgate 2>&1 | grep -iE 'span|otlp|tempo' | tail -n 5)"
tempo_get "/api/traces/$trace_id" >"$TMP/trace.json" || fail "could not fetch trace $trace_id"
names=$(jq -r '[.batches[].scopeSpans[].spans[].name] | unique | join(",")' "$TMP/trace.json")
for want in "POST /v1/chat/completions" vramgate.admit vramgate.load vramgate.runtime; do
  [[ ",$names," == *",$want,"* ]] || fail "trace $trace_id has the spans $names, not $want"
done
# The load is a child of the admit span of the request that caused it.
jq -e '[.batches[].scopeSpans[].spans[]] as $s | ($s[] | select(.name == "vramgate.admit") | .spanId) as $a |
  any($s[]; .name == "vramgate.load" and .parentSpanId == $a)' "$TMP/trace.json" >/dev/null ||
  fail "trace $trace_id: the load span is not a child of the admit span"
# Every trace of the run, not just this one: no prompt, no key.
ids=$(tempo_get "/api/search?q=$q_any&limit=100&start=$(($(date +%s) - 3600))&end=$(($(date +%s) + 60))" | jq -r '.traces[].traceID')
n=0
for id in $ids; do
  tempo_get "/api/traces/$id" >"$TMP/trace.json"
  for secret in "$PROMPT" "$KEY" "$MASTER" pong; do
    grep -qF "$secret" "$TMP/trace.json" && fail "trace $id holds request or response content ($secret)"
  done
  n=$((n + 1))
done
[ "$n" -ge 5 ] || fail "only $n traces in Tempo"
echo "trace $trace_id: $names; $n traces, none with a prompt, response or key"

check "tracing: Tempo is reachable only through its sidecar, which admits the orchestrator only"
got=$(tlsprobe tcp tempo 4318)
[[ $got == error:* ]] || fail "tempo:4318 is reachable from the control network: $got"
# Its leaf names tempo; the orchestrator checks the identity, not the name.
refused "traces:4318 without a client certificate" CERTIFICATE_REQUIRED "$(TLSPROBE_NAME=tempo tlsprobe http traces 4318)"
refused "traces:4318 with the litellm certificate" BAD_CERTIFICATE "$(TLSPROBE_NAME=tempo TLSPROBE_CERTS=litellm tlsprobe http traces 4318 /certs/litellm)"
[ "$(TLSPROBE_NET=tracing tlsprobe tcp tempo 3200)" = open ] || fail "tempo:3200 is not reachable on the tracing network (the positive control)"

check "tracing: requests go on while Tempo is down; Grafana queries it once it is back"
compose stop tempo >/dev/null 2>&1
expect 200 "$(edge POST /v1/chat/completions "$KEY" -H 'Content-Type: application/json' -d "$(chat_body chat)")" "chat with Tempo stopped"
compose start tempo >/dev/null 2>&1
for _ in $(seq 1 30); do
  [ "$(gapi -u "admin:$GRAFANA_PW" "$GRAFANA/api/datasources/uid/tempo/health")" = 200 ] && jq -e '.status == "OK"' "$TMP/body" >/dev/null && break
  sleep 1
done
jq -e '.status == "OK"' "$TMP/body" >/dev/null || fail "Grafana cannot query Tempo: $(head -c 300 "$TMP/body")"

check "alerting: Prometheus reaches Alertmanager, which delivers to the receiver (but not the watchdog)"
received() { docker logs "$RECEIVER" 2>/dev/null | jq -s --arg a "$1" '[.[].alerts[] | select(.labels.alertname == $a and .status == "firing")] | length'; }
for _ in $(seq 1 150); do
  [ "$(received VramgateComposeTest)" -ge 1 ] && [ "$(received VramgateNotificationsFailing)" -ge 1 ] && break
  sleep 1
done
[ "$(received VramgateComposeTest)" -ge 1 ] || fail "the receiver did not get VramgateComposeTest: $(docker logs "$RECEIVER" 2>&1 | tail -c 600)"
# Fired by Prometheus from Alertmanager's own metrics: the whole path.
[ "$(received VramgateNotificationsFailing)" -ge 1 ] ||
  fail "the receiver did not get Prometheus' VramgateNotificationsFailing: $(docker logs "$RECEIVER" 2>&1 | tail -c 600)"
[ "$(received VramgateWatchdog)" = 0 ] || fail "the watchdog reached the receiver (it is routed to none)"
am wget -q -T 5 -O - 'http://127.0.0.1:9093/api/v2/alerts?filter=alertname%3D%22VramgateWatchdog%22' >"$TMP/am-alerts"
jq -e 'length == 1' "$TMP/am-alerts" >/dev/null || fail "Alertmanager has no VramgateWatchdog from Prometheus: $(head -c 300 "$TMP/am-alerts")"
[ "$(promq 'up{job="alertmanager"}' | jq -r '.[0].value[1]')" = 1 ] || fail "Prometheus does not scrape Alertmanager: $(promq 'up')"
# Alertmanager reaches Prometheus' network only: not the control network's
# services, nor the orchestrator.
AM_CID=$(compose ps -q alertmanager)
for target in "vramgate 8090" "litellm 4443" "postgres 5432"; do
  if probe "$AM_CID" "nc -z -w 3 $target" >/dev/null 2>&1; then
    fail "Alertmanager reaches $target"
  fi
done

check "client allowlist: VRAMGATE_ALLOWED_CLIENTS refuses other sources with 403"
# This host's requests reach Caddy from the edge network's gateway.
VRAMGATE_ALLOWED_CLIENTS=192.0.2.0/24 compose up -d --wait --wait-timeout 120 caddy >/dev/null 2>&1 || fail "caddy with an allowlist did not start"
expect 403 "$(edge GET /v1/models "$KEY")" "a source outside VRAMGATE_ALLOWED_CLIENTS"
jq -e '.error.message == "client address not allowed"' "$TMP/body" >/dev/null || fail "allowlist refusal: $(head -c 300 "$TMP/body")"
# The edge subnet holds the gateway (docker network inspect does not show
# the gateway on every Docker version).
VRAMGATE_ALLOWED_CLIENTS="192.0.2.0/24 $VRAMGATE_EDGE_SUBNET" compose up -d --wait --wait-timeout 120 caddy >/dev/null 2>&1 ||
  fail "caddy with the edge subnet allowed did not start"
expect 200 "$(edge GET /v1/models "$KEY")" "a source in VRAMGATE_ALLOWED_CLIENTS ($VRAMGATE_EDGE_SUBNET)"
compose up -d --wait --wait-timeout 120 caddy >/dev/null 2>&1 || fail "caddy did not start with the default allowlist"
expect 200 "$(edge GET /v1/models "$KEY")" "the default allowlist"

check "restarts: Caddy and LiteLLM restarted outside compose rejoin their sidecars' namespaces"
# docker restart, as the restart policy does after a crash or an OOM kill:
# the component rejoins the namespace of its sidecar, which keeps running.
started() { docker inspect -f '{{.State.StartedAt}}' "$(compose ps -q "$1")"; }
sidecars_before="$(started caddy-sidecar) $(started litellm-sidecar)"
for svc in litellm caddy; do
  t0=$(date +%s)
  docker restart -t 5 "$(compose ps -q "$svc")" >/dev/null
  code=
  while [ "$(date +%s)" -lt $((t0 + 150)) ]; do
    code=$(edge GET /v1/models "$KEY" --max-time 5 2>/dev/null) && [ "$code" = 200 ] && break
    sleep 2
  done
  [ "$code" = 200 ] || fail "the edge did not answer 200 within 150 s of restarting $svc (last status $code)"
  echo "$svc restarted: the edge answers again after $(($(date +%s) - t0)) s"
done
[ "$(started caddy-sidecar) $(started litellm-sidecar)" = "$sidecars_before" ] || fail "a sidecar was restarted"

check "restarts: a sidecar restarted alone takes its component along (follow-sidecar.sh)"
# A restarted sidecar has a new network namespace; Caddy or LiteLLM is left
# in the old one until follow-sidecar.sh stops it (three missed checks, 10 s
# apart) and the restart policy starts it in the new one.
for svc in litellm caddy; do
  component_before=$(started "$svc")
  t0=$(date +%s)
  docker restart -t 5 "$(compose ps -q "$svc-sidecar")" >/dev/null
  code=
  while [ "$(date +%s)" -lt $((t0 + 240)) ]; do
    # The test publishes on ephemeral ports, which a restarted caddy
    # sidecar gets anew (a deployment's are fixed).
    if [ "$svc" = caddy ]; then
      EDGE=https://localhost:$(compose port caddy-sidecar 8443 | sed 's/.*://')
      ADMIN=http://$(compose port caddy-sidecar 4001)
      GRAFANA=http://$(compose port caddy-sidecar 13000)
    fi
    code=$(edge GET /v1/models "$KEY" --max-time 5 2>/dev/null) && [ "$code" = 200 ] && break
    sleep 2
  done
  [ "$code" = 200 ] || fail "the edge did not answer 200 within 240 s of restarting $svc-sidecar (last status $code)"
  [ "$(started "$svc")" != "$component_before" ] || fail "$svc was not restarted after its sidecar"
  # Into a file first: grep -q stops at the match, and with pipefail the
  # SIGPIPE of compose logs would fail the check.
  compose logs "$svc" >"$TMP/$svc.log" 2>&1
  grep -q "follow-sidecar: nothing has listened on 127.0.0.1:9901 for 3 checks" "$TMP/$svc.log" ||
    fail "$svc's log lacks follow-sidecar's message (restarts: $(docker inspect -f '{{.RestartCount}}' "$(compose ps -q "$svc")"))"
  echo "$svc-sidecar restarted: $svc followed, the edge answers again after $(($(date +%s) - t0)) s"
done

check "metrics: Prometheus scrapes on after its first leaf expired, on new connections, without a restart (design §13)"
# Prometheus reads its certificate files on every scrape and opens a new
# connection once they changed; the server checks the certificate at the
# handshake. A connection dialed after the first leaf expired, while every
# scrape succeeded, shows that it presented a rotated leaf.
for _ in $(seq 1 90); do
  dials=$(prom_dials)
  [ "${dials:-0}" -gt "$PROM_DIALS" ] && break
  sleep 1
done
[ "${dials:-0}" -gt "$PROM_DIALS" ] || fail "Prometheus dialed no new connection to vramgate within 90 s of its first leaf's expiry ($PROM_DIALS dials)"
first_end=$(date -d "$(openssl x509 -noout -enddate -in "$TMP/first/prometheus/current/cert.pem" | sed 's/^notAfter=//')" +%s)
for _ in $(seq 1 30); do
  last=$(promq 'timestamp(up{job="vramgate"})' | jq -r '.[0].value[1] // 0 | tonumber | floor')
  [ "$last" -gt "$((first_end + 15))" ] && break
  sleep 1
done
got=$(promq 'up{job="vramgate"}')
[ "$last" -gt "$((first_end + 15))" ] && [ "$(jq -r '.[0].value[1]' <<<"$got")" = 1 ] ||
  fail "no successful scrape since the first prometheus leaf expired (last at $last, expiry $first_end): $got"
# Every scrape since Prometheus started, the expiry included, succeeded,
# but for at most one per rotation of its leaf: Prometheus reads cert.pem
# and key.pem one after the other, so a scrape whose reads straddle the
# swap of current gets a certificate and a key that do not match, and the
# next one reads them again (design §6.2).
compose logs --no-color --no-log-prefix vramgate >"$TMP/vramgate.log" 2>&1
rotations=$(grep -c '"msg":"mtls_certificate_issued".*"service":"prometheus"' "$TMP/vramgate.log" || true)
failed=$(promq 'count_over_time(up{job="vramgate"}[15m]) - sum_over_time(up{job="vramgate"}[15m])' | jq -r '.[0].value[1] // "none"')
[ "$failed" != none ] && [ "$failed" -le "$rotations" ] || fail "$failed scrapes failed across $rotations rotations of Prometheus' leaf"
# Never two in a row: the scrape after a failed one succeeds.
got=$(promq 'max_over_time((max_over_time(up{job="vramgate"}[35s]) == bool 0)[15m:15s])')
[ "$(jq -r '.[0].value[1] // 1' <<<"$got")" = 0 ] || fail "two scrapes in a row failed: $got"
[ "$(docker inspect -f '{{.State.StartedAt}} {{.RestartCount}}' "$PROM_CID")" = "$PROM_STATE" ] ||
  fail "Prometheus was restarted ($PROM_STATE -> $(docker inspect -f '{{.State.StartedAt}} {{.RestartCount}}' "$PROM_CID"))"
# The orchestrator refused none of Prometheus' handshakes.
prom_ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"vramgate-test-$RUN_ID-control\").IPAddress}}" "$PROM_CID")
grep -F "TLS handshake error from $prom_ip:" "$TMP/vramgate.log" &&
  fail "vramgate refused a handshake of Prometheus: $(grep -F "TLS handshake error from $prom_ip:" "$TMP/vramgate.log" | head -c 300)"
echo "$((dials - PROM_DIALS)) new connections after the first prometheus leaf expired, $(promq 'count_over_time(up{job="vramgate"}[15m])' | jq -r '.[0].value[1]') scrapes, $failed failed across $rotations leaf rotations"

check "policy: every container of the stack and every runtime complies (docker inspect)"
# The document runtime among them (Docling's spec has no store mount).
expect 200 "$(edge POST /v1/ocr "$KEY_DOC" -H 'Content-Type: application/json' --data-binary "@$TMP/ocr.json")" "OCR before the policy check"
[ -n "$(docker ps -q --filter "label=vramgate.instance=$VRAMGATE_INSTANCE" --filter label=vramgate.model=fake-document)" ] || fail "no runtime container for fake-document"
go build -o "$TMP/policy" ./test/compose/policy
local_image="$VRAMGATE_IMAGE=$(docker image inspect -f '{{.Id}}' "$VRAMGATE_IMAGE")"
mapfile -t cids < <(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT"; docker ps -aq --filter "label=vramgate.instance=$VRAMGATE_INSTANCE")
runtimes=$(docker ps -aq --filter "label=vramgate.instance=$VRAMGATE_INSTANCE" | wc -l)
[ "${#cids[@]}" -ge 12 ] && [ "$runtimes" -ge 3 ] || fail "only ${#cids[@]} containers, $runtimes of them runtimes"
docker inspect "${cids[@]}" >"$TMP/inspect.json"
"$TMP/policy" -local "$local_image" "$TMP/inspect.json" || fail "the running containers break the policy"
# Negative controls: a container created as Docker's defaults make it (never
# started; the run's label, so teardown removes it if this fails), and the
# orchestrator's own inspect output with each dangerous setting.
docker create --name "$PROJECT-noncompliant" --label "vramgate.instance=$VRAMGATE_INSTANCE" "$PROBE_IMAGE" >/dev/null
docker inspect "$PROJECT-noncompliant" >"$TMP/noncompliant.json"
docker rm -f "$PROJECT-noncompliant" >/dev/null
if "$TMP/policy" -local "$local_image" "$TMP/noncompliant.json" >"$TMP/policy.out"; then
  fail "the policy passed a container with Docker's defaults"
fi
for rule in user read-only cap-drop no-new-privileges pids-limit memory-limit; do
  grep -q "^$PROJECT-noncompliant: $rule: " "$TMP/policy.out" || fail "the policy missed $rule on the default container: $(cat "$TMP/policy.out")"
done
vramgate_json=$(docker inspect "$VRAMGATE_CID")
# Each setting breaks its own rule, on the orchestrator as it is (its
# exceptions included).
while read -r rule mutation; do
  jq ".[0].HostConfig.$mutation" <<<"$vramgate_json" >"$TMP/mutated.json"
  if "$TMP/policy" -local "$local_image" "$TMP/mutated.json" >"$TMP/policy.out"; then
    fail "the policy passed the orchestrator with HostConfig.$mutation"
  fi
  grep -q ": $rule: " "$TMP/policy.out" || fail "HostConfig.$mutation did not break $rule: $(cat "$TMP/policy.out")"
done <<'MUTATIONS'
privileged Privileged = true
cap-add CapAdd = ["SYS_ADMIN"]
host-network NetworkMode = "host"
read-only ReadonlyRootfs = false
MUTATIONS
# The host PID namespace is the orchestrator's alone: under another service
# name, the same container breaks host-pid.
jq '.[0].HostConfig.PidMode = "host" | .[0].Config.Labels["com.docker.compose.service"] = "vramgate-copy"' <<<"$vramgate_json" >"$TMP/mutated.json"
if "$TMP/policy" -local "$local_image" "$TMP/mutated.json" >"$TMP/policy.out"; then
  fail "the policy passed another service in the host PID namespace"
fi
grep -q ": host-pid: " "$TMP/policy.out" || fail "PidMode host on another service did not break host-pid: $(cat "$TMP/policy.out")"
jq '.[0].Config.Image = "vramgate:latest"' <<<"$vramgate_json" >"$TMP/mutated.json"
if "$TMP/policy" -local "$local_image" "$TMP/mutated.json" >/dev/null; then
  fail "the policy passed an image pinned neither by digest nor as the local build"
fi

echo "compose test: OK"
