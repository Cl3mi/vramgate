#!/usr/bin/env bash
# Acceptance test of the prod profile on its hardware, for the two
# assumptions of design §13 that no test on the dev GPU can settle:
#
#   1. vLLM sleep mode works for the prod models in the pinned vLLM: every
#      model with standby_mib answers, goes to sleep (models standby) and
#      frees most of its VRAM, and wakes on the next request, faster than its
#      cold load.
#   2. Several vLLM instances share one GPU with their computed
#      --gpu-memory-utilization: all of them ready at once, each answering,
#      within the GPU's memory.
#
# It also restarts the gateway with a model asleep: the sleeping runtime is
# adopted, not reloaded, and the next request wakes it.
#
# It pulls the catalog's models and runtime images (for catalog/prod.yaml
# about 70 GB of weights and 30 GB of images), serves them in host mode as
# make e2e-gpu does, and writes the figures to $DATA/prod-acceptance.txt
# for design §13. Nothing else may use the GPU meanwhile: the VRAM checks
# read nvidia-smi's total.
#
# Settings (environment): CATALOG (catalog/prod.yaml), DATA (.data-prod),
# GPU_INDEX (0), SKIP_PULL=1 (the models and images are there already),
# DRYRUN=1 (fake runtimes that hold no VRAM: the VRAM figures are reported,
# not checked). test/e2e/prod-gpu-dryrun.sh runs it that way on any NVIDIA
# GPU.
#
#	usage: test/e2e/prod-gpu.sh      (make e2e-prod-gpu)
set -euo pipefail
cd "$(dirname "$0")/../.."

for c in curl jq docker nvidia-smi; do command -v "$c" >/dev/null || { echo "missing: $c" >&2; exit 1; }; done

BIN=./bin/vramgate
CATALOG=${CATALOG:-catalog/prod.yaml}
DATA=$(realpath -m "${DATA:-.data-prod}")
GPU_INDEX=${GPU_INDEX:-0}
STORE=$DATA/models
STATE=$DATA/prod-state.json
SOCK=$DATA/admin.sock
ADDR=127.0.0.1:18092
INSTANCE=prod-acceptance
REPORT=$DATA/prod-acceptance.txt
PID=

fail() { echo "FAIL: $*" >&2; exit 1; }
check() { echo "--- $*"; }
now() { date +%s%N; }
secs() { echo "$(( ($(now) - $1) / 1000000000 ))"; }

make build >/dev/null
mkdir -p "$STORE"
if [ "${SKIP_PULL:-}" != 1 ]; then
  check "pull the models and the runtime images of $CATALOG"
  "$BIN" models pull --catalog "$CATALOG" --store "$STORE" --all
  sed -n 's/^ *image: *//p' "$CATALOG" | sort -u | xargs -n1 docker pull -q
fi
rm -f "$STATE"

