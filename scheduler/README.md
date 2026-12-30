# Wego Scheduler

Wego Scheduler is a standalone Go 1.26 module for one-shot tasks. The core
uses only the standard library. A producer can create tasks without importing
Mesa or registering any handlers.

Use the built-in [memory store](store/memory), the optional
[PostgreSQL store](store/postgres/README.md) or a custom [store](store.go).
Call `Start` to run registered handlers with bounded
concurrency, automatic [lease](lease.go) renewal and retries. Applications
can also claim and settle tasks directly.

The optional [Mesa integration](../docs/guides/scheduler.md) can manage
service startup, readiness and shutdown. Standalone applications can keep
managing the service and store themselves.
The separate [observe module](observe/README.md) provides Prometheus
metrics, OpenTelemetry tracing and structured logging.

## Install

Run the first command in your Go module to use Scheduler and the memory
store. Add the PostgreSQL and observability modules independently.

```sh
go get github.com/Jinchenyuan/wego/scheduler@v0.1.0
go get github.com/Jinchenyuan/wego/scheduler/store/postgres@v0.1.0
go get github.com/Jinchenyuan/wego/scheduler/observe@v0.1.0
```

## Run a one-shot task

The [standalone example](example/main.go) schedules an order expiry,
stops intake inside the handler and checks the stored status after the
worker drains. Run it directly from the published core module.

```sh
go run github.com/Jinchenyuan/wego/scheduler/example@v0.1.0
```

From a Wego checkout, use `go run -C scheduler ./example`. Both commands
print `handling order-42` followed by `succeeded`.

## Choose a store

Import `github.com/Jinchenyuan/wego/scheduler` and
`github.com/Jinchenyuan/wego/scheduler/store/memory`. Create one store for
the lifetime of the application and pass it to each service.

```go
store, err := memory.New(memory.WithCapacity(10_000))
if err != nil {
    return err
}
defer store.Close(context.Background())
```

Memory keeps all records, including terminal tasks, until `Close` or process
exit. It provides no durability across restarts. `memory.New()` has unlimited
capacity. A positive `WithCapacity` bounds the total record count across all
namespaces. A new key returns `scheduler.ErrStoreFull` at capacity. Existing
keys remain reserved and records are never evicted. Closing the store
invalidates outstanding leases. `Ping(ctx)` reports `ErrStoreClosed` afterward.

For durable storage across restarts and workers in different processes,
use the [PostgreSQL module](store/postgres/README.md). Pass an existing
`*sql.DB` to `postgres.New`, apply `store.Migrate(ctx)` during deployment
and pass the store to `scheduler.WithStore`. Worker startup checks schema
readiness. The same scheduling and handler APIs work with both stores.

The service name defaults to `scheduler`. The namespace defaults to `default`.
Use a distinct namespace for each isolated queue, even when the services
have different names.

```go
func scheduleExpiry(ctx context.Context, store scheduler.Store) (*scheduler.Task, error) {
    svc, err := scheduler.New(
        scheduler.WithStore(store),
        scheduler.WithName("orders-api"),
        scheduler.WithNamespace("orders"),
    )
    if err != nil {
        return nil, err
    }
    return svc.Schedule(ctx, scheduler.TaskSpec{
        Key:     "order-42-expiry",
        Type:    "order.expire",
        Payload: []byte("42"),
        RunAt:   time.Now().Add(30 * time.Minute),
    })
}
```

Keys and types are trimmed and case-sensitive. A nonzero time in the past
makes the task immediately eligible. Each successful creation has a stable
ID and starts pending with zero attempts. The namespace and key must be
unique across all states. If a creation result is uncertain, use `Get` with
the same key to check the persisted task. The service copies payload bytes,
headers and retry slices on input and returns independent snapshots.

## Manage tasks

