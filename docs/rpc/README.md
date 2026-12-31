# Using Wego RPC

Use the [standalone module](../../rpc/README.md#standalone-module) for an
RPC client or server without Mesa. The framework module depends on the RPC
module. Both use the same package paths and wire protocol.

## Local development and releases

From the repository root, run checks for both modules. The root `./...`
pattern stops at the nested `rpc/go.mod` boundary. Both modules work with
`GOWORK=off`.

```sh
go vet ./...
go test -race ./...
go vet -C rpc ./...
go test -C rpc -race ./...
```

The repository's root module and comparison modules resolve RPC from the
checkout. Go ignores these local replacements in downstream modules.
To try unpublished changes from an application next to the Wego checkout,
use the following in the application's module. For an RPC-only application,
omit the first command.

```sh
go mod edit -replace=github.com/Jinchenyuan/wego=../wego
go mod edit -replace=github.com/Jinchenyuan/wego/rpc=../wego/rpc
go mod tidy
```

For a published upgrade, remove local replacements and update Wego and RPC
together. An older Wego release still contains the RPC packages and can
cause an ambiguous import when combined with the standalone module.

```sh
go get github.com/Jinchenyuan/wego@main github.com/Jinchenyuan/wego/rpc@main
go mod tidy
```

Release the RPC module before distributing a framework version that requires
it. The first RPC version targeted by the root `go.mod` is `v0.1.0`, with Git
tag `rpc/v0.1.0`. Consumers use `github.com/Jinchenyuan/wego/rpc@v0.1.0`
after that tag is published. For subsequent releases, update the RPC
requirement in the root and comparison modules and test an external consumer
without local replacements. See the [CI and release checks](../guides/ci.md)
for the automated consumer test.

## Wego RPC with Mesa

Wego RPC is the only built-in RPC transport. Configure discovery with
`wego.WithEtcdConfig` or pass a shared in-memory registry with
`wego.WithWegoRPCRegistry` for local tests. Mesa opens a TCP listener only
when you register handlers. An HTTP-only app can run without a registry.

The old `remote` package has been removed. Upgrade Wego first, then use the
matching `wego-gen` to regenerate Mesa bindings on both peers before building.
Remove any legacy transport selection options. The generated
`RegisterOrdersRemote` and `NewOrdersRemote` entry points keep their names.
See the [Mesa integration guide](../../rpc/README.md#mesa-integration) and
[multi-service tests](../../examples/remote/mesa_rpc_test.go).

## Generate a service proxy

Define the contract in a Go package shared by the caller and provider.
The default generator creates a Mesa proxy and typed handlers in one file.
Each method gets an endpoint such as `OrdersRemoteHandler.Get`.

```go
//go:generate go run github.com/Jinchenyuan/wego/rpc/cmd/wego-gen -type OrdersRemote -service orders

type OrdersRemote interface {
    Get(ctx context.Context, id string) (Order, error)
    Cancel(ctx context.Context, id string) error
}
```

The existing `go run github.com/Jinchenyuan/wego/cmd/wego-gen` entry point
continues to work in projects using the framework. Use the RPC command for
standalone projects and versioned installs.

Run `go generate ./...` and commit the generated file. Alternatively, install
the CLI with `go install github.com/Jinchenyuan/wego/rpc/cmd/wego-gen@<version>`
using your RPC module version, then run `wego-gen -type OrdersRemote -service orders`
in the contract directory. Use `-dir` to select the input package and `-out`
to override the filename. The default service name strips the final `Remote`
and lowercases the first letter.

## Optional JSON generation for repeated records

For contracts that carry many rows, add `-fast-json` to the generator
command. See the [Details contract](../../internal/rpctest/detail/contract.go)
and [paired measurements](../benchmarks/p2-codec/README.md).

```sh
go run github.com/Jinchenyuan/wego/rpc/cmd/wego-gen -type Details -service orders -fast-json
```

The generator specializes a single argument or result whose local exported
struct contains slices of local exported records. Fields must be exported
and use plain `string`, `int` or `bool` values, with simple JSON names.
Custom methods, embedded fields and tag options skip specialization.
The Wego runtime uses the generated writer and can decode matching large
unary frames directly. It falls back to the existing JSON codec for other
layouts and error responses. The wire format stays compatible.

Use a Wego runtime with the generated JSON helpers when compiling these
files. Regenerate after changing fields, tags or methods. Omit the flag
and regenerate to remove the specializations.

## Serve and call

The provider and caller use the same etcd cluster. The generated contract
sets the service name. Here `clientv3` is `go.etcd.io/etcd/client/v3`.

```go
func newMesa() (*wego.Mesa, error) {
    return wego.New(wego.WithEtcdConfig(clientv3.Config{
        Endpoints: []string{"127.0.0.1:2379"},
    }))
}

func serveOrders(ctx context.Context) error {
    m, err := newMesa()
    if err != nil { return err }
    defer m.Shutdown(context.Background())
    if err := RegisterOrdersRemote(m, OrdersService{}); err != nil { return err }
    return m.Run(ctx)
}

func serveGateway(ctx context.Context) error {
    m, err := newMesa()
    if err != nil { return err }
    defer m.Shutdown(context.Background())
    orders, err := NewOrdersRemote(m)
    if err != nil { return err }
    // Inject orders into the gateway's handlers before starting Mesa.
    registerGatewayHandlers(m, orders)
    return m.Run(ctx)
}
```

Reuse the proxy across goroutines. In a gateway handler, pass the request
context through and handle public errors with `errors.As`.

```go
order, err := orders.Get(ctx, "order-123")
var businessErr *rpc.Error
if errors.As(err, &businessErr) {
    // Inspect businessErr.Code, e.g. "invalid_argument".
}
```

Return `rpc.NewError(code, message)` for errors callers should see.
Generated handlers hide unexpected error details. A call shares one timeout
across discovery, queueing, dialing and I/O. Wego RPC never retries a
submitted request. Handlers should honor `ctx.Done()`.

For services with multiple providers, combine [adaptive routing](../../rpc/README.md#adaptive-routing)
with [outlier detection](../../rpc/README.md#optional-outlier-detection) on the caller.
Inspect the local view with `m.RPCHealth(ctx, "orders", "OrdersRemoteHandler.Get")`.
Add `wego.WithWegoRPCRoutingTelemetry()` to enable
[routing counters and trace annotations](../../rpc/README.md#routing-diagnostics).

## Standalone Wego RPC proxies

Use `-transport wego` for an independent TCP client and server. Register
the implementation with `RegisterOrdersRemoteRPC` and pass a serial client, a
multiplexed pool or a service client to `NewOrdersRemoteRPC`.
For [service discovery](../../rpc/README.md#service-registration-and-discovery),
configure a multiplexed server with `direct.WithRegistry`. Use an in-memory
registry or the native etcd adapter for automatic registration.
Service clients default to round robin. Use `direct.WithSelector` for
[other built-in or custom routing policies](../../rpc/README.md#selectors).
[Optional unary interceptors](../../rpc/README.md#unary-interceptors) add admission
limits, circuit breaking, OpenTelemetry tracing, Prometheus metrics and slow
call logging. Both proxy types use the same wire protocol and can coexist.
See the [native RPC guide](../../rpc/README.md)
and [runnable JSON, Protobuf and Raw example](../../examples/rpc/contract_test.go).

```sh
go run ./cmd/wego-gen -dir ./examples/remote -type OrdersRemote -service orders -transport wego
go test ./examples/rpc
```
