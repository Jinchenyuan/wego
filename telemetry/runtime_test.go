package telemetry

import (
	"context"
	"math"
	"testing"
)

func TestDisabledRuntimeIsNoopAndClosable(t *testing.T) {
	runtime, err := New(context.Background(), Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, span := runtime.Tracer("test").Start(context.Background(), "operation")
	if ctx == nil || span == nil {
		t.Fatal("expected usable no-op tracer")
	}
	span.End()
	if err := runtime.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func TestEnabledRuntimeValidatesEndpoint(t *testing.T) {
	if _, err := New(context.Background(), Config{Enabled: true, ServiceName: "orders"}); err == nil {
		t.Fatal("expected missing endpoint error")
	}
}

func TestEnabledRuntimeRejectsNaNSampling(t *testing.T) {
	rt, err := New(t.Context(), Config{Enabled: true, ServiceName: "orders", OTLPEndpoint: "localhost:4317", TraceSampleRatio: math.NaN()})
	if err == nil {
		_ = rt.Shutdown(t.Context())
		t.Fatal("expected invalid sample ratio")
	}
}
