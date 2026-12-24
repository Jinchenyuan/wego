package rpc

import (
	"context"

	"github.com/Jinchenyuan/wego/rpc/codec"
)

// CallInfo identifies a logical unary call. It deliberately excludes payloads,
// metadata, node IDs and connection addresses.
type CallInfo struct {
	Service, Method string
	Codec           codec.Type
	Server          bool
}

// Finish receives the call result, including application errors returned in
// generated JSON envelopes. Finish functions run in reverse order.
type Finish func(error)

// Interceptor runs once before a call. Return a context derived from ctx,
// an optional completion hook and an optional error to reject the call.
// The runtime owns invocation and never retries a request. Interceptors and
// their hooks must support concurrent use and honor cancellation.
type Interceptor func(ctx context.Context, info CallInfo) (context.Context, Finish, error)
