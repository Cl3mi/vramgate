#!/usr/bin/env bash
# Creates the secrets of the compose stack: the LiteLLM master key, the
# Postgres password and the passphrase of the CA keys, one file each in DIR
# (default: secrets/ next to this script). Existing files are kept: the
# Postgres password is fixed in the database volume when it is first
# created, the CA passphrase in the encrypted keys of vramgate ca init.
#
# Compose mounts file secrets with the host file's owner and mode, so the
# files are 0644 (readable by the container users 65534 and 70, and by the
# vramgate user) inside a 0700 directory (not readable by other host users).
#
#	usage: init-secrets.sh [DIR]
set -euo pipefail

dir=${1:-$(dirname "$0")/secrets}
command -v openssl >/dev/null || { echo "missing: openssl" >&2; exit 1; }
mkdir -p "$dir"
chmod 0700 "$dir"

write() {
  local file=$dir/$1
  if [ -e "$file" ]; then
    echo "kept $file"
    return
  fi
  (umask 077 && printf '%s' "$2" >"$file")
  chmod 0644 "$file"
  echo "wrote $file"
}

# LiteLLM requires the master key to start with sk-. Hex keeps both values
# safe inside the database URL.
write litellm_master_key "sk-$(openssl rand -hex 32)"
write postgres_password "$(openssl rand -hex 32)"
write ca_passphrase "$(openssl rand -hex 32)"
