#!/usr/bin/env bash
# Checks the Prometheus configuration of the compose stack with promtool from
# the pinned Prometheus image (the one compose.yaml runs): check config
# (prometheus.yml and the rule file it loads), check rules, and test rules
# (the alert unit tests in rules_test.yml). The container has no network and
# sees only these three files, empty stand-ins for the certificate files
# that prometheus.yml names (check config requires them to exist) and a
# tmpfs for the test storage of test rules. Then amtool from the pinned
# Alertmanager image checks alertmanager.yml the same way.
# Run by make compose-test and CI (make prometheus-check).
#
#	usage: test/compose/promtool.sh
set -euo pipefail
cd "$(dirname "$0")/../.."

dir=deploy/compose/prometheus
# The image of the prometheus service, read from compose.yaml so the two never drift.
image=$(sed -n 's/^ *image: *\(prom\/prometheus:[^ ]*\) *$/\1/p' deploy/compose/compose.yaml)
[[ $image =~ ^prom/prometheus:v[0-9.]+@sha256:[0-9a-f]{64}$ ]] || { echo "promtool.sh: no pinned prom/prometheus image in compose.yaml ($image)" >&2; exit 1; }
am_image=$(sed -n 's/^ *image: *\(prom\/alertmanager:[^ ]*\) *$/\1/p' deploy/compose/compose.yaml)
[[ $am_image =~ ^prom/alertmanager:v[0-9.]+@sha256:[0-9a-f]{64}$ ]] || { echo "promtool.sh: no pinned prom/alertmanager image in compose.yaml ($am_image)" >&2; exit 1; }

certs=$(mktemp -d)
trap 'rm -rf "$certs"' EXIT
mkdir "$certs/current"
touch "$certs/current/ca.pem" "$certs/current/cert.pem" "$certs/current/key.pem"
chmod -R a+rX "$certs"

promtool() {
  docker run --rm --network none --read-only --tmpfs /tmp --cap-drop ALL --security-opt no-new-privileges --user 65534:65534 \
    -v "$PWD/$dir/prometheus.yml:/etc/prometheus/prometheus.yml:ro" \
    -v "$PWD/$dir/rules.yml:/etc/prometheus/rules.yml:ro" \
    -v "$PWD/$dir/rules_test.yml:/etc/prometheus/rules_test.yml:ro" \
    -v "$certs:/certs:ro" -w /etc/prometheus --entrypoint promtool "$image" "$@"
}

# --lint-fatal: a lint finding (duplicate rules, a scrape interval too long
# for the staleness window) fails as well.
promtool check config --lint=all --lint-fatal prometheus.yml
promtool check rules --lint=all --lint-fatal rules.yml
promtool test rules rules_test.yml
docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges --user 65534:65534 \
  -v "$PWD/deploy/compose/alertmanager/alertmanager.yml:/etc/alertmanager/alertmanager.yml:ro" \
  --entrypoint amtool "$am_image" check-config /etc/alertmanager/alertmanager.yml
