package postgres

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/Jinchenyuan/wego/telemetry"
	"github.com/uptrace/bun"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type BunQueryHook struct {
	runtime *telemetry.Runtime
	metrics *telemetry.Registry
}

func NewBunQueryHook(runtime *telemetry.Runtime, metrics *telemetry.Registry) *BunQueryHook {
	return &BunQueryHook{runtime: runtime, metrics: metrics}
}

func (h *BunQueryHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	op := strings.ToUpper(event.Operation())
	ctx, _ = h.runtime.Tracer("wego/postgres").Start(ctx, "postgres "+op,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("db.system.name", "postgresql"), attribute.String("db.operation.name", op)),
	)
	return ctx
}

func (h *BunQueryHook) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	span := trace.SpanFromContext(ctx)
	defer span.End()
	result := "success"
	if event.Err != nil && event.Err != sql.ErrNoRows {
		result = "error"
		// Driver errors may contain private connection or row data.
		span.SetStatus(codes.Error, "")
	}
	labels := map[string]string{"operation": strings.ToUpper(event.Operation()), "result": result}
	h.metrics.Inc("wego_postgres_queries_total", labels)
	h.metrics.Observe("wego_postgres_query_duration_seconds", labels, time.Since(event.StartTime).Seconds())
}
