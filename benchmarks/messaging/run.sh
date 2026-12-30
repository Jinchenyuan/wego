#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
export GOMAXPROCS="${GOMAXPROCS:-4}" GOWORK=off
mode=${1:-smoke}
pkg=./benchmarks/messaging

case "$mode" in
  restart)
    WEGO_MESSAGING_RESTART=1 go test -race "$pkg" -run '^TestRedisRestart$' -count=1 -timeout=90s -v
    exit ;;
  smoke|core|matrix|soak|stress|profile)
    : "${WEGO_REDIS_ADDR:?set WEGO_REDIS_ADDR to a dedicated Redis 7.4 test instance}" ;;
  *) echo "usage: $0 [smoke|core|matrix|soak|stress|profile|restart]" >&2; exit 2 ;;
esac

case "$mode" in
  smoke|matrix)
    WEGO_MESSAGING_RUN="$mode" go test "$pkg" -run '^TestMeasure$' -count=1 -v ;;
  core)
    WEGO_MESSAGING_RUN=core go test "$pkg" -run '^TestMeasure$' -count=5 -v
    go test "$pkg" -run '^$' -bench '^BenchmarkStream$/Memory' -benchmem -benchtime=300ms -count=5
    go test "$pkg" -run '^$' -bench '^BenchmarkStream$/Redis' -benchmem -benchtime=10000x -count=5
    go test -C messaging -run "^$" -bench BenchmarkIdleLeaseScan -benchmem -benchtime=300ms -count=5
    go test -C messaging/observe -run '^$' -bench BenchmarkObserve -benchmem -benchtime=300ms -count=5 ;;
  stress)
    go test -race "$pkg" -run '^Test(Burst|ConcurrentStop)$' -count=1 -v
    go test -C messaging/stream/redis -race -run '^Test(ReadDisconnect|LostAckReply)$' -count=1 -v ;;
  profile)
    out=${OUT:-$(mktemp -d)}
    mkdir -p "$out"
    echo "Profiles in $out"
    for s in Memory Redis; do
      WEGO_MESSAGING_RUN=core go test "$pkg" -run "TestMeasure/$s/Ack/128/C8$" -count=2 \
        -cpuprofile "$out/$s.cpu" -memprofile "$out/$s.mem" -mutexprofile "$out/$s.mutex" \
        -blockprofile "$out/$s.block" -o "$out/$s.test"
    done ;;
  soak)
    out=${OUT:-$(mktemp -d)}
    mkdir -p "$out"
    echo "Soak logs in $out"
    go test -c -o "$out/soak.test" "$pkg"
    export WEGO_MESSAGING_RUN=soak
    "$out/soak.test" -test.v -test.run '^TestMeasure$/^Memory$' -test.timeout=15m > "$out/Memory.soak" 2>&1 &
    mem=$!
    "$out/soak.test" -test.v -test.run '^TestMeasure$/^Redis$' -test.timeout=15m > "$out/Redis.soak" 2>&1 &
    redis=$!
    status=0
    wait "$mem" || status=1
    wait "$redis" || status=1
    tail -n 4 "$out"/*.soak
    exit "$status" ;;
esac
