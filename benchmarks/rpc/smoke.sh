#!/usr/bin/env bash
# Quick correctness and measurement checks, with no performance thresholds.
set -euo pipefail
cd "$(dirname "$0")/../.."
export GOMAXPROCS=4
go version
go test -mod=readonly -run '^$' -bench '^(BenchmarkOrders|BenchmarkOrdersCodec|BenchmarkUnaryHooks)$' \
    -benchmem -benchtime=100ms -count=1 ./benchmarks/rpc
WEGO_COMPARE=direct WEGO_SCENARIO=Simple go test -mod=readonly -run '^$' \
    -bench '^BenchmarkTransportCompare$' -benchmem -benchtime=100ms -count=1 ./benchmarks/rpc
WEGO_MUX_ENGINE=mux WEGO_MUX_WORKERS=4 WEGO_MUX_SIZE=2 WEGO_MUX_MIXED=0 \
    go test -mod=readonly -count=1 -v -run '^TestMuxMeasure$' ./benchmarks/rpc
