# Mesa components

## Component registry

Register application components before calling `Run`. Each component needs a unique name and a `Start(context.Context) error` method.

```go
if err := mesa.RegisterComponent(svc); err != nil {
	panic(err)
}

component, ok := mesa.GetComponent("reminder")
if !ok {
	panic("component not found")
}

reminderSvc, ok := wego.GetComponentAs[*reminder.Service](mesa, "reminder")
if !ok {
	panic("unexpected component type")
}

_ = component
_ = reminderSvc
```

## Optional integrations

Import the integrations your application uses. HTTP and RPC applications can
use Mesa without compiling Bun, go-redis or Reminder.

| Integration | Option | Borrow from Mesa | Dependencies |
| --- | --- | --- | --- |
| PostgreSQL | `postgres.WithDSN(dsn)` | `postgres.DB(m)` | PostgreSQL DSN |
| Redis | `redis.WithConfig(cfg)` | `redis.Client(m)` | Redis address |
| [Pub/Sub](pubsub.md#mesa-integration) | `mesapubsub.WithConfig(cfg)` | `mesapubsub.Get(m)` | Memory, a caller-owned stream or Mesa Redis |
| [Reminder](reminder.md) | `mesareminder.WithConfig(cfg)` | `mesareminder.Get(m)` | PostgreSQL and a notifier |

These lookups return a value and a boolean. Use the `Must` variants below
when the dependency is required. Mesa owns the clients and closes them on
shutdown. Do not close a borrowed client.

```go
import (
    "context"
    "time"

    "github.com/Jinchenyuan/wego"
    "github.com/Jinchenyuan/wego/integration/postgres"
    "github.com/Jinchenyuan/wego/integration/redis"
    mesareminder "github.com/Jinchenyuan/wego/integration/reminder"
    "github.com/Jinchenyuan/wego/reminder"
)

func run(ctx context.Context, dsn string, notifier reminder.Notifier) error {
    m, err := wego.New(
        postgres.WithDSN(dsn),
        redis.WithConfig(redis.Config{Addr: "127.0.0.1:6379"}),
        mesareminder.WithConfig(mesareminder.Config{
            Notifier: notifier, PollInterval: 2 * time.Second,
        }),
    )
    if err != nil {
        return err
    }
    defer m.Shutdown(context.Background())

    // In production, run the migration in deployment tooling.
    if err := reminder.Migrate(ctx, postgres.MustDB(m)); err != nil {
        return err
    }
    return m.Run(ctx)
}
```

To migrate an existing application, move driver settings out of `wego.Config`
and append the integration options to the slice returned by `Config.Options()`.
Replace direct Mesa field access with `postgres.MustDB(m)` and
`redis.MustClient(m)`. Each component option enables one service. Omit the
option to disable it. Use `mesareminder.MustGet(m)` for the default service,
or pass a custom name as the second argument.

The Pub/Sub backend and explicit name override native service options.
Opt-in tracing runs before custom middleware so hooks can read the active span.
Reminder applies its named settings after native options and adds telemetry last. Applications can also use the standalone `reminder` package
with their own PostgreSQL pool.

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
with shutdown. For components that keep draining after a stop deadline,
implement `Wait(context.Context) error` and return the stop context error
when cleanup is still pending. Mesa waits for them before releasing clients.
Factories may register owned cleanup with `m.OnCleanup` during assembly.
This also covers construction rollback and shutdown before Run.
