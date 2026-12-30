// Package observe provides optional OpenTelemetry, slog and Prometheus
// integration for Wego Scheduler.
package observe

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

func outcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, scheduler.ErrLeaseLost):
		return "lease_lost"
	case errors.Is(err, scheduler.ErrHandlerPanic), errors.Is(err, scheduler.ErrMiddlewarePanic):
		return "panic"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "error"
	}
}

type traceOptions struct{ baggage bool }

// TraceOption configures a tracing middleware.
type TraceOption func(*traceOptions)

// WithBaggage enables W3C Baggage injection and extraction. Enable only
// for metadata suitable for durable storage with the task.
func WithBaggage(enabled bool) TraceOption {
	return func(o *traceOptions) { o.baggage = enabled }
}

// Tracing creates a producer span on schedule. Each execution starts a
// separate trace with a link to that original span, including retries.
func Tracing(provider trace.TracerProvider, opts ...TraceOption) scheduler.Middleware {
	if provider == nil {
		provider = otel.GetTracerProvider()
	}
	var cfg traceOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	tracer := provider.Tracer("github.com/Jinchenyuan/wego/scheduler")
	var prop propagation.TextMapPropagator = propagation.TraceContext{}
	if cfg.baggage {
		prop = propagation.NewCompositeTextMapPropagator(prop, propagation.Baggage{})
	}
	return func(ctx context.Context, info scheduler.OperationInfo) (context.Context, scheduler.Finish, error) {
		carrier := propagation.MapCarrier(info.Headers)
		var span trace.Span
		if info.Operation == "schedule" {
			ctx, span = tracer.Start(ctx, "scheduler.schedule", trace.WithSpanKind(trace.SpanKindProducer))
			// Never persist stale fields supplied by the caller, even when
			// a non-recording tracer injects nothing.
			for k := range carrier {
				switch strings.ToLower(k) {
				case "traceparent", "tracestate", "baggage":
					delete(carrier, k)
				}
			}
			prop.Inject(ctx, carrier)
		} else {
			// Extract independently so the worker's own parent cannot be
			// mistaken for the remote producer on missing or invalid headers.
			remote := prop.Extract(context.Background(), carrier)
			start := []trace.SpanStartOption{trace.WithNewRoot(), trace.WithSpanKind(trace.SpanKindConsumer)}
			if sc := trace.SpanContextFromContext(remote); sc.IsValid() {
				start = append(start, trace.WithLinks(trace.Link{SpanContext: sc}))
			}
			// Never leak baggage from the worker's startup context into tasks.
			ctx = baggage.ContextWithBaggage(ctx, baggage.FromContext(remote))
			ctx, span = tracer.Start(ctx, "scheduler.execute", start...)
			span.SetAttributes(attribute.Int("wego.attempt", info.Attempt),
				attribute.Float64("wego.delay_seconds", max(0, time.Since(info.RunAt).Seconds())))
		}
		span.SetAttributes(attribute.String("wego.service", info.Service),
			attribute.String("wego.namespace", info.Namespace), attribute.String("wego.task_type", info.TaskType))
		return ctx, func(result scheduler.Result) {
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

// Logging reports failures and successful operations taking at least slow.
// A nonpositive threshold disables successful logs. Install after Tracing
// for trace and span IDs. No payloads, headers, keys or raw errors are logged.
func Logging(logger *slog.Logger, slow time.Duration) scheduler.Middleware {
	if logger == nil {
		logger = slog.Default()
	}
	return func(ctx context.Context, info scheduler.OperationInfo) (context.Context, scheduler.Finish, error) {
		info.Headers = nil
		return ctx, func(r scheduler.Result) {
			if r.Err == nil && (slow <= 0 || r.Duration < slow) {
				return
			}
			attrs := []slog.Attr{
				slog.String("service", info.Service), slog.String("namespace", info.Namespace),
				slog.String("operation", info.Operation), slog.String("task_type", info.TaskType),
				slog.String("task_id", info.TaskID), slog.Int("attempt", info.Attempt),
				slog.Duration("duration", r.Duration), slog.String("result", outcome(r.Err)),
			}
			if r.Settlement != "" {
				attrs = append(attrs, slog.String("settlement", r.Settlement), slog.String("settlement_result", outcome(r.SettlementErr)))
			}
			if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
				attrs = append(attrs, slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
			}
			logger.LogAttrs(ctx, slog.LevelWarn, "Scheduler completed", attrs...)
		}, nil
	}
}
