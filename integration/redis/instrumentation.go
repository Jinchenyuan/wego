package redis

import (
	"context"
	"net"
	"strings"
	"time"

	"github.com/Jinchenyuan/wego/telemetry"
	redis "github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type RedisHook struct {
	runtime *telemetry.Runtime
	metrics *telemetry.Registry
}

func NewRedisHook(runtime *telemetry.Runtime, metrics *telemetry.Registry) *RedisHook {
	return &RedisHook{runtime: runtime, metrics: metrics}
}

func (h *RedisHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		ctx, span := h.runtime.Tracer("wego/redis").Start(ctx, "redis connect", trace.WithSpanKind(trace.SpanKindClient))
		defer span.End()
		conn, err := next(ctx, network, addr)
		if err != nil {
			// Driver errors may contain private connection or row data.
			span.SetStatus(codes.Error, "")
		}
		return conn, err
	}
}

func (h *RedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		op := strings.ToUpper(cmd.FullName())
		ctx, span := h.runtime.Tracer("wego/redis").Start(ctx, "redis "+op,
			trace.WithSpanKind(trace.SpanKindClient),
			trace.WithAttributes(attribute.String("db.system.name", "redis"), attribute.String("db.operation.name", op)),
		)
		start := time.Now()
		err := next(ctx, cmd)
		span.End()
		h.record(op, start, err)
		return err
	}
}

func (h *RedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		ctx, span := h.runtime.Tracer("wego/redis").Start(ctx, "redis pipeline",
			trace.WithSpanKind(trace.SpanKindClient),
			trace.WithAttributes(attribute.Int("db.operation.batch.size", len(cmds))),
		)
		start := time.Now()
		err := next(ctx, cmds)
		span.End()
		h.record("PIPELINE", start, err)
		return err
	}
}

func (h *RedisHook) record(operation string, start time.Time, err error) {
	result := "success"
	if err != nil && err != redis.Nil {
		result = "error"
	}
	labels := map[string]string{"operation": operation, "result": result}
	h.metrics.Inc("wego_redis_commands_total", labels)
	h.metrics.Observe("wego_redis_command_duration_seconds", labels, time.Since(start).Seconds())
}
