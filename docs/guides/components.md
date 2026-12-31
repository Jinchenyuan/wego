# Mesa components

## Component registry

Register application components before calling `Run`. Each component needs a unique name and a `Start(context.Context) error` method.

```go
if err := mesa.RegisterComponent(svc); err != nil {
	panic(err)
}

component, ok := mesa.GetComponent(svc.Name())
if !ok {
	panic("component not found")
}

// For a concrete component type, use wego.GetComponentAs[T].
_ = component
```

## Optional integrations

Import the integrations your application uses. HTTP and RPC applications can
use Mesa without compiling Bun or go-redis.

| Integration | Option | Borrow from Mesa | Dependencies |
| --- | --- | --- | --- |
| PostgreSQL | `postgres.WithDSN(dsn)` | `postgres.DB(m)` | PostgreSQL DSN |
| Redis | `redis.WithConfig(cfg)` | `redis.Client(m)` | Redis address |
| [Scheduler](scheduler.md) | `mesascheduler.WithConfig(cfg)` | `mesascheduler.Get(m)` | Memory, a borrowed store or Mesa PostgreSQL |
| [Messaging](messaging.md#mesa-integration) | `mesamessaging.WithConfig(cfg)` | `mesamessaging.Get(m)` | Memory, a caller-owned stream or Mesa Redis |

These lookups return a value and a boolean. Use the `Must` variants below
when the dependency is required. Mesa owns the clients and closes them on
shutdown. Do not close a borrowed client.

```go
import (
    "context"

    "github.com/Jinchenyuan/wego"
    "github.com/Jinchenyuan/wego/integration/postgres"
    "github.com/Jinchenyuan/wego/integration/redis"
    mesamessaging "github.com/Jinchenyuan/wego/integration/messaging"
    mesaredis "github.com/Jinchenyuan/wego/integration/messaging/redis"
)

func run(ctx context.Context, dsn string) error {
    m, err := wego.New(
        postgres.WithDSN(dsn),
        redis.WithConfig(redis.Config{Addr: "127.0.0.1:6379"}),
        mesamessaging.WithConfig(mesamessaging.Config{
            Backend: mesaredis.Backend(),
        }),
    )
    if err != nil {
        return err
    }
    defer m.Shutdown(context.Background())
    return m.Run(ctx)
}
```

Use `postgres.MustDB(m)` and `redis.MustClient(m)` for required resources.
Use `mesamessaging.MustGet(m)` for the default Messaging service, or pass a
custom name as the second argument.

The Messaging backend and explicit name override native service options.
Opt-in tracing runs before custom middleware so hooks can read the active span.

## Custom resources and components

Pass a `wego.ResourceFactory` to `wego.WithResource`. Its optional `Validate`
function checks settings before startup. `Open` receives Mesa's telemetry
runtime and metrics registry and returns a `wego.Resource` with a non-nil
`Value`. Use `wego.GetResourceAs[T](m, name)` to borrow that value.

- Use a unique name. Mesa reserves `etcd`, `rpc` and the `rpc.` and `component.` prefixes for health checks.
- The last configuration for a resource name wins. Set `Disabled` to remove it.
  An empty PostgreSQL DSN or Redis address disables the corresponding resource.
- Only resources with a `Check` callback contribute to readiness. Checks must
  respect cancellation and tolerate concurrent shutdown.
- Mesa runs each supplied `Close` callback in reverse acquisition order, even
  when `Open` returns a partial resource with an error.

Use `wego.WithComponentFactory` for services that need these resources.
Its `Validate` callback sees the final set of names regardless of option order.
Its `New` callback runs after all clients open. Start background work in
`Start` and implement `Stop(context.Context) error` to wait for it to finish
before Mesa closes shared resources.

Implement `CheckReady(context.Context) error` to publish a component check on
`/readyz`. Only return public error messages. Probes can run concurrently
with shutdown.

The [shutdown grace period](../architecture/README.md#startup-and-shutdown)
is shared across all components and servers. Always signal workers to stop,
even when `Stop` receives an already canceled context. Once the deadline
expires, other stop callbacks may run concurrently.

- If `Stop` is the only cleanup method, finish using shared resources before
  returning. Mesa keeps those resources alive until the callback returns.
- For asynchronous cleanup, implement `Wait(context.Context) error` and
  return `ctx.Err()` from `Stop` when cleanup remains pending at cancellation.
  Mesa then calls `Wait` with cancellation removed and waits for it to finish.
  This contract also applies to custom servers.

Factories may register owned cleanup with `m.OnCleanup` during assembly.
This also covers construction rollback and shutdown before Run.