status() { curl -fsS --max-time 10 --unix-socket "$SOCK" http://admin/v1/status; }
field() { status | jq -r --arg m "$1" --arg f "$2" '.models[] | select(.id == $m) | .[$f]'; }
gpu_used() { nvidia-smi -i "$GPU_INDEX" --query-gpu=memory.used --format=csv,noheader,nounits | tr -d ' '; }
gpu_total() { nvidia-smi -i "$GPU_INDEX" --query-gpu=memory.total --format=csv,noheader,nounits | tr -d ' '; }
# until_phase MODEL PHASE SECONDS
until_phase() {
  local deadline=$((SECONDS + $3))
  while [ "$(field "$1" phase)" != "$2" ]; do
    [ "$SECONDS" -lt "$deadline" ] || fail "$1 is $(field "$1" phase) after $3 s, want $2 ($(field "$1" reason))"
    sleep 1
  done
}
# chat MODEL: one completion, which loads or wakes the model; fails on an
# empty answer. A text prompt suits the OCR model too.
chat() {
  curl -fsS --max-time 1800 "http://$ADDR/v1/chat/completions" -H 'Content-Type: application/json' \
    -d "$(jq -nc --arg m "$1" '{model: $m, max_tokens: 8, messages: [{role: "user", content: "Reply with the single word: pong"}]}')" |
    jq -e '.choices[0].message.content | length > 0' >/dev/null || fail "$1 gave no answer"
}

cleanup() {
  if [ -n "$PID" ]; then
    "$BIN" models deactivate --all --timeout 5m --admin-socket "$SOCK" >/dev/null 2>&1 || true
    kill -TERM "$PID" 2>/dev/null || true
    wait "$PID" 2>/dev/null || true
  fi
}
trap cleanup EXIT

serve() {
  "$BIN" serve --catalog "$CATALOG" --store "$STORE" --state "$STATE" --admin-socket "$SOCK" \
    --instance "$INSTANCE" --listen "$ADDR" --gpu-index "$GPU_INDEX" &
  PID=$!
  for _ in $(seq 1 100); do curl -fsS "http://$ADDR/healthz" >/dev/null 2>&1 && break; sleep 0.2; done
  curl -fsS "http://$ADDR/healthz" >/dev/null || fail "serve did not come up on $ADDR"
}

check "serve $CATALOG on GPU $GPU_INDEX"
serve
mapfile -t MODELS < <(status | jq -r '.models[] | select(.standby_mib > 0) | .id')
[ "${#MODELS[@]}" -ge 1 ] || fail "$CATALOG has no model with standby_mib"
gpu=$(nvidia-smi -i "$GPU_INDEX" --query-gpu=name,driver_version --format=csv,noheader)
{
  echo "vramgate prod acceptance, $(date -u +%FT%TZ), $(git describe --always --dirty 2>/dev/null || echo unknown)"
  echo "GPU $GPU_INDEX: $gpu, $(gpu_total) MiB; catalog $CATALOG; budget $(status | jq .budget_mib) MiB${DRYRUN:+; DRYRUN (fake runtimes, VRAM not checked)}"
  sed -n 's/^ *image: *\(vllm[^ ]*\).*/vLLM image: \1/p' "$CATALOG" | sort -u
  printf '%-32s %10s %7s %6s %24s\n' model "cold load" sleep wake "GPU MiB awake→asleep"
} >"$REPORT"

declare -A COLD
for m in "${MODELS[@]}"; do
  check "sleep mode: $m loads, sleeps, wakes (design §13, assumption 1)"
  t=$(now)
  chat "$m"
  cold=$(secs "$t")
  [ "$(field "$m" phase)" = ready ] || fail "$m is $(field "$m" phase) after its first answer"
  awake=$(gpu_used)
  t=$(now)
  "$BIN" models standby --admin-socket "$SOCK" "$m" >/dev/null
  until_phase "$m" sleeping 600
  slept=$(secs "$t")
  asleep=$(gpu_used)
  standby=$(field "$m" standby_mib) need=$(field "$m" need_mib)
  [ "$(field "$m" reserved_mib)" = "$standby" ] || fail "$m asleep reserves $(field "$m" reserved_mib) MiB, want its standby_mib $standby"
  # Sleep level 1 offloads the weights and drops the KV cache: at least half
  # of what the model holds beyond standby_mib must be free again.
  if [ -z "${DRYRUN:-}" ] && [ $((awake - asleep)) -lt $(((need - standby) / 2)) ]; then
    fail "$m freed $((awake - asleep)) MiB going to sleep (GPU $awake -> $asleep MiB), want at least $(((need - standby) / 2)) of its $((need - standby))"
  fi
  t=$(now)
  chat "$m"
  wake=$(secs "$t")
  [ "$(field "$m" phase)" = ready ] || fail "$m is $(field "$m" phase) after waking"
  [ "$wake" -le "$cold" ] || fail "$m took $wake s to wake, longer than its cold load ($cold s)"
  printf '%-32s %8s s %5s s %4s s %13s → %s (standby %s)\n' "$m" "$cold" "$slept" "$wake" "$awake" "$asleep" "$standby" | tee -a "$REPORT"
  COLD[$m]=$cold
done

m=${MODELS[0]}
check "a restart adopts $m asleep, and a request wakes it"
"$BIN" models standby --admin-socket "$SOCK" "$m" >/dev/null
until_phase "$m" sleeping 600
container=$(docker ps -q --filter "label=vramgate.instance=$INSTANCE" --filter "label=vramgate.model=$m")
[ -n "$container" ] || fail "no runtime container of $m"
kill -TERM "$PID"
wait "$PID" || true
serve
until_phase "$m" sleeping 30
[ "$(field "$m" reserved_mib)" = "$(field "$m" standby_mib)" ] || fail "$m adopted asleep reserves $(field "$m" reserved_mib) MiB, want its standby_mib"
t=$(now)
chat "$m"
wake=$(secs "$t")
[ "$(docker ps -q --filter "label=vramgate.instance=$INSTANCE" --filter "label=vramgate.model=$m")" = "$container" ] ||
  fail "$m was reloaded after the restart, not woken"
[ "$wake" -le "${COLD[$m]}" ] || fail "$m took $wake s to wake after the restart, longer than its cold load (${COLD[$m]} s)"
echo "restart with $m asleep: adopted asleep, woke in $wake s (cold load ${COLD[$m]} s)" | tee -a "$REPORT"

if [ "${#MODELS[@]}" -ge 2 ]; then
  check "several vLLM instances on one GPU, all ready at once (design §13, assumption 2)"
  pids=()
  for m in "${MODELS[@]}"; do chat "$m" & pids+=("$!"); done
  for p in "${pids[@]}"; do wait "$p" || fail "a concurrent request failed"; done
  for m in "${MODELS[@]}"; do
    [ "$(field "$m" phase)" = ready ] || fail "$m is $(field "$m" phase), not ready next to the others"
  done
  used=$(gpu_used) total=$(gpu_total)
  [ "$used" -le "$total" ] || fail "GPU memory $used of $total MiB"
  echo "all ${#MODELS[@]} vLLM models ready at once, each answered; GPU $used of $total MiB used" | tee -a "$REPORT"
else
  echo "only one model with standby_mib: assumption 2 not tested" | tee -a "$REPORT"
fi

check "full stop"
"$BIN" models deactivate --all --timeout 10m --admin-socket "$SOCK" >/dev/null
for _ in $(seq 1 300); do
  [ -z "$(docker ps -aq --filter "label=vramgate.instance=$INSTANCE")" ] && break
  sleep 1
done
kill -TERM "$PID"
wait "$PID" || true
PID=
[ -z "$(docker ps -aq --filter "label=vramgate.instance=$INSTANCE")" ] || fail "leftover runtime containers"
rm -f "$STATE"

echo
cat "$REPORT"
echo "prod acceptance: OK (report: $REPORT)"
