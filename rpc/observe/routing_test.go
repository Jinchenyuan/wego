package observe

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/selector"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Keep this test independent of the application's metrics exporter.
type routingRecorder struct {
	mu     sync.Mutex
	events map[string]bool
}

func (r *routingRecorder) RecordRPCRouting(service, method, kind, scope, reason, result string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events[kind] = true
}

func (r *routingRecorder) check(t *testing.T, enabled bool) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !enabled && len(r.events) != 0 {
		t.Fatalf("unexpected routing events: %v", r.events)
	}
	for _, kind := range []string{"isolated", "recovered", "no_eligible", "probe"} {
		if r.events[kind] != enabled {
			t.Fatalf("routing enabled=%v, events=%v", enabled, r.events)
		}
	}
}

func TestRoutingSpans(t *testing.T) {
	var reg discovery.Memory
	var timeout atomic.Bool
	s := direct.NewMuxServer(direct.WithRegistry(&reg), direct.WithInstanceID("provider-1"),
		direct.WithServerInterceptor(func(ctx context.Context, _ rpc.CallInfo) (context.Context, rpc.Finish, error) {
			if timeout.Load() {
				return ctx, nil, context.DeadlineExceeded
			}
			return ctx, nil, nil
		}))
	if err := direct.Register(s, "svc", "get", codec.JSON, func(ctx context.Context, v *int) (*int, error) { return v, nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context(), "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(context.Background())
	for _, tc := range []struct {
		name            string
		enabled, sample bool
	}{
		{"default", false, true}, {"routing", true, true}, {"unsampled", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spans := tracetest.NewSpanRecorder()
			sampler := sdktrace.AlwaysSample()
			if !tc.sample {
				sampler = sdktrace.NeverSample()
			}
			tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sampler), sdktrace.WithSpanProcessor(spans))
			defer tp.Shutdown(context.Background())
			metrics := &routingRecorder{events: make(map[string]bool)}
			opts := []direct.Option{direct.WithClientInterceptor(Tracing(tp)), direct.WithSelector(selector.Adaptive()),
				direct.WithOutlierDetection(direct.WithInitialCooldown(50*time.Millisecond), direct.WithFailureThreshold(1), direct.WithSuccessThreshold(1))}
			if tc.enabled {
				opts = append(opts, direct.WithRoutingObserver(Routing(metrics)))
			}
			c, err := direct.NewServiceClient(&reg, opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			call := func() error { return c.Call(t.Context(), "svc", "get", 1, new(int)) }
			timeout.Store(false)
			if err := call(); err != nil {
				t.Fatal(err)
			}
			timeout.Store(true)
			if err := call(); direct.Status(err) != "deadline_exceeded" {
				t.Fatal(err)
			}
			if err := call(); err != discovery.ErrUnavailable {
				t.Fatal(err)
			}
			timeout.Store(false)
			ns, err := c.HealthSnapshot(t.Context(), "svc", "get")
			if err != nil || len(ns) != 1 {
				t.Fatal(ns, err)
			}
			time.Sleep(time.Until(ns[0].Method.RetryAt))
			if err := call(); err != nil {
				t.Fatal(err)
			}
			metrics.check(t, tc.enabled)
			ended := spans.Ended()
			if !tc.sample {
				if len(ended) != 0 {
					t.Fatal(ended)
				}
				return
			}
			if len(ended) != 4 {
				t.Fatal(len(ended))
			}
			for i, span := range ended {
				attrs := map[string]any{}
				for _, a := range span.Attributes() {
					if strings.HasPrefix(string(a.Key), "wego.rpc.") {
						attrs[string(a.Key)] = a.Value.AsInterface()
					}
					if strings.Contains(a.Value.Emit(), s.Addr().String()) {
						t.Fatal("address in span")
					}
				}
				if !tc.enabled {
					if len(attrs) > 0 || len(span.Events()) > 0 {
						t.Fatal(attrs, span.Events())
					}
					continue
				}
				if i != 2 && (attrs["wego.rpc.instance.id"] != "provider-1" || attrs["wego.rpc.selector"] != "adaptive" || attrs["wego.rpc.probe"] != (i == 3)) {
					t.Fatal(i, attrs)
				}
				if _, ok := attrs["wego.rpc.peak_ewma_ms"]; ok != (i == 1 || i == 3) {
					t.Fatal(i, attrs)
				}
				if i > 0 {
					want := []string{"", "isolated", "no_eligible", "recovered"}[i]
					if len(span.Events()) != 1 || span.Events()[0].Name != "wego.rpc."+want {
						t.Fatal(span.Events())
					}
				}
			}
		})
	}
}
