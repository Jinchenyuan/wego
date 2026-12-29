# Wego architecture

## Layers and resource ownership

| Layer | Responsibility |
| --- | --- |
| [Mesa](../../mesa.go) | Validates configuration, constructs clients and coordinates the application lifecycle |
| [Transport](../../transport/) | Runs HTTP and TCP servers registered with Mesa |
| [RPC](../../rpc/README.md) | Provides typed contracts, discovery, routing and multiplexed TCP calls |
| [Components](../guides/components.md) | Run application services such as Reminder and Pub/Sub |
| [Integrations](../../integration/) | Supply optional PostgreSQL and Redis resources and factories for Reminder and Pub/Sub |
| [Infrastructure](../../internal/infrastructure/) | Implements driver setup for the integrations and Mesa's built-in etcd client |

[Mesa resource setup](../../mesa_resources.go) starts telemetry before opening
configured clients so their hooks share the same metrics and tracing runtime.
The root package and telemetry package compile independently of both database
drivers. Applications opt into each [integration](../guides/components.md).
Reminder borrows the PostgreSQL pool and the built-in etcd registry borrows
Mesa's etcd connection. Mesa closes the clients after their consumers stop.
An application that supplies its own
registry remains responsible for that registry's lifetime.

The RPC runtime and generator form a [separate module](../../rpc/go.mod).
Mesa supplies lifecycle management and telemetry through RPC interfaces.
A [standalone RPC client](../../examples/rpc/contract_test.go) owns its pool
and the application stops its server. See the [module guide](../rpc/README.md)
for development and release commands.

[Pub/Sub](../../pubsub/README.md) is a standalone module.
It provides bounded in-process queues through `stream/memory`, supports
user-supplied streams and includes reusable `streamtest` contract checks.
The service runs a bounded worker pool per subscription and settles deliveries
after handling. Applications may also drive consumers directly. The optional
[Redis Streams adapter](../../pubsub/stream/redis/README.md) has its own Go
module so the core stays independent of go-redis and Mesa. The optional
[observe module](../../pubsub/observe/README.md) implements tracing, logs
and metrics through public middleware and observer hooks.

The [Mesa integration](../guides/pubsub.md#mesa-integration) builds a service
after resources open. Importing the memory or custom stream integration keeps
go-redis out of the application's production imports. The Redis backend
factory lives in a separate package and borrows Mesa's client. Component
readiness and metric collection use generic interfaces, keeping Mesa and
telemetry independent of the messaging modules.

## Runtime and health checks

`New` initializes configured dependencies and publishes the global Mesa and
logger only after setup succeeds. If setup fails, Mesa releases the resources
it acquired in reverse order. Calling `Shutdown` before `Run` also releases
these resources without stopping servers or components that never started.

`Run` starts servers first, followed by components. On startup failure or
shutdown, Mesa calls `Stop` in reverse order on successfully started items
that implement it. A failing `Start` must clean up its own partial work.
The default HTTP server drains active requests before Mesa releases shared
clients. When the shutdown deadline expires, Mesa closes the built-in HTTP
and RPC listeners and interrupts remaining connections.

Concurrent calls to `Shutdown` share one cleanup operation. A waiting caller
can time out independently. `Run` reports both startup and rollback errors,
while subsequent calls to `Shutdown` return the cleanup result.

When the default HTTP server is enabled with `WithHttpPort`, it exposes `GET /livez` and `GET /readyz`. The same status is available through `mesa.Liveness()` and `mesa.Readiness(ctx)`.

The `rpc` readiness check covers every service on the shared listener.
With etcd it verifies the stored values and lease ownership. Client-only
instances have no registration check. Liveness is independent of registration.

Components implementing `CheckReady(context.Context) error` contribute
`component.<name>` checks while Mesa is running. A terminal Pub/Sub failure
makes readiness fail immediately, including while accepted deliveries drain.
HTTP, RPC and unrelated components remain active. On a shutdown deadline,
Mesa signals cancellation to components supporting both Stop and Wait. It
stays in `StateStopping` until their cleanup completes and then releases
shared resources. A later Shutdown call can wait for completion.

```go
mesa, err := wego.New(wego.WithHttpPort(8080))
if err != nil {
	return err
}

ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
defer stop()
return mesa.Run(ctx)
```
