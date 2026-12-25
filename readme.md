### Project Overview
Wego is a microservices framework for lightweight mobile apps and small game backends.

### Tech Stack

#### Framework
- API gateway / HTTP handler: **Gin**
- RPC transport: **Wego RPC** (native TCP)

#### Drivers
- Database: **pgx** (PostgreSQL driver)
- Cache: **go-redis** (Redis client)

#### Middleware & Components
- Cache: **Redis**
- Database: **PostgreSQL**
- Service discovery & configuration: **etcd**

## How Wego RPC works

Wego RPC runs unary calls over persistent TCP connections. `wego-gen` turns
a Go interface into a typed client proxy and server handlers. Each method's
signature determines whether it uses JSON, Protobuf or raw bytes.

By default, the Mesa client discovers instances through etcd and selects
one using round robin. It sends a frame containing the request ID, routing
metadata and payload. Multiple calls can share a connection. The server
dispatches them concurrently, and the client matches replies by ID even
when they arrive out of order.

### RPC benchmarks

These historical benchmarks measured order lookup performance over loopback TCP with one service
instance and `GOMAXPROCS=4`. Each value is the median of six runs. QPS counts
successful calls per second. p99 is the 99th percentile of call latency.

| Codec | Transport | QPS at 32 callers | p99 (ms) | QPS at 128 callers | p99 (ms) |
| --- | --- | ---: | ---: | ---: | ---: |
| JSON | go-micro v5.19.1 | 26,249 | 4.280 | 27,129 | 14.365 |
| JSON | Wego RPC | 119,749 | 0.834 | 127,009 | 2.435 |
| Protobuf | Kratos v3.0.0 (gRPC) | 98,076 | 1.246 | 104,722 | 2.941 |
| Protobuf | Wego RPC | 178,426 | 0.591 | 264,712 | 1.508 |

Compare rows within each codec. The archived [JSON benchmark](examples/remote/mesa-compare/README.md)
used each transport's default pool settings. The [Protobuf benchmark](examples/remote/kratos-compare/p1/README.md)
used up to two TCP connections for Wego RPC and two gRPC channels for Kratos.

#### Direct Protobuf calls with rpcx and Kitex

Two separate tests measured order lookups over loopback TCP without service discovery.
Both used Go 1.27.1 and `GOMAXPROCS=4`. The table shows the median of six runs
per configuration. Compare each framework with the Wego RPC row directly below it.
The two connection counts correspond to 32 and 128 concurrent callers.

| Transport | TCP connections (32 / 128) | QPS at 32 callers | p99 (ms) | QPS at 128 callers | p99 (ms) |
| --- | ---: | ---: | ---: | ---: | ---: |
| [rpcx v1.9.4](examples/remote/rpcx-compare/README.md) | 2 / 2 | 149,599 | 0.719 | 169,307 | 1.961 |
| Wego RPC | 2 / 2 | 184,129 | 0.706 | 277,628 | 1.369 |
| [Kitex v0.16.4](examples/remote/kitex-compare/README.md) (TTHeader Framed) | 32 / 128 | 208,839 | 0.499 | 190,428 | 2.202 |
| Wego RPC | 2 / 2 | 184,636 | 0.512 | 271,821 | 1.443 |

At 128 callers, Wego RPC handled 64% more calls per second than rpcx and 43% more
than Kitex in their respective tests. At 32 callers, Kitex handled more calls per
second when Wego RPC used two connections. In a [follow-up test](examples/remote/kitex-compare/pool.csv),
Wego RPC reached 207,553 QPS with four connections, close to Kitex's 205,984 QPS.

## Wego RPC with Mesa

Wego RPC is the only built-in RPC transport. Configure discovery with
`wego.WithEtcdConfig` or pass a shared in-memory registry with
`wego.WithWegoRPCRegistry` for local tests. Mesa opens a TCP listener only
when you register handlers. An HTTP-only app can run without a registry.

