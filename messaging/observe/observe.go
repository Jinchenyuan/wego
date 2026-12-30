// Package observe provides optional tracing, logging and metrics for Wego Messaging.
package observe

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

func outcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, messaging.ErrHandlerPanic), errors.Is(err, messaging.ErrMiddlewarePanic):
		return "panic"
	default:
		return "error"
	}
}

type spanRoute struct {
	service, topic string
	kind           trace.SpanKind
}

type spanSpec struct {
	name string
	opts []trace.SpanStartOption
}

// Only static attributes are shared. Baggage, attempts, group and settlement
// come from each call, including when several services use the same hook.
type spanCache struct {
	mu     sync.RWMutex
	routes map[spanRoute]spanSpec
}

func (c *spanCache) spec(key spanRoute) spanSpec {
	c.mu.RLock()
	spec, ok := c.routes[key]
	cache := len(c.routes) < maxRoutes && len(key.topic) <= 128 && len(key.service) <= 128
	c.mu.RUnlock()
	if ok {
		return spec
	}
	if cache {
		key.service, key.topic = strings.Clone(key.service), strings.Clone(key.topic)
	}
	op := "publish"
	if key.kind == trace.SpanKindConsumer {
		op = "consume"
	}
	spec = spanSpec{op + " " + key.topic, []trace.SpanStartOption{
		trace.WithSpanKind(key.kind),
		trace.WithAttributes(attribute.String("messaging.system", "wego"),
			attribute.String("messaging.operation.name", op),
			attribute.String("messaging.destination.name", key.topic),
			attribute.String("wego.service", key.service)),
	}}
	if cache {
		c.mu.Lock()
		if len(c.routes) < maxRoutes {
			c.routes[key] = spec
		}
		c.mu.Unlock()
	}
	return spec
}

// Tracing propagates W3C Trace Context and Baggage. A nil provider uses the
// global provider. Each consumption attempt starts from the published context.
func Tracing(provider trace.TracerProvider) messaging.Middleware {
	if provider == nil {
		provider = otel.GetTracerProvider()
	}
	tracer := provider.Tracer("github.com/Jinchenyuan/wego/messaging")
	propagator := propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})
	fields := propagator.Fields()
	cache := spanCache{routes: make(map[spanRoute]spanSpec)}
	return func(ctx context.Context, info messaging.OperationInfo) (context.Context, messaging.Finish, error) {
		carrier := propagation.MapCarrier(info.Headers)
		kind := trace.SpanKindProducer
		if info.Operation == "consume" {
			kind = trace.SpanKindConsumer
			ctx = propagator.Extract(ctx, carrier)
		}
		spec := cache.spec(spanRoute{info.Service, info.Topic, kind})
		ctx, span := tracer.Start(ctx, spec.name, spec.opts...)
		if kind == trace.SpanKindProducer {
			// Remove stale propagation fields before injecting the current context.
			for _, key := range fields {
				delete(carrier, key)
			}
			propagator.Inject(ctx, carrier)
		} else {
			span.SetAttributes(attribute.String("messaging.consumer.group.name", info.Group),
				attribute.Int("wego.attempt", info.Attempt))
		}
		return ctx, func(result messaging.Result) {
			defer span.End()
			if result.Settlement != "" {
				span.SetAttributes(attribute.String("wego.settlement", result.Settlement),
					attribute.String("wego.settlement.result", outcome(result.SettlementErr)))
			}
			if result.Err != nil {
				status := outcome(result.Err)
				span.SetStatus(codes.Error, status)
				span.SetAttributes(attribute.String("error.type", status))
			}
		}, nil
	}
}

// Logging records failures and operations taking at least slow. A nonpositive
// slow disables successful operation logs. Install after Tracing for trace IDs.
func Logging(logger *slog.Logger, slow time.Duration) messaging.Middleware {
	if logger == nil {
		logger = slog.Default()
	}
	return func(ctx context.Context, info messaging.OperationInfo) (context.Context, messaging.Finish, error) {
		info.Headers = nil
		return ctx, func(r messaging.Result) {
			if r.Err == nil && (slow <= 0 || r.Duration < slow) {
				return
			}
			attrs := []slog.Attr{
				slog.String("service", info.Service), slog.String("operation", info.Operation),
				slog.String("topic", info.Topic), slog.String("group", info.Group),
				slog.String("message_id", info.MessageID), slog.Int("attempt", info.Attempt),
				slog.String("result", outcome(r.Err)), slog.Duration("duration", r.Duration),
			}
			if r.Settlement != "" {
				attrs = append(attrs, slog.String("settlement", r.Settlement), slog.String("settlement_result", outcome(r.SettlementErr)))
			}
			if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
				attrs = append(attrs, slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
			}
			logger.LogAttrs(ctx, slog.LevelWarn, "Messaging completed", attrs...)
		}, nil
	}
}
