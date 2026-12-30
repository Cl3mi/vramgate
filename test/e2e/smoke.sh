#!/usr/bin/env bash
# Real-GPU smoke test for the dev profile: pulls the dev models, serves them
# side by side within the VRAM budget, checks streaming, learned VRAM, an
# alias swap, adoption of running runtimes across a restart, one real request
# per modality (embeddings, rerank, transcription, OCR, document OCR), the
# route allowlist,
# and a full stop.
set -euo pipefail
cd "$(dirname "$0")/../.."

for c in curl jq docker base64 magick; do command -v "$c" >/dev/null || { echo "missing: $c" >&2; exit 1; }; done
if command -v espeak-ng >/dev/null; then
  TTS=espeak-ng
elif command -v pico2wave >/dev/null; then
  TTS=pico2wave
else
  echo "missing: espeak-ng or pico2wave (generates the speech for the transcription check)" >&2
  exit 1
fi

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
EMBED=bge-small-en-v1.5
RERANK=ms-marco-minilm-l6-v2
ASR=whisper-small
VL=qwen2.5-vl-3b-instruct
DOC=docling-1.39
PID=

make build
"$BIN" models pull --catalog "$CATALOG" --store "$STORE" --all
# Pull the runtime images up front: a first request that has to wait for a
# multi-GB image pull can outlast its queue timeout.
sed -n 's/^ *image: *//p' "$CATALOG" | sort -u | xargs -n1 docker pull -q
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

echo "--- endpoints outside the route table are a 404"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "http://$ADDR/v1/models/x" \
  -H 'Content-Type: application/json' -d '{"model":"chat"}')
[ "$code" = 404 ] || { echo "POST /v1/models/x answered $code, want 404" >&2; exit 1; }

# The modality checks below call the catalog aliases. Next to $SMALL
# (1024 MiB reserved) they hold embed and rerank (1024 MiB each), then asr
# (1536 MiB), then ocr (4096 MiB), then document (2560 MiB): models are
# deactivated once checked, so the 5632 MiB budget of the 6 GB card is never
# short.
echo "--- embeddings"
curl -fsS --max-time 300 "http://$ADDR/v1/embeddings" -H 'Content-Type: application/json' \
  -d '{"model":"embed","input":"vramgate packs models into GPU memory"}' \
  | jq -e '.data[0].embedding | length == 384' >/dev/null

echo "--- rerank"
curl -fsS --max-time 300 "http://$ADDR/v1/rerank" -H 'Content-Type: application/json' \
  -d '{"model":"rerank","query":"What is the capital of France?","documents":["Berlin is the capital of Germany.","Paris is the capital of France.","Bananas are rich in potassium."]}' \
  | jq -e '.results[0].index == 1' >/dev/null
# 40 documents (more than TEI's default batch size of 32), one longer than 512 tokens
LONG=$(printf 'Paris is a large city with many old streets and bridges. %.0s' $(seq 1 120))
jq -n --arg long "$LONG" '{model:"rerank",query:"What is the capital of France?",
  documents:([range(0;39)|"Filler document number \(.) about bananas and potassium."] + [$long])}' \
  | curl -fsS --max-time 300 "http://$ADDR/v1/rerank" -H 'Content-Type: application/json' -d @- \
  | jq -e '(.results | length == 40) and .results[0].index == 39' >/dev/null
admin deactivate "$EMBED" "$RERANK"

echo "--- transcription ($TTS)"
WAV=$DATA/smoke-speech.wav
if [ "$TTS" = espeak-ng ]; then
  espeak-ng -w "$WAV" "Hello world. The weather is nice today."
else
  pico2wave -w "$WAV" "Hello world. The weather is nice today."
fi
text=$(curl -fsS --max-time 600 "http://$ADDR/v1/audio/transcriptions" \
  -F "file=@$WAV" -F model=asr -F response_format=json | jq -r .text)
echo "transcript: $text"
grep -qi weather <<<"$text" || { echo "transcript lacks \"weather\"" >&2; exit 1; }
admin deactivate "$ASR"

echo "--- OCR"
PNG=$DATA/smoke-ocr.png
magick -size 640x160 xc:white -fill black -pointsize 48 -gravity center -annotate 0 'VRAMGATE OCR 4711' "$PNG"
jq -n --arg img "data:image/png;base64,$(base64 -w0 "$PNG")" '{model: "ocr", max_tokens: 32, messages: [{role: "user", content: [
  {type: "text", text: "Read the text in this image. Reply with the text only."},
  {type: "image_url", image_url: {url: $img}}]}]}' >"$DATA/smoke-ocr.json"
answer=$(curl -fsS --max-time 600 "http://$ADDR/v1/chat/completions" -H 'Content-Type: application/json' \
  --data-binary "@$DATA/smoke-ocr.json" | jq -r '.choices[0].message.content')
echo "OCR answer: $answer"
# The small VL model misreads the made-up word now and then ("V RAMGATE",
# "Vramidgate"): the number and "OCR", which it cannot guess, show that it
# read the image; the word is only reported.
flat=$(tr -d '[:space:]' <<<"$answer")
if ! grep -q 4711 <<<"$flat" || ! grep -qi OCR <<<"$flat"; then
  echo "OCR answer lacks 4711 or OCR" >&2
  exit 1
fi
grep -qi VRAMGATE <<<"$flat" || echo "note: the model misread VRAMGATE"
admin status
admin deactivate "$VL"
rm -f "$WAV" "$PNG" "$DATA/smoke-ocr.json"

echo "--- document OCR (Docling): a born-digital page and a scanned table"
test/docpdf/request.sh "$DATA" document
curl -fsS --max-time 900 "http://$ADDR/v1/ocr" -H 'Content-Type: application/json' \
  --data-binary "@$DATA/ocr.json" >"$DATA/smoke-doc.json"
test/docpdf/verify.sh "$DATA/smoke-doc.json"
admin status
admin deactivate "$DOC"
rm -f "$DATA/ocr.json" "$DATA/smoke-doc.json"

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
