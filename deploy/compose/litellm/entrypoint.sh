#!/bin/sh
# Entrypoint shim of the litellm service: LiteLLM reads its master key and
# database URL only from the environment, so they are exported from the
# compose secret files before LiteLLM's own entrypoint starts.
set -eu

LITELLM_MASTER_KEY=$(cat /run/secrets/litellm_master_key)
DATABASE_URL="postgresql://litellm:$(cat /run/secrets/postgres_password)@postgres:5432/litellm"
export LITELLM_MASTER_KEY DATABASE_URL

exec /app/docker/prod_entrypoint.sh "$@"
