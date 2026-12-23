#!/usr/bin/env bash
# Run from the repository root. Build all variants without editing sources.
set -euo pipefail
out=$(mktemp -d)
echo "$out"
export GOMAXPROCS=4 WEGO_BENCH_NATIVE=0 WEGO_RPC_BASELINE=1 WEGO_RPC_LONG_HEAP=0
src=transport/micro/service.go
grep -Fq 'server.Codec("application/json", newRPCJSONCodec)' "$src"
grep -Fq 'svc.Client().Init(client.Codec("application/json", newRPCJSONCodec))' "$src"
sed '/if err := svc.Client().Init(client.Codec(.*newRPCJSONCodec/,/^[[:space:]]*}$/d' "$src" > "$out/server.go"
sed '/server.Codec(.*newRPCJSONCodec/d' "$out/server.go" > "$out/before.go"
for build in before server; do
    printf '{"Replace":{"%s":"%s"}}\n' "$src" "$out/$build.go" > "$out/$build.json"
    go test -c -overlay="$out/$build.json" -o "$out/$build.test" ./examples/remote
done
go test -c -o "$out/after.test" ./examples/remote
cd "$out"
go version -m after.test > build.txt
run() {
    local build=$1 name=$2
    shift 2
    echo "$name"
    "./$build.test" -test.cpu=4 -test.timeout=180s "$@" > "$name.log" 2>&1
    grep -qx PASS "$name.log"
    if grep -Eq -- '--- (FAIL|SKIP)|"code":408' "$name.log"; then exit 1; fi
}
run before frames -test.run='^$' -test.count=3 -test.benchmem -test.benchtime=350ms \
    -test.bench='^BenchmarkOrdersCodec$/^(Large|Multi)$/^(Decode|ReadAll|BufferCopy|Unmarshal)$'
run server server-only -test.run='^$' -test.count=3 -test.benchmem -test.benchtime=1s \
    -test.bench='^BenchmarkOrders$/^(Large|Multi)$'

for phase in bench latency profile heap; do
    rounds=6
    workloads=(Large Multi Simple Parallel)
    if [[ $phase == bench ]]; then rounds=12; fi
    if [[ $phase == profile || $phase == heap ]]; then
        rounds=3
        workloads=(Large Multi)
    fi
    for ((i=1; i<=rounds; i++)); do
        builds=(before after)
        if (( i % 2 == 0 )); then builds=(after before); fi
        if (( i > 6 )); then workloads=(Parallel); fi
        for workload in "${workloads[@]}"; do
            for build in "${builds[@]}"; do
                name="$phase-$workload-$i-$build"
                case $phase in
                    bench|profile)
                        args=(-test.run='^$' -test.bench="^BenchmarkOrders$/^${workload}$" -test.benchmem)
                        if [[ $phase == profile ]]; then
                            args+=(-test.benchtime=3s -test.cpuprofile="$name.cpu" -test.memprofile="$name.mem")
                        else
                            args+=(-test.benchtime=1s)
                        fi ;;
                    latency) args=(-test.v -test.run="^TestOrdersLatency$/^${workload}$") ;;
                    heap) args=(-test.v -test.run="^TestOrdersLargeRetention$/^${workload}$") ;;
                esac
                run "$build" "$name" "${args[@]}"
            done
        done
    done
done

export WEGO_RPC_LONG_HEAP=1
for workload in Large Multi; do
    for build in before after; do
        run "$build" "long-$workload-$build" -test.v -test.run="^TestOrdersLargeRetention$/^${workload}$"
    done
done
