package integration_test

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/integration/postgres"
	"github.com/Jinchenyuan/wego/integration/redis"
	"github.com/uptrace/bun"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestDriverSpansOmitPrivateErrors(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(context.Background())
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	defer otel.SetTracerProvider(previous)

	failure := errors.New("private connection or row data")
	pg := postgres.NewBunQueryHook(nil, nil)
	event := &bun.QueryEvent{Query: "SELECT 1", StartTime: time.Now(), Err: failure}
	pg.AfterQuery(pg.BeforeQuery(t.Context(), event), event)
	dial := redis.NewRedisHook(nil, nil).DialHook(func(context.Context, string, string) (net.Conn, error) { return nil, failure })
	if _, err := dial(t.Context(), "tcp", "localhost:6379"); err != failure || event.Err != failure {
		t.Fatal("driver error changed")
	}

	spans := recorder.Ended()
	if len(spans) != 2 {
		t.Fatalf("recorded %d spans", len(spans))
	}
	for _, s := range spans {
		if s.Status().Code != codes.Error || s.Status().Description != "" || len(s.Events()) != 0 {
			t.Errorf("expected only error status on %s", s.Name())
		}
	}
}
