package micro

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"go-micro.dev/v5/client"
	raw "go-micro.dev/v5/codec/bytes"
	"google.golang.org/protobuf/proto"
)

// In go-micro v5.19.1 Call can return on cancellation while its worker
// is still dialing. The worker calls Body and encodes only after dialing.
// Bound access to caller-owned JSON values to the lifetime of Call.
type rpcClient struct {
	client.Client
	outboundState
}

// Also cover selectors installed later through client.Init.
func (c *rpcClient) Init(opts ...client.Option) error {
	if !c.begin() {
		return ErrStopped
	}
	defer c.end()
	return c.Client.Init(append(slices.Clip(opts), func(o *client.Options) {
		if _, wrapped := o.Transport.(*outboundTransport); !wrapped && o.Transport != nil {
			o.Transport = &outboundTransport{o.Transport, &c.outboundState}
		}
		if _, wrapped := o.Selector.(*callSelector); !wrapped && o.Selector != nil {
			o.Selector = &callSelector{o.Selector}
		}
	})...)
}

// Keep direct selector use (including readiness probes) synchronous.
func (c *rpcClient) Options() client.Options {
	o := c.Client.Options()
	if tr, ok := o.Transport.(*outboundTransport); ok {
		o.Transport = tr.Transport
	}
	if s, ok := o.Selector.(*callSelector); ok {
		o.Selector = s.Selector
	}
	return o
}

func (c *rpcClient) Call(ctx context.Context, req client.Request, rsp any, opts ...client.CallOption) error {
	if !c.begin() {
		return ErrStopped
	}
	defer c.end()
	// Native Call discards RequestTimeout if ctx already has a deadline.
	// Honor the shorter limit and evaluate user-supplied options only once.
	if deadline, ok := ctx.Deadline(); ok && !req.Stream() {
		o := c.Client.Options().CallOptions
		o.SelectOptions = slices.Clip(o.SelectOptions)
		o.CallWrappers = slices.Clip(o.CallWrappers)
		for _, opt := range opts {
			opt(&o)
		}
		if o.RequestTimeout < time.Until(deadline) {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, o.RequestTimeout)
			defer cancel()
		}
		opts = []client.CallOption{func(dst *client.CallOptions) { *dst = o }}
	}
	if req.Stream() || req.ContentType() != "application/json" {
		return c.Client.Call(ctx, req, rsp, opts...)
	}
	body := req.Body()
	switch body.(type) {
	case nil, *raw.Frame, proto.Message:
		// These have their own framing or marshaling rules in go-micro.
		return c.Client.Call(ctx, req, rsp, opts...)
	}
	r := &rpcJSONRequest{Request: req, ctx: ctx, value: body}
	defer r.release()
	return c.Client.Call(ctx, r, rsp, opts...)
}

type rpcJSONRequest struct {
	client.Request
	ctx   context.Context
	mu    sync.Mutex
	value any
}

func (r *rpcJSONRequest) Body() any { return r }

// Wait only for a local encoder already reading the value, never for
// discovery, dialing, the network write or the response.
func (r *rpcJSONRequest) release() {
	r.mu.Lock()
	r.value = nil
	r.mu.Unlock()
}

func (r *rpcJSONRequest) encode(write func(any) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.value == nil {
		return context.Canceled
	}
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if err := write(r.value); err != nil {
		return err
	}
	// A codec error prevents rpcCodec.Write from calling transport.Send.
	return r.ctx.Err()
}

// Preserve the same guard when using native JSON or legacy JSON-RPC.
func (r *rpcJSONRequest) MarshalJSON() ([]byte, error) {
	var data []byte
	err := r.encode(func(v any) error {
		var err error
		data, err = json.Marshal(v)
		return err
	})
	return data, err
}
