package rpcexample

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/observe"
	"github.com/Jinchenyuan/wego/telemetry"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type observedEcho struct {
	echoService
	seen chan context.Context
}

func (e observedEcho) Ping(ctx context.Context) error {
	e.seen <- ctx
	return nil
}

func TestGeneratedObservability(t *testing.T) {
	ctx := t.Context()
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer tp.Shutdown(context.Background())
	var logs bytes.Buffer
	registry := telemetry.NewRegistry()
	hooks := []rpc.Interceptor{observe.Tracing(tp), observe.Metrics(registry), observe.Logging(slog.New(slog.NewJSONHandler(&logs, nil)), 0)}
	var r discovery.Memory
	s := direct.NewMuxServer(direct.WithRegistry(&r), direct.WithServerInterceptor(hooks...))
	e := observedEcho{seen: make(chan context.Context, 1)}
	if err := RegisterEchoRPC(s, e); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(ctx)
	c, err := direct.NewServiceClient(&r, direct.WithClientInterceptor(hooks...))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	proxy, err := NewEchoRPC(c, rpc.WithMetadata(map[string]string{"tenant": "private-tenant"}))
	if err != nil {
		t.Fatal(err)
	}
	bag, err := baggage.Parse("region=private-region")
	if err != nil {
		t.Fatal(err)
	}
	ts, err := trace.ParseTraceState("wego=state")
	if err != nil {
		t.Fatal(err)
	}
	parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled, TraceState: ts})
	reqCtx := trace.ContextWithSpanContext(baggage.ContextWithBaggage(ctx, bag), parent)
	if err := proxy.Ping(reqCtx); err != nil {
		t.Fatal(err)
	}
	incoming := <-e.seen
	if md := rpc.Metadata(incoming); len(md) != 1 || md["tenant"] != "private-tenant" {
		t.Fatal(md)
	}
	if baggage.FromContext(incoming).Member("region").Value() != "private-region" {
		t.Fatal("baggage lost")
	}
	if trace.SpanContextFromContext(incoming).TraceState().String() != ts.String() {
		t.Fatal("tracestate lost")
	}
	spans := recorder.Ended()
	if len(spans) != 2 {
		t.Fatal("expected a single client/server pair", len(spans))
	}
	server, client := spans[0], spans[1]
	if client.SpanKind() != trace.SpanKindClient || server.SpanKind() != trace.SpanKindServer || client.Parent().SpanID() != parent.SpanID() || !server.Parent().IsRemote() || server.Parent().SpanID() != client.SpanContext().SpanID() || server.SpanContext().TraceID() != parent.TraceID() {
		t.Fatal("broken trace parenting")
	}
	if _, err := proxy.Join(reqCtx, "private", ""); err == nil {
		t.Fatal("expected JSON business error")
	}
	if _, err := proxy.Message(reqCtx, wrapperspb.String("error")); err == nil {
		t.Fatal("expected protobuf business error")
	}
	if _, err := proxy.Bytes(reqCtx, []byte("error")); err == nil {
		t.Fatal("expected raw business error")
	}
	spans = recorder.Ended()
	if len(spans) != 8 {
		t.Fatal(len(spans))
	}
	for _, span := range spans[2:] {
		if status := span.Status(); status.Code != codes.Error || status.Description != "application_error" {
			t.Fatal(status)
		}
	}
	w := httptest.NewRecorder()
	registry.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	metrics := w.Body.String()
	for _, side := range []string{"client", "server"} {
		for _, method := range []string{"Join", "Message", "Bytes"} {
			if !strings.Contains(metrics, `wego_rpc_`+side+`_requests_total{method="EchoHandler.`+method+`",service="echo",status="application_error"} 1`) {
				t.Fatal(metrics)
			}
		}
	}
	if !strings.Contains(logs.String(), parent.TraceID().String()) || strings.Count(logs.String(), "application_error") != 6 {
		t.Fatal(logs.String())
	}
	for _, secret := range []string{"private-tenant", "private-region", "private details", "invalid input", "explicit public message"} {
		if strings.Contains(metrics+logs.String(), secret) {
			t.Fatal("data leaked", secret)
		}
	}
	for _, key := range []string{"traceparent", "tracestate", "baggage"} {
		bad, err := NewEchoRPC(c, rpc.WithMetadata(map[string]string{key: "fake"}))
		if err != nil {
			t.Fatal(err)
		}
		if err := bad.Ping(reqCtx); !errors.Is(err, rpc.ErrInvalidMetadata) {
			t.Fatal(key, err)
		}
	}
}

// BenchmarkUnaryHooks compares the same generated Ping over one multiplexed
// loopback connection. Metrics run on both sides with a warm registry.
func BenchmarkUnaryHooks(b *testing.B) {
	for _, mode := range []string{"disabled", "metrics"} {
		b.Run(mode, func(b *testing.B) {
			var hooks []rpc.Interceptor
			if mode == "metrics" {
				hooks = []rpc.Interceptor{observe.Metrics(telemetry.NewRegistry())}
			}
			s := direct.NewMuxServer(direct.WithServerInterceptor(hooks...))
			if err := RegisterEchoRPC(s, echoService{}); err != nil {
				b.Fatal(err)
			}
			if err := s.Start(b.Context(), "127.0.0.1:0"); err != nil {
				b.Fatal(err)
			}
			defer s.Stop(context.Background())
			p, err := direct.DialPool(b.Context(), s.Addr().String(), direct.WithPoolSize(1), direct.WithClientInterceptor(hooks...))
			if err != nil {
				b.Fatal(err)
			}
			defer p.Close()
			e, err := NewEchoRPC(p)
			if err != nil {
				b.Fatal(err)
			}
			if err := e.Ping(b.Context()); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if err := e.Ping(b.Context()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
