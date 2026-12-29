#!/usr/bin/env bash
# Dry run of the prod acceptance test (test/e2e/prod-gpu.sh) on any NVIDIA
# GPU, without vLLM: two vLLM catalog entries with standby_mib served by the
# fake runtime (test/fakeruntime), which sleeps and wakes like vLLM's sleep
# mode but holds no VRAM. It exercises the script, the vLLM adapter and the
# scheduler's sleep and wake against the real Docker daemon and nvidia-smi;
# what only real vLLM on the prod GPU can show (design §13) stays for
# make e2e-prod-gpu there.
#
# The fake is pushed to a throwaway registry on a free loopback port (the
# catalog pins images by digest), its weights are seeded without network
# (test/compose/seed), and everything is removed on exit.
#
#	usage: test/e2e/prod-gpu-dryrun.sh      (make e2e-prod-gpu-dryrun)
set -euo pipefail
cd "$(dirname "$0")/../.."

for c in curl jq docker nvidia-smi go; do command -v "$c" >/dev/null || { echo "missing: $c" >&2; exit 1; }; done

RUN_ID=$(openssl rand -hex 4)
REGISTRY=vramgate-prod-dryrun-$RUN_ID-registry
# The compose test's registry image (test/compose/run.sh).
REGISTRY_IMAGE=$(sed -n 's/^REGISTRY_IMAGE=//p' test/compose/run.sh)
[ -n "$REGISTRY_IMAGE" ] || { echo "no REGISTRY_IMAGE in test/compose/run.sh" >&2; exit 1; }
TMP=$(mktemp -d)
FAKE=

cleanup() {
  docker rm -fv "$REGISTRY" >/dev/null 2>&1 || true
  [ -z "$FAKE" ] || docker image rm "$FAKE" >/dev/null 2>&1 || true
  rm -rf "$TMP"
}
trap cleanup EXIT

docker run -d --name "$REGISTRY" -p 127.0.0.1::5000 "$REGISTRY_IMAGE" >/dev/null
addr=$(docker port "$REGISTRY" 5000/tcp | grep -m1 '^127\.0\.0\.1:')
FAKE=$addr/vramgate-fakeruntime:prod-dryrun-$RUN_ID
docker buildx build -q --load -f test/fakeruntime/Dockerfile -t "$FAKE" . >/dev/null
for _ in $(seq 1 50); do curl -fsS "http://$addr/v2/" >/dev/null 2>&1 && break; sleep 0.2; done
digest=$(docker push "$FAKE" | sed -n 's/.*digest: \(sha256:[0-9a-f]\{64\}\).*/\1/p')
[ -n "$digest" ] || { echo "no digest from docker push $FAKE" >&2; exit 1; }

# A chat and an OCR model on the vLLM adapter, as in catalog/prod.yaml, at
# a size that fits next to each other on a 6 GB card. Loads take 3 s, wakes
# 200 ms, so a wake is faster than a cold load as with vLLM.
cat >"$TMP/catalog.yaml" <<EOF
version: 1
aliases:
  chat: fake-vllm-chat
  ocr: fake-vllm-ocr
models:
$(for m in chat:chat:1 ocr:ocr:2; do
  IFS=: read -r name modality rev <<<"$m"
  cat <<ENTRY
  - id: fake-vllm-$name
    modality: $modality
    runtime: vllm
    image: ${FAKE%:*}@$digest
    source:
      repo: vramgate-test/fake-vllm-$name
      revision: $(printf '%040d' "$rev")
      include: [config.json, tokenizer.json, model.safetensors]
    vram_estimate_mib: 1024
    standby_mib: 128
    args: [FAKE_LOAD_DELAY=3s, FAKE_WAKE_DELAY=200ms]
    load_timeout: 2m
ENTRY
done)
EOF
go run ./test/compose/seed --catalog "$TMP/catalog.yaml" --store "$TMP/data/models"
CATALOG=$TMP/catalog.yaml DATA=$TMP/data SKIP_PULL=1 DRYRUN=1 test/e2e/prod-gpu.sh
