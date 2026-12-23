package micro

import (
	"context"
	"net/textproto"
	"strings"

	"github.com/Jinchenyuan/wego/telemetry"
	"go-micro.dev/v5/client"
	"go-micro.dev/v5/metadata"
	"go-micro.dev/v5/server"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// Keep the existing instrumentation scope. Cache the tracer, not the
// recording state: an embedding application can install a global SDK.
type rpcTracing struct {
	tracer     trace.Tracer
	propagator propagation.TextMapPropagator
}

func newRPCTracing(rt *telemetry.Runtime) rpcTracing {
	return rpcTracing{
		tracer:     rt.Tracer("github.com/micro/plugins/v5/wrapper/trace/opentelemetry"),
		propagator: rt.Propagator(),
	}
}

// HTTP canonicalizes metadata keys. Other transports may preserve casing.
type rpcCarrier map[string]string

func (h rpcCarrier) Get(key string) string {
	if v, ok := h[key]; ok {
		return v
	}
	if v, ok := h[textproto.CanonicalMIMEHeaderKey(key)]; ok {
		return v
	}
	for k, v := range h {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

func (h rpcCarrier) Set(key, value string) {
	for k := range h {
		if strings.EqualFold(k, key) {
			delete(h, k)
		}
	}
	h[textproto.CanonicalMIMEHeaderKey(key)] = value
}

func (h rpcCarrier) Keys() []string { return propagation.MapCarrier(h).Keys() }

type tracedClient struct {
	client.Client
	unary client.Client
	rpcTracing
}

func (t rpcTracing) wrapClient(native client.Wrapper) client.Wrapper {
	return func(c client.Client) client.Client {
		return &tracedClient{Client: native(c), unary: c, rpcTracing: t}
	}
}

func (c *tracedClient) Call(ctx context.Context, req client.Request, rsp any, opts ...client.CallOption) error {
	// Prefer the current local span to inherited metadata on nested RPCs.
	md, _ := metadata.FromContext(ctx)
	if len(md) != 0 && !trace.SpanContextFromContext(ctx).IsValid() {
		ctx = c.propagator.Extract(ctx, rpcCarrier(md))
	}
	ctx, span := c.tracer.Start(ctx, req.Service()+"."+req.Endpoint(), trace.WithSpanKind(trace.SpanKindClient))
	defer span.End()
	if span.SpanContext().IsValid() || baggage.FromContext(ctx).Len() != 0 {
		if md == nil {
			md = make(metadata.Metadata)
		}
		c.propagator.Inject(ctx, rpcCarrier(md))
		ctx = metadata.NewContext(ctx, md)
	}
	return recordRPCError(span, c.unary.Call(ctx, req, rsp, opts...))
}

func (t rpcTracing) wrapHandler(native server.HandlerWrapper) server.HandlerWrapper {
	return func(next server.HandlerFunc) server.HandlerFunc {
		stream := native(next)
		return func(ctx context.Context, req server.Request, rsp any) error {
			if req.Stream() {
				return stream(ctx, req, rsp)
			}
			ctx = t.propagator.Extract(ctx, rpcCarrier(req.Header()))
			ctx, span := t.tracer.Start(ctx, req.Service()+"."+req.Endpoint(), trace.WithSpanKind(trace.SpanKindServer))
			defer span.End()
			return recordRPCError(span, next(ctx, req, rsp))
		}
	}
}

func recordRPCError(span trace.Span, err error) error {
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		span.RecordError(err)
	}
	return err
}