When upgrading, remove transport selection options and regenerate the
contracts on both peers with the updated `wego-gen`. The generated
`RegisterOrdersRemote` and `NewOrdersRemote` entry points keep their names.
See the [Mesa integration guide](rpc/README.md#mesa-integration) and
[multi-service tests](examples/remote/mesa_rpc_test.go).

### Generate a service proxy

Define the contract in a Go package shared by the caller and provider.
The default generator creates a Mesa proxy and typed handlers in one file.
Each method gets an endpoint such as `OrdersRemoteHandler.Get`.

```go
//go:generate go run github.com/Jinchenyuan/wego/cmd/wego-gen -type OrdersRemote -service orders

type OrdersRemote interface {
    Get(ctx context.Context, id string) (Order, error)
    Cancel(ctx context.Context, id string) error
}
```

Run `go generate ./...` and commit the generated file. Alternatively, install
the CLI with `go install github.com/Jinchenyuan/wego/cmd/wego-gen@<version>`
using your Wego module version, then run `wego-gen -type OrdersRemote -service orders`
in the contract directory. Use `-dir` to select the input package and `-out`
to override the filename. The default service name strips the final `Remote`
and lowercases the first letter.

### Optional JSON generation for repeated records

For contracts that carry many rows, add `-fast-json` to the generator
command. See the [Details contract](examples/remote/internal/detail/contract.go)
and [paired measurements](examples/remote/p2-codec/README.md).

```sh
go run github.com/Jinchenyuan/wego/cmd/wego-gen -type Details -service orders -fast-json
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

### Serve and call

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
var businessErr *remote.Error
if errors.As(err, &businessErr) {
    // Inspect businessErr.Code, e.g. "invalid_argument".
}
```

Return `remote.NewError(code, message)` for errors callers should see.
Generated handlers hide unexpected error details. A call shares one timeout
across discovery, queueing, dialing and I/O. Wego RPC never retries a
submitted request. Handlers should honor `ctx.Done()`.

For services with multiple providers, combine [adaptive routing](rpc/README.md#adaptive-routing)
with [outlier detection](rpc/README.md#optional-outlier-detection) on the caller.
Inspect the local view with `m.RPCHealth(ctx, "orders", "OrdersRemoteHandler.Get")`.
Add `wego.WithWegoRPCRoutingTelemetry()` to enable
[routing counters and trace annotations](rpc/README.md#routing-diagnostics).

## Standalone Wego RPC proxies

Use `-transport wego` for an independent TCP client and server. Register
the implementation with `RegisterOrdersRemoteRPC` and pass a serial client, a
multiplexed pool or a service client to `NewOrdersRemoteRPC`.
For [service discovery](rpc/README.md#service-registration-and-discovery),
configure a multiplexed server with `direct.WithRegistry`. Use an in-memory
registry or the native etcd adapter for automatic registration.
Service clients default to round robin. Use `direct.WithSelector` for
[other built-in or custom routing policies](rpc/README.md#selectors).
[Optional unary interceptors](rpc/README.md#unary-interceptors) add admission
limits, circuit breaking, OpenTelemetry tracing, Prometheus metrics and slow
call logging. Both proxy types use the same wire protocol and can coexist.
See the [native RPC guide](rpc/README.md)
and [runnable JSON, Protobuf and Raw example](examples/rpc/contract_test.go).

```sh
go run ./cmd/wego-gen -dir ./examples/remote -type OrdersRemote -service orders -transport wego
go test ./examples/rpc
```

## Reminder MVP

The framework now includes a minimal reminder worker built on PostgreSQL and the Mesa lifecycle.

### Included capabilities

- Store reminder records in PostgreSQL
- Poll due reminders in the background
- Deliver reminders through a user-supplied notifier
- Retry failed deliveries with backoff
- Recover stale processing reminders after restart
- Cancel or reschedule reminders by key

Reminder dispatch is sequential by default. Set `DispatchConcurrency` on
`ReminderComponentConfig` to a value greater than one to process a claimed
batch in parallel; configure this only when the notifier supports concurrent
calls.

### Basic usage

```go
mesa, err := wego.New(
	wego.WithDSN(dsn),
)
if err != nil {
	panic(err)
}

svc := reminder.NewService(
	mesa.DB,
	reminder.NotifierFunc(func(ctx context.Context, r *reminder.Reminder) error {
		// send email, push, webhook, etc.
		return nil
	}),
)

// Run versioned migrations before starting Mesa (normally in deployment tooling).
if err := reminder.Migrate(context.Background(), mesa.DB); err != nil {
	panic(err)
}

if err := mesa.RegisterComponent(svc); err != nil {
	panic(err)
}

reminderSvc, ok := wego.GetComponentAs[*reminder.Service](mesa, svc.Name())
if !ok {
	panic("reminder component not found")
}

_, err := reminderSvc.Create(context.Background(), reminder.CreateParams{
	Key:        "order-123-pay-deadline",
	UserID:     "42",
	Channel:    "in_app",
	Payload:    `{"title":"Payment due soon"}`,
	ScheduleAt: time.Now().Add(10 * time.Minute),
})
```

### Querying and state errors

Reminder schema changes are explicit: call `reminder.Migrate(ctx, db)` before the worker starts. `Service.Start` never creates or alters tables.

```go
item, err := reminderSvc.GetByKey(ctx, "order-123-pay-deadline")
if errors.Is(err, reminder.ErrNotFound) {
	// handle a missing reminder
}

page, err := reminderSvc.List(ctx, reminder.ListParams{
	UserID:   "42",
	Statuses: []reminder.Status{reminder.StatusPending},
	Limit:    50,
})
nextPage, err := reminderSvc.List(ctx, reminder.ListParams{
	UserID: "42",
	Limit:  50,
	Cursor: page.NextCursor,
})

_ = item
_ = nextPage
```

`Create` returns `ErrAlreadyExists` for duplicate keys. Cancel and reschedule return `ErrNotFound` for unknown keys and `ErrStateConflict` when the current state does not allow the operation. Canceling an already canceled reminder succeeds.

### Dispatcher notifier

When reminder scenes grow, you can register handlers by `channel`, by payload `type`, or by an exact `channel + type` route.

```go
dispatcher := reminder.NewDispatcherNotifier()

_ = dispatcher.RegisterChannel("in_app", reminder.NotifierFunc(func(ctx context.Context, r *reminder.Reminder) error {
	// generic in-app delivery
	return nil
}))

_ = dispatcher.RegisterType("payment_due", reminder.NotifierFunc(func(ctx context.Context, r *reminder.Reminder) error {
	// shared payment_due template logic
	return nil
}))

_ = dispatcher.Register("sms", "payment_due", reminder.NotifierFunc(func(ctx context.Context, r *reminder.Reminder) error {
	// exact route for sms + payment_due
	return nil
}))

_ = dispatcher.SetFallback(reminder.NotifierFunc(func(ctx context.Context, r *reminder.Reminder) error {
	// last-resort handler
	return nil
}))

mesa, err := wego.New(
	wego.WithDSN(dsn),
)
if err != nil {
	panic(err)
}

svc := reminder.NewService(mesa.DB, dispatcher)

if err := mesa.RegisterComponent(svc); err != nil {
	panic(err)
}

component, ok := mesa.GetComponent(svc.Name())
if !ok {
	panic("component not found")
}

reminderSvc := component.(*reminder.Service)

_, _ = reminderSvc.Create(ctx, reminder.CreateParams{
	Key:        "order-123-pay-deadline",
	UserID:     "42",
	Channel:    "sms",
	Payload:    `{"type":"payment_due","title":"Payment due soon"}`,
	ScheduleAt: time.Now().Add(10 * time.Minute),
})
```

Dispatch priority is:

- exact `channel + type`
- payload `type`
- `channel`
- fallback

### Component registry

Mesa now acts as a generic component registry.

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

### Default component configuration

`WithComponents(...)` lets Mesa auto-register built-in components in one place.

```go
mesa, err := wego.New(
	wego.WithDSN(dsn),
	wego.WithRedisConfig(wego.RedisConfig{
		Addr: "127.0.0.1:6379",
	}),
	wego.WithComponents(wego.ComponentsConfig{
		Reminder: wego.ReminderComponentConfig{
			Enabled:  true,
			Notifier: reminder.NotifierFunc(func(ctx context.Context, r *reminder.Reminder) error {
				return nil
			}),
			PollInterval: 2 * time.Second,
		},
		PubSub: wego.PubSubComponentConfig{
			Enabled:      true,
			StreamPrefix: "wego:events",
		},
	}),
)
if err != nil {
	panic(err)
}

reminderSvc := mesa.MustGetReminder()
pubsubSvc := mesa.MustGetPubSub()

_ = reminderSvc
_ = pubsubSvc
```

### Pub/Sub component

`pubsub` provides a Redis Streams based component for cross-instance publish and subscribe with consumer groups.

### Included capabilities

- Publish messages to a topic backed by Redis Streams
- Register subscriptions before Mesa runtime starts
- Competing consumers within one consumer group
- Fan-out delivery through different consumer groups
- Retry failed deliveries with configurable backoff
- Ack on success and dead-letter on max delivery attempts

### Basic usage

```go
mesa, err := wego.New(
	wego.WithDSN(dsn),
	wego.WithRedisConfig(wego.RedisConfig{
		Addr: "127.0.0.1:6379",
	}),
	wego.WithComponents(wego.ComponentsConfig{
		PubSub: wego.PubSubComponentConfig{
			Enabled: true,
		},
	}),
)
if err != nil {
	panic(err)
}

pubsubSvc := mesa.MustGetPubSub()

pubsubSvc.MustSubscribe(pubsub.Subscription{
	Topic: "order.created",
	Group: "billing",
	Handler: pubsub.HandlerFunc(func(ctx context.Context, delivery *pubsub.Delivery) error {
		fmt.Println("received:", delivery.Message.Type, string(delivery.Message.Data))
		return nil
	}),
})

_, err := pubsubSvc.Publish(context.Background(), "order.created", pubsub.Message{
	Key:  "order-123",
	Type: "order.created",
	Data: []byte(`{"id":"123"}`),
})
if err != nil {
	panic(err)
}
```

Runtime rules are:

- subscriptions must be registered before `mesa.Run(ctx)`
- handlers must be idempotent because delivery is at least once
- one `topic + group` maps to one handler within a process
- use different consumer groups when the same topic needs fan-out
- handler failures are re-published through an internal retry queue using the configured backoff policy
- retry queues are isolated by `topic + group`; scheduling a retry and acknowledging the source entry are atomic on Redis
- auto-registration only happens when `wego.WithComponents(...)` or `wego.WithPubSub(...)` is provided and Redis is configured

Pub/Sub can also be configured with framework-level fields such as `Name`, `RetryPolicy`, `StreamPrefix`, `StreamMaxLen`, `StreamBlock`, `StreamReadCount`, and dead-letter options through `wego.PubSubComponentConfig`.

### Pub/Sub integration tests

The Redis-backed integration tests for `pubsub` are opt-in and use the `integration` build tag.

Required environment variables:

- `WEGO_REDIS_TEST_ADDR`: Redis address such as `127.0.0.1:6379`

Optional environment variables:

- `WEGO_REDIS_TEST_PASSWORD`: Redis password
- `WEGO_REDIS_TEST_DB`: Redis database index, defaults to `15`

Run the default unit tests:

```bash
go test ./pubsub
```

Run the Redis integration tests:

```bash
WEGO_REDIS_TEST_ADDR=127.0.0.1:6379 go test -tags=integration ./pubsub
```

Run the full repository test suite without integration tests:

```bash
go test ./...
```

If `WEGO_REDIS_TEST_ADDR` is not set or Redis is unreachable, the integration tests are skipped.

### Reminder integration tests

PostgreSQL-backed Reminder tests are opt-in. Each test creates and removes an isolated schema and applies the production migration.

```bash
WEGO_POSTGRES_TEST_DSN='postgres://user:password@127.0.0.1:5432/land_contract?sslmode=disable' go test -tags=integration ./reminder
```

### TCP transport

`transport/tcp` provides a generic TCP server implementation that matches the existing `transport.Server` lifecycle.

```go
tcpServer := tcp.NewTCPServer(
	tcp.WithHost(net.ParseIP("0.0.0.0")),
	tcp.WithPort(9000),
	tcp.WithHandler(func(ctx context.Context, conn net.Conn) {
		defer conn.Close()

		buf := make([]byte, 1024)
		n, err := conn.Read(buf)
		if err != nil {
			return
		}

		_, _ = conn.Write(buf[:n])
	}),
)

mesa, err := wego.New(
	wego.WithDSN(dsn),
	wego.WithServers(tcpServer),
)
if err != nil {
	panic(err)
}
```

### Installation (main)
```
go get github.com/Jinchenyuan/wego@main
```

### Runtime and health checks

`New` only initializes configured dependencies and returns connection or configuration errors. `Run` accepts a context, and `Shutdown` is safe to call more than once.

When the default HTTP server is enabled with `WithHttpPort`, it exposes `GET /livez` and `GET /readyz`. The same status is available through `mesa.Liveness()` and `mesa.Readiness(ctx)`.

The `rpc` readiness check covers every service on the shared listener.
With etcd it verifies the stored values and lease ownership. Client-only
instances have no registration check. Liveness is independent of registration.

```go
mesa, err := wego.New(wego.WithHttpPort(8080))
if err != nil {
	return err
}

ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
defer stop()
return mesa.Run(ctx)
```

### Validated configuration

`wego.Config` is the typed production configuration surface. Applications remain
responsible for loading environment variables, files, and secrets, then call
`Validate` or `Options` before creating Mesa:

```go
cfg := wego.Config{
	Profile: wego.Profile{Name: "orders"},
	HTTP:    wego.HTTPConfig{Port: 8080},
	Redis:   wego.RedisConfig{Addr: "127.0.0.1:6379"},
}
opts, err := cfg.Options()
if err != nil {
	return err
}
mesa, err := wego.New(opts...)
```

Configuration errors include the invalid field path and may be inspected with
`errors.As(err, *wego.ConfigError)`.

### Pluggable authentication

`middleware.Authenticate` accepts a context-aware `Authenticator`. Successful
authentication stores a `Principal` in the request context for handlers to read
with `middleware.PrincipalFromContext`. The existing `AuthMiddleware` remains
available for header ID plus cached-token schemes.

### Production baseline

The default HTTP transport uses bounded header, request, response, idle, body,
and header sizes. Override them without breaking the legacy `WithHttpPort` API:

```go
m, err := wego.New(wego.WithHTTPConfig(wego.HTTPConfig{
	Port:              8080,
	ReadHeaderTimeout: 3 * time.Second,
	ReadTimeout:       10 * time.Second,
	WriteTimeout:      20 * time.Second,
	IdleTimeout:       60 * time.Second,
	MaxHeaderBytes:    1 << 20,
	MaxBodyBytes:      8 << 20,
	RequestTimeout:    15 * time.Second,
}))
```

`/livez`, `/readyz`, and `/metrics` are exposed by the default server. Logs are
newline-delimited JSON. Redis TLS can be configured with
`RedisConfig.TLSConfig`; TLS termination for public HTTP traffic is expected at
the Kubernetes Ingress. Reusable CORS, security-header, and per-instance rate
limit middleware is available in `middleware`.

HTTP access logs sample 10% of successful requests by default and always log
client errors, server errors, and requests slower than one second. Configure
`HTTPConfig.AccessLogSampleRate` to change the success sample rate, or set it to
`1` to log every successful request. `DisableAccessLog` turns access logging off.

### OpenTelemetry tracing

Tracing is configured per Mesa instance and is disabled by default. When
enabled, Wego exports spans through OTLP gRPC and automatically instruments the
HTTP server, Wego RPC handlers and clients, PostgreSQL, Redis, Pub/Sub, and
Reminder delivery. W3C trace context is propagated through HTTP headers and
Pub/Sub message headers.

```go
cfg := wego.Config{
	Profile: wego.Profile{Name: "orders"},
	Telemetry: telemetry.Config{
		Enabled:          true,
		OTLPEndpoint:     "otel-collector:4317",
		Insecure:         true, // use false with TLS credentials at the collector
		TraceSampleRatio: 0.1,
	},
}
opts, err := cfg.Options()
if err != nil {
	return err
}
mesa, err := wego.New(opts...)
```

The default `/metrics` endpoint remains available and includes bounded-label
request, database, Redis, Pub/Sub, and Reminder counters and duration summaries.
Telemetry never records request bodies, message payloads, credentials, user
IDs, or reminder keys.

### Deployable HTTP example

`examples/http-server` is a minimal application that uses the Mesa lifecycle,
registers `GET /hello`, and includes Docker and Helm deployment assets. Run it
locally from the repository root:

```sh
go run ./examples/http-server
curl http://127.0.0.1:8080/hello
```

The default server also exposes `/livez`, `/readyz`, and `/metrics`. Override
the port with `WEGO_HTTP_PORT`.

Build the image with the repository root as the Docker context:

```sh
docker build -f examples/http-server/Dockerfile -t wego-http-server-example .
docker run --rm -p 8080:8080 wego-http-server-example
```

Install the example chart after publishing the image to a registry:

```sh
helm upgrade --install wego-http-server \
  examples/http-server/deploy/helm/http-server \
  --set image.repository=registry.example.com/wego-http-server-example \
  --set image.tag=1.0.0
```

### Usage
Import packages to your .go files.

```go
"github.com/Jinchenyuan/wego"
"github.com/Jinchenyuan/wego/logger"
"github.com/Jinchenyuan/wego/middleware"
clientv3 "go.etcd.io/etcd/client/v3"
```
Run a mesa instance with your configuration.

```go 
// read config from file
cfg, err := config.Read("config.toml")
if err != nil {
	fmt.Printf("failed to read config: %v\n", err)
	return
}
m, err := wego.New(
	wego.WithEtcdConfig(clientv3.Config{
		Endpoints:   cfg.Etcd.Endpoints,
		DialTimeout: 5 * time.Second,
		Username:    cfg.Etcd.User,
		Password:    cfg.Etcd.Password,
	}),
	wego.WithHttpPort(cfg.Http.Port),
	wego.WithDSN(cfg.PostgreSQL.DSN),
	wego.WithLogLevel(logger.ParseLevel(cfg.Log.Level)),
	wego.WithRedisConfig(wego.RedisConfig{
		Addr:     cfg.Redis.Addr,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
	}),
	wego.WithProfile(wego.Profile{
		Name: cfg.Profile.Name,
	}),
)
if err != nil {
	fmt.Printf("failed to initialize mesa: %v\n", err)
	return
}

ginhandler.SetAuthMiddleware(middleware.AuthMiddleware("account", func(id string) string {
	cacheToken, err := m.Redis.Get(context.Background(), fmt.Sprintf("token:%s", id)).Result()
	if err != nil {
		return ""
	}
	return cacheToken
}, cfg.Http.ExcludeAuthPaths...))

ginhandler.Registry()

if err := m.Run(context.Background()); err != nil {
	fmt.Printf("failed to run mesa: %v\n", err)
}
```

example project see: <https://github.com/Jinchenyuan/weserver>
