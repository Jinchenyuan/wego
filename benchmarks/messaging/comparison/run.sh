#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
export GOMAXPROCS=4 GOWORK=off
mode=${1:-smoke}
out=${2:-$(mktemp -d)}
mkdir -p "$out"
out=$(cd "$out" && pwd)
echo "Writing samples to $out"
case "$mode" in
 smoke|race|matrix|extras|soak|ownership|p0|p0-race|p1|p1-soak|p1-race|full) ;;
 *) echo "usage: $0 [smoke|race|matrix|extras|soak|ownership|p0|p0-race|p1|p1-soak|p1-race|full] [output-directory]" >&2; exit 2;;
esac
bin=$(mktemp)
trap 'rm -f "$bin"' EXIT
flags=()
if [[ $mode == race || $mode == p0-race || $mode == p1-race ]];then flags+=(-race); export GORACE=atexit_sleep_ms=0;fi
if [[ $mode == ownership ]]; then
  go test -c -o "$bin" .
  python3 -B run.py "$bin" "$mode" "$out"
  exit
fi
go build "${flags[@]}" -o "$bin" .
id=$(docker run -d --rm -p 127.0.0.1::6379 redis:7.4.0 redis-server --save "" --appendonly no --maxmemory 2100mb --maxmemory-policy noeviction)
trap 'docker stop "$id" >/dev/null; rm -f "$bin"' EXIT
export WEGO_REDIS_ADDR=$(docker port "$id" 6379/tcp)
for i in {1..30};do if docker exec "$id" redis-cli ping |grep -q PONG;then break;fi;sleep 0.2;done
{
 date -u
 go version
 go version -m "$bin"
 grep -m1 'model name' /proc/cpuinfo
 docker exec "$id" redis-server --version
 git rev-parse HEAD
} > "$out/$mode.env"
case "$mode" in
  p1*) python3 -B p1.py "$bin" "$mode" "$out" ;;
  p0*) python3 -B p0.py "$bin" "$mode" "$out" ;;
  *) python3 -B run.py "$bin" "$mode" "$out" ;;
esac
