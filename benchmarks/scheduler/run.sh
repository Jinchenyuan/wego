#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
export GOWORK=off GOMAXPROCS="${GOMAXPROCS:-4}"
export WEGO_SCHEDULER_RUN=${1:-smoke}
pkg=./benchmarks/scheduler
case "$WEGO_SCHEDULER_RUN" in
  restart)
    go test -race "$pkg" -run '^TestRestart$' -count=1 -timeout=3m -v
    exit ;;
  smoke|core|matrix|profile|stress|soak)
    : "${WEGO_POSTGRES_TEST_DSN:?set WEGO_POSTGRES_TEST_DSN to a dedicated PostgreSQL 15 test database}" ;;
  *) echo "usage: $0 [smoke|core|matrix|profile|stress|restart|soak]" >&2; exit 2 ;;
esac
out=${OUT:-$(mktemp -d)}
mkdir -p "$out"
echo "Output in $out"
case "$WEGO_SCHEDULER_RUN" in
  soak)
    go test -c -o "$out/soak.test" "$pkg"
    pids=()
    for backend in Memory Postgres; do
      "$out/soak.test" -test.v -test.run "^TestSoak$/^${backend}$" -test.timeout=13m > "$out/$backend.soak" 2>&1 &
      pids+=("$!")
    done
    status=0
    for pid in "${pids[@]}"; do wait "$pid" || status=1; done
    tail -n 6 "$out"/*.soak
    exit "$status" ;;
esac
case "$WEGO_SCHEDULER_RUN" in
  smoke|core|matrix)
    count=1
    if [[ "$WEGO_SCHEDULER_RUN" == core ]]; then count=5; fi
    log="$out/$WEGO_SCHEDULER_RUN.log"
    go test "$pkg" -run '^TestMeasure$' -count="$count" -v -timeout=10m | tee "$log"
    {
      echo "backend,scenario,payload_bytes,workers,tasks,schedule_s,execution_s,settlement_s,schedule_p50_ns,schedule_p95_ns,schedule_p99_ns,delay_p50_ns,delay_p95_ns,delay_p99_ns,final_p50_ns,final_p95_ns,final_p99_ns,bytes_task,allocs_task,heap_bytes,gc,pool_waits"
      sed -n 's/^.*RESULT,//p' "$log"
    } > "$out/$WEGO_SCHEDULER_RUN.csv"
    if [[ "$WEGO_SCHEDULER_RUN" == core ]]; then
      go test -C scheduler . -run '^$' -bench '^BenchmarkRuntime$' -count=5 -benchtime=500ms -benchmem
      go test -C scheduler/store/postgres . -run '^$' -bench 'Benchmark(Runtime|ClaimDue)$' -count=5 -benchtime=300ms -benchmem
    fi ;;
  stress)
    go test -race "$pkg" -run '^Test(Burst|ConcurrentStop|LostReply|PoolExhaustion|ForcedRecovery)$' -count=1 -v
    go test -race ./integration/scheduler -run '^TestFaultIsolation$' -count=1 -v ;;
  profile)
    for backend in Memory Postgres; do
      go test "$pkg" -run "^TestMeasure$/^${backend}$" -count=2 -timeout=5m \
        -cpuprofile "$out/$backend.cpu" -memprofile "$out/$backend.mem" \
        -mutexprofile "$out/$backend.mutex" -blockprofile "$out/$backend.block" -o "$out/$backend.test"
    done
    go test "$pkg" -run '^TestClaimPlan$' -count=1 -v | tee "$out/claim-plan.log" ;;
esac
