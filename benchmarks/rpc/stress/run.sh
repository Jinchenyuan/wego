#!/usr/bin/env bash
# Run the opt-in suites sequentially so they do not compete for CPU.
set -euo pipefail
cd "$(dirname "$0")/../../.."
suite=${1:-all}
case "$suite" in
    mesa|direct|mux|all) ;;
    *) echo "usage: bash benchmarks/rpc/stress/run.sh [mesa|direct|mux|all]" >&2; exit 2 ;;
esac

if [[ "$suite" == mesa || "$suite" == all ]]; then
    WEGO_RPC_STRESS=1 go test -count=1 -cpu=4 -timeout=10m -v \
        -run '^(TestOrdersStress|TestGeneratedJSONStress)$' ./benchmarks/rpc
fi
if [[ "$suite" == direct || "$suite" == all ]]; then
    WEGO_DIRECT_STRESS=1 go test -count=1 -cpu=4 -timeout=10m -v \
        -run '^TestDirectStress$' ./benchmarks/rpc
fi
if [[ "$suite" == mux || "$suite" == all ]]; then
    WEGO_MUX_STRESS=1 go test -count=1 -cpu=4 -timeout=8m -v -p=1 \
        -run '^TestMux(Orders|Stress)$' ./examples/remote ./benchmarks/rpc
fi
