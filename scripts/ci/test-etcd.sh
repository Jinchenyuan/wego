#!/usr/bin/env bash
# Run only against an isolated, short-lived registry. Never reuse application data.
set -euo pipefail
cd "$(dirname "$0")/../.."
export GOWORK=off

tmp=$(mktemp -d)
id=
cleanup() {
  if [[ -n "$id" ]]; then
    if [[ $1 != 0 ]]; then docker logs --tail 60 "$id" >&2 || true; fi
    docker rm -f "$id" >/dev/null || true
  fi
  rm -rf "$tmp"
}
trap 'cleanup "$?"' EXIT

id=$(docker run -d --rm -p 127.0.0.1::2379 quay.io/coreos/etcd:v3.6.14 \
  /usr/local/bin/etcd --listen-client-urls=http://0.0.0.0:2379 \
  --advertise-client-urls=http://127.0.0.1:2379 --log-level=warn)
WEGO_TEST_ETCD=$(docker port "$id" 2379/tcp)
export WEGO_TEST_ETCD
[[ "$WEGO_TEST_ETCD" == 127.0.0.1:* ]]
for _ in {1..30}; do
  if curl -fs --max-time 1 "http://$WEGO_TEST_ETCD/health" | grep -q '"health":"true"'; then
    break
  fi
  sleep 1
done
curl -fsS --max-time 2 "http://$WEGO_TEST_ETCD/health" | grep -q '"health":"true"'

# Require a passing test in each suite. go test alone succeeds on skips.
run_suite() {
  local directory=$1 package=$2
  (cd "$directory" && go test -timeout=2m -race -count=1 -v -run 'Etcd' "$package") | tee "$tmp/tests"
  grep -q '^--- PASS: Test.*Etcd' "$tmp/tests"
  if grep -q -- '--- SKIP:' "$tmp/tests"; then
    echo "Unexpected skip in $package" >&2
    exit 1
  fi
}
run_suite rpc ./discovery/etcd
run_suite . ./examples/rpc
run_suite . ./examples/remote
