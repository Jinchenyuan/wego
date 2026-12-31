# Wego RPC v1

Wego RPC is Mesa's built-in RPC transport. The runtime and generator are
also available as the Go module `github.com/Jinchenyuan/wego/rpc`.

## Standalone module

Use Go 1.26 or later. In your contract package, define an exported Go
interface and run the generator from the same module as the runtime.

```sh
go get github.com/Jinchenyuan/wego/rpc@main
go run github.com/Jinchenyuan/wego/rpc/cmd/wego-gen -type OrdersRemote -service orders -transport wego
go mod tidy
```

The import paths for `rpc`, `rpc/codec`, `rpc/direct` and the other RPC
packages are unchanged. The module has no dependency on Mesa, Gin, Bun or
Redis. The etcd and OpenTelemetry adapters live in `rpc/discovery/etcd`
and `rpc/observe`. A program that imports only `rpc/direct` leaves those
adapters out of the binary.

See the [standalone contract](codegen/testdata/standalone/contract.go) and
[round-trip test](codegen/testdata/standalone/contract_test.go) for JSON,
Protobuf and Raw methods on one connection. From a checkout, run
`go test -C rpc -count=1 -run '^TestStandaloneModule$' ./codegen` to generate
and test this example in a temporary module.

Applications that use Mesa should upgrade the [framework and RPC module
together](../docs/rpc/README.md#local-development-and-releases).

## Mesa integration

Generate the Mesa binding in the shared contract package. Older Mesa
bindings import the removed `remote` package. Upgrade Wego and regenerate
those bindings with the matching generator before building either peer.
For handwritten code, import `rpc` for contracts and errors and `rpc/codec`
for `JSONReader` and `JSONWriter`. The wire format is unchanged.

```sh
wego-gen -type OrdersRemote -service orders
```

Call `RegisterOrdersRemote(provider, impl)` before `provider.Run(ctx)` and
`NewOrdersRemote(caller)` to construct a reusable proxy. The default binding
uses `rpc.Registrar` for registration and `rpc.ClientProvider` to obtain
a shared client. Mesa owns the client and closes it during shutdown.
The constructor accepts optional defaults such as `rpc.WithTimeout(time.Second)`.

```go
registry := wego.WithEtcdConfig(clientv3.Config{Endpoints: []string{"127.0.0.1:2379"}})
provider, err := wego.New(registry, wego.WithWegoRPCAddress("127.0.0.1:9001"))
if err != nil { return err }
defer provider.Shutdown(context.Background())

caller, err := wego.New(registry)
if err != nil { return err }
defer caller.Shutdown(context.Background())
```

- Mesa shares its etcd connection with discovery. For in-process tests,
  pass `wego.WithWegoRPCRegistry(&reg)` with a shared `var reg discovery.Memory`
  to both peers. The caller owns a custom registry. Applications without
  RPC or a registry can still use `wego.New()`.
- Each generated `-service` name gets its own registration. Handlers share
  one multiplexed listener, bound to loopback on an ephemeral port by default.
  Configure `RPC.Service.Port` and `RPC.Service.InstanceID` in `wego.Config`
  or pass `wego.WithServiceScheme`. The legacy `Name` and `Version` fields
  do not affect registration or routing. The bind address in `RPC.ListenAddress`
  or `wego.WithWegoRPCAddress` takes precedence over the service port.
- For multiple hosts on a trusted network, pair
  `wego.WithWegoRPCAddress("0.0.0.0:9002")` with
  `wego.WithWegoRPCOptions(direct.WithAdvertiseAddress("shipping-host:0"))`.
  Supply a reachable hostname. Port zero advertises the actual listener port.
- Mesa starts the native listener only when handlers are registered.
  It manages discovery, connection pools, readiness, startup rollback and
  graceful shutdown. It also installs tracing and metrics interceptors.
  Pass additional options such as `direct.WithSelector(selector.Random())`,
  `direct.WithPoolSize(4)` or
  `direct.WithServerInterceptor(guard.MaxConcurrent(64))` through
  `wego.WithWegoRPCOptions`.

## Generate a typed contract

The [Echo interface](../examples/rpc/contract.go) uses all three wire
codecs. Run the [TCP example](../examples/rpc/contract_test.go) and
regenerate the files from the repository root.

```sh
go run ./cmd/wego-gen -dir ./examples/rpc -type Echo -service echo -transport wego
go test -run '^ExampleNewEchoRPC$' ./examples/rpc
go generate ./examples/remote ./examples/rpc ./internal/rpctest/detail
go test ./cmd/wego-gen ./examples/rpc ./examples/remote ./internal/rpctest/detail
go test -C rpc ./...
```

In your contract package use a directive like this one.

```go
//go:generate go run github.com/Jinchenyuan/wego/rpc/cmd/wego-gen -type OrdersRemote -service orders -transport wego
```

| Target | Default file | Server registration | Client constructor |
| --- | --- | --- | --- |
| Mesa (default or `-transport mesa`) | `zz_ordersRemote_remote.gen.go` | `RegisterOrdersRemote` | `NewOrdersRemote` |
| Standalone `-transport wego` | `zz_ordersRemote_rpc.gen.go` | `RegisterOrdersRemoteRPC` | `NewOrdersRemoteRPC` |

Both bindings use the same wire protocol and can coexist. A standalone
client can call a Mesa provider with matching codecs and endpoints such
as `OrdersRemoteHandler.Get`. To use Wego RPC independently of Mesa,
follow these steps.

1. Create a `direct.NewServer()` or `direct.NewMuxServer()`. Pass the server
   and implementation to `RegisterOrdersRemoteRPC` before Start. The
   generated function submits all typed methods to `rpc.Registrar.RegisterRPC`
   atomically. Duplicate or invalid routes leave registration unchanged.
2. Dial the server using `direct.Dial` or `direct.DialPool`, respectively.
   Pass the resulting `rpc.Client` to `NewOrdersRemoteRPC(client, opts...)`.
   The caller owns the connection and closes it after using the proxy.
   Proxies are reusable across goroutines with a concurrency-safe client.
3. Call `orders.Get(ctx, id)` using the original signature. The constructor
   snapshots optional defaults such as `rpc.WithTimeout` and
   `rpc.WithMetadata`. Read incoming fields with `rpc.Metadata(ctx)`.
   A context can shorten the timeout. The generated method fixes its codec,
   overriding a constructor codec option. Calls are never retried.

Use an exported, non-generic interface with directly listed exported unary
methods taking context.Context first and returning error or (value, error).
The default `-codec auto` selects a codec independently for each method.

| Signature after context | Encoding |
| --- | --- |
| One concrete Protobuf message pointer → concrete message pointer, error | Standard Protobuf bytes |
| `[]byte` → `[]byte, error` | Raw bytes |
| Other supported JSON arguments → optional JSON result, error | JSON with arg0, arg1, result and optional error |

Use `-codec raw` or `-codec protobuf` to require the matching signature on
every method, or `-codec json` for JSON methods including byte slices.
Top-level Protobuf messages require the pointer pair signature. Use
`emptypb.Empty` for an empty Protobuf request or response. Use
`-fast-json` to specialize supported JSON records as in the
[Details interface](../internal/rpctest/detail/contract.go).
Binary methods keep their original payloads.

Use `rpc.NewError(code, message)` for information intended for callers.
Generated handlers preserve these errors through wrapping and sanitize
other failures. Use `errors.As` with `*rpc.Error` for application errors
and `*direct.Error` for framework failures. A failed proxy call returns
a zero result.

## Service registration and discovery

The same generated proxy can follow providers as they come and go. See
[the two-provider test](../examples/rpc/discovery_test.go) for both a
process-local registry and a shared etcd cluster. The following example
uses the generated Echo contract and an implementation named impl.

```go
func ping(ctx context.Context, impl Echo) error {
    registry := &discovery.Memory{}
    server := direct.NewMuxServer(direct.WithRegistry(registry))
    if err := RegisterEchoRPC(server, impl); err != nil {
        return err
    }
    if err := server.Start(ctx, "127.0.0.1:0"); err != nil {
        return err
    }
    defer server.Stop(context.Background())

    client, err := direct.NewServiceClient(registry)
    if err != nil {
        return err
    }
    defer client.Close()
    echo, err := NewEchoRPC(client)
    if err != nil {
        return err
    }
    return echo.Ping(ctx)
}
```

For separate processes, import
`github.com/Jinchenyuan/wego/rpc/discovery/etcd` and pass an existing
`*clientv3.Client` to `etcd.New` in each process.

```go
registry, err := etcd.New(cli, etcd.WithTTL(15*time.Second))
if err != nil {
    return err
}
```

The application owns the etcd client. Close the service clients and stop
the servers before closing it. Direct dialing and in-memory discovery do
not import the etcd adapter.

### Provider lifecycle

- `WithRegistry` requires a multiplexed server with at least one service.
  Start binds the socket and publishes one registration per service. A
  failure rolls back earlier registrations and closes the listener.
  Stop withdraws registrations while active RPCs drain. Use a fresh server
  after a failed publication or a stop.
- Each server generates an ID. Use `direct.WithInstanceID("orders-1")`
  for a stable ID unique within each service. A duplicate live registration
  returns `discovery.ErrConflict`. With a wildcard listener, set
  `direct.WithAdvertiseAddress("orders-1.example:0")` to publish a reachable
  hostname and the actual bound port. A nonzero port overrides the bound port.
- The etcd adapter stores leased JSON records under
  `/wego/rpc/v1/<escaped-service>/<escaped-id>`.
  Only valid records matching their key are accepted. The default lease
  lasts 15 seconds. The minimum is 3 seconds. Registry operations default to
  a 3 second timeout, adjustable with `etcd.WithTimeout`.
- Renewal checks ownership every third of the lease lifetime. A missing
  key is reclaimed only if still free. A competing owner stops renewal.
  Inspect `server.RegistrationError()` for renewal failures or conflicts.
  The server keeps serving existing connections during a registry outage.

### Client behavior

- One client can back several generated proxies. Each service starts one
  shared watch on first use. The initial lookup, dialing and request share
  the caller's timeout. Use `client.Instances(ctx, service)` to obtain a
  copy of the latest list sorted by ID. Close the client to stop watches.
- The etcd watch starts at the revision following a consistent snapshot.
  Compaction triggers a fresh snapshot. The adapter refreshes every 15
  seconds even on a silent watch. On a watch error, the client reconnects
  with backoff and uses the last nonempty snapshot for up to 30 seconds
  after the error. Adjust this with `direct.WithStaleTimeout`.
- A confirmed empty list clears membership immediately. Calls then return
  `discovery.ErrNoInstances`. An initial discovery failure, expired snapshot
  or lack of eligible nodes returns `discovery.ErrUnavailable`. Use
  `errors.Is` to check these errors.
- By default the client rotates through instance IDs and opens a pool
  lazily for each instance. Removed or replaced instances finish existing
  calls and their pools close. Network failures temporarily exclude a node
  from new calls for 100 ms, doubling up to 3 seconds. A complete response
  clears this delay. Application errors, codec errors and caller cancellation
  do not exclude a node. **Each call selects at most one instance.**

From the repository root, run `bash scripts/ci/test-etcd.sh` to start a
temporary etcd container and run all three discovery suites. To supply
your own isolated etcd endpoint, use the following commands.

```sh
export WEGO_TEST_ETCD=127.0.0.1:2379
go test -C rpc -race -count=1 ./discovery/etcd
go test -race -count=1 ./examples/rpc ./examples/remote
```

### Optional outlier detection

Enable `direct.WithOutlierDetection()` on a discovery client to isolate
unresponsive methods and limit recovery traffic. This works with all
selectors and needs no server changes or proxy regeneration.

```go
// These are the defaults when the detector is enabled.
detect := direct.WithOutlierDetection(
    direct.WithFailureThreshold(3),
    direct.WithInitialCooldown(500*time.Millisecond),
    direct.WithMaxCooldown(30*time.Second),
    direct.WithHalfOpenRequests(1),
    direct.WithSuccessThreshold(2),
)
client, err := direct.NewServiceClient(registry, detect)
if err != nil { return err }
defer client.Close()
```

For Mesa, pass the option through the caller’s RPC configuration.

```go
caller, err := wego.New(
    wego.WithWegoRPCRegistry(registry),
    wego.WithWegoRPCOptions(direct.WithOutlierDetection()),
)
if err != nil { return err }
defer caller.Shutdown(context.Background())
```

- Each client keeps its own state. A failed dial, broken connection or
  heartbeat timeout isolates the instance across methods. Losing a socket
  counts once even when many calls fail together.
- Consecutive response timeouts isolate only the affected method on that
  instance. For example, a slow `Orders.Get` leaves `Orders.Cancel` available.
  Timeouts count after a successful batch write or when the peer reports
  `deadline_exceeded`. Choose realistic deadlines. Client cancellation,
  local queue expiry, codec errors and overload rejections are neutral.
  Normal and application responses reset the consecutive timeout count.
- After cooldown, an ordinary call selected for the instance probes it.
  Each circuit admits one concurrent probe by default. Two successful
  probes restore normal admission. A repeat failure doubles the cooldown
  with ±20% jitter, capped at 30 seconds. There are no background probes,
  automatic retries or changes to `Instances`. If all candidates are
  isolated or their probe slots are full, calls return
  `discovery.ErrUnavailable`. `ByID` never falls back to another ID.
- Each instance retains up to 1,024 method states. New methods reclaim
  idle healthy entries. If none are available, new methods still use
  instance protection without individual timeout tracking. Changing an
  address resets its history. Updating only the weight preserves it.
- The optional `guard.CircuitBreaker` interceptor remains independent.
  It can reject a whole service method before selection, including calls
  to healthy instances and recovery probes. Leave it off when only local
  outlier isolation is desired. Fixed-address clients and pools do not
  select instances and are unaffected.

See the [two-provider fault tests and performance comparison](../docs/benchmarks/adaptive/README.md).

## Selectors

Import `github.com/Jinchenyuan/wego/rpc/selector`. Set the policy once
on a service client and pass that client to any generated proxy. Existing
proxies need no regeneration. Direct clients and address-bound pools already
have a fixed destination and do not use selection.

### How a service call is routed

`direct.ServiceClient` owns discovery watches and TCP pools. Its
[routing state](internal/routing/state.go) tracks eligible instances, load,
latency and circuit health separately for each service. Changing a weight
preserves the pool and feedback. Replacing an address or re-registering a
removed ID creates a new generation. Calls already in flight can finish on
the old pool without updating the replacement's health.

The client reserves an instance and counts the call under one lock.
Context-based routes and custom selectors run outside that lock. Before
reserving their choice, the client checks that the original generation is
still eligible and has room for a probe if required. The transport then
reports the outcome and, for Adaptive, the measured round-trip time.
Observers receive snapshots after the locks are released.

### Built-in policies

| Policy | Behavior |
| --- | --- |
| `selector.RoundRobin()` | Default. Rotate through eligible IDs independently for each service and client. |
| `selector.Random()` | Choose uniformly among eligible instances. |
| `selector.WeightedRoundRobin()` | Smooth weighted round robin. Publish relative weights with `direct.WithWeight(3)` on a server. Zero and missing weights count as one. |
| `selector.LeastInFlight()` | Choose the fewest outstanding calls from this client, including queued calls. Rotate on ties. |
| `selector.P2C()` | Sample two distinct eligible instances uniformly and choose the one with fewer outstanding calls. |
| `selector.Adaptive()` | Sample the same way, then compare recent method latency multiplied by instance load. |
| `selector.ConsistentHash()` | Apply rendezvous hashing to the key from `selector.WithHashKey(ctx, key)` and each stable instance ID. |
| `selector.ByID()` | Require the exact ID from `selector.WithTarget(ctx, id)`. An absent or cooling target never falls back to another node. |

For example, route calls for a room to a stable instance.

```go
client, err := direct.NewServiceClient(registry,
    direct.WithSelector(selector.ConsistentHash()))
if err != nil {
    return err
}
defer client.Close()
echo, err := NewEchoRPC(client)
if err != nil {
    return err
}
return echo.Ping(selector.WithHashKey(ctx, "room-42"))
```

Routing hints stay local to the client. Each policy reads only its own
hint. Missing values produce `selector.ErrMissingHashKey` or
`selector.ErrMissingTarget`. Set stable instance IDs for repeatable hashing.
When an instance becomes ineligible, its keys move to other eligible
instances. Use ByID if changing the destination would be incorrect.
A missing target in a nonempty service returns `discovery.ErrUnavailable`.

### Adaptive routing

Use P2C for similarly fast replicas when comparing every instance would be
expensive. Use Adaptive when a replica can remain connected but become
slow, especially with too little concurrent traffic to expose a queue.
Both policies ignore instance weights. Keep `WeightedRoundRobin` for
configured traffic ratios and `ByID` for strict affinity.

```go
route := direct.WithSelector(selector.Adaptive(selector.WithDecay(10*time.Second)))
detect := direct.WithOutlierDetection()
client, err := direct.NewServiceClient(registry, route, detect)
if err != nil { return err }
defer client.Close()
```

For Mesa, use `wego.WithWegoRPCOptions(route, detect)`. Both policies
can run without `detect`. Outlier detection independently limits traffic
to failing instances. When the sampled pair contains an eligible half-open
probe, it gets priority within the configured probe budget. Successful
probes refresh the latency estimate. An expired request is never replayed.

- Each service client tracks Peak EWMA separately per instance and method.
  The score is the estimated latency times `1 + instance in-flight calls`.
  Higher latencies raise the estimate immediately. Lower observations and
  idle estimates decay exponentially. The default time constant is 10 seconds.
  Shorter values follow changes faster but are more sensitive to noise.
- The interval starts when the writer prepares the request and ends when
  the reader delivers the response. It includes batching and network time.
  Discovery, pool acquisition, request encoding and response decoding are
  excluded. Successes and business responses supply latency samples.
  A response timeout supplies a lower bound. Local cancellation, codec
  errors and fast overload rejections supply no sample.
- A fresh method gets a chance to collect its first sample. If that
  sample is outstanding, a measured peer gets preference. Once both have
  samples, one selection in 64 on average explores a random member of the
  pair. Slow replicas can therefore still affect tail latency.
- Adaptive shares the 1,024 method slots per instance with outlier
  detection. At capacity, untracked names use in-flight comparison.
  Calling `Select` directly or through a custom wrapper also uses P2C
  because only a directly installed policy receives transport feedback.

See the [routing experiments](../docs/benchmarks/adaptive/routing.md)
for comparisons under equal load, persistent slowness and timeouts.

### Routing diagnostics

Query the local view of a discovery client at any time. Mesa exposes the
same snapshot through `m.RPCHealth(ctx, service, method)`. Use the wire
method name from the generated proxy. Pass an empty method to read only
instance-level information.

```go
nodes, err := client.HealthSnapshot(ctx, "orders", "OrdersRemoteHandler.Get")
if err != nil { return err }
for _, node := range nodes {
    if node.Transport.State == direct.Open || node.Method.State == direct.Open {
        fmt.Println(node.Instance.ID, node.Transport.RetryAt, node.Method.RetryAt)
    }
}
```

Like `Instances`, the query starts a watch if needed and returns an owned
slice sorted by ID. It includes isolated providers. A read creates no pool
or method record and consumes no probe slot. It takes the client lock for
a scan of current providers, so use it for diagnostics outside the call path.

- `InFlight` covers all methods. `MethodTracked` distinguishes an unseen or
  evicted method from a tracked, healthy method. `PeakEWMA` is the decayed
  latency at read time, before multiplying by load. A zero `LastSample`
  means no latency has been recorded.
- `Closed` admits calls normally. `Open` lasts until the jittered `RetryAt`.
  `HalfOpen` means cooldown has expired. All probe slots may still be in
  use. `Failures` counts current consecutive failures and resets on a trip.
  `Probes` counts outstanding probes and `Successes` counts successful
  probes toward recovery. Without outlier detection, transport state
  reflects the client's basic connection backoff, without probe limits.

Routing telemetry is off by default. In Mesa, add
`wego.WithWegoRPCRoutingTelemetry()` alongside `wego.WithWegoRPCOptions(...)`.
For standalone clients, install the observer directly.

```go
metrics := telemetry.NewRegistry()
client, err := direct.NewServiceClient(registry,
    direct.WithSelector(selector.Adaptive()),
    direct.WithOutlierDetection(),
    direct.WithClientInterceptor(observe.Tracing(provider)),
    direct.WithRoutingObserver(observe.Routing(metrics)),
)
if err != nil { return err }
defer client.Close()
```

The existing metrics handler exports these counters. Each has `service`
and `method` labels. Transport events use an empty method. New routes
over 1,024 pairs or names over 128 bytes share the `_other` bucket.

| Counter | Additional labels | Meaning |
| --- | --- | --- |
| `wego_rpc_client_isolations_total` | `scope`, `reason` | Opened or reopened after a timeout, transport error, disconnect or heartbeat failure. |
| `wego_rpc_client_probes_total` | `scope`, `result` | Completed probe with a success, failure or neutral result. |
| `wego_rpc_client_recoveries_total` | `scope` | Circuit returned to closed. |
| `wego_rpc_client_no_eligible_total` | none | Providers exist but isolation or exhausted probe slots exclude all of them. |

Scope is `transport` or `method`. A single probe can exercise both circuits.
A failed probe also counts as a new isolation. Empty discovery results and
missing target IDs do not count as exhausted candidates.

Recorded RPC client spans receive `wego.rpc.instance.id`, `wego.rpc.selector`,
`wego.rpc.probe` and, when available, `wego.rpc.peak_ewma_ms` at selection.
Call-related transitions add `wego.rpc.isolated`, `wego.rpc.recovered` or
`wego.rpc.no_eligible` events. Socket and heartbeat notifications from I/O
workers only contribute metrics. The observer creates no spans or workers.
Instance IDs never appear in metric labels. Use opaque IDs suitable for
tracing and restrict access to health snapshots, which include addresses.

An explicit `direct.WithRoutingObserver` overrides Mesa's routing observer.
Callbacks run synchronously outside client and pool locks. Keep them fast,
concurrent-safe and independent of client shutdown. See the
[multi-instance experiments](../docs/benchmarks/adaptive/scale.md) for
overhead and recovery measurements.

### Custom selection

Implement `selector.Selector` or use `selector.Func`. This example routes to
a requested ID when supplied and uses round robin otherwise.

```go
byID, rotate := selector.ByID(), selector.RoundRobin()
policy := selector.Func(func(ctx context.Context, nodes []discovery.Instance) (discovery.Instance, error) {
    if selector.Target(ctx) != "" {
        return byID.Select(ctx, nodes)
    }
    return rotate.Select(ctx, nodes)
})
client, err := direct.NewServiceClient(registry, direct.WithSelector(policy))
```

- The selector runs synchronously outside client locks. Implementations
  must support concurrent use and respect cancellation. The call deadline
  includes selection. Closing the client cancels pending selector contexts.
- Each callback receives a private, nonempty slice of eligible instances
  for one service, sorted by ID. Read the service from `nodes[0].Service`,
  the generated endpoint from `selector.Method(ctx)`, and a snapshot of
  local load from `selector.InFlight(ctx, id)`.
- Return one supplied instance unchanged or an error. An unrecognized
  result yields `selector.ErrInvalidSelection`. If a selected instance was
  retired, replaced or isolated in the meantime, the client returns
  `discovery.ErrUnavailable`. Selector errors propagate without a fallback
  or replay. The client retains ownership of all connections.
- See the [generated proxy tests](../examples/rpc/discovery_test.go),
  [selection tests](direct/selection_test.go) and
  [routing state tests](internal/routing/state_test.go).
  To measure selection and release separately from TCP, run
  `go test -C rpc -run '^$' -bench '^Benchmark(Selector|OutlierSelector|TwoChoices)$' -benchmem ./direct`.

## Unary interceptors

All hooks are opt-in. Both server modes, serial clients, pools and service
clients support them. A service client runs its hooks once around the whole
call, including discovery, selection, pool acquisition, I/O and decoding.
The selected pool does not run them a second time.

The following setup uses `rpc/guard`, `rpc/observe`, `rpc/direct` and the
project's `telemetry` package. Supply an OpenTelemetry tracer provider
such as `runtime.TracerProvider()`. The numbers illustrate configuration
and should reflect the capacity of the deployment.

```go
metrics := telemetry.NewRegistry()
tracing := observe.Tracing(provider)
measure := observe.Metrics(metrics)
logCalls := observe.Logging(slog.Default(), 250*time.Millisecond)

server := direct.NewMuxServer(
    direct.WithRegistry(registry),
    direct.WithServerInterceptor(tracing, measure, logCalls,
        guard.RateLimit(1000, 100), guard.MaxConcurrent(64)),
)
client, err := direct.NewServiceClient(registry,
    direct.WithClientInterceptor(tracing, measure, logCalls,
        guard.CircuitBreaker(5, 10*time.Second)),
)
```

Register handlers and start the server as in the discovery example. Pass
the client to the generated proxy. The caller owns the client, server,
metrics handler and tracer provider. No listener or exporter is created by
an interceptor. See the [end-to-end example](../examples/rpc/observe_test.go).

### Execution and errors

- `rpc.Interceptor` receives the context and `rpc.CallInfo` with service,
  method, codec and side. Return a derived context, an optional
  `rpc.Finish` function and an optional rejection error. Entry runs in
  registration order. Completion runs in reverse order, including on
  rejection and handler panic. No hook can replay the request.
- Hooks run synchronously and must support concurrent calls. Keep the
  caller's cancellation and deadline. You may shorten the deadline. A nil
  context, removed or extended deadline, or panic at entry fails the call.
  Completion hooks cannot change the return value. A panic in one completion
  hook does not prevent the others from releasing their resources.
- Server hooks run after transport admission and route lookup, before request
  decoding. They see `rpc.Metadata(ctx)` and finish after response encoding,
  before the socket write. Malformed frames, unknown routes and overload
  rejected by transport limits bypass the server hooks. Client hooks observe
  the returned failure. Server rejection exposes only a known framework
  status, with private error details suppressed.
- `direct.Status(err)` yields a bounded status such as `ok`,
  `application_error`, `resource_exhausted` or `deadline_exceeded`.
  Regenerate JSON contracts with the updated `wego-gen` and your original
  binding to add the `RPCError()` accessor. Older standalone proxies still work,
  but their JSON business failures appear as successful exchanges to hooks.
  Protobuf and Raw already carry application errors in the wire status.

### Admission and circuit breaking

- Put observers before guards to count rejected calls. Each limiter instance
  owns one process-local budget shared by its users. Use separate instances
  for separate budgets. `guard.RateLimit(rate, burst)` uses a token bucket.
  `guard.MaxConcurrent(limit)` reserves one slot until completion. Both reject
  immediately. Clients see `direct.ErrRateLimited` or `direct.ErrBusy` for
  local rejection, and `resource_exhausted` for server rejection.
- `guard.CircuitBreaker(threshold, cooldown)` tracks service and method pairs
  on the client. Transport failures, deadlines and remote internal or
  unavailable responses count toward the threshold. Success and application
  responses reset the count. Cancellation, missing targets and local
  admission failures do not trip it. Open circuits return
  `direct.ErrCircuitOpen`. One new call probes after cooldown. A failed
  probe opens the circuit again. Use stable contract names as the breaker
  retains per-route state for its lifetime. No automatic retries occur.
- Nonpositive rate, concurrency limit, breaker threshold or cooldown
  disables the respective guard. Burst defaults to one.

### Telemetry

- `observe.Tracing` creates client and server spans. It propagates W3C
  `traceparent`, `tracestate` and `baggage` independently of application
  metadata. A nil provider uses the global provider. Application metadata
  cannot set the reserved keys. The existing frame size limits still apply.
  Each tracing interceptor caches span names and start options for up to
  1,024 combinations of service, method, codec and side. Names longer than
  128 bytes bypass the cache. Span creation and propagation run per call.
- Expose `metrics.Handler()` on the application's metrics endpoint.
  `observe.Metrics` records `wego_rpc_client_` and `wego_rpc_server_` series
  with suffixes `in_flight`, `requests_total`, `request_duration_seconds_sum`
  and `request_duration_seconds_count`. Labels identify service and method.
  Completed calls also include status. After 1,024 routes or for names over
  128 bytes, new labels are grouped under `_other`.
- `observe.Logging` emits structured warnings for errors and slow calls.
  A nonpositive duration logs errors only. Install tracing before logging to
  include trace and span IDs. Built-in observers omit payloads, application
  metadata and error messages from logs, metric labels and span status.
- Run `go test -run '^$' -bench '^BenchmarkUnaryHooks$' -benchmem ./benchmarks/rpc`
  to compare a generated loopback Ping with and without metrics.

## Multiplexed calls

Use [the concurrent example](direct/example_test.go) as a starting point.
The [stage 3 measurements](../docs/benchmarks/mux/README.md) compare the
two modes at equal connection counts. The [P0 measurements](../docs/benchmarks/kratos/p0/README.md)
cover single-connection contention, batched I/O and generated Protobuf calls.
The [P1 results](../docs/benchmarks/kratos/p1/README.md) measure
tracing, metadata and client allocation changes against that baseline.

- Create a server using `direct.NewMuxServer(opts...)`. Register typed
  handlers and start it exactly as for the serial server below. Handlers
  may run concurrently even for requests from the same TCP peer.
- Create a shared client with `direct.DialPool(ctx, address, opts...)`.
  It implements `rpc.Client`. Use the same Call, codecs and metadata options
  as for a serial client. `Close()` interrupts I/O, releases queued callers
  and waits for the I/O goroutines. `Stats()` snapshots live connections,
  reservations, waiters, successful and failed dials, late replies and
  heartbeat failures.
- Use a mux server for a pool. There is no protocol negotiation. A serial
  client can also call a mux server. The stage 2 server does not implement
  concurrent handling or Cancel.

| Option | Default | Purpose |
| --- | ---: | --- |
| WithPoolSize | 2 | Maximum TCP connections to one address |
| WithMaxInFlight | 64 | Per-connection limit, configured independently on client and server |
| WithMaxWaiters | 256 | Client callers waiting for capacity |
| WithMaxHandlers | 1,024 | Concurrent handlers across all server connections |
| WithHeartbeat | 15 s / 5 s | Probe after read inactivity and bound the Pong wait |
| WithIdleTimeout | 60 s | Retire unused pool connections and expire idle server sockets |

DialPool opens one connection immediately, grows on demand and picks the
least loaded available connection. Only one dial may run at a time.
Following a failed dial the pool delays the next attempt by 10 ms, doubling
to 1 s until a dial succeeds. A new call may replace a lost or expired
connection. **No submitted request is retried.** If the connection fails,
any outstanding call may already have run. Applications must decide what
to do with an uncertain outcome.

Slot acquisition, dialing, encoding, writing and waiting for a reply share
the caller's budget. When all slots are taken, callers wait up to that
budget. A healthy connection hands each released slot to the oldest
queued caller. Changes to pool membership wake waiters to select again.
An overflowing wait or send queue returns `direct.ErrBusy`.
The server rejects excess work with `resource_exhausted` while continuing
to read control frames. Set limits with encoded frame sizes and decoded
objects in mind. The limits count requests, not bytes.

Each client connection has one reader and one writer. The writer assigns
strictly increasing IDs in send order and refreshes the timeout before
writing. The reader transfers each complete response to its waiter, which
owns decoding. Neither loop decodes into a caller's response object.
Per-frame scratch space stays owned until its last use, then returns to
a pool with the same 128 KiB retention limit. Replies can arrive in any
order. IDs for completed or canceled requests are discarded on arrival.
An unissued ID, wrong codec for a live call, malformed frame or I/O error
retires the connection and fails its remaining calls.

The pool can reuse a request record and its reply channel after receiving
the matching response. Calls abandoned while the writer might still see
them are left to the garbage collector. The pool drains slot notifications
under its lock before reusing them, including when cancellation races a handoff.

The mux reader uses a per-connection read buffer. Both endpoints can
write up to 16 ready frames together, capped at 32 KiB per batch. They
never wait to fill a batch. Larger frames travel alone. A request batch
uses the earliest write deadline in it. Queued replies retain server
admission slots until the writer takes ownership.

Cancellation removes the pending call and queues a best-effort Cancel frame
for sent requests. A handler should watch its context. The original
deadline remains the fallback if Cancel cannot be delivered. Canceling a
request does not interrupt another call's I/O. A failed or partial frame
write still invalidates the shared stream. A stalled handler cannot block
dispatch of other admitted requests, though TCP writes on a connection
are still serialized.

Heartbeats run on the writer's maintenance tick. Pass
`WithHeartbeat(0, 0)` to disable probes. Probes do not extend client idle
retention. On graceful shutdown the server stops admitting work and sends
GoAway. The pool drains the connection, rejecting further submissions with
`direct.ErrDraining` if no replacement is available. Stop's context
bounds the drain. On disconnect or forced stop, active handlers receive
context cancellation.

## Serial direct calls

See the [runnable Protobuf example](direct/example_test.go) and
[paired measurements](../docs/benchmarks/direct/README.md).

1. Create a server with `direct.NewServer`. Before calling `Start`, register
   each service and method with `direct.Register`. A handler has signature
   `func(context.Context, *Request) (*Response, error)`. Raw uses `*[]byte`
   on both sides of the handler. For Protobuf use pointers to generated
   messages. The route has one fixed encoding. Registration rejects duplicate
   and invalid names. Calls dispatch through typed functions without reflective
   invocation.
2. `Start(ctx, "127.0.0.1:0")` binds synchronously. Get the actual endpoint
   from `Addr().String()`. Canceling the startup context forces shutdown.
   `Stop(ctx)` closes the listener and idle sockets, then drains active calls.
   Once the stop budget runs out it cancels handler contexts, closes remaining
   sockets and returns the context error. Handlers must honor cancellation.
   A repeated Stop can wait for the handlers to exit.
3. `direct.Dial(ctx, address)` opens one TCP connection. The client implements
   `rpc.Client`. Use `Call(ctx, service, method, req, &rsp, opts...)`, then
   `Close()` when finished. Concurrent calls on a client queue for exclusive
   access. Use independent serial clients or the multiplexed pool for parallel work.
   A serial client cannot reconnect or retry.
4. Calls default to JSON. Select `rpc.WithCodec(codec.Protobuf)` for binary
   messages and `rpc.WithCodec(codec.Raw)` for a byte slice. Attach application
   fields with `rpc.WithMetadata` and read a copy with `direct.Metadata(ctx)`.
   The generated JSON methods and the standard fallback use the same wire
   number. Custom fast methods must preserve the output prefix and copy any
   retained input.

| Setting | Default | Scope |
| --- | ---: | --- |
| WithDialTimeout | 3 s | Dial |
| WithRequestTimeout | 5 s | Client and server budgets |
| WithIdleTimeout | 60 s | Server waiting for a full header |
| WithMaxConnections | 1,024 | Server, excess sockets closed |
| WithLimits | 16 KiB / 8 MiB | Metadata / body in either direction |

TCP uses the Go default TCP_NODELAY and 30 s keepalive. The transport reads
a header before growing the receive area and reads the remaining bytes in
one exact-length operation. The encoder appends into a private send buffer
with header space reserved. Each direction starts with 4 KiB. Buffers larger
than 128 KiB are dropped after the exchange.

The client takes the earliest of its request timeout, `rpc.WithTimeout`
and the caller's context deadline. Waiting for the connection and synchronous
encoding consume this budget. Cancellation during encoding waits until the
encoder releases the request. No bytes are sent if cancellation is observed
before transmission. During I/O, cancellation closes the socket. The server
uses the smaller of its own timeout and the incoming budget from header
receipt. The serial client does not send Cancel frames, so a handler may continue
until its deadline after the client disconnects. Decoding a complete
reply runs synchronously. Deadlines cannot preempt user code.

A malformed frame, I/O error or mismatched response type, ID or codec ends
the connection. After such a failure dial a new client. A complete codec
failure or framework error leaves the stream aligned. Use `errors.As` to
inspect `*direct.Error`. Possible codes include `service_not_found`,
`method_not_found`, `unsupported_codec`, `invalid_argument`,
`resource_exhausted`, `deadline_exceeded` and `internal`. Handler errors
and panics are sanitized. Generated JSON methods keep business errors in
the typed response. Binary methods use the public status described below.
A transport error after sending does not establish whether the handler ran. No request is replayed.

The server answers Ping with Pong. Streaming, TLS and authentication
remain out of scope. Use only on trusted test networks.

## Wire format

One frame consists of a 24-byte header, metadata, then a body. There is no
padding or trailing delimiter. All integers are unsigned and big-endian.
Lengths count bytes. The Go struct layout is independent of this format.

| Offset | Bytes | Field | v1 rule |
| ---: | ---: | --- | --- |
| 0 | 2 | Magic | `57 47` (ASCII WG) |
| 2 | 1 | Version | 1 |
| 3 | 1 | Type | See message table |
| 4 | 2 | Flags | Codec and error bit |
| 6 | 2 | MetadataLen | Length of the metadata block |
| 8 | 8 | RequestID | Scoped to a connection |
| 16 | 4 | BodyLen | Length of the encoded payload |
| 20 | 4 | Timeout | Remaining request budget in milliseconds |

| Type | Number | RequestID | Contents |
| --- | ---: | --- | --- |
| Request | 1 | Nonzero | Service and method metadata, encoded body |
| Response | 2 | Same as request | Same codec as request, result or error |
| Cancel | 3 | Same as request | Empty |
| Ping | 4 | 0 | Empty |
| Pong | 5 | 0 | Empty |
| GoAway | 6 | 0 | Empty |

Requests start at ID 1 and increase on each connection. The connection owner
must drain and replace a connection before ID reuse. Correlation of responses
and cancellations, matching the response codec and handling late replies are
connection-level responsibilities. Stream types 0x10 through 0x12 are
reserved. Version 1 rejects all unrecognized types.

Bits 0–3 of Flags select the codec. Bits 4–7 reserve compression and bits
9–15 reserve future features. All reserved bits must be zero. Control frames
have zero flags, metadata length, body length and timeout. Bit 8 (`0x0100`)
is valid only for a Response carrying an error. That response keeps
the original codec, requires a nonempty `error-code`, may include a public
`error-message`, and has an empty body. JSON business errors stay in the typed
response body. Protobuf and Raw do not have that envelope. For these
codecs the runtime reserves the `application.` prefix in `error-code`
for public application errors. The client strips the prefix and returns
`*rpc.Error`. Invalid or oversized public fields fall back to an internal
framework error without exposing private details.

Only a Request may set Timeout. Zero leaves the timeout to server policy.
At send time the runtime converts a positive remaining duration using
`TimeoutMillis`, rounding up to milliseconds and saturating at 4,294,967,295.
An exhausted budget fails locally with `context.DeadlineExceeded`. The server
should start counting as soon as the header is read. The caller's deadline
still applies during transit. No clock synchronization is required.

### Metadata and bounds

Each entry has a one-byte key length, two-byte value length, key bytes and
value bytes. Entries fill the block exactly, with no count or ordering
requirement. Keys match `[a-z0-9_.-]+` and values are UTF-8. Duplicate keys
are invalid. A Request requires nonempty `service` and `method`. Only error
frames may carry `error-code` or `error-message`. Use `AppendUserMetadata` for
application fields. It also protects `traceparent`, `tracestate` and `baggage`
from being overwritten. Use `AppendMetadata` for runtime-owned fields.

| Limit | Value |
| --- | ---: |
| Metadata block | 16 KiB by default |
| Encoded body | 8 MiB by default |
| Fields | 64 |
| Key | 255 bytes |
| Value | 8 KiB |

Zero fields in `protocol.Limits` select the defaults. Both endpoints should
agree on overrides. The frame layer checks wire widths, configured bounds
and host integer overflow before allocating payload storage. These bounds
apply to encoded bytes, not the size of decoded Go objects. The TCP transport
discards buffers with capacity above 128 KiB.

The following bytes encode request 7 for `orders.Get` with 123 ms remaining,
28 metadata bytes and the JSON body `{}`. See `TestFrameWire`.

```text
57 47 01 01 00 01 00 1c 00 00 00 00 00 00 00 07
00 00 00 02 00 00 00 7b
07 00 06 73 65 72 76 69 63 65 6f 72 64 65 72 73
06 00 03 6d 65 74 68 6f 64 47 65 74
7b 7d
```

## Payload codecs

| Number | Codec | Encode input | Decode destination |
| ---: | --- | --- | --- |
| 0 | None | Control frames only | No decoder |
| 1 | JSON | Values accepted by encoding/json | Non-nil pointer |
| 2 | Raw | []byte | *[]byte |
| 3 | Protobuf | Non-nil proto.Message | Non-nil mutable proto.Message |

`codec.Lookup` rejects all other values. At the call boundary the default
zero option leaves selection to the generated method. The direct client defaults
to JSON. Binary methods require an explicit Protobuf option. An explicit
`rpc.WithCodec(codec.Raw)` selects raw bytes. A type mismatch fails without
trying another format. Generated Fast JSON shares JSON's encoding number.

Protobuf uses the standard binary wire format with no inner length prefix,
type name or schema. Both ends must agree on the message descriptor for a
method. Empty messages and messages containing only defaults may occupy
zero bytes. Unknown fields survive decoding. Compare messages with
`proto.Equal` because map encoding order can vary. No gRPC stack or protoc
installation is required for this stage.

```go
c, err := codec.Lookup(codec.Protobuf)
if err != nil {
    return err
}
body, err := c.MarshalAppend(nil, wrapperspb.String("order-1"))
if err != nil {
    return err
}
var result wrapperspb.StringValue
return c.Unmarshal(body, &result)
```

## Ownership and failures

- `AppendFrame` computes lengths from its input slices. The appended region
  must not overlap its inputs. `WriteFrame` validates before writing and
  handles short writes. Serialize concurrent writes outside this package.
- `ParseFrame` returns capped views into the original bytes and the exact
  number consumed. On incomplete input it returns `ErrIncompleteFrame` and
  consumes zero bytes. Preserve the original bytes and retry with more data.
- `ReadFrame` reads exactly one frame. Supply scratch with capacity at least
  the larger of 24 and the combined metadata and body length to avoid
  allocations. The next read can overwrite both slices. Finish using them
  first. Keep asynchronous send buffers alive through write completion.
- Clean EOF between frames yields `io.EOF`. Truncation yields
  `io.ErrUnexpectedEOF`. Discard a connection after a malformed frame or a
  failed write. A codec error on a complete frame affects only that request.
- `DecodeMetadata` returns owned strings. The codecs replace the destination
  after successful decoding. Raw clones the byte slice. JSON decodes into
  fresh storage. For caller-owned targets, Protobuf stages the message and
  commits via Reset and Merge. Server requests and `rpc.BindProtobuf` responses
  decode directly into fresh messages, discarded on failure. Existing proxies
  still work. Regenerate them with the updated `wego-gen` to use this client
  optimization.
  Custom JSON methods must copy retained input. Wrapped codec failures support
  `errors.Is` and `errors.As`. Keep underlying error details local.

## Verification

Run from the repository root with Go 1.26 or later.

```sh
go test -C rpc ./...
go test -C rpc -race -count=40 ./...
go test -C rpc -run '^$' -bench . -benchmem -count=5 ./...
for target in DecodeHeader ParseFrame DecodeMetadata; do
  go test -C rpc -run '^$' -fuzz="^Fuzz${target}$" -fuzztime=30s ./internal/protocol
done
for target in JSONCodec ProtobufCodec; do
  go test -C rpc -run '^$' -fuzz="^Fuzz${target}$" -fuzztime=30s ./codec
done
```

## Stage 1 microbenchmarks

Medians of five samples using the command above on Go 1.27.1, linux/amd64,
Intel Core i7-12700F, GOMAXPROCS=10. Some samples overlapped other checks.
These numbers measure local CPU and allocations. TCP and RPC dispatch are
outside this benchmark.

JSON and Protobuf encode the same single string field in a
`wrapperspb.StringValue`. Raw handles only its bytes. Input sizes are 128 B
and 64 KiB of repeated ASCII. RoundTrip encodes and decodes once, counting
the encoded body length once for throughput. Encoding reuses a destination
with sufficient capacity. Results for nested messages and escaped strings
will differ.

Frame benchmarks add a 24-byte header and 28 bytes of metadata. ReadNew
and ReadReuse use a bytes.Reader. Parse only inspects the header and metadata
and borrows the payload. Write targets io.Discard and allocates a 24-byte
header. Throughput is omitted where no payload bytes are processed.

| Operation | ns/op | B/op | allocs/op | Encoded body bytes | MB/s |
| --- | ---: | ---: | ---: | ---: | ---: |
| Codec/JSON/128/Encode | 228.9 | 144 | 1 | 140 | 611.6 |
| Codec/JSON/128/Decode | 362.2 | 64 | 1 | 140 | 386.57 |
| Codec/JSON/128/RoundTrip | 642.1 | 208 | 2 | 140 | 218.03 |
| Codec/Protobuf/128/Encode | 59.9 | 0 | 0 | 131 | 2186.92 |
| Codec/Protobuf/128/Decode | 187.4 | 192 | 2 | 131 | 698.93 |
| Codec/Protobuf/128/RoundTrip | 266.9 | 192 | 2 | 131 | 490.76 |
| Codec/Raw/128/Encode | 5.478 | 0 | 0 | 128 | 23368.12 |
| Codec/Raw/128/Decode | 35.52 | 128 | 1 | 128 | 3603.79 |
| Codec/Raw/128/RoundTrip | 41.04 | 128 | 1 | 128 | 3119.17 |
| Codec/JSON/65536/Encode | 43484 | 73829 | 1 | 65548 | 1507.41 |
| Codec/JSON/65536/Decode | 71191 | 65636 | 2 | 65548 | 920.74 |
| Codec/JSON/65536/RoundTrip | 145017 | 141458 | 3 | 65548 | 452 |
| Codec/Protobuf/65536/Encode | 2386 | 0 | 0 | 65540 | 27468.2 |
| Codec/Protobuf/65536/Decode | 14288 | 65600 | 2 | 65540 | 4587.2 |
| Codec/Protobuf/65536/RoundTrip | 16332 | 65600 | 2 | 65540 | 4012.95 |
| Codec/Raw/65536/Encode | 1094 | 0 | 0 | 65536 | 59926.56 |
| Codec/Raw/65536/Decode | 11168 | 65536 | 1 | 65536 | 5868.21 |
| Codec/Raw/65536/RoundTrip | 13177 | 65536 | 1 | 65536 | 4973.59 |
| Header/Encode | 7.025 | 0 | 0 | — | — |
| Header/Decode | 6.901 | 0 | 0 | — | — |
| Metadata/Append | 75.47 | 0 | 0 | — | — |
| Metadata/Decode | 219.6 | 360 | 6 | — | — |
| Frame/Append/128 | 52.79 | 0 | 0 | — | 3409.65 |
| Frame/Parse/128 | 45.09 | 0 | 0 | — | — |
| Frame/ReadNew/128 | 107 | 184 | 2 | — | 1682.4 |
| Frame/ReadReuse/128 | 64.39 | 0 | 0 | — | 2795.51 |
| Frame/Write/128 | 66.08 | 24 | 1 | — | — |
| Frame/Append/65536 | 1233 | 0 | 0 | — | 53178.05 |
| Frame/Parse/65536 | 45.06 | 0 | 0 | — | — |
| Frame/ReadNew/65536 | 10588 | 73752 | 2 | — | 6194.51 |
| Frame/ReadReuse/65536 | 1232 | 0 | 0 | — | 53249.92 |
| Frame/Write/65536 | 65.96 | 24 | 1 | — | — |
