package direct

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"github.com/Jinchenyuan/wego/rpc/internal/transport"
)

func waitFor[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for signal")
	}
	var zero T
	return zero
}

type pausedJSON struct {
	started, release chan struct{}
}

func (v pausedJSON) MarshalJSON() ([]byte, error) {
	close(v.started)
	<-v.release
	return []byte("1"), nil
}

func TestCancelBeforeSend(t *testing.T) {
	s := NewServer()
	must(t, Register(s, "a", "m", codec.JSON, echo[int]))
	c := start(t, s)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	input := pausedJSON{make(chan struct{}), make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, "a", "m", input, new(int)) }()
	waitFor(t, input.started)
	cancel()
	if err := c.Call(t.Context(), "a", "m", 1, new(int), rpc.WithTimeout(time.Millisecond)); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	select {
	case <-done:
		t.Fatal("Call released arguments before encoding finished")
	default:
	}
	close(input.release)
	if err := waitFor(t, done); err != context.Canceled {
		t.Fatal(err)
	}
	if c.id != 0 {
		t.Fatal("request sent")
	}
	must(t, c.Call(t.Context(), "a", "m", 2, new(int)))
}

func TestInFlightCancellation(t *testing.T) {
	for _, kind := range []string{"cancel", "close", "timeout", "serverTimeout", "stop"} {
		t.Run(kind, func(t *testing.T) {
			s := NewServer()
			if kind == "serverTimeout" {
				s = NewServer(WithRequestTimeout(50 * time.Millisecond))
			}
			entered := make(chan struct{})
			exited := make(chan error, 1)
			must(t, Register(s, "a", "block", codec.JSON, func(ctx context.Context, v *int) (*int, error) {
				close(entered)
				<-ctx.Done()
				exited <- ctx.Err()
				return v, nil
			}))
			must(t, Register(s, "a", "echo", codec.JSON, echo[int]))
			c := start(t, s)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			timeout := time.Second
			if kind == "timeout" {
				timeout = 80 * time.Millisecond
			}
			done := make(chan error, 1)
			got := 123
			go func() { done <- c.Call(ctx, "a", "block", 0, &got, rpc.WithTimeout(timeout)) }()
			waitFor(t, entered)
			switch kind {
			case "cancel":
				cancel()
			case "close":
				must(t, c.Close())
			case "stop":
				stop, abort := context.WithCancel(t.Context())
				abort()
				if err := s.Stop(stop); err != context.Canceled {
					t.Fatal(err)
				}
			}
			err := waitFor(t, done)
			if err == nil || got != 123 {
				t.Fatal(got, err)
			}
			switch kind {
			case "timeout":
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
				if waitFor(t, exited) != context.DeadlineExceeded {
					t.Fatal("handler deadline missing")
				}
			case "serverTimeout":
				checkCode(t, err, "deadline_exceeded")
				must(t, c.Call(t.Context(), "a", "echo", 1, &got))
				return
			case "stop":
				if waitFor(t, exited) != context.Canceled {
					t.Fatal("handler not canceled")
				}
			case "cancel":
				if err != context.Canceled {
					t.Fatal(err)
				}
			case "close":
				if !errors.Is(err, ErrClosed) {
					t.Fatal(err)
				}
			}
			if err := c.Call(t.Context(), "a", "echo", 2, &got); err != ErrClosed {
				t.Fatal(err)
			}
		})
	}
}

func TestGracefulDrain(t *testing.T) {
	s := NewServer()
	entered, release := make(chan struct{}), make(chan struct{})
	must(t, Register(s, "a", "block", codec.JSON, func(ctx context.Context, v *int) (*int, error) {
		close(entered)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return v, nil
		}
	}))
	c := start(t, s)
	idle := dialPeer(t, s)
	ping(t, idle)
	var got int
	result := make(chan error, 1)
	go func() { result <- c.Call(t.Context(), "a", "block", 7, &got) }()
	waitFor(t, entered)
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(t.Context()) }()
	expectDisconnect(t, idle)
	close(release)
	must(t, waitFor(t, result))
	must(t, waitFor(t, stopped))
	if got != 7 {
		t.Fatal(got)
	}
	must(t, s.Stop(t.Context()))
	if s.Start(t.Context(), loopback) != ErrClosed {
		t.Fatal("restart allowed")
	}
	ln, err := net.Listen("tcp", s.Addr().String())
	must(t, err)
	ln.Close()
}

func dialPeer(t *testing.T, s *Server) net.Conn {
	t.Helper()
	peer, err := net.DialTimeout("tcp", s.Addr().String(), time.Second)
	must(t, err)
	t.Cleanup(func() { peer.Close() })
	must(t, peer.SetDeadline(time.Now().Add(2*time.Second)))
	return peer
}

func expectDisconnect(t *testing.T, c net.Conn) {
	t.Helper()
	var b [1]byte
	n, err := c.Read(b[:])
	var ne net.Error
	if n != 0 || err == nil || errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("expected disconnect, got %d, %v", n, err)
	}
}

func ping(t *testing.T, c net.Conn) {
	t.Helper()
	h := protocol.Header{Magic: protocol.Magic, Version: 1, Type: protocol.Ping}
	must(t, protocol.WriteFrame(c, protocol.Frame{Header: h}, protocol.Limits{}))
	f, err := protocol.ReadFrame(c, nil, protocol.Limits{})
	must(t, err)
	if f.Header.Type != protocol.Pong {
		t.Fatal(f)
	}
}

func TestServerLimits(t *testing.T) {
	s := NewServer(WithIdleTimeout(100*time.Millisecond), WithMaxConnections(1))
	must(t, s.Start(t.Context(), loopback))
	defer s.Stop(context.Background())
	first := dialPeer(t, s)
	ping(t, first)
	expectDisconnect(t, dialPeer(t, s))
	expectDisconnect(t, first)
}

