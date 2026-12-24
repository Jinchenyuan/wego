#!/usr/bin/env bash
# Run from the repository root. Each path, case and round gets a fresh process.
set -euo pipefail
export GOMAXPROCS=4
out=$(mktemp -d "${TMPDIR:-/tmp}/wego-mux.XXXXXXXX")
echo "$out"
go test -c -o "$out/orders.test" ./examples/remote
cd "$out"
echo 'round,workers,connections,mixed,path,calls,throughput,fast_p50_ns,fast_p95_ns,fast_p99_ns,bytes_op,allocs_op' > samples.csv
for round in {1..6}; do
    engines=(serial mux)
    if ((round % 2 == 0)); then engines=(mux serial); fi
    for spec in 1,1,0 4,1,0 4,4,0 32,1,0 32,2,0 32,4,0 32,1,1 32,2,1 32,4,1; do
        IFS=, read -r WEGO_MUX_WORKERS WEGO_MUX_SIZE WEGO_MUX_MIXED <<< "$spec"
        export WEGO_MUX_WORKERS WEGO_MUX_SIZE WEGO_MUX_MIXED
        for engine in "${engines[@]}"; do
            key="$round,$spec,$engine"
            WEGO_MUX_ENGINE=$engine ./orders.test -test.run='^TestMuxMeasure$' -test.v -test.timeout=45s > "$key.log" 2>&1
            awk -F 'sample,' -v k="$key" 'NF==2{print k","$2; ok=1} END{exit !ok}' "$key.log" >> samples.csv
        done
    done
    echo "round $round complete"
done
