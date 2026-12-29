#!/usr/bin/env bash
# Creates the secrets of the compose stack: the LiteLLM master key and salt
# key, the Postgres password, the CA passphrase (the intermediate key, given to the
# orchestrator), the root CA passphrase (the root key, given only to the
# ca tool) and Grafana's admin password, one file each in DIR (default:
# secrets/ next to this script), and an empty alertmanager_webhook_url for
# the URL of the alerts' receiver, which only the operator knows. Existing files are kept: the Postgres
# password is fixed in the database volume when it is first created, the
# passphrases in the encrypted keys of vramgate ca init, and Grafana's
# password in its volume when its admin user is created on the first start.
#
# Move ca_root_passphrase off this machine after ca init, with the root key
# (README.md, mTLS): it is written only together with a new ca_passphrase,
# so a later run does not put a new, useless one in its place.
#
# Compose mounts file secrets with the host file's owner and mode, so the
# files are 0644 (readable by the container users: LiteLLM's account,
# Postgres' 70, Grafana's 472, Alertmanager's account and the vramgate
# account) inside a 0700 directory (not readable by other host users).
#
# Once VRAMGATE_CA_ROOT is set (in the environment or .env), it first runs
# check-ca-settings.sh and refuses to write anything if the settings would
# put the root key where the orchestrator reads it.
#
#	usage: init-secrets.sh [DIR]
set -euo pipefail

here=$(dirname "$0")
dir=${1:-$here/secrets}
command -v openssl >/dev/null || { echo "missing: openssl" >&2; exit 1; }
if [ -n "${VRAMGATE_CA_ROOT:-}" ] || grep -qs '^VRAMGATE_CA_ROOT=.' "$here/.env"; then
  "$here/check-ca-settings.sh"
fi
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
# Fixed once LiteLLM has started with it: it encrypts stored credentials.
write litellm_salt_key "sk-$(openssl rand -hex 32)"
write postgres_password "$(openssl rand -hex 32)"
if [ -e "$dir/ca_passphrase" ] && [ ! -e "$dir/ca_root_passphrase" ]; then
  echo "skipped $dir/ca_root_passphrase (the CA exists; its root passphrase belongs off this machine)"
else
  write ca_root_passphrase "$(openssl rand -hex 32)"
fi
write ca_passphrase "$(openssl rand -hex 32)"
write grafana_admin_password "$(openssl rand -hex 24)"
write alertmanager_webhook_url ""
if [ ! -s "$dir/alertmanager_webhook_url" ]; then
  echo "note: $dir/alertmanager_webhook_url is empty: alerts are not delivered until it holds the receiver's URL (README.md, Alerting)"
fi
