package direct

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"github.com/Jinchenyuan/wego/rpc/internal/tracefields"
	"github.com/Jinchenyuan/wego/rpc/internal/transport"
)

var _ rpc.Client = (*Client)(nil)

// Client serializes calls, including response decoding, on one TCP connection.
type Client struct {
	conn   *transport.Conn
	cfg    config
	busy   chan struct{}
	closed chan struct{}
	once   sync.Once
	id     uint64
}

func Dial(ctx context.Context, address string, opts ...Option) (*Client, error) {
	cfg := configure(opts)
	d := net.Dialer{Timeout: cfg.dial, KeepAlive: 30 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	// net.TCPConn defaults to TCP_NODELAY on both dial and accept.
	return &Client{conn: transport.New(conn, cfg.limits), cfg: cfg, busy: make(chan struct{}, 1), closed: make(chan struct{})}, nil
}

// Close interrupts pending I/O and wakes queued callers.
func (c *Client) Close() error {
	var err error
	c.once.Do(func() { close(c.closed); err = c.conn.Close() })
	return err
}

func (c *Client) acquire(ctx context.Context, until time.Time) error {
	select {
	case c.busy <- struct{}{}:
		return nil
	default:
	}
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	select {
	case c.busy <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return context.DeadlineExceeded
	case <-c.closed:
		return ErrClosed
	}
}

func (c *Client) Call(ctx context.Context, service, method string, req, rsp any, opts ...rpc.CallOption) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	o, until := c.cfg.callOptions(ctx, opts)
	if len(c.cfg.clientChain) != 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, until)
		defer cancel()
		var done completions
		ctx, done, err = begin(ctx, rpc.CallInfo{Service: service, Method: method, Codec: o.Codec}, c.cfg.clientChain)
		defer done.finishClient(&err, rsp)
		if err != nil {
			return err
		}
		until = callDeadline(ctx, until)
	}
	if err := c.acquire(ctx, until); err != nil {
		return err
	}
	defer func() { c.conn.Release(); <-c.busy }()
	select {
	case <-c.closed:
		return ErrClosed
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !time.Now().Before(until) {
		return context.DeadlineExceeded
	}
	enc, err := codec.Lookup(o.Codec)
	if err != nil {
		return err
	}
	if c.id == ^uint64(0) {
		c.Close()
		return ErrClosed
	}
	conn := c.conn
	if err := c.cfg.encodeRequest(ctx, conn, service, method, o.Metadata, enc, req); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	budget, err := protocol.TimeoutMillis(time.Until(until))
	if err != nil {
		return err
	}
	h := protocol.Header{
		Magic: protocol.Magic, Version: protocol.Version, Type: protocol.Request,
		RequestID: c.id + 1, Flags: uint16(o.Codec), Timeout: budget,
	}
	if err := conn.Seal(h); err != nil {
		return err
	}
	c.id = h.RequestID
	f, err := c.exchange(ctx, until, h)
	if err != nil {
		return err
	}
	return decodeResponse(f, c.cfg.limits, enc, rsp, o)
}

// Binary methods use the existing v1 error frame to carry a public
// application status without wrapping successful messages.
const applicationPrefix = "application."

func decodeResponse(f protocol.Frame, limits protocol.Limits, enc codec.Codec, rsp any, opts rpc.CallOptions) error {
	if f.Header.Flags&protocol.FlagError != 0 {
		md, err := protocol.DecodeMetadata(f.Metadata, limits)
		if err != nil {
			return err
		}
		if code, ok := strings.CutPrefix(md[protocol.ErrorCode], applicationPrefix); ok && code != "" && enc.Type() != codec.JSON {
			return rpc.NewError(code, md[protocol.ErrorMessage])
		}
		return &Error{Code: md[protocol.ErrorCode], Message: md[protocol.ErrorMessage]}
	}
	return opts.DecodeResponse(enc, f.Body, rsp)
}

// Cancellation after starting I/O makes reply correlation uncertain. Close
// the socket and synchronize with the callback before releasing ownership.
func (c *Client) exchange(ctx context.Context, until time.Time, req protocol.Header) (protocol.Frame, error) {
	var stop func() bool
	if ctx.Done() != nil {
		stop = context.AfterFunc(ctx, func() { c.Close() })
	}
	conn := c.conn
	var f protocol.Frame
	err := conn.SetDeadline(until)
	if err == nil {
		err = conn.WriteFrame()
	}
	if err == nil {
		var h protocol.Header
		h, err = conn.ReadHeader()
		if err == nil && h.Type == protocol.GoAway {
			// A mux server may drain while this serial call is active.
			// Finish the admitted exchange, then retire the connection.
			defer c.Close()
			h, err = conn.ReadHeader()
		}
		if err == nil {
			if h.Type != protocol.Response || h.RequestID != req.RequestID || h.Flags&protocol.CodecMask != req.Flags {
				err = ErrResponse
			} else {
				f, err = conn.ReadPayload(h)
			}
		}
	}
	if stop != nil && !stop() {
		c.Close()
		return f, ctx.Err()
	}
	// A readable socket can win the race with the netpoll deadline.
	// Apply the local budget before publishing even a complete reply.
	if cause := ctx.Err(); cause != nil {
		c.Close()
		return f, cause
	}
	if !time.Now().Before(until) {
		c.Close()
		return f, context.DeadlineExceeded
	}
	if err == nil {
		err = conn.SetDeadline(time.Time{})
	}
	if err != nil {
		c.Close()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return f, context.DeadlineExceeded
		}
		if errors.Is(err, net.ErrClosed) {
			return f, ErrClosed
		}
	}
	return f, err
}

func (cfg *config) callOptions(ctx context.Context, opts []rpc.CallOption) (rpc.CallOptions, time.Time) {
	start := time.Now()
	var o rpc.CallOptions
	for _, opt := range opts {
		opt(&o)
	}
	if o.Codec == codec.None {
		o.Codec = codec.JSON
	}
	timeout := cfg.request
	if o.Timeout > 0 {
		timeout = min(timeout, o.Timeout)
	}
	until := start.Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(until) {
		until = d
	}
	return o, until
}

func (cfg *config) encodeRequest(ctx context.Context, conn *transport.Conn, service, method string, md map[string]string, enc codec.Codec, req any) error {
	if err := conn.BeginRequest(service, method); err != nil {
		return err
	}
	if len(cfg.clientChain) != 0 {
		for k, v := range tracefields.Outgoing(ctx) {
			if err := conn.Field(k, v, false); err != nil {
				return err
			}
		}
	}
	for k, v := range md {
		if err := conn.Field(k, v, true); err != nil {
			return err
		}
	}
	return conn.Encode(enc, req)
}
