# HTTP, TCP and deployment

## Pluggable authentication

`middleware.Authenticate` accepts a context-aware `Authenticator`. Successful
authentication stores a `Principal` in the request context for handlers to read
with `middleware.PrincipalFromContext`. The existing `AuthMiddleware` remains
available for header ID plus cached-token schemes. Send one Authorization
header with a Bearer token. Both APIs return 401 for missing or ambiguous
credentials. Exclusions use Gin templates such as `/public/:id`.

`RegisterRoute` supports Gin's HTTP methods including PATCH, HEAD and OPTIONS.
`SetAuthMiddleware` applies to subsequent `RegisterRoute` calls. For routes
registered directly with Gin, attach authentication to the group itself.

```go
api := server.GetEngine().Group("/api",
    middleware.SecurityHeaders(),
    middleware.RateLimit(1000, 100),
    middleware.MaxConcurrent(256),
    middleware.Authenticate(authenticator),
)
api.PATCH("/orders/:id", updateOrder)
```

Each limiter instance shares its budget across its routes. RateLimit refills
at the first argument in requests per second and honors any positive burst,
even one smaller than the rate. A nonpositive burst selects one second of
tokens. A nonpositive rate disables throttling. Exhaustion returns 429.
MaxConcurrent rejects excess requests with 503. Both return `Retry-After: 1`.

For cross-origin requests, install `middleware.CORS` with explicit
`AllowedOrigins` on the engine before authentication and route registration.
An OPTIONS request with Origin and Access-Control-Request-Method is a
preflight. Allowed preflights return 204, denied ones return 403, and
ordinary OPTIONS requests reach the route. Existing Vary fields are preserved.

## Production baseline

The default HTTP transport limits timeouts, body size and header size.
Use `WithHTTPConfig` to override them. The legacy `WithHttpPort` API remains available.

```go
m, err := wego.New(wego.WithHTTPConfig(wego.HTTPConfig{
	Host:                  "127.0.0.1",
	Port:                  8080,
	MaxConcurrentRequests: 1024,
	ReadHeaderTimeout:     3 * time.Second,
	ReadTimeout:           10 * time.Second,
	WriteTimeout:          20 * time.Second,
	IdleTimeout:           60 * time.Second,
	MaxHeaderBytes:        1 << 20,
	MaxBodyBytes:          8 << 20,
	RequestTimeout:        15 * time.Second,
}))
```

`Host` accepts an IPv4 or IPv6 address without a port. Empty binds all
interfaces. `MaxConcurrentRequests` defaults to zero (unlimited). Mesa
exempts its built-in health and metrics routes. Standalone servers can use
`http.WithHost(net.ParseIP("::1"))` and `http.WithMaxConcurrentRequests(n)`.
Create a new server after stopping a successfully started instance.

Gin uses the direct peer for `ClientIP()` by default. If a reverse proxy
overwrites forwarded headers, configure only that proxy's addresses before
starting the server. Replace the example address with your actual proxy IP.

```go
if err := server.GetEngine().SetTrustedProxies([]string{"192.0.2.10"}); err != nil {
    return err
}
```

Mesa registers its health and metrics routes before application middleware.
Limit public ingress to business routes. HTTP panic logs contain the route
template and stack trace and omit the raw path and panic value.

Request timeouts are cooperative. Pass the request context to downstream
operations and return promptly on cancellation. Leave the write timeout
longer than the request timeout so a 504 response can reach the client.
An oversized Content-Length returns 413 before dispatch. For streamed
uploads, check read or binding errors and return without writing a response
on `*http.MaxBytesError`. The middleware then supplies 413. Recovered panics
return 500. Mesa preserves responses that have already been sent or flushed.
Framework errors include an `error` field and the X-Request-ID response header.

`/livez`, `/readyz`, and `/metrics` are exposed by the default server. Logs are
newline-delimited JSON. Redis TLS can be configured with
`redis.Config.TLSConfig` from `integration/redis`. TLS termination for public HTTP traffic is expected at
the Kubernetes Ingress. Reusable CORS, security-header, and per-instance rate
limit middleware is available in `middleware`.

HTTP access logs sample 10% of successful requests by default and always log
client errors, server errors, and requests slower than one second. Configure
`HTTPConfig.AccessLogSampleRate` to change the success sample rate, or set it to
`1` to log every successful request. `DisableAccessLog` turns access logging off.

## Deployable HTTP example

`examples/http-server` is a minimal application that uses the Mesa lifecycle,
registers `GET /hello`, and includes Docker and Helm deployment assets. Run it
locally from the repository root and use another terminal for curl.

```sh
go run ./examples/http-server
curl http://127.0.0.1:8080/hello
```

The default server also exposes `/livez`, `/readyz`, and `/metrics`. Override
the port with `WEGO_HTTP_PORT`.

Build the image with the repository root as the Docker context.

```sh
docker build -f examples/http-server/Dockerfile -t wego-http-server-example .
docker run --rm -p 8080:8080 wego-http-server-example
```

Install the example chart after publishing the image to a registry.

```sh
helm upgrade --install wego-http-server \
  examples/http-server/deploy/helm/http-server \
  --set image.repository=registry.example.com/wego-http-server-example \
  --set image.tag=1.0.0
```

## TCP transport

Run the [loopback echo example](../../examples/tcp-server/main.go) in one
terminal and connect from another.

```sh
go run ./examples/tcp-server -port 9000
nc 127.0.0.1 9000
```

Send several lines. Stop the server with Ctrl+C to receive its final
`bye` on an active connection. The example registers a generic TCP server
with `wego.WithServers`. Wego RPC has its own transport.

- `WithMaxConnections(n)` caps active handlers. Zero means unlimited.
  Excess connections close before dispatch. `ActiveConnections()` counts
  admitted connections until their handlers exit.
- `WithIdleTimeout(d)` closes a connection after a period without successful
  reads or writes. Both directions refresh the same idle timer.
  `WithReadTimeout` and `WithWriteTimeout` set independent per-call deadlines.
- Canceling the start context or calling `Stop(ctx)` stops admission,
  cancels handler contexts and wakes blocked readers. A final write can
  complete until the stop deadline. A standalone caller should call
  `Stop` with a deadline to force remaining sockets closed at expiry.
- `Wait(ctx)` waits for all handlers without canceling them. Mesa waits
  before releasing shared resources, including after a forced stop.
  Handlers must honor cancellation. An individual panic closes that
  connection and leaves the listener running.
- Retry a failed bind on the same instance. After a successful start,
  create a new instance for the next run.

See [transport validation](transport-validation.md) for local benchmark results and commands.

## Local infrastructure

The [deployment guide](../../deploy/README.md) covers Docker Compose and Apple
container for etcd, PostgreSQL, Redis and Traefik, including how to reuse
data from the previous layout. The [PostgreSQL example](../../examples/postgres/README.md)
shows how to insert and update a record with Bun.
