package direct

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/discovery"
)

var (
	ErrRateLimited = errors.New("rpc: rate limit exceeded")
	ErrCircuitOpen = errors.New("rpc: circuit open")
	ErrInterceptor = errors.New("rpc: invalid or panicking interceptor")
)

// WithClientInterceptor appends hooks around one logical call, including
// service discovery, selection, queueing, dialing and response decoding.
func WithClientInterceptor(chain ...rpc.Interceptor) Option {
	chain = slices.Clone(chain)
	return func(c *config) { c.clientChain = append(c.clientChain, chain...) }
}

// WithServerInterceptor appends hooks around a registered unary method.
func WithServerInterceptor(chain ...rpc.Interceptor) Option {
	chain = slices.Clone(chain)
	return func(c *config) { c.serverChain = append(c.serverChain, chain...) }
}

// Status classifies errors for bounded metric labels. Remote and application
// error text and arbitrary wire codes are never used as labels.
func Status(err error) string {
	if err == nil {
		return "ok"
	}
	var framework *Error
	var application *rpc.Error
	var network net.Error
	switch {
	case errors.Is(err, codec.ErrMarshal), errors.Is(err, codec.ErrUnmarshal):
		return "codec_error"
	case errors.As(err, &application):
		return "application_error"
	case errors.As(err, &framework) && framework != nil:
		switch framework.Code {
		case "invalid_argument", "unsupported_codec", "resource_exhausted", "canceled", "deadline_exceeded", "service_not_found", "method_not_found", "unavailable", "permission_denied", "unauthenticated":
			return framework.Code
		}
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, ErrBusy), errors.Is(err, ErrRateLimited), errors.Is(err, rpc.ErrBodyTooLarge), errors.Is(err, rpc.ErrFrameTooLarge), errors.Is(err, rpc.ErrMetadataTooLarge):
		return "resource_exhausted"
	case errors.Is(err, ErrCircuitOpen), errors.Is(err, ErrDraining), errors.Is(err, ErrClosed), errors.Is(err, discovery.ErrUnavailable), errors.Is(err, discovery.ErrNoInstances):
		return "unavailable"
	case errors.Is(err, codec.ErrUnsupportedCodec):
		return "unsupported_codec"
	case errors.Is(err, codec.ErrInvalidMessage), errors.Is(err, codec.ErrInvalidDestination), errors.Is(err, rpc.ErrInvalidMetadata), errors.Is(err, discovery.ErrInvalidInstance):
		return "invalid_argument"
	case errors.As(err, &network), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, ErrHeartbeat), errors.Is(err, ErrResponse):
		return "transport_error"
	}
	return "internal"
}

type completions []rpc.Finish

func (f completions) run(err error) {
	for i := len(f) - 1; i >= 0; i-- {
		// A broken observer cannot strand an outer limiter or a tracing span.
		func() { defer func() { recover() }(); f[i](err) }()
	}
}

func begin(ctx context.Context, info rpc.CallInfo, chain []rpc.Interceptor) (out context.Context, done completions, err error) {
	out = ctx
	done = make(completions, 0, len(chain))
	defer func() {
		if recover() != nil {
			err = ErrInterceptor
		}
	}()
	for _, fn := range chain {
		if err = out.Err(); err != nil {
			return
		}
		prior, limited := out.Deadline()
		var end rpc.Finish
		out, end, err = fn(out, info)
		if end != nil {
			done = append(done, end)
		}
		if err != nil {
			return
		}
		if out == nil {
			err = ErrInterceptor
			return
		}
		if deadline, ok := out.Deadline(); limited && (!ok || deadline.After(prior)) {
			err = ErrInterceptor
			return
		}
	}
	err = out.Err()
	return
}

// The optional generated accessor describes a JSON business error without
// decoding the response a second time or changing the caller's return value.
func outcome(err error, response any) (result error) {
	if err != nil {
		return err
	}
	envelope, ok := response.(interface{ RPCError() *rpc.Error })
	if !ok {
		return nil
	}
	defer func() {
		if recover() != nil {
			result = ErrInterceptor
		}
	}()
	if e := envelope.RPCError(); e != nil {
		return e
	}
	return nil
}

func (done completions) finishClient(err *error, rsp any) {
	if v := recover(); v != nil {
		done.run(&Error{Code: "internal"})
		panic(v)
	}
	done.run(outcome(*err, rsp))
}

// If an interceptor shortened the deadline, also shorten the wire budget.
func callDeadline(ctx context.Context, until time.Time) time.Time {
	if d, ok := ctx.Deadline(); ok && d.Before(until) {
		return d
	}
	return until
}
