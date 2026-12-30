# Configuration and telemetry

## Validated configuration

Load environment variables, files, and secrets in your application. Call
`Config.Validate()` to check the values or `Config.Options()` to validate them
and build Mesa options. The example adds Redis using
`github.com/Jinchenyuan/wego/integration/redis`.

```go
cfg := wego.Config{
	Profile: wego.Profile{Name: "orders"},
	HTTP:    wego.HTTPConfig{Port: 8080},
}
opts, err := cfg.Options()
if err != nil {
	return err
}
opts = append(opts, redis.WithConfig(redis.Config{Addr: "127.0.0.1:6379"}))
mesa, err := wego.New(opts...)
```

`wego.ValidateOptions(opts...)` checks the complete option set without
opening connections or changing globals. `wego.New` performs the same checks
before startup. Include any `WithWegoRPCRegistry` override and
[optional integrations](components.md#optional-integrations) in the final
slice. A blank telemetry service name falls back to the final profile name.

Validation can report several fields at once. Use `var field *wego.ConfigError`
and `errors.As(err, &field)` to inspect the first invalid field.

## Scheduler configuration

Add [Scheduler options](scheduler.md) to the final Mesa option slice. The
backend is required. Validation checks options, declared handlers and the
final resource set without opening a connection. The PostgreSQL backend
requires `postgres.WithDSN` and an explicitly migrated schema. Workers may
register additional handlers before `Run`. Set `ProducerOnly: true` for
services that manage tasks without executing them.

## Messaging configuration

Append [Messaging component options](messaging.md#mesa-integration) before calling
`wego.ValidateOptions` or `wego.New`. Both check backend capabilities, service
options and subscriptions without opening consumers. The Redis backend
requires a configured Redis resource, in either option order. Check
`errors.Is(err, messagingredis.ErrRedisNotConfigured)` for a missing client.

Enable `Metrics` and `Tracing` separately per component. Both default to
false. Group snapshots require `messaging.WithGroupStats` and either Mesa
metrics or an application observer. Trace export uses Mesa's existing
OpenTelemetry configuration.

## etcd client configuration

`Config.Etcd` and `WithEtcdConfig` forward the full `clientv3.Config`, including
TLS, keepalive, custom gRPC dial options and the client context. Mesa waits
for the connection at startup. A zero `DialTimeout` selects five seconds.
Use a context that lives as long as the client. Mesa shares the client with
RPC discovery and closes it on shutdown.

The legacy `third_party/etcd` import remains available for compatibility.
New applications can use `WithEtcdConfig` or the native etcd client directly.

```go
func newProvider(roots *x509.CertPool) (*wego.Mesa, error) {
	return wego.New(wego.WithEtcdConfig(clientv3.Config{
		Endpoints:   []string{"https://etcd.example.com:2379"},
		TLS:         &tls.Config{RootCAs: roots},
		DialTimeout: 3 * time.Second,
	}))
}
```

## OpenTelemetry tracing

Tracing is configured per Mesa instance and is disabled by default. When
enabled, Wego exports spans through OTLP gRPC and automatically instruments the
HTTP server, Wego RPC handlers and clients, PostgreSQL and Redis.
W3C trace context is propagated through HTTP headers.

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
request, database and Redis counters and duration summaries.
Telemetry never records request bodies, message payloads, credentials or user IDs.

## Application configuration

This integration sketch assumes your application provides the configuration
loader and Gin handler registry. It uses the following Wego and etcd imports.

```go
"github.com/Jinchenyuan/wego"
"github.com/Jinchenyuan/wego/integration/postgres"
"github.com/Jinchenyuan/wego/integration/redis"
"github.com/Jinchenyuan/wego/logger"
"github.com/Jinchenyuan/wego/middleware"
clientv3 "go.etcd.io/etcd/client/v3"
```
Pass the loaded values to Mesa before registering handlers.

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
	postgres.WithDSN(cfg.PostgreSQL.DSN),
	wego.WithLogLevel(logger.ParseLevel(cfg.Log.Level)),
	redis.WithConfig(redis.Config{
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

defer m.Shutdown(context.Background())
cache := redis.MustClient(m)
ginhandler.SetAuthMiddleware(middleware.AuthMiddleware("account", func(id string) string {
	cacheToken, err := cache.Get(context.Background(), fmt.Sprintf("token:%s", id)).Result()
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

See [Mesa components](components.md) for service registration and resource ownership.
