#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
mkdir -p "${SCRIPT_DIR}/initdb" "${SCRIPT_DIR}/pgdata"

container run -d \
  --name postgres \
  --publish 5432:5432 \
  --mount "type=bind,src=${SCRIPT_DIR}/pgdata,dst=/var/lib/postgresql/data" \
  --mount "type=bind,src=${SCRIPT_DIR}/initdb,dst=/docker-entrypoint-initdb.d,ro=true" \
  --env POSTGRES_USER=user \
  --env POSTGRES_PASSWORD=password \
  --env POSTGRES_DB=land_contract \
  postgres:15.4

container logs -f postgres
