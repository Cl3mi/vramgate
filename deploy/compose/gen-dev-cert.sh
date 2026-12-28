#!/usr/bin/env bash
# Generates a self-signed TLS certificate for the dev profile: cert.pem and
# key.pem in DIR (default: tls/ next to this script), ECDSA P-256, valid for
# localhost and 127.0.0.1 for 365 days. Existing files are never replaced
# (DIR may hold the company certificate).
#
# Caddy (its own uid, VRAMGATE_CADDY_UID) reads the files through
# single-file bind mounts, so they are 0644 inside a 0700 directory, like the
# secrets.
#
#	usage: gen-dev-cert.sh [DIR]
set -euo pipefail

dir=${1:-$(dirname "$0")/tls}
command -v openssl >/dev/null || { echo "missing: openssl" >&2; exit 1; }
if [ -e "$dir/cert.pem" ] || [ -e "$dir/key.pem" ]; then
  echo "$dir already holds cert.pem or key.pem; remove them first" >&2
  exit 1
fi
mkdir -p "$dir"
chmod 0700 "$dir"
(umask 077 && openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -subj /CN=localhost -addext subjectAltName=DNS:localhost,IP:127.0.0.1 -days 365 \
  -keyout "$dir/key.pem" -out "$dir/cert.pem" 2>/dev/null)
chmod 0644 "$dir/cert.pem" "$dir/key.pem"
echo "wrote $dir/cert.pem and $dir/key.pem"
