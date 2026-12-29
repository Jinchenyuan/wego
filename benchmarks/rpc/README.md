# Wego RPC benchmarks

Use Go 1.26 or later. Run commands from the repository root. The Linux
comparison runners also need Python 3. Keep timing runs separate from race
tests and save new results outside the [historical archive](../../docs/benchmarks/README.md).

## Short checks

```sh
bash benchmarks/rpc/smoke.sh
```

This runs the Orders, codec, unary interceptor and direct TCP benchmarks plus
a fixed-work multiplexed call test. It uses four logical processors and local
listeners. The manual [RPC benchmarks workflow](../../.github/workflows/benchmarks.yml)
also compiles each comparison module and uploads the log. These checks have
no throughput thresholds. Push and pull request CI still runs functional tests.

## Profiling and stress tests

```sh
out=$(mktemp -d)
bash benchmarks/rpc/profiling/baseline.sh "$out" bench
go test -run '^$' -bench '^BenchmarkOrdersCodec$' -benchmem ./benchmarks/rpc
bash benchmarks/rpc/profiling/direct.sh
bash benchmarks/rpc/profiling/mux.sh
bash benchmarks/rpc/profiling/p2-codec.sh
```

Use a fresh directory for each baseline invocation. Replace `bench` with
`parallel`, `latency`, `heap`, `profile` or `all` to change the workload.
The other scripts print the temporary output directory. The codec experiment
uses a Go overlay for the generated Details contract.

Run `bash benchmarks/rpc/stress/run.sh mesa`, `direct` or `mux` for one
suite, or pass `all` for a sequential run. These suites can take several
minutes. For routing and failure experiments see [adaptive routing](../../docs/benchmarks/adaptive/README.md),
[policy selection](../../docs/benchmarks/adaptive/routing.md) and [scale](../../docs/benchmarks/adaptive/scale.md).

## Comparisons

Kratos, rpcx and Kitex each have their own Go module. Their local replace
directives select this checkout. The latter two use the Kratos module's
Protobuf messages. Run each module's commands from its own directory.
Mesa and Kratos start a temporary etcd process. Put `etcd` on PATH or set
`WEGO_ETCD_BIN` to the executable's absolute path.

```sh
out=$(mktemp -d)
python3 benchmarks/rpc/comparison/mesa/run.py "$out/mesa.csv"
(cd benchmarks/rpc/comparison/kratos && python3 compare.py "$out/kratos.csv")
(cd benchmarks/rpc/comparison/rpcx && python3 compare.py "$out/rpcx.csv")
(cd benchmarks/rpc/comparison/kitex && python3 compare.py "$out/kitex.csv")
```

Each output file must be new. The [Mesa runner](comparison/mesa/run.py)
measures Wego RPC only. The [Kratos](../../docs/benchmarks/kratos/README.md),
[rpcx](../../docs/benchmarks/rpcx/README.md) and [Kitex](../../docs/benchmarks/kitex/README.md)
reports include the additional commands for connection experiments, race
checks and summaries. Follow each report's file naming scheme when generating
a complete set for its summary script. Historical go-micro data remains
available in the archive.

## Command migration

| Previous location | Current location |
| --- | --- |
| `./examples/remote` for benchmarks, profiling and stress tests | `./benchmarks/rpc` |
| `./examples/rpc` for `BenchmarkUnaryHooks` | `./benchmarks/rpc` |
| `examples/remote/baseline.sh` | [profiling/baseline.sh](profiling/baseline.sh) |
| `examples/remote/{direct,mux,p2-codec}/compare.sh` | [profiling/direct.sh](profiling/direct.sh), [mux.sh](profiling/mux.sh), [p2-codec.sh](profiling/p2-codec.sh) |
| `examples/remote/adaptive` | [adaptive](adaptive/) |
| `examples/remote/<name>-compare` | [comparison](comparison/) under `mesa`, `kratos`, `rpcx` or `kitex` |
| `examples/remote/internal/detail` | [internal/rpctest/detail](../../internal/rpctest/detail/) |

Functional Orders and Echo tests still run under `./examples/remote` and
`./examples/rpc`. The stress wrapper runs both packages needed by the mux suite.
