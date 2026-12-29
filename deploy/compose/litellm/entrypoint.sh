#!/bin/sh
# Entrypoint shim of the litellm service: LiteLLM reads its master key, its
# salt key and the database URL only from the environment, so they are
# exported from the compose secret files before LiteLLM's own entrypoint
# starts.
set -eu

LITELLM_MASTER_KEY=$(cat /run/secrets/litellm_master_key)
# Encrypts what LiteLLM stores encrypted in Postgres; without it LiteLLM
# uses the master key, so rotating that would make the data unreadable.
LITELLM_SALT_KEY=$(cat /run/secrets/litellm_salt_key)
password=$(cat /run/secrets/postgres_password)
# The password goes into the URL unescaped: @ / : # % ? would break it.
case $password in
  "" | *[!A-Za-z0-9._~-]*)
    echo "secrets/postgres_password must be non-empty and use only A-Z a-z 0-9 . _ ~ - (openssl rand -hex 32)" >&2
    exit 1
    ;;
esac
DATABASE_URL="postgresql://litellm:$password@postgres:5432/litellm"
export LITELLM_MASTER_KEY LITELLM_SALT_KEY DATABASE_URL

exec /app/docker/prod_entrypoint.sh "$@"
