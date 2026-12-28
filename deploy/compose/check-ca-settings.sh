#!/usr/bin/env bash
# Checks the CA settings before ca init and renew-intermediate (README.md,
# Setup step 6), on this host, where symbolic links resolve as Docker will
# resolve the mount sources:
#   - VRAMGATE_CA_ROOT is not VRAMGATE_DATA, inside it or holding it: the
#     orchestrator mounts the whole data directory (the ca tool's --data-dir
#     sees only the paths, not the host's links);
#   - VRAMGATE_PROMETHEUS_DATA is not VRAMGATE_DATA, inside it or holding
#     it: Prometheus runs as the orchestrator's account, and inside the data
#     directory the orchestrator would mount its TSDB and walk it in the
#     root-key scan;
#   - VRAMGATE_CA_UID and VRAMGATE_CA_GID differ from VRAMGATE_UID and
#     VRAMGATE_GID: the root key directory is the ca tool's alone;
#   - the accounts of Caddy, LiteLLM and the socket proxy
#     (VRAMGATE_CADDY_UID/GID, VRAMGATE_LITELLM_UID/GID,
#     VRAMGATE_DOCKER_PROXY_UID/GID, defaults 64180-64182) are their own:
#     their uids differ from each other, from the orchestrator's, the ca
#     tool's, root, Postgres' 70, Grafana's 472 and nobody (65534, also the
#     runtimes'); their gids from each other, the orchestrator's, the ca
#     tool's, root and DOCKER_GID; and no such uid is a login account of this
#     host. A host process of a container's uid can read its environment
#     (LiteLLM's holds the master key) and files through /proc.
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
  [ -n "$value" ] || value=${2:-}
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
prom=$(setting VRAMGATE_PROMETHEUS_DATA)
data=$(realpath -m "$data")
root=$(realpath -m "$root")
prom=$(realpath -m "$prom")
if inside "$root" "$data"; then
  echo "check-ca-settings: VRAMGATE_CA_ROOT ($root) is in VRAMGATE_DATA ($data), which the orchestrator mounts; put it outside" >&2
  exit 1
fi
if inside "$data" "$root"; then
  echo "check-ca-settings: VRAMGATE_DATA ($data) is in VRAMGATE_CA_ROOT ($root); keep them apart" >&2
  exit 1
fi
if inside "$prom" "$data" || inside "$data" "$prom"; then
  echo "check-ca-settings: VRAMGATE_PROMETHEUS_DATA ($prom) and VRAMGATE_DATA ($data) overlap: put Prometheus' storage outside the data directory (README.md, Setup step 1)" >&2
  exit 1
fi
if inside "$prom" "$root" || inside "$root" "$prom"; then
  echo "check-ca-settings: VRAMGATE_PROMETHEUS_DATA ($prom) and VRAMGATE_CA_ROOT ($root) overlap; keep them apart" >&2
  exit 1
fi
if [ "$ca_uid" = "$uid" ] || [ "$ca_gid" = "$gid" ]; then
  echo "check-ca-settings: VRAMGATE_CA_UID/GID ($ca_uid:$ca_gid) must differ from VRAMGATE_UID/GID ($uid:$gid): the vramgate-ca account (README.md, Setup step 1)" >&2
  exit 1
fi

# The service accounts (compose.yaml's defaults when unset).
declare -A uids=([VRAMGATE_UID]=$uid [VRAMGATE_CA_UID]=$ca_uid [root]=0 [postgres]=70 [grafana]=472 [nobody]=65534)
declare -A gids=([VRAMGATE_GID]=$gid [VRAMGATE_CA_GID]=$ca_gid [root]=0)
docker_gid=$(setting DOCKER_GID -)
[ "$docker_gid" = - ] || gids[DOCKER_GID]=$docker_gid
for svc in CADDY:64180 LITELLM:64181 DOCKER_PROXY:64182; do
  name=${svc%%:*} default=${svc#*:}
  for kind in UID GID; do
    var=VRAMGATE_${name}_$kind
    value=$(setting "$var" "$default")
    [[ $value =~ ^[0-9]+$ ]] || { echo "check-ca-settings: $var ($value) is not a number" >&2; exit 1; }
    value=$((10#$value))
    if [ "$kind" = UID ]; then
      for other in "${!uids[@]}"; do
        if [ "${uids[$other]}" = "$value" ]; then
          echo "check-ca-settings: $var ($value) is also $other's uid: give each service an account of its own (README.md, Setup step 1)" >&2
          exit 1
        fi
      done
      uids[$var]=$value
      # A login with that uid could read the container's environment.
      if entry=$(getent passwd "$value" 2>/dev/null); then
        shell=${entry##*:}
        case $shell in
          */nologin | */false | "") ;;
          *)
            echo "check-ca-settings: $var ($value) is the login account ${entry%%:*} ($shell) of this host: use an unused uid or a system account without a login" >&2
            exit 1
            ;;
        esac
      fi
    else
      for other in "${!gids[@]}"; do
        if [ "${gids[$other]}" = "$value" ]; then
          echo "check-ca-settings: $var ($value) is also $other's gid: give each service a group of its own (README.md, Setup step 1)" >&2
          exit 1
        fi
      done
      gids[$var]=$value
    fi
  done
done
