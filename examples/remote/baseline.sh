#!/usr/bin/env bash
# Run from the repository root. Keep failed runs and continue the remaining pairs.
set -euo pipefail
out=${1:?usage: bash examples/remote/baseline.sh OUTPUT_DIRECTORY [bench|parallel|latency|heap|profile|all]}
mode=${2:-all}
case "$mode" in bench|parallel|latency|heap|profile|all) ;; *) exit 2 ;; esac
mkdir -p "$out"
out=$(cd "$out" && pwd)
bin="$out/orders.test"
if [[ -e $bin ]]; then
    echo "Choose a fresh directory to preserve the previous samples." >&2
    exit 2
fi
export GOMAXPROCS=4
go test -c -o "$bin" ./examples/remote
go version -m "$bin" > "$out/build.txt"
failed=0

run() {
    local name=$1 status=0
    shift
    echo "$name"
    "$bin" -test.cpu=4 -test.count=1 -test.timeout=90s "$@" > "$out/$name.log" 2>&1 || status=$?
    if ! grep -qx PASS "$out/$name.log" || grep -Eq -- '--- (FAIL|SKIP)|"code":408' "$out/$name.log"; then
        status=1
    fi
    printf '%s\t%s\n' "$name" "$status" >> "$out/$mode.tsv"
    if ((status)); then
        echo "Failed: $name (see $out/$name.log)" >&2
        failed=1
    fi
}

pair() {
    local phase=$1 workload=$2 round=$3 path name bench duration
    local paths=(wego native)
    if (( round % 2 == 0 )); then paths=(native wego); fi
    for path in "${paths[@]}"; do
        name="$phase-$workload-$round-$path"
        bench=BenchmarkOrders
        export WEGO_BENCH_NATIVE=0
        if [[ $path == native ]]; then
            bench=BenchmarkOrdersNative
            export WEGO_BENCH_NATIVE=1
        fi
        case $phase in
            bench)
                run "$name" -test.run='^$' -test.bench="^${bench}\$/^${workload}\$" -test.benchmem -test.benchtime=1s ;;
            latency)
                WEGO_RPC_BASELINE=1 run "$name" -test.v -test.run="^TestOrdersLatency\$/^${workload}\$" ;;
            heap)
                WEGO_RPC_BASELINE=1 WEGO_HEAP_PREFIX="$out/$name" run "$name" -test.v -test.run='^TestOrdersRetention$' ;;
            profile)
                duration=5s
                if [[ $workload == Parallel ]]; then duration=2s; fi
                run "$name" -test.run='^$' -test.bench="^${bench}\$/^${workload}\$" -test.benchtime="$duration" \
                    -test.cpuprofile="$out/$name.cpu" -test.memprofile="$out/$name.mem" ;;
        esac
    done
}

for phase in bench parallel latency heap profile; do
    if [[ $mode != all && $mode != "$phase" ]]; then continue; fi
    # Six additional parallel pairs give more observations of rare failures.
    if [[ $phase == parallel ]]; then
        for ((i=7; i<=12; i++)); do pair bench Parallel "$i"; done
        continue
    fi
    rounds=6
    workloads=(Simple Struct Large Multi Parallel)
    if [[ $phase == heap ]]; then workloads=(Parallel); fi
    if [[ $phase == profile ]]; then rounds=1; fi
    for ((i=1; i<=rounds; i++)); do
        for workload in "${workloads[@]}"; do
            pair "$phase" "$workload" "$i"
        done
    done
    if [[ $phase == profile ]]; then
        for i in 2 3; do pair profile Parallel "$i"; done
    fi
done
exit "$failed"