func TestParentShutdown(t *testing.T) {
	for range 10 {
		ctx, cancel := context.WithCancel(t.Context())
		s := NewServer()
		must(t, s.Start(ctx, loopback))
		peer := dialPeer(t, s)
		ping(t, peer)
		cancel()
		waitFor(t, s.done)
		expectDisconnect(t, peer)
		if len(s.conns) != 0 {
			t.Fatal("connection leak")
		}
	}
}

func TestServerWireErrors(t *testing.T) {
	s := NewServer(WithLimits(0, 32))
	var calls atomic.Int32
	must(t, Register(s, "a", "m", codec.JSON, func(ctx context.Context, v *int) (*int, error) {
		calls.Add(1)
		return v, nil
	}))
	must(t, s.Start(t.Context(), loopback))
	defer s.Stop(context.Background())
	var limits protocol.Limits
	md, err := protocol.AppendMetadata(nil, "service", "a", limits)
	must(t, err)
	md, err = protocol.AppendMetadata(md, "method", "m", limits)
	must(t, err)
	h := protocol.Header{Magic: protocol.Magic, Version: 1, Type: protocol.Request, Flags: protocol.CodecJSON, RequestID: 1}
	f := protocol.Frame{Header: h, Metadata: md, Body: []byte("{")}
	peer := dialPeer(t, s)
	must(t, protocol.WriteFrame(peer, f, limits))
	reply, err := protocol.ReadFrame(peer, nil, limits)
	must(t, err)
	if reply.Header.Flags&protocol.FlagError == 0 {
		t.Fatal(reply)
	}
	f.Header.RequestID++
	f.Body = []byte("5")
	must(t, protocol.WriteFrame(peer, f, limits))
	reply, err = protocol.ReadFrame(peer, nil, limits)
	must(t, err)
	if string(reply.Body) != "5" {
		t.Fatal(reply)
	}
	// The duplicate ID is rejected as soon as the header arrives. Send the
	// entire frame in one write so a later payload write cannot race the FIN.
	duplicate, err := protocol.AppendFrame(nil, f, limits)
	must(t, err)
	_, err = peer.Write(duplicate)
	must(t, err)
	expectDisconnect(t, peer)

	for _, kind := range []string{"tooLarge", "slow", "truncated", "badMetadata"} {
		p := dialPeer(t, s)
		h.MetadataLen, h.BodyLen, h.Timeout = uint16(len(md)), 1, 30
		if kind == "tooLarge" {
			h.BodyLen = 33
			h.Timeout = 5000
		}
		buf := make([]byte, protocol.HeaderSize)
		must(t, protocol.EncodeHeader(buf, h, limits))
		switch kind {
		case "badMetadata":
			buf = append(buf, make([]byte, len(md)+1)...)
		case "truncated":
			buf = buf[:10]
		}
		_, err = p.Write(buf)
		must(t, err)
		if kind == "truncated" {
			must(t, p.(*net.TCPConn).CloseWrite())
		}
		expectDisconnect(t, p)
	}
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
}

func TestCloseDuringWrite(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := &Client{cfg: configure(nil), busy: make(chan struct{}, 1), closed: make(chan struct{})}
	c.conn = transport.New(a, c.cfg.limits)
	defer c.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, "a", "m", 1, new(int)) }()
	must(t, b.SetReadDeadline(time.Now().Add(time.Second)))
	_, err := io.ReadFull(b, make([]byte, 1))
	must(t, err)
	cancel()
	if err := waitFor(t, done); err != context.Canceled {
		t.Fatal(err)
	}
}

func TestCanceledStartupAndExhaustedIDs(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := NewServer()
	if err := s.Start(ctx, loopback); !errors.Is(err, context.Canceled) || s.Addr() != nil {
		t.Fatal(err)
	}
	must(t, Register(s, "a", "m", codec.JSON, echo[int]))
	c := start(t, s)
	if err := s.Start(t.Context(), loopback); err != ErrStarted {
		t.Fatal(err)
	}
	if _, err := Dial(ctx, s.Addr().String()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := c.Call(ctx, "a", "m", 1, new(int)); err != context.Canceled || c.id != 0 {
		t.Fatal(err, c.id)
	}
	c.id = ^uint64(0) - 1
	must(t, c.Call(t.Context(), "a", "m", 1, new(int)))
	if err := c.Call(t.Context(), "a", "m", 1, new(int)); err != ErrClosed {
		t.Fatal(err)
	}
}

// lateReadConn simulates a goroutine resuming after its deadline even though
// the kernel has already delivered the final bytes successfully.
type lateReadConn struct {
	net.Conn
	deadline time.Time
	reads    int
}

func (c *lateReadConn) SetDeadline(d time.Time) error {
	c.deadline = d
	return c.Conn.SetDeadline(d)
}

func (c *lateReadConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.reads++
	if c.reads == 2 && err == nil {
		time.Sleep(time.Until(c.deadline) + time.Millisecond)
	}
	return n, err
}

func TestCompleteReplyAfterDeadline(t *testing.T) {
	s := NewServer()
	must(t, Register(s, "a", "echo", codec.JSON, echo[int]))
	c := start(t, s)
	late := &lateReadConn{Conn: c.conn.Conn}
	c.conn.Conn = late
	got := 42
	err := c.Call(t.Context(), "a", "echo", 1, &got, rpc.WithTimeout(50*time.Millisecond))
	if err != context.DeadlineExceeded || got != 42 || late.reads != 2 {
		t.Fatal(err, got, late.reads)
	}
	if err := c.Call(t.Context(), "a", "echo", 2, &got); err != ErrClosed {
		t.Fatal(err)
	}
}
