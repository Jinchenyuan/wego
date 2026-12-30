# Wego architecture

## Layers and resource ownership

| Layer | Responsibility |
| --- | --- |
| [Mesa](../../mesa.go) | Validates configuration, constructs clients and coordinates the application lifecycle |
| [Transport](../../transport/) | Runs HTTP and TCP servers registered with Mesa |
| [RPC](../../rpc/README.md) | Provides typed contracts, discovery, routing and multiplexed TCP calls |
| [Components](../guides/components.md) | Run application services such as Messaging |
| [Integrations](../../integration/) | Supply optional PostgreSQL and Redis resources and Messaging factories |
| [Infrastructure](../../internal/infrastructure/) | Implements driver setup for the integrations and Mesa's built-in etcd client |

[Mesa resource setup](../../mesa_resources.go) starts telemetry before opening
configured clients so their hooks share the same metrics and tracing runtime.
The root package and telemetry package compile independently of both database
drivers. Applications opt into each [integration](../guides/components.md).
The built-in etcd registry borrows Mesa's etcd connection. Mesa closes the
clients after their consumers stop. An application that supplies its own
registry remains responsible for that registry's lifetime.

The RPC runtime and generator form a [separate module](../../rpc/go.mod).
Mesa supplies lifecycle management and telemetry through RPC interfaces.
A [standalone RPC client](../../examples/rpc/contract_test.go) owns its pool
and the application stops its server. See the [module guide](../rpc/README.md)
for development and release commands.

[Scheduler](../../scheduler/README.md) is a standalone, standard-library-only
module. A producer can create tasks without a local handler. Stores isolate
tasks by namespace and bind each claim to a lease. Applications can share
an in-process `store/memory` instance or supply a custom store and verify it
with `storetest`. Each running service polls only for registered types,
reserves one worker per claim through settlement and renews active leases
during graceful shutdown. The application owns the store and worker lifetime.
The optional [PostgreSQL store](../../scheduler/store/postgres/README.md)
borrows a `*sql.DB`. Short transactions claim rows with `SKIP LOCKED`.
Each lease has a fresh token so an old worker cannot overwrite a newer
attempt. Schema migration is an explicit deployment step.
The optional [observe module](../../scheduler/observe/README.md) uses
public middleware and observer hooks. A service can periodically collect
namespace snapshots from a store implementing `scheduler.StatsProvider`.
Metric scrapes only read local state.
The [Mesa integration](../guides/scheduler.md) registers the native
`*scheduler.Service` as a component. Producer-only instances check store
readiness without claiming work. Mesa waits for workers to drain before
closing owned memory stores and the shared PostgreSQL pool.

[Messaging](../../messaging/README.md) is a standalone module.
It provides bounded in-process queues through `stream/memory`, supports
user-supplied streams and includes reusable `streamtest` contract checks.
The service runs a bounded worker pool per subscription and settles deliveries
after handling. Applications may also drive consumers directly. The optional
[Redis Streams adapter](../../messaging/stream/redis/README.md) has its own Go
module so the core stays independent of go-redis and Mesa. The optional
[observe module](../../messaging/observe/README.md) implements tracing, logs
and metrics through public middleware and observer hooks.

The [Mesa integration](../guides/messaging.md#mesa-integration) builds a service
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
`component.<name>` checks while Mesa is running. A terminal Messaging failure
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
