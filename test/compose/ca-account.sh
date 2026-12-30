# Sourced by test/compose/run.sh and test/e2e/compose-gpu.sh: the ca tool's
# account of its own (deploy/compose/README.md, Setup step 1), without root
# on the host.
#
# The tests run the orchestrator and the sidecars as the caller's uid and
# gid. The ca tool runs as a uid and gid that no account of this host has,
# which own the root key directory (0700) and the pki dir (0750, in the
# caller's group), as vramgate-ca does in a deployment; so the tests also
# check that the orchestrator's uid cannot read the root key directory. The
# caller cannot give a directory to another uid, so a throwaway container of
# PROBE_IMAGE with only CAP_CHOWN (and CAP_DAC_READ_SEARCH, to give them
# back) does it, with only these two directories mounted.

# ca_account: exports VRAMGATE_CA_UID and VRAMGATE_CA_GID; never the
# defaults of Caddy's, LiteLLM's, the socket proxy's and Alertmanager's
# accounts (64180-64184 in compose.yaml), which the tests keep.
ca_account() {
  local id
  for id in $(seq 64000 64999); do
    case $id in 64180 | 64181 | 64182 | 64183 | 64184) continue ;; esac
    if ! getent passwd "$id" >/dev/null && ! getent group "$id" >/dev/null; then
      export VRAMGATE_CA_UID=$id VRAMGATE_CA_GID=$id
      return
    fi
  done
  echo "no uid and gid in 64000-64999 free for the ca tool" >&2
  return 1
}

# ca_chown ARGS...: chown as root in a throwaway container, with the pki
# dir at /pki and the root key directory at /ca-root.
ca_chown() {
  docker run --rm --network none --read-only --cap-drop ALL --cap-add CHOWN --cap-add DAC_READ_SEARCH \
    --security-opt no-new-privileges -v "$VRAMGATE_DATA/pki:/pki" -v "$VRAMGATE_CA_ROOT:/ca-root" \
    --entrypoint /bin/sh "$PROBE_IMAGE" -c "$1" sh "${@:2}"
}

# ca_dirs_create: creates $VRAMGATE_DATA/pki and $VRAMGATE_CA_ROOT for the
# ca account (README.md, Setup step 1).
ca_dirs_create() {
  install -d -m 0750 "$VRAMGATE_DATA/pki"
  install -d -m 0700 "$VRAMGATE_CA_ROOT"
  ca_chown 'chown "$1:$2" /pki && chown "$1:$3" /ca-root' "$VRAMGATE_CA_UID" "$VRAMGATE_GID" "$VRAMGATE_CA_GID"
}

# ca_dirs_return: gives both directories and their files back to the caller,
# so that they can be removed; a no-op unless both exist.
ca_dirs_return() {
  [ -d "$VRAMGATE_DATA/pki" ] && [ -d "$VRAMGATE_CA_ROOT" ] || return 0
  ca_chown 'chown -R "$1:$2" /pki /ca-root' "$(id -u)" "$(id -g)"
}
