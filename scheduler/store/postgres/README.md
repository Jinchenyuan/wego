# PostgreSQL store for Wego Scheduler

This optional Go 1.26 module persists one-shot tasks for the
[Scheduler runtime](../../README.md). Multiple processes can claim tasks
from the same namespace. The adapter uses `database/sql` and the Scheduler
core. The [example](example/main.go) and integration tests use Bun's
`pgdriver` with PostgreSQL 15.

## Install

Install the adapter in your Go module. It resolves the Scheduler core
automatically. Supply your own PostgreSQL driver and pool.

```sh
go get github.com/Jinchenyuan/wego/scheduler/store/postgres@v0.1.0
```

## Try it locally

From the repository root, set `WEGO_POSTGRES_DSN` to a disposable database
where your role can create tables. Run each step in a separate process.

```sh
go run -C scheduler/store/postgres ./example migrate
go run -C scheduler/store/postgres ./example schedule
go run -C scheduler/store/postgres ./example worker
```

The producer exits after writing a task. The worker prints the same task ID
and the greeting once the task is due. Press Ctrl+C to drain the worker.
Start a second worker in another terminal to share the queue.

## Connect a pool

Import `github.com/Jinchenyuan/wego/scheduler` and
`github.com/Jinchenyuan/wego/scheduler/store/postgres`. Pass your configured
PostgreSQL pool to the adapter. With an existing `*bun.DB`, use
`postgres.New(bunDB.DB)`. Calls go directly to the shared SQL pool and
bypass Bun query hooks. The application closes the pool after all workers
have drained. Allow spare connections for renewals during peak activity.

```go
func run(ctx context.Context, db *sql.DB, expire scheduler.Handler) error {
    store, err := postgres.New(db)
    if err != nil {
        return err
    }
    svc, err := scheduler.New(
        scheduler.WithStore(store),
        scheduler.WithNamespace("orders"),
        scheduler.WithConcurrency(8),
        scheduler.WithLeaseDuration(30*time.Second),
    )
    if err != nil {
        return err
    }
    svc.MustHandle("order.expire", expire)
    if err := svc.Start(ctx); err != nil {
        return err
    }
    return svc.Wait(context.Background())
}
```

A producer can use the same store and namespace with `svc.Schedule` without
starting any workers. Use distinct namespaces to isolate business keys.
Keys remain reserved after success, failure or cancellation. Plan storage
capacity for retained history. Monitor table and index growth. Scheduler
does not automatically purge terminal records. Removing a record also
removes the uniqueness guard for its key.

## Deploy and upgrade

1. Configure a consistent, trusted `search_path` on **every connection**
   in both pools. Use a dedicated schema for each independent installation.
2. With a deployment role that owns the target tables and can create objects
   in the schema, construct a store and call `store.Migrate(ctx)`. The
   embedded migrations run in order inside a transaction protected by an
   advisory lock. Repeated runs are safe. The tables are
   `wego_scheduler_migrations` and `wego_scheduler_tasks`. Existing Reminder
   tables are left untouched.
3. Grant the runtime role schema usage, SELECT on the migration table and
   SELECT, INSERT and UPDATE on the task table. Normal operation requires
   no DDL permissions.
4. Start workers. `New` performs no I/O. `Start` calls `Ping` to check
   connectivity, migration history and required columns. On a schema
   error, check the search path and migration version before retrying startup.

## Claims and recovery

- Each claim uses a short transaction with `FOR UPDATE SKIP LOCKED` to
  select eligible rows by run time and ID. Locked tasks can be overtaken.
  The transaction commits before business code runs.
- PostgreSQL supplies the clock for eligibility and lease expiry. Run times
  and time filters are stored or compared in UTC at microsecond precision.
  Positive lease durations round up to a whole microsecond.
- Every acquisition assigns a fresh random token, including when the same
  worker reclaims a task. Updates lock the row and check expiry against the
  database clock. Stale handles return `scheduler.ErrLeaseLost`.
- A crashed worker's task becomes eligible when its lease expires. Recovery
  increments the attempt count and preserves the confirmed failure budget.
  A failure during settlement can leave the outcome uncertain. Use the task
  ID to deduplicate external effects and inspect the current task with Get.
- Payloads accept arbitrary binary data. Names and headers must be valid
  UTF-8 without NUL. Error messages replace invalid UTF-8 and NUL with the
  Unicode replacement character. Retry delays are stored as integer
  nanoseconds in JSONB.

## Verification

Set `WEGO_POSTGRES_TEST_DSN` to a dedicated test database. Each test creates
a randomly named schema and drops it on cleanup. Tests that require a live
database skip when the variable is unset. CI supplies a PostgreSQL 15 service.

```sh
go test -C scheduler/store/postgres -race -count=1 ./...
go vet -C scheduler/store/postgres ./...
go test -C scheduler/store/postgres -run '^$' -bench . -benchmem -count=3 .
```

Benchmarks use 256-byte payloads. ClaimDue measures one SQL batch per
operation and also reports individual tasks per second. Runtime uses
preloaded tasks, a minimal handler, and one or eight workers. It includes
startup, claiming, settlement and shutdown. Database storage, connection
latency and commit settings influence these results.

### Local baseline

This historical baseline predates the [worker renewal optimization](../../../benchmarks/scheduler/README.md#runtime-optimization).
See the [end-to-end results](../../../benchmarks/scheduler/README.md#end-to-end-comparison)
for submission, execution and settlement measured together.

Medians of three 200 ms samples on Linux amd64, Intel Core i7-12700F,
Go 1.26.12 with GOMAXPROCS=4, PostgreSQL 15.4 in a local Docker container
with default commit settings. Latency is elapsed time per benchmark
operation. Runtime reports amortized time per completed task.

| Operation | Time/op | Go bytes/op | Go allocs/op | Tasks/s |
| --- | ---: | ---: | ---: | ---: |
| Create | 3.07 ms | 6,032 | 65 | — |
| Get | 0.224 ms | 4,094 | 52 | — |
| ClaimDue, batch of 1 | 3.32 ms | 8,140 | 70 | 302 |
| ClaimDue, batch of 16 | 4.27 ms | 66,792 | 690 | 3,747 |
| Extend | 3.07 ms | 1,848 | 9 | — |
| Complete | 3.13 ms | 1,824 | 8 | — |
| Runtime, 1 worker | 6.74 ms | 11,559 | 92 | 148 |
| Runtime, 8 workers | 2.18 ms | 15,894 | 142 | 458 |
