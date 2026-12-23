package remoteexample

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/remote"
	"go-micro.dev/v5/client"
	"go-micro.dev/v5/metadata"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

type spyClient struct {
	client.Client
	call func(context.Context, client.Request, ...client.CallOption) error
}

func (s spyClient) Call(ctx context.Context, req client.Request, _ any, opts ...client.CallOption) error {
	return s.call(ctx, req, opts...)
}

func TestProxyRequest(t *testing.T) {
	var impl *OrdersService
	if err := RegisterOrdersRemote(nil, impl); !errors.Is(err, remote.ErrInvalidHandler) {
		t.Fatal(err)
	}
	if _, err := NewOrdersRemote(provider{}); !errors.Is(err, remote.ErrInvalidClient) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	transportErr := errors.New("transport failure")
	calls := 0
	c := spyClient{client.NewClient(), func(got context.Context, req client.Request, opts ...client.CallOption) error {
		calls++
		o := client.CallOptions{Retries: 5}
		for _, opt := range opts {
			opt(&o)
		}
		if got != ctx || o.Retries != 0 || req.Service() != "orders" || req.ContentType() != "application/json" || req.Endpoint() != "OrdersRemoteHandler.Get" || req.Body().(*OrdersRemoteGetRequest).Arg0 != "id" {
			t.Error("incorrect request or call options")
		}
		return transportErr
	}}
	orders, err := NewOrdersRemote(provider{c})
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

type internalService struct{ OrdersService }

func (internalService) Cancel(context.Context, string) error {
	return errors.New("private database details")
}

func TestHandlerError(t *testing.T) {
	rsp := new(OrdersRemoteCancelResponse)
	h := OrdersRemoteHandler{impl: internalService{}}
	if err := h.Cancel(t.Context(), &OrdersRemoteCancelRequest{}, rsp); err != nil || rsp.Error == nil || rsp.Error.Code != "internal" || strings.Contains(rsp.Error.Message, "private") {
		t.Fatalf("internal error leaked: %+v, %v", rsp, err)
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
				if a.Key == "wego.rpc.error_code" && a.Value.AsString() == "invalid_argument" {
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
	OrdersService
	got chan context.Context
}

func (s traceOrders) Get(ctx context.Context, id string) (Order, error) {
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
	provider, caller := newMesa("orders"), newMesa("gateway")
	impl := traceOrders{got: make(chan context.Context, 1)}
	if err := RegisterOrdersRemote(provider, impl); err != nil {
		t.Fatal(err)
	}
	startMesa(t, provider)
	proxy, err := NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	bag, err := baggage.Parse("tenant=test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, root := tp.Tracer("test").Start(baggage.ContextWithBaggage(t.Context(), bag), "root")
	defer root.End()
	md := metadata.Metadata{"Traceparent": "stale", "Caller": "preserved"}
	if _, err := proxy.Get(metadata.NewContext(ctx, md), "trace"); err != nil {
		t.Fatal(err)
	}
	got := <-impl.got
	in, _ := metadata.FromContext(got)
	if baggage.FromContext(got).Member("tenant").Value() != "test" || md["Traceparent"] != "stale" || in["Caller"] != "preserved" {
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
