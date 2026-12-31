# Wego examples

Run these commands from the repository root with Go 1.26 or later.
The RPC examples open temporary loopback listeners and stop them on exit.

| Example | Command | What to look for |
| --- | --- | --- |
| [Echo](rpc/contract_test.go) | `go test -v -count=1 -run '^ExampleNewEchoRPC$' ./examples/rpc` | A generated client sends a Protobuf message over TCP |
| [Orders](remote/orders_test.go) | `go test -v -count=1 -run '^TestOrdersThroughMesa$' ./examples/remote` | A provider and a caller share in-memory discovery |
| [Orders and Shipping](remote/mesa_rpc_test.go) | `go test -v -count=1 -run '^TestMesaMultipleServices$' ./examples/remote` | Two contracts share one listener |
| [HTTP](http-server/main.go) | `go run ./examples/http-server` | Open `http://localhost:8080/hello` and `/readyz` |
| [TCP](tcp-server/main.go) | `go run ./examples/tcp-server` | Connect with `nc 127.0.0.1 9000` and send a line to see it echoed |
| [PostgreSQL](postgres/README.md) | `go run ./examples/postgres` | Create the example table first. Each run inserts and updates one row |
| [Scheduler](../docs/guides/scheduler.md) | `go run ./examples/scheduler memory` | Schedule and complete a task in Mesa, or use separate PostgreSQL producers and workers |

The generated proxies are checked in. After changing a contract, run
`go generate ./examples/remote ./examples/rpc` and `go test ./examples/...`.
For details, see the [generator guide](../docs/rpc/README.md).
For timing, profiling or stress tests, see [RPC benchmarks](../benchmarks/rpc/README.md).
