#!/usr/bin/env bash
# Checks the CA settings before ca init and renew-intermediate (README.md,
# Setup step 6), on this host, where symbolic links resolve as Docker will
# resolve the mount sources:
#   - VRAMGATE_CA_ROOT is not VRAMGATE_DATA, inside it or holding it: the
#     orchestrator mounts the whole data directory (the ca tool's --data-dir
#     sees only the paths, not the host's links);
#   - VRAMGATE_CA_UID and VRAMGATE_CA_GID differ from VRAMGATE_UID and
#     VRAMGATE_GID: the root key directory is the ca tool's alone.
# Each setting comes from the environment, else from .env next to this
# script (as Compose reads them). Exits 1 with the reason.
#
#	usage: check-ca-settings.sh
set -euo pipefail

env_file=$(dirname "$0")/.env

setting() {
  local value=${!1:-}
  if [ -z "$value" ] && [ -f "$env_file" ]; then
    value=$(sed -n "s/^$1=//p" "$env_file" | tail -n 1)
    value=${value%\"} value=${value#\"}
  fi
  [ -n "$value" ] || { echo "check-ca-settings: $1 is not set (environment or $env_file)" >&2; exit 1; }
  printf '%s' "$value"
}

# inside A B: A is B or lies inside it (both resolved).
inside() { [ "$1" = "$2" ] || [[ $1 == "$2"/* ]]; }

data=$(setting VRAMGATE_DATA)
root=$(setting VRAMGATE_CA_ROOT)
uid=$(setting VRAMGATE_UID)
gid=$(setting VRAMGATE_GID)
ca_uid=$(setting VRAMGATE_CA_UID)
ca_gid=$(setting VRAMGATE_CA_GID)
data=$(realpath -m "$data")
root=$(realpath -m "$root")
if inside "$root" "$data"; then
  echo "check-ca-settings: VRAMGATE_CA_ROOT ($root) is in VRAMGATE_DATA ($data), which the orchestrator mounts; put it outside" >&2
  exit 1
fi
if inside "$data" "$root"; then
  echo "check-ca-settings: VRAMGATE_DATA ($data) is in VRAMGATE_CA_ROOT ($root); keep them apart" >&2
  exit 1
fi
if [ "$ca_uid" = "$uid" ] || [ "$ca_gid" = "$gid" ]; then
  echo "check-ca-settings: VRAMGATE_CA_UID/GID ($ca_uid:$ca_gid) must differ from VRAMGATE_UID/GID ($uid:$gid): the vramgate-ca account (README.md, Setup step 1)" >&2
  exit 1
fi