| Operation | Contract |
| --- | --- |
| `Get(ctx, key)` | Fetch the current snapshot or return `ErrNotFound`. |
| `List(ctx, opts)` | Filter by type, statuses and inclusive run time bounds. Order by run time and ID. Limit defaults to 50, capped at 200. Pass the opaque next cursor with the same filters. |
| `Cancel(ctx, key)` | Cancel pending or failed tasks. Canceling an already canceled task succeeds without changing its timestamp. |
| `Reschedule(ctx, key, runAt)` | Move pending or failed work to pending at the supplied time, resetting both counters, the last error and terminal timestamps. |

Running and succeeded tasks reject both changes. Canceled tasks reject
rescheduling. Match errors with `errors.Is`, including `ErrAlreadyExists`
and `ErrStateConflict`.

The default retry policy allows three attempts including the initial one,
with delays of one minute and five minutes. Use `WithRetryPolicy` to change
the service default or set `TaskSpec.Retry` per task. A zero policy inherits
the default. Use `MaxAttempts: 1` to disable retries after a confirmed failure.
The worker uses the policy stored with the task to choose `Retry` or `Fail`
and the next run time. Delays repeat the last entry if necessary. An empty
resolved backoff or a zero delay permits immediate retry.

## Run workers

A worker service registers one handler per type with `Handle` or `MustHandle`.
`Types()` returns a sorted copy of those names. Registration is local to the
worker. A producer and worker can have different names and share the same
store and namespace.

```go
func runWorker(ctx context.Context, store scheduler.Store, expire scheduler.Handler) error {
    svc, err := scheduler.New(
        scheduler.WithStore(store),
        scheduler.WithNamespace("orders"),
        scheduler.WithConcurrency(8),
        scheduler.WithHandlerTimeout(10*time.Second),
    )
    if err != nil {
        return err
    }
    svc.MustHandle("order.expire", expire)
    if err := svc.Start(ctx); err != nil {
        return err
    }
    // Canceling ctx stops intake. Wait for handlers before closing the store.
    return svc.Wait(context.Background())
}
```

| Option | Default | Behavior |
| --- | --- | --- |
| `WithConcurrency` | 1 | Maximum active claims including settlement. Handlers must support this concurrency. |
| `WithProducerOnly` | false | Enable lifecycle and readiness checks without starting workers. Handler registration returns `ErrProducerOnly`. |
| `WithWorkerID` | Random per service | Identifies the worker in claims and errors. |
| `WithPollInterval` | 1 second | Delay after an empty poll. Local Schedule and Reschedule calls wake the poller. |
| `WithLeaseDuration` | 30 seconds | Initial lease and renewal duration. Each running task renews every third of this duration. |
| `WithHandlerTimeout` | Unlimited | Cooperative deadline per attempt. |
| `WithErrorHandler` | Standard library slog | Receives a `scheduler.RuntimeError` for handler and background store errors. |

The worker polls immediately, then claims up to the number of free slots.
Other services sharing the store discover new tasks on their next poll.
Future tasks can start up to a poll interval after their due time when
workers are idle. Busy workers and store latency can add further delay.
If claiming and dispatching take at least one renewal interval, the
worker extends the lease before invoking the handler to verify ownership.

### Lifecycle

- Register at least one handler before starting a worker. Producers can
  schedule tasks directly without starting a runtime. To participate in
  lifecycle management, configure `WithProducerOnly(true)` and call `Start`.
  Both modes check `Ping` if supported. A failed start can be retried.
  Success freezes registration and makes the runtime single-use.
- Canceling the start context or calling `Stop(ctx)` stops intake. Workers
  release unstarted claims, renew active leases and finish settlement.
  If the stop deadline expires, the runtime cancels handlers and stops
  renewing leases. Interrupted work is left for expiry and reclamation.
- `Wait(ctx)` observes the terminal result. Canceling its context only ends
  the wait. After a stop timeout, wait again with a fresh context before
  closing the store. The service still supports task management after stop.
