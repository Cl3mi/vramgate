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
#   - the accounts of Caddy, LiteLLM, the socket proxy, Alertmanager and
#     Tempo (VRAMGATE_CADDY_UID/GID, VRAMGATE_LITELLM_UID/GID,
#     VRAMGATE_DOCKER_PROXY_UID/GID, VRAMGATE_ALERTMANAGER_UID/GID,
#     VRAMGATE_TEMPO_UID/GID, defaults 64180-64184) are their own:
#     their uids differ from each other, from the orchestrator's, the ca
#     tool's, root, Postgres' 70, Grafana's 472 and nobody (65534, also the
#     runtimes'); their gids from each other, the orchestrator's, the ca
#     tool's, root, 70, 472, 65534 and DOCKER_GID; and no account or group
#     of this host has one of them unless its name starts with vramgate
#     (vramgate-caddy, …: Setup step 1 reserves them so). A host process of
#     a container's uid can read its environment (LiteLLM's holds the master
#     key) and files through /proc, and a daemon without a login runs
#     processes as well. (Alertmanager's holds the webhook URL, which may
#     carry a token.)
# Each setting comes from the environment, else from .env next to this
# script (as Compose reads them); uids and gids must be decimal numbers and
# are compared as numbers (010 is 10). Exits 1 with the reason.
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

# number NAME [DEFAULT]: the setting NAME as a decimal number without leading
# zeros.
number() {
  local value
  value=$(setting "$@")
  [[ $value =~ ^[0-9]+$ ]] || { echo "check-ca-settings: $1 ($value) is not a number" >&2; exit 1; }
  printf '%s' "$((10#$value))"
}

# inside A B: A is B or lies inside it (both resolved).
inside() { [ "$1" = "$2" ] || [[ $1 == "$2"/* ]]; }

data=$(setting VRAMGATE_DATA)
root=$(setting VRAMGATE_CA_ROOT)
uid=$(number VRAMGATE_UID)
gid=$(number VRAMGATE_GID)
ca_uid=$(number VRAMGATE_CA_UID)
ca_gid=$(number VRAMGATE_CA_GID)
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
declare -A gids=([VRAMGATE_GID]=$gid [VRAMGATE_CA_GID]=$ca_gid [root]=0 [postgres]=70 [grafana]=472 [nobody]=65534)
docker_gid=$(setting DOCKER_GID -)
[ "$docker_gid" = - ] || gids[DOCKER_GID]=$(number DOCKER_GID)
for svc in CADDY:64180 LITELLM:64181 DOCKER_PROXY:64182 ALERTMANAGER:64183 TEMPO:64184; do
  name=${svc%%:*} default=${svc#*:}
  for kind in UID GID; do
    var=VRAMGATE_${name}_$kind
    value=$(number "$var" "$default")
    if [ "$kind" = UID ]; then
      db=passwd what=account
      for other in "${!uids[@]}"; do
        if [ "${uids[$other]}" = "$value" ]; then
          echo "check-ca-settings: $var ($value) is also $other's uid: give each service an account of its own (README.md, Setup step 1)" >&2
          exit 1
        fi
      done
      uids[$var]=$value
    else
      db=group what=group
      for other in "${!gids[@]}"; do
        if [ "${gids[$other]}" = "$value" ]; then
          echo "check-ca-settings: $var ($value) is also $other's gid: give each service a group of its own (README.md, Setup step 1)" >&2
          exit 1
        fi
      done
      gids[$var]=$value
    fi
    # Any account of the host with that uid, a daemon's without a login
    # too, could read the container's environment; only vramgate's own
    # reservations (Setup step 1) may have it, and its group alike.
    if entry=$(getent "$db" "$value" 2>/dev/null); then
      owner=${entry%%:*}
      if [[ $owner != vramgate* ]]; then
        echo "check-ca-settings: $var ($value) is the $what $owner of this host: use a $what of its own, named vramgate-… (README.md, Setup step 1), or an unused id" >&2
        exit 1
      fi
    fi
  done
done
