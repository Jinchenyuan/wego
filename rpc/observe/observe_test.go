package observe

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/internal/tracefields"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/trace"
)

func TestSpanRouteCache(t *testing.T) {
	c := spanCache{routes: make(map[rpc.CallInfo]spanSpec)}
	long := rpc.CallInfo{Service: strings.Repeat("x", 129), Method: "Get"}
	if c.spec(long).name != long.Service+"/Get" || len(c.routes) != 0 {
		t.Fatal("oversized route was retained or truncated")
	}
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for n := range maxSpanRoutes {
				info := rpc.CallInfo{Service: "orders", Method: strconv.Itoa(n), Server: i%2 == 0}
				spec := c.spec(info)
				cfg := trace.NewSpanStartConfig(spec.opts...)
				want := trace.SpanKindClient
				if info.Server {
					want = trace.SpanKindServer
				}
				if spec.name != "orders/"+info.Method || cfg.SpanKind() != want ||
					len(cfg.Attributes()) != 3 || cfg.Attributes()[2].Value.AsString() != info.Method {
					t.Errorf("incorrect options for %+v", info)
					return
				}
			}
		})
	}
	wg.Wait()
	if len(c.routes) != maxSpanRoutes {
		t.Fatal(len(c.routes))
	}
}

func TestTracePropagationAcrossCachedCalls(t *testing.T) {
	hook := Tracing(nil)
	call := func(ctx context.Context, server bool) context.Context {
		t.Helper()
		ctx, end, err := hook(ctx, rpc.CallInfo{Service: "orders", Method: "Get", Server: server})
		if err != nil {
			t.Fatal(err)
		}
		if end != nil {
			end(nil)
		}
		return ctx
	}
	for _, id := range []byte{1, 0, 2} {
		ctx := t.Context()
		if id != 0 {
			parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{id}, SpanID: trace.SpanID{1}})
			bag, err := baggage.Parse("tenant=" + strconv.Itoa(int(id)))
			if err != nil {
				t.Fatal(err)
			}
			ctx = trace.ContextWithSpanContext(baggage.ContextWithBaggage(ctx, bag), parent)
		}
		fields := tracefields.Outgoing(call(ctx, false))
		incoming := call(tracefields.Extract(t.Context(), fields), true)
		if trace.SpanContextFromContext(incoming).TraceID() != (trace.TraceID{id}) ||
			baggage.FromContext(incoming).Member("tenant").Value() != baggage.FromContext(ctx).Member("tenant").Value() {
			t.Fatal("trace or baggage leaked across calls", id)
		}
	}
}
