#!/usr/bin/env bash
# Run from the repository root. Only change the client transport.
set -euo pipefail
out=$(mktemp -d)
echo "$out"
export GOMAXPROCS=4 WEGO_BENCH_NATIVE=0 WEGO_RPC_BASELINE=1 WEGO_RPC_LONG_HEAP=0
src=transport/micro/service.go
sed '/client.Transport(rpcOutbound(/d' "$src" > "$out/service.go"
! cmp -s "$src" "$out/service.go" || exit 1
printf '{"Replace":{"%s":"%s"}}\n' "$src" "$out/service.go" > "$out/before.json"
go test -c -overlay="$out/before.json" -o "$out/before.test" ./examples/remote
go test -c -o "$out/after.test" ./examples/remote
cd "$out"
for phase in bench latency profile heap; do
    rounds=6
    cases=(Multi Unique Large Simple Parallel)
    if [[ $phase == profile || $phase == heap ]]; then rounds=3; cases=(Multi); fi
    for ((i=1; i<=rounds; i++)); do
        builds=(before after)
        if (( i % 2 == 0 )); then builds=(after before); fi
        for workload in "${cases[@]}"; do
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
                echo "$name"
                "./$build.test" -test.count=1 -test.cpu=4 -test.timeout=90s "${args[@]}" > "$name.log" 2>&1
                grep -qx PASS "$name.log"
                if grep -Eq -- '--- (FAIL|SKIP)|"code":408' "$name.log"; then exit 1; fi
            done
        done
    done
done

export WEGO_RPC_LONG_HEAP=1
for build in after before; do
    name="long-Multi-$build"
    "./$build.test" -test.cpu=4 -test.v -test.timeout=180s \
        -test.run='^TestOrdersLargeRetention$/^Multi$' > "$name.log" 2>&1
    grep -qx PASS "$name.log"
    if grep -Eq -- '--- (FAIL|SKIP)|"code":408' "$name.log"; then exit 1; fi
done