- `CheckReady(ctx)` reports local runtime state without store I/O. Fatal
  errors cause `ErrRuntimeFailed` immediately, including during shutdown.

### Errors and delivery

- Keep handlers idempotent. Lease expiry can cause duplicate execution.
  A lost lease cancels only its handler and prevents stale settlement.
- Returned errors, panics and handler timeouts follow the task retry policy.
  Handlers must honor cancellation. A worker waits for its handler to return
  and continues renewal during timeout cleanup until forced shutdown.
- Transient claim failures retry after 100, 200 and 400 ms. A fourth
  consecutive failure, closed store, invalid batch or unexpected renewal
  or settlement failure stops intake. A settlement with an uncertain result
  is never repeated. Inspect the final error from Stop or Wait using
  `errors.As` with a `*scheduler.RuntimeError` target.
- Error callbacks run synchronously and may run concurrently. Keep them
  short. Avoid waiting on Stop or Wait from a handler or callback. Callback
  panics are recovered and logged.

## Middleware and observation

Use `WithScheduleMiddleware` for validated calls before task creation and
`WithExecuteMiddleware` for each worker attempt. Hooks enter in registration
order. Return a context derived from the input and an optional finish hook.
Schedule hooks can inject headers into the stored copy. Execution hooks
share a private copy of the headers and can pass context to the handler.

Returning an error rejects creation or counts as a failed execution subject
to the retry policy. Entry panics become `ErrMiddlewarePanic`. Registered
finish hooks run in reverse order, including on rejection. Execution results
separate handler and settlement errors. A lost lease can prevent settlement
entirely. A finish panic is reported without changing the outcome.

Use `WithObserver` and `WithAdditionalObserver` for [events](observer.go)
covering scheduling, claims, execution, settlement, renewal, runtime errors
and optional queue snapshots. Each observer has its own panic boundary.
Hooks and observers run synchronously and can be called concurrently.
Keep them short and never wait for service shutdown inside a callback.
Direct store calls and manual claims bypass service instrumentation.

### Queue snapshots

`WithStoreStats(interval)` defaults to zero (disabled). A positive interval
requires an observer and a store implementing `StatsProvider`. Both built-in
stores support it. Custom stores can implement
`StoreStats(context.Context, string) (scheduler.StoreStats, error)` using
their own clock. Count pending and running tasks across the namespace,
excluding terminal history. Pending equals due plus scheduled. Running
includes expired leases until reclamation.

After a successful start, workers and producer-only services collect once
immediately and then periodically. Reads never overlap within one instance.
The timeout is the shorter of the interval and five seconds. Providers must
honor cancellation. Shutdown cancels collection and waits for the active
read. Snapshot failures produce an event and leave readiness unchanged.
Memory scans active heaps under a read lock. PostgreSQL runs one aggregate
query. Choose the interval according to queue size and contention.

## Claim one task manually

This example handles one claim and returns the settlement result. Call it
when work is due. Keep the handler idempotent and extend the lease before
it expires if work can run for longer than a minute.

```go
func runOne(ctx context.Context, store scheduler.Store, expire scheduler.Handler) error {
    worker, err := scheduler.New(scheduler.WithStore(store), scheduler.WithNamespace("orders"))
    if err != nil {
        return err
    }
    worker.MustHandle("order.expire", expire)
    claims, err := store.ClaimDue(ctx, scheduler.ClaimRequest{
        Namespace: worker.Namespace(), Types: worker.Types(), WorkerID: "worker-1",
        Limit: 1, LeaseDuration: time.Minute,
    })
    if err != nil || len(claims) == 0 {
        return err
    }
    c := claims[0]
    policy, failures := c.Task.Retry, c.Task.FailureCount
    if err := expire.Handle(ctx, &c.Task); err != nil {
        if failures+1 >= policy.MaxAttempts {
            return c.Lease.Fail(ctx, err.Error())
        }
        var delay time.Duration
        if len(policy.Backoff) != 0 {
            delay = policy.Backoff[min(failures, len(policy.Backoff)-1)]
        }
        return c.Lease.Retry(ctx, time.Now().Add(delay), err.Error())
    }
    return c.Lease.Complete(ctx)
}
```

