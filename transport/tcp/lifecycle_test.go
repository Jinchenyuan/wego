package tcp

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/transport"
)

func dial(t *testing.T, s *Server) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", s.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestStartRetryAndWait(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	s := NewTCPServer(WithHost(net.IPv4(127, 0, 0, 1)), WithPort(occupied.Addr().(*net.TCPAddr).Port), WithType(0))
	if s.GetType() != transport.TCP || s.Addr() != nil || s.Wait(t.Context()) != nil {
		t.Fatal("invalid initial state")
	}
	s.SetHandler(func(context.Context, net.Conn) {})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(s.Start(ctx), context.Canceled) {
		t.Fatal("started with canceled context")
	}
	if err := s.Start(t.Context()); err == nil {
		t.Fatal("expected bind error")
	}
	occupied.Close()
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(s.Start(t.Context()), ErrServerStarted) {
		t.Fatal("duplicate start")
	}
	if !errors.Is(s.Wait(ctx), context.Canceled) {
		t.Fatal("Wait ignored cancellation")
	}
	if err := s.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.Addr() != nil || s.Wait(ctx) != nil || s.Stop(ctx) != nil {
		t.Fatal("stopped state")
	}
}

func TestHandlerPanicAndReplacement(t *testing.T) {
	s := NewTCPServer(WithHost(net.IPv4(127, 0, 0, 1)), WithIdleTimeout(time.Minute), WithHandler(func(context.Context, net.Conn) { panic("isolated") }))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(t.Context())
	if _, err := dial(t, s).Read(make([]byte, 1)); err == nil || isTimeout(err) {
		t.Fatal("panic did not close socket")
	}
	s.SetHandler(func(_ context.Context, c net.Conn) { _, _ = c.Write([]byte("ok")) })
	buf := make([]byte, 2)
	if _, err := io.ReadFull(dial(t, s), buf); err != nil || string(buf) != "ok" {
		t.Fatal("server not usable", err)
	}
}

func TestOperationTimeouts(t *testing.T) {
	s := NewTCPServer(WithReadTimeout(20*time.Millisecond), WithWriteTimeout(20*time.Millisecond), WithIdleTimeout(time.Second))
	raw, peer := net.Pipe()
	defer peer.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := newConn(raw, &s.opts, cancel)
	defer c.Close()
	if _, err := c.Read(make([]byte, 1)); !isTimeout(err) {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte{1}); !isTimeout(err) {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("operation timeout closed connection")
	}
	go func() { _, _ = peer.Write([]byte{2}) }()
	if _, err := c.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
}

func TestListenerFailure(t *testing.T) {
	s := NewTCPServer(WithHost(net.IPv4(127, 0, 0, 1)), WithHandler(func(context.Context, net.Conn) {}))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	ln := s.listener
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := s.Wait(ctx); !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
}
