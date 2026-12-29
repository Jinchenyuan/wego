# HTTP, TCP and deployment

## Pluggable authentication

`middleware.Authenticate` accepts a context-aware `Authenticator`. Successful
authentication stores a `Principal` in the request context for handlers to read
with `middleware.PrincipalFromContext`. The existing `AuthMiddleware` remains
available for header ID plus cached-token schemes.

## Production baseline

The default HTTP transport limits timeouts, body size and header size.
Use `WithHTTPConfig` to override them. The legacy `WithHttpPort` API remains available.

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
	wego.WithServers(tcpServer),
)
if err != nil {
	panic(err)
}
```

## Local infrastructure

The [deployment guide](../../deploy/README.md) covers Docker Compose and Apple
container for etcd, PostgreSQL, Redis and Traefik, including how to reuse
data from the previous layout. The [PostgreSQL example](../../examples/postgres/README.md)
shows how to insert and update a record with Bun.
