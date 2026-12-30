# Wego Scheduler with Mesa

Use the [Scheduler service](../../scheduler/README.md) directly in standalone
applications, or register it with Mesa to share lifecycle, resources and
readiness checks. A worker executes tasks. A producer-only service can
schedule, inspect, cancel and reschedule tasks without claiming them.

## Install

Use Go 1.26 or later. The Mesa adapter ships in the root module. In an
application module, install Mesa and select the Scheduler version together.

```sh
go get github.com/Jinchenyuan/wego@main github.com/Jinchenyuan/wego/scheduler@v0.1.0
```

For applications that manage their own lifecycle, see the
[standalone installation](../../scheduler/README.md#install).

## Run the example

From the repository root, run the [in-memory example](../../examples/scheduler/main.go).

```sh
go run ./examples/scheduler memory
```

The program waits for a task to finish and shuts down. For separate processes,
set `WEGO_POSTGRES_DSN` to the same PostgreSQL database in each terminal.
Run the migration with a deployment account, then start the producer and
worker with their runtime credentials.

```sh
go run -C scheduler/store/postgres ./example migrate
go run ./examples/scheduler produce
go run ./examples/scheduler worker
```

The producer exits after scheduling a task. Check that the worker prints
the same task ID. Press Ctrl+C to drain the worker. You can also start
multiple workers and send more tasks from a separate terminal.

## Register a worker

The built-in memory backend needs no database or driver.

```go
import (
    "context"
    "time"

    "github.com/Jinchenyuan/wego"
    mesascheduler "github.com/Jinchenyuan/wego/integration/scheduler"
    "github.com/Jinchenyuan/wego/scheduler"
    "github.com/Jinchenyuan/wego/scheduler/store/memory"
)

func run(ctx context.Context, expire, notify scheduler.Handler) error {
    m, err := wego.New(mesascheduler.WithConfig(mesascheduler.Config{
        Namespace: "orders",
        Backend:   mesascheduler.Memory(memory.WithCapacity(10_000)),
        Options: []scheduler.Option{
            scheduler.WithConcurrency(8),
            scheduler.WithHandlerTimeout(10 * time.Second),
        },
        Handlers: map[string]scheduler.Handler{"order.expire": expire},
    }))
    if err != nil {
        return err
    }
    defer m.Shutdown(context.Background())
    svc := mesascheduler.MustGet(m)
    if err := svc.Handle("order.notify", notify); err != nil {
        return err
    }
    return m.Run(ctx)
}
```

Declare handlers in the configuration or register them on the native service
before `Run`. Each task type can have one handler per service. Registration
freezes at startup. A worker with no handlers fails to start with
`scheduler.ErrHandlerRequired`. Task creation never requires a local handler.

Each component needs a unique name within Mesa. `Get(m)` and `MustGet(m)`
look up the default name `scheduler`. Pass a second argument for a named
instance, for example `mesascheduler.Get(m, "billing")`. The namespace
defaults to `default` and scopes keys and claims independently of the
component name.

## Share PostgreSQL across producers and workers

Import `github.com/Jinchenyuan/wego/integration/postgres` as `postgres` and
`github.com/Jinchenyuan/wego/integration/scheduler/postgres` as `schedulerpg`.
Use this configuration in a producer application.

```go
m, err := wego.New(
    postgres.WithDSN(dsn),
    mesascheduler.WithConfig(mesascheduler.Config{
        Name:         "orders-api",
        Namespace:    "orders",
        Backend:      schedulerpg.Backend(),
        ProducerOnly: true,
    }),
)
if err != nil {
    return err
}
defer m.Shutdown(context.Background())
producer := mesascheduler.MustGet(m, "orders-api")
```

Call `m.Run(ctx)` to start the application. In a request handler, schedule
work using the producer and the request context.

```go
task, err := producer.Schedule(ctx, scheduler.TaskSpec{
    Key:     "order-42-expiry",
    Type:    "order.expire",
    Payload: []byte("42"),
    RunAt:   time.Now().Add(30 * time.Minute),
})
```

For the worker, configure the same database, schema and namespace, omit
`ProducerOnly` and register an `order.expire` handler. Workers sharing a
queue compete for eligible tasks. Use the stable task ID to make business
effects idempotent across attempts. A producer rejects handler registration
with `scheduler.ErrProducerOnly`.

Mesa reuses the SQL pool inside its Bun resource. The adapter accesses
`database/sql` directly, so Bun query hooks do not run for Scheduler
operations. Follow the [PostgreSQL deployment guide](../../scheduler/store/postgres/README.md#deploy-and-upgrade)
for permissions and explicit migration. Mesa never creates or upgrades
tables automatically. A missing schema fails startup in either mode.

## Configuration and ownership

- An explicit backend is required. `Backend` and `ProducerOnly` override the
  corresponding native options. Nonempty `Name` and `Namespace` override
  native values. `WithConfig` copies the handler map and option slice.
- `wego.ValidateOptions` checks the final resource configuration, options
  and declared handlers without connecting to a database. The PostgreSQL
  resource may appear before or after the Scheduler option. A missing or
  disabled resource returns `schedulerpg.ErrPostgresNotConfigured`.
- `mesascheduler.Memory()` creates a fresh store per registration per Mesa.
  Records disappear on shutdown. Explicitly share a caller-owned store with
  `mesascheduler.FromStore(store)` when multiple components need the same
  in-process queue. Close it only after all users finish.
- For a custom `mesascheduler.Backend`, `Validate` checks resource names and
  returns a store for static validation without opening clients. `Open`
  binds live resources during Mesa construction. Register cleanup for new
  resources with `m.OnCleanup`. Borrowed resources remain with their owners.

## Observability

Metrics, tracing, baggage and periodic snapshots are disabled by default.
Enable them per component. This example installs logging after the built-in
tracing middleware. Import `github.com/Jinchenyuan/wego/scheduler/observe`
and `log/slog` alongside the worker imports above.

```go
logging := observe.Logging(slog.Default(), 500*time.Millisecond)
cfg := mesascheduler.Config{
    Name:      "orders-worker",
    Namespace: "orders",
    Backend:   mesascheduler.Memory(),
    Metrics:   true,
    Tracing:   true,
    Options: []scheduler.Option{
        scheduler.WithStoreStats(30*time.Second),
        scheduler.WithScheduleMiddleware(logging),
        scheduler.WithExecuteMiddleware(logging),
    },
    Handlers: map[string]scheduler.Handler{"order.expire": expire},
}
m, err := wego.New(mesascheduler.WithConfig(cfg))
```

`Metrics` adds a collector to Mesa's metrics endpoint and preserves native
observers. Scraping reads only process memory. `WithStoreStats` separately
enables queue reads, including on producer-only services. On a shared store,
enable snapshots on one instance per namespace to limit database work.

`Tracing` uses Mesa's tracer provider. Enable it on producers and workers
to link each attempt to the schedule span. `Baggage` requires tracing and
persists W3C baggage in task headers. Enable it only for metadata suitable
for storage. See [Scheduler observability](../../scheduler/observe/README.md)
for metric names, logging policy and benchmarks.

## Health and shutdown

Keep handlers idempotent across attempts. Use the stable task ID to
deduplicate business writes, including after a worker loses its lease.
Budget database connections for every worker process, producers, renewal
and other Mesa components. Watch the oldest due delay, lease losses and
connection pool waits as load grows. See the [deployment measurements](../../benchmarks/scheduler/README.md#profile-findings-and-sizing)
for examples of the tradeoff between throughput and tail latency.

Both modes call the optional store health check at startup. While Mesa runs,
`/readyz` includes `component.scheduler` or `component.<name>`. This probe
reports local service state. The shared PostgreSQL resource has a separate
connectivity check. A terminal worker error makes the component unready.
Use `scheduler.WithErrorHandler` for details outside the public health page.

Mesa calls `Stop` and waits for active tasks before releasing owned resources.
If a shutdown deadline expires, handlers receive cancellation and Mesa
continues waiting in the background. Call `m.Shutdown` again with a fresh
context to observe completion before closing a borrowed store.
