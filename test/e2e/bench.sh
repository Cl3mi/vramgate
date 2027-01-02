#!/usr/bin/env bash
# Benchmarks the dev profile on the real GPU: serves the dev catalog (plain
# listener, no key), runs the in-process gateway-overhead benchmark, then
# `vramgate bench --disruptive` against the gateway, and writes the report to
# docs/benchmarks/dev-gtx1660s.json. The README's and the reference's
# generated tables are updated from it. Skips are fine (the dev catalog has
# no model with standby_mib, embed is locked, most aliases have no second
# model); a failed measurement is not.
set -euo pipefail
cd "$(dirname "$0")/../.."

for c in curl jq docker go; do command -v "$c" >/dev/null || { echo "missing: $c" >&2; exit 1; }; done

BIN=./bin/vramgate
CATALOG=catalog/dev.yaml
DATA=./.data
STORE=$DATA/models
STATE=$DATA/bench-state.json
SOCK=$DATA/bench-admin.sock
OUT=$DATA/bench
ADDR=127.0.0.1:18091
INSTANCE=bench
REPORT=docs/benchmarks/dev-gtx1660s.json
PID=

make build
"$BIN" models pull --catalog "$CATALOG" --store "$STORE" --all
sed -n 's/^ *image: *//p' "$CATALOG" | sort -u | while read -r image; do
  docker image inspect "$image" >/dev/null 2>&1 || docker pull -q "$image"
done
rm -f "$STATE"
mkdir -p "$OUT"

echo "--- gateway overhead (in-process)"
go test -run '^$' -bench GatewayOverhead -count 6 ./test/integration | tee "$OUT/overhead.txt"

cleanup() {
  if [ -n "$PID" ]; then
    "$BIN" models deactivate --all --admin-socket "$SOCK" >/dev/null 2>&1 || true
    sleep 2
    kill -TERM "$PID" 2>/dev/null || true
    wait "$PID" 2>/dev/null || true
  fi
}
trap cleanup EXIT

"$BIN" serve --catalog "$CATALOG" --store "$STORE" --state "$STATE" --admin-socket "$SOCK" \
  --instance "$INSTANCE" --listen "$ADDR" &
PID=$!
for _ in $(seq 1 100); do
  curl -fsS "http://$ADDR/healthz" >/dev/null 2>&1 && break
  sleep 0.2
done
curl -fsS "http://$ADDR/healthz" >/dev/null || { echo "server did not come up on $ADDR" >&2; exit 1; }

echo "--- vramgate bench --disruptive"
status=0
"$BIN" bench --url "http://$ADDR" --admin-socket "$SOCK" --catalog "$CATALOG" \
  --disruptive --yes --overhead "$OUT/overhead.txt" --out "$OUT" >/dev/null || status=$?
[ "$status" -le 1 ] || exit "$status"
json=$(ls -t "$OUT"/bench-*.json | head -1)
# Exit 1 is fine for skips only: not for a failed measurement, and not for a
# run that ended early.
if jq -e '.error // empty' "$json" >/dev/null; then
  echo "the bench ended early: $(jq -r .error "$json")" >&2
  exit 1
fi
if jq -e '[.skipped[] | select(.reason | startswith("failed"))] | length > 0' "$json" >/dev/null; then
  jq -r '.skipped[] | select(.reason | startswith("failed")) | "\(.name) \(.model): \(.reason)"' "$json" >&2
  exit 1
fi

cp "$json" "$REPORT"
"$BIN" bench report --update README.md --update docs/reference.md "$REPORT"
"$BIN" bench report "$REPORT"
echo "--- wrote $REPORT and updated the tables in README.md and docs/reference.md"
