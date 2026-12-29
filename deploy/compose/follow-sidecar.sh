#!/bin/sh
# Entrypoint of the services that run in a sidecar's network namespace
# (caddy and litellm, network_mode: service:<name>-sidecar):
#
#   follow-sidecar.sh COMMAND [ARGUMENT...]
#
# It runs COMMAND and stops it once nothing has listened on the sidecar's
# health port (127.0.0.1:9901) in this namespace for three checks in a row.
# A sidecar restarted on its own (a crash, an OOM kill) gets a new network
# namespace while this container stays in the old one, which has no
# networks left. Once COMMAND has stopped, the restart policy starts this
# container again, and Docker puts it into the sidecar's new namespace.
# TERM and INT are passed on to COMMAND; the exit status is COMMAND's.
#
# FOLLOW_SIDECAR_PORT, FOLLOW_SIDECAR_INTERVAL (seconds) and
# FOLLOW_SIDECAR_MISSES replace the defaults 9901, 10 and 3 (for tests).
set -u

port=${FOLLOW_SIDECAR_PORT:-9901}
interval=${FOLLOW_SIDECAR_INTERVAL:-10}
misses=${FOLLOW_SIDECAR_MISSES:-3}

# listening: whether anything accepts a TCP connection on 127.0.0.1:$port,
# not whether the sidecar is healthy (an expired certificate must not
# restart the component). Caddy's image has nc, LiteLLM's only Python.
listening() {
  if command -v nc >/dev/null 2>&1; then
    nc -z -w 3 127.0.0.1 "$port" </dev/null >/dev/null 2>&1
  else
    python3 -c 'import socket, sys; socket.create_connection(("127.0.0.1", int(sys.argv[1])), 3).close()' "$port" \
      </dev/null >/dev/null 2>&1
  fi
}

if [ "$#" -eq 0 ]; then
  echo "usage: follow-sidecar.sh COMMAND [ARGUMENT...]" >&2
  exit 64
fi

"$@" &
child=$!
trap 'kill -TERM "$child" 2>/dev/null' TERM INT

(
  missed=0
  # sleep's output is not the logs': an orphaned sleep must not hold them.
  while sleep "$interval" >/dev/null 2>&1; do
    if listening; then
      missed=0
      continue
    fi
    missed=$((missed + 1))
    if [ "$missed" -ge "$misses" ]; then
      echo "follow-sidecar: nothing has listened on 127.0.0.1:$port for $missed checks: the sidecar runs in a new network namespace. Stopping $* for the restart policy to start this container in it" >&2
      kill -TERM "$child" 2>/dev/null
      exit 0
    fi
  done
) &
watcher=$!

# wait returns early when a trapped signal arrives: wait again until
# COMMAND has exited.
while :; do
  wait "$child"
  status=$?
  kill -0 "$child" 2>/dev/null || break
done
kill "$watcher" 2>/dev/null
exit "$status"
