#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
mkdir -p "${SCRIPT_DIR}/redis-data"

container run -d \
  --name redis \
  --publish 6379:6379 \
  --mount "type=bind,src=${SCRIPT_DIR}/redis-data,dst=/data" \
  --mount "type=bind,src=${SCRIPT_DIR}/conf,dst=/usr/local/etc/redis,ro=true" \
  redis:7.4.0 \
  redis-server /usr/local/etc/redis/redis.conf

container logs -f redis