`Attempt` increases on every claim. `Release` undoes an unused attempt.
`FailureCount` increases only on `Retry` or `Fail`. A crashed worker can lose
its lease on the last attempt. The next worker can reclaim that task even
when `Attempt` has reached `MaxAttempts`. The old lease loses write access at
its deadline. Expired work stays running until reclaimed.

Memory indexes ready tasks by run time and active leases by expiry within
each namespace and type. A claim checks only the requested types. Listing
scans the namespace and retains at most one page of candidates. Each page
is a fresh snapshot, so rescheduling between pages can change the results.

## Implement a store

Implement [Store](store.go) and [Lease](lease.go) in your own module.
Pass the resulting store to `WithStore` in standalone applications or
`mesascheduler.FromStore` in Mesa. Health checks and queue snapshots are
optional capabilities. See the [external consumer fixture](testdata/standalone/consumer_test.go)
for a minimal test double. Production adapters also need concurrent access,
lease fencing, durable writes where required and the full contract below.

- Implement concurrency-safe `TaskStore` and `ClaimStore`. Honor the caller's
  context. Check the namespace and current state in the same atomic operation
  as each mutation. Set timestamps from the store clock.
- Validate `ClaimRequest` and claim at most `Limit` eligible tasks from
  `Namespace` matching `Types`. An empty type set must return no work.
  Only due pending tasks and expired running tasks are eligible. Order
  them by `RunAt` then `ID`.
- For each claim, enter running, increment the attempt and issue a fresh
  ownership token. Keep the token in the lease, separate from the task
  passed to business code. Atomically check ownership and expiry for
  extensions and settlement. Reusing a worker ID cannot restore an old lease.
- `Extend` keeps the attempt active. Exactly one of `Complete`, `Retry`,
  `Fail` and `Release` may succeed on that handle. Release unstarted work
  without spending its attempt. Return `ErrLeaseLost` for a stale lease and
  `ErrAlreadySettled` after successful settlement of the same handle.
- Design handlers for at-least-once execution. Use the stable task ID to
  deduplicate external effects if the process exits before settlement.

Import `github.com/Jinchenyuan/wego/scheduler/storetest` in your adapter
tests. Provide a fresh store per subtest and register cleanup with
`t.Cleanup`. See the [memory contract test](store/memory/contract_test.go).

```go
func TestStore(t *testing.T) {
    storetest.Run(t, func(t *testing.T) scheduler.Store {
        return newIsolatedStore(t)
    })
}
```

The suite checks snapshot isolation, scoped cursors, transitions, context
cancellation, lease expiry, concurrent claims and settlement. Add your own
tests for persistence, restarts and backend failures.

## Verify

See [Scheduler benchmarks and recovery drills](../benchmarks/scheduler/README.md)
for end-to-end latency, worker and database restart tests, a ten-minute
soak and local before/after measurements.

Run these checks from the repository root. The root module's `./...`
pattern stops at the scheduler module boundary.

```sh
go test -C scheduler -race -count=1 ./...
go test -C scheduler/observe -race -count=1 ./...
go vet -C scheduler ./...
go test -C scheduler ./store/memory -run '^$' -bench . -benchmem
go test -C scheduler . -run '^$' -bench BenchmarkRuntime -benchmem
```

Runtime benchmarks use memory and pre-created tasks. Single, Parallel
and RetryOnce use 256-byte payloads, minimal handlers and batches of up
to 512 tasks. Results include worker startup, claims, execution, settlement
and shutdown. RetryOnce includes one immediate retry per task. Renewal
waits for an actual lease extension with a 10 ms interval per task.

The [external consumer tests](testdata/standalone) exercise both memory and
a custom store fixture in an isolated temporary Go module.
