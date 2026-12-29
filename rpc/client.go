package rpc

import (
	"context"
	"maps"
	"time"

	"github.com/Jinchenyuan/wego/rpc/codec"
)

// Client performs unary calls without automatic retries. Call must release
// the caller's arguments before returning and publish a response only on
// successful decoding.
type Client interface {
	Call(ctx context.Context, service, method string, req, rsp any, opts ...CallOption) error
}

// ClientProvider supplies a shared client to generated Mesa proxies.
// The provider owns the client's lifetime.
type ClientProvider interface {
	RPCClient() (Client, error)
}

type CallOptions struct {
	// Timeout further limits the context deadline. Zero uses the runtime default.
	Timeout  time.Duration
	Metadata map[string]string
	// Zero leaves the codec choice to the generated method.
	Codec           codec.Type
	privateResponse bool // set only by BindProtobuf, which owns the target
}

type CallOption func(*CallOptions)

// WithCodec selects a wire encoding for one call.
func WithCodec(t codec.Type) CallOption {
	return func(o *CallOptions) { o.Codec = t }
}

// WithTimeout further limits the time available to a call, including queuing.
func WithTimeout(d time.Duration) CallOption {
	return func(o *CallOptions) { o.Timeout = d }
}

// WithMetadata snapshots application metadata. Reserved keys are rejected at send time.
func WithMetadata(fields map[string]string) CallOption {
	snapshot := maps.Clone(fields)
	return func(o *CallOptions) { o.Metadata = maps.Clone(snapshot) }
}

type metadataKey struct{}

// NewIncomingContext attaches decoded application fields to a handler context.
// A transport must not mutate fields after handing ownership to the context.
func NewIncomingContext(ctx context.Context, fields map[string]string) context.Context {
	return context.WithValue(ctx, metadataKey{}, fields)
}

// Metadata returns a private copy of the incoming fields, excluding routing.
func Metadata(ctx context.Context) map[string]string {
	fields, _ := ctx.Value(metadataKey{}).(map[string]string)
	return maps.Clone(fields)
}
