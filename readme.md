# Wego

Wego is a Go microservices framework for mobile apps and small game backends.
Its native **Wego RPC** transport multiplexes concurrent calls over TCP.
Mesa manages service discovery, HTTP endpoints and shared resources.
PostgreSQL and Redis are [optional integrations](docs/guides/components.md).
[Wego Scheduler](scheduler/README.md) runs one-shot tasks with bounded
concurrency, lease renewal and retries. Choose an in-memory or custom store,
or use [PostgreSQL](scheduler/store/postgres/README.md) to persist tasks across processes.
[Register Scheduler with Mesa](docs/guides/scheduler.md) to run workers or
producer-only services with shared resources and readiness checks.
[Scheduler observability](scheduler/observe/README.md) adds Prometheus
metrics, linked OpenTelemetry traces and structured logs.
[Wego Messaging](messaging/README.md) supports in-memory streams,
[Redis Streams](messaging/stream/redis/README.md) and custom backends.
It supersedes Wego Pub/Sub. [Migrate existing applications](docs/guides/messaging.zh-CN.md#pubsub)
before switching Redis namespaces.
[Register Messaging with Mesa](docs/guides/messaging.md#mesa-integration) to share Redis, expose metrics and monitor consumer readiness.
The [Wego RPC module](rpc/README.md#standalone-module) includes the client, server and code generator.

## Install

Use **Go 1.26 or later**. The framework's first root release, v0.1.0, is
[in preparation](docs/releases/v0.1.0.md). Until the root tag is available,
start a new application with the development branch.

```sh
mkdir wego-orders
cd wego-orders
go mod init example.org/orders
go get github.com/Jinchenyuan/wego@main
go list -m github.com/Jinchenyuan/wego
```

Go records a pseudo-version for the selected commit. A proxy can cache an
older branch tip. For a specific revision, replace `@main` with `@` followed
by the commit hash. Commit the application's `go.mod` and `go.sum`.

For standalone task scheduling, install [Wego Scheduler](scheduler/README.md#install).
The core includes the memory store. Add PostgreSQL persistence or
observability as needed.

```sh
go get github.com/Jinchenyuan/wego/scheduler@v0.1.0
```

For standalone messaging, install [Wego Messaging](messaging/README.md#install).
The core includes the in-memory stream. Redis and observability are optional.

```sh
go get github.com/Jinchenyuan/wego/messaging@v0.1.1
```

For an RPC-only application, install the standalone module instead. The
generator runs at the version selected by your application.

```sh
go get github.com/Jinchenyuan/wego/rpc@v0.1.0
go run github.com/Jinchenyuan/wego/rpc/cmd/wego-gen -help
```

See [local development and releases](docs/rpc/README.md#local-development-and-releases)
for using an unpublished checkout or upgrading from the single-module layout.

## Quick start

Save this as `main.go` in the application module created above. It starts a
loopback RPC server, looks up an order using the [generated Orders
contract](examples/remote/orders.go), then closes the connection and server.
No external services are required.

```go
package main

import (
    "context"
    "fmt"

    orders "github.com/Jinchenyuan/wego/examples/remote"
    "github.com/Jinchenyuan/wego/rpc/direct"
)

func main() {
    ctx := context.Background()
    server := direct.NewMuxServer()
    check(orders.RegisterOrdersRemoteRPC(server, orders.OrdersService{}))
    check(server.Start(ctx, "127.0.0.1:0"))
    defer server.Stop(ctx)

    pool, err := direct.DialPool(ctx, server.Addr().String())
    check(err)
    defer pool.Close()
    client, err := orders.NewOrdersRemoteRPC(pool)
    check(err)
    order, err := client.Get(ctx, "order-1")
    check(err)
    fmt.Println(order.Status)
}

func check(err error) {
    if err != nil {
        panic(err)
    }
}
```

Run the application. It should print `accepted` and exit.

```sh
go mod tidy
go run .
```

To try Mesa with an in-memory stream, run the following command from the
same application. It should print `processed order-42`.

```sh
go run -mod=mod github.com/Jinchenyuan/wego/examples/messaging
```

For a production deployment, review the [configuration defaults](docs/guides/configuration.md)
and [HTTP proxy and listener settings](docs/guides/http.md#production-baseline).

From a checkout of this repository, try both RPC examples.

```sh
go test -v -count=1 -run '^ExampleNewEchoRPC$' ./examples/rpc
go test -v -count=1 -run '^TestOrdersThroughMesa$' ./examples/remote
```

The [standalone Echo example](examples/rpc/contract_test.go) sends a Protobuf
message over one connection. The [Orders example](examples/remote/orders_test.go)
starts a provider and a caller with in-memory discovery. To try HTTP, run
`go run ./examples/http-server` and open [localhost:8080/hello](http://localhost:8080/hello).

## How Wego RPC works

Wego RPC runs unary calls over persistent TCP connections. `wego-gen` turns
a Go interface into a typed client proxy and server handlers. Each method's
signature determines whether it uses JSON, Protobuf or raw bytes.

By default, the Mesa client discovers instances through etcd and selects
one using round robin. It sends a frame containing the request ID, routing
metadata and payload. Multiple calls can share a connection. The server
dispatches them concurrently, and the client matches replies by ID even
when they arrive out of order.

## RPC benchmarks

These historical benchmarks measured order lookup performance over loopback TCP with one service
instance and `GOMAXPROCS=4`. Each value is the median of six runs. QPS counts
successful calls per second. p99 is the 99th percentile of call latency.

| Codec | Transport | QPS at 32 callers | p99 (ms) | QPS at 128 callers | p99 (ms) |
| --- | --- | ---: | ---: | ---: | ---: |
| JSON | go-micro v5.19.1 | 26,249 | 4.280 | 27,129 | 14.365 |
| JSON | Wego RPC | 119,749 | 0.834 | 127,009 | 2.435 |
| Protobuf | Kratos v3.0.0 (gRPC) | 98,076 | 1.246 | 104,722 | 2.941 |
| Protobuf | Wego RPC | 178,426 | 0.591 | 264,712 | 1.508 |

Compare rows within each codec. The archived [JSON benchmark](docs/benchmarks/mesa/README.md)
used each transport's default pool settings. The [Protobuf benchmark](docs/benchmarks/kratos/p1/README.md)
used up to two TCP connections for Wego RPC and two gRPC channels for Kratos.

### Direct Protobuf calls with rpcx and Kitex

Two separate tests measured order lookups over loopback TCP without service discovery.
Both used Go 1.27.1 and `GOMAXPROCS=4`. The table shows the median of six runs
per configuration. Compare each framework with the Wego RPC row directly below it.
The two connection counts correspond to 32 and 128 concurrent callers.

| Transport | TCP connections (32 / 128) | QPS at 32 callers | p99 (ms) | QPS at 128 callers | p99 (ms) |
| --- | ---: | ---: | ---: | ---: | ---: |
| [rpcx v1.9.4](docs/benchmarks/rpcx/README.md) | 2 / 2 | 149,599 | 0.719 | 169,307 | 1.961 |
| Wego RPC | 2 / 2 | 184,129 | 0.706 | 277,628 | 1.369 |
| [Kitex v0.16.4](docs/benchmarks/kitex/README.md) (TTHeader Framed) | 32 / 128 | 208,839 | 0.499 | 190,428 | 2.202 |
| Wego RPC | 2 / 2 | 184,636 | 0.512 | 271,821 | 1.443 |

At 128 callers, Wego RPC handled 64% more calls per second than rpcx and 43% more
than Kitex in their respective tests. At 32 callers, Kitex handled more calls per
second when Wego RPC used two connections. In a [follow-up test](docs/benchmarks/kitex/pool.csv),
Wego RPC reached 207,553 QPS with four connections, close to Kitex's 205,984 QPS.

## Explore Wego

- [Changelog](CHANGELOG.md) and [CI and release checks](docs/guides/ci.md)
- [Documentation](docs/README.md) and [Mesa lifecycle](docs/architecture/README.md)
- [Generate a service proxy](docs/rpc/README.md) and [RPC reference](rpc/README.md)
- [Examples](examples/README.md) and [local infrastructure](deploy/README.md)
- [Run benchmarks](benchmarks/rpc/README.md) and [read the reports](docs/benchmarks/README.md)
- [Weserver sample application](https://github.com/Jinchenyuan/weserver)
