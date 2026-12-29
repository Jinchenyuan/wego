package remoteexample_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	example "github.com/Jinchenyuan/wego/examples/remote"
	"github.com/Jinchenyuan/wego/internal/rpctest"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

type provider struct {
	c   rpc.Client
	err error
}

func (p provider) RPCClient() (rpc.Client, error) { return p.c, p.err }

type spyClient func(context.Context, string, string, any, any, ...rpc.CallOption) error

func (s spyClient) Call(ctx context.Context, service, method string, req, rsp any, opts ...rpc.CallOption) error {
	return s(ctx, service, method, req, rsp, opts...)
}

func TestProxyDependencies(t *testing.T) {
	if err := example.RegisterOrdersRemote(nil, example.OrdersService{}); !errors.Is(err, rpc.ErrInvalidHandler) {
		t.Fatal(err)
	}
	var impl *example.OrdersService
	if err := example.RegisterOrdersRemote(struct{ rpc.Registrar }{}, impl); !errors.Is(err, rpc.ErrInvalidHandler) {
		t.Fatal(err)
	}
	for _, p := range []rpc.ClientProvider{nil, (*provider)(nil), provider{}, provider{c: spyClient(nil)}} {
		if _, err := example.NewOrdersRemote(p); !errors.Is(err, rpc.ErrInvalidClient) {
			t.Errorf("provider %#v: got %v, want ErrInvalidClient", p, err)
		}
	}
	unavailable := errors.New("provider unavailable")
	if _, err := example.NewOrdersRemote(provider{err: unavailable}); err != unavailable {
		t.Fatalf("provider error changed: %v", err)
	}
}

func TestProxyRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	transportErr := errors.New("transport failure")
	calls := 0
	c := spyClient(func(got context.Context, service, method string, req, rsp any, opts ...rpc.CallOption) error {
		calls++
		o := rpc.CallOptions{}
		for _, opt := range opts {
			opt(&o)
		}
		if got != ctx || o.Codec != codec.JSON || service != "orders" || method != "OrdersRemoteHandler.Get" || req.(*example.OrdersRemoteGetRequest).Arg0 != "id" {
			t.Error("incorrect request or call options")
		}
		return transportErr
	})
	orders, err := example.NewOrdersRemote(provider{c: c})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orders.Get(ctx, "id"); err != transportErr {
		t.Fatal(err)
	}
	expired, stop := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer stop()
	if _, err := orders.Get(expired, "id"); !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatal("expired request sent")
	}
}

type internalService struct{ example.OrdersService }

func (internalService) Cancel(context.Context, string) error {
	return errors.New("private database details")
}

func TestHandlerError(t *testing.T) {
	err := rpctest.NewClients(t, internalService{}).Cancel(t.Context(), "id")
	var public *rpc.Error
	if !errors.As(err, &public) || public.Code != "internal" || strings.Contains(public.Message, "private") {
		t.Fatalf("unexpected public error: %v", err)
	}
}

func TestRPCSpans(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer otel.SetTracerProvider(old)
	defer tp.Shutdown(context.Background())
	testOrders(t, "")
	var get, cancel bool
	for _, span := range recorder.Ended() {
		if span.SpanKind() != trace.SpanKindServer {
			continue
		}
		if strings.HasSuffix(span.Name(), "OrdersRemoteHandler.Get") {
			get = true
		}
		if strings.HasSuffix(span.Name(), "OrdersRemoteHandler.Cancel") && span.Status().Code == codes.Error {
			for _, a := range span.Attributes() {
				if a.Key == "error.type" && a.Value.AsString() == "application_error" {
					cancel = true
				}
			}
		}
	}
	if !get || !cancel {
		t.Fatalf("missing RPC server spans: Get=%v, Cancel error=%v", get, cancel)
	}
}

type traceOrders struct {
	example.OrdersService
	got chan context.Context
}

func (s traceOrders) Get(ctx context.Context, id string) (example.Order, error) {
	s.got <- ctx
	return s.OrdersService.Get(ctx, id)
}

func TestRPCTracePropagation(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer otel.SetTracerProvider(old)
	defer tp.Shutdown(context.Background())
	newMesa := ordersMesas(t, "")
	provider, caller := newMesa(), newMesa()
	impl := traceOrders{got: make(chan context.Context, 1)}
	if err := example.RegisterOrdersRemote(provider, impl); err != nil {
		t.Fatal(err)
	}
	rpctest.StartMesa(t, provider)
	md := map[string]string{"caller": "preserved"}
	proxy, err := example.NewOrdersRemote(caller, rpc.WithMetadata(md))
	if err != nil {
		t.Fatal(err)
	}
	bag, err := baggage.Parse("tenant=test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, root := tp.Tracer("test").Start(baggage.ContextWithBaggage(t.Context(), bag), "root")
	defer root.End()
	if _, err := proxy.Get(ctx, "trace"); err != nil {
		t.Fatal(err)
	}
	got := <-impl.got
	in := rpc.Metadata(got)
	if baggage.FromContext(got).Member("tenant").Value() != "test" || len(in) != 1 || in["caller"] != "preserved" {
		t.Fatal("lost baggage or modified caller metadata")
	}
	var clientSpan, serverSpan sdktrace.ReadOnlySpan
	for _, span := range recorder.Ended() {
		switch span.SpanKind() {
		case trace.SpanKindClient:
			clientSpan = span
		case trace.SpanKindServer:
			serverSpan = span
		}
	}
	if clientSpan == nil || serverSpan == nil || clientSpan.Parent().SpanID() != root.SpanContext().SpanID() ||
		serverSpan.Parent().SpanID() != clientSpan.SpanContext().SpanID() || !serverSpan.Parent().IsRemote() ||
		serverSpan.SpanContext().TraceID() != root.SpanContext().TraceID() {
		t.Fatal("expected a continuous root -> RPC client -> RPC server trace")
	}
}
