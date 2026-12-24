// Package observe provides opt-in unary interceptors. The RPC transport
// itself does not import an OpenTelemetry SDK or an exporter.
package observe

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/internal/tracefields"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// Only immutable route data is shared. Start must still run for each call:
// a global provider can acquire an SDK after the interceptor is installed.
type spanSpec struct {
	name string
	opts []trace.SpanStartOption
}

type spanCache struct {
	mu     sync.RWMutex
	routes map[rpc.CallInfo]spanSpec
}

const maxSpanRoutes = 1024

func (c *spanCache) spec(info rpc.CallInfo) spanSpec {
	c.mu.RLock()
	spec, ok := c.routes[info]
	cache := len(c.routes) < maxSpanRoutes && len(info.Service) <= 128 && len(info.Method) <= 128
	c.mu.RUnlock()
	if ok {
		return spec
	}
	if cache {
		// A dynamic route may be a substring of a much larger string.
		info.Service, info.Method = strings.Clone(info.Service), strings.Clone(info.Method)
	}
	kind := trace.SpanKindClient
	if info.Server {
		kind = trace.SpanKindServer
	}
	spec = spanSpec{info.Service + "/" + info.Method, []trace.SpanStartOption{
		trace.WithSpanKind(kind),
		trace.WithAttributes(attribute.String("rpc.system", "wego"), attribute.String("rpc.service", info.Service), attribute.String("rpc.method", info.Method)),
	}}
	if cache {
		c.mu.Lock()
		if len(c.routes) < maxSpanRoutes {
			c.routes[info] = spec
		}
		c.mu.Unlock()
	}
	return spec
}

// Tracing uses the supplied provider, or the global provider if nil.
// Only W3C Trace Context and Baggage fields travel over the wire.
func Tracing(provider trace.TracerProvider) rpc.Interceptor {
	if provider == nil {
		provider = otel.GetTracerProvider()
	}
	tracer := provider.Tracer("github.com/Jinchenyuan/wego/rpc")
	propagator := propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})
	cache := spanCache{routes: make(map[rpc.CallInfo]spanSpec)}
	return func(ctx context.Context, info rpc.CallInfo) (context.Context, rpc.Finish, error) {
		if info.Server {
			if fields := tracefields.Incoming(ctx); len(fields) != 0 {
				ctx = propagator.Extract(ctx, propagation.MapCarrier(fields))
			}
		}
		spec := cache.spec(info)
		ctx, span := tracer.Start(ctx, spec.name, spec.opts...)
		if !info.Server && (span.SpanContext().IsValid() || baggage.FromContext(ctx).Len() != 0) {
			fields := make(propagation.MapCarrier, 3)
			propagator.Inject(ctx, fields)
			ctx = tracefields.Inject(ctx, fields)
		}
		return ctx, func(err error) {
			defer span.End()
			if err != nil {
				status := direct.Status(err)
				span.SetStatus(codes.Error, status)
				span.SetAttributes(attribute.String("error.type", status))
			}
		}, nil
	}
}

// Recorder is implemented by telemetry.Registry.
type Recorder interface {
	BeginRPC(server bool, service, method string) func(status string)
}

// Metrics records outstanding calls, completions and duration by route.
func Metrics(registry Recorder) rpc.Interceptor {
	return func(ctx context.Context, info rpc.CallInfo) (context.Context, rpc.Finish, error) {
		if registry == nil {
			return ctx, nil, nil
		}
		finish := registry.BeginRPC(info.Server, info.Service, info.Method)
		if finish == nil {
			return ctx, nil, nil
		}
		return ctx, func(err error) { finish(direct.Status(err)) }, nil
	}
}

// Logging records errors and calls taking at least slow. A nonpositive slow
// disables successful call logs. Install after Tracing to include trace IDs.
func Logging(logger *slog.Logger, slow time.Duration) rpc.Interceptor {
	if logger == nil {
		logger = slog.Default()
	}
	return func(ctx context.Context, info rpc.CallInfo) (context.Context, rpc.Finish, error) {
		start := time.Now()
		return ctx, func(err error) {
			elapsed := time.Since(start)
			if err == nil && (slow <= 0 || elapsed < slow) {
				return
			}
			side := "client"
			if info.Server {
				side = "server"
			}
			attrs := []slog.Attr{slog.String("side", side), slog.String("service", info.Service), slog.String("method", info.Method), slog.String("status", direct.Status(err)), slog.Duration("duration", elapsed)}
			if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
				attrs = append(attrs, slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
			}
			logger.LogAttrs(ctx, slog.LevelWarn, "RPC completed", attrs...)
		}, nil
	}
}
