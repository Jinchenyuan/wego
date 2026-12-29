# RPC benchmark archive

The reports and raw samples describe specific builds, machines and workloads.
Read the connection counts, codec, Go version and test setup before comparing
numbers. The [current runners](../../benchmarks/rpc/README.md) write new results
separately. The archived go-micro measurements require the retired adapter.

## Framework comparisons

| Report | Scope | Raw samples |
| --- | --- | --- |
| [Mesa and go-micro](mesa/README.md) | Historical end-to-end migration with discovery | [CSV](mesa/samples.csv) |
| [Kratos](kratos/README.md) | gRPC and Wego with etcd, including legacy samples | [CSV](kratos/samples.csv) |
| [Kratos P0](kratos/p0/README.md) and [P1](kratos/p1/README.md) | Follow-up measurements using saved builds | [P0](kratos/p0/samples.csv) and [P1](kratos/p1/samples.csv) |
| [rpcx](rpcx/README.md) | Direct calls and connection scaling | [CSV](rpcx/samples.csv) |
| [Kitex](kitex/README.md) | Direct calls with elastic and fixed connection pools | [CSV](kitex/samples.csv) |

## Routing and transport

- [Serial direct connections](direct/README.md) and [multiplexing](mux/README.md)
- [Outlier detection](adaptive/README.md), [routing policies](adaptive/routing.md) and [scaling](adaptive/scale.md)

## Earlier work

The [optimization notes](../rpc/optimization-plan.md), [initial measurements](performance-phase-2.1.md)
and [Orders baseline](performance.md) describe the earlier implementation.
The investigations cover [small messages](p2-small/README.md),
[large frames](p2-large/README.md), [generated JSON](p2-codec/README.md)
and [HTTP/1 transfers](p3-transport/README.md). Commands for historical
checkouts use their original paths and toolchains.
