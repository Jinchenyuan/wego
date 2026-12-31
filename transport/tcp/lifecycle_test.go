package tcp

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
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

func TestCapacityRecovery(t *testing.T) {
	if err := NewTCPServer(WithMaxConnections(-1), WithHandler(func(context.Context, net.Conn) {})).Start(t.Context()); err == nil {
		t.Fatal("negative limit")
	}
	entered := make(chan struct{}, 2)
	s := NewTCPServer(WithHost(net.IPv4(127, 0, 0, 1)), WithMaxConnections(1), WithHandler(func(ctx context.Context, c net.Conn) {
		entered <- struct{}{}
		_, _ = c.Read(make([]byte, 1))
	}))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(t.Context())
	first := dial(t, s)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("no handler")
	}
	if s.ActiveConnections() != 1 {
		t.Fatal(s.ActiveConnections())
	}
	if _, err := dial(t, s).Read(make([]byte, 1)); err == nil || isTimeout(err) {
		t.Fatal("connection not rejected", err)
	}
	first.Close()
	for until := time.Now().Add(time.Second); s.ActiveConnections() != 0; {
		if time.Now().After(until) {
			t.Fatal("capacity not released")
		}
		time.Sleep(time.Millisecond)
	}
	dial(t, s)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("slot not reused")
	}
}

func TestGracefulFinalWrite(t *testing.T) {
	entered := make(chan struct{})
	s := NewTCPServer(WithHost(net.IPv4(127, 0, 0, 1)), WithHandler(func(ctx context.Context, c net.Conn) {
		close(entered)
		_, _ = c.Read(make([]byte, 1))
		<-ctx.Done()
		_, _ = c.Write([]byte("bye"))
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	addr := s.Addr().String()
	c := dial(t, s)
	<-entered
	cancel()
	buf := make([]byte, 3)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "bye" {
		t.Fatal("final write", err)
	}
	wait, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if err := s.Stop(wait); err != nil {
		t.Fatal(err)
	}
	if s.ActiveConnections() != 0 {
		t.Fatal(s.ActiveConnections())
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
}

func TestConcurrentTCPStop(t *testing.T) {
	const count = 64
	entered := make(chan struct{}, count)
	s := NewTCPServer(WithHost(net.IPv4(127, 0, 0, 1)), WithHandler(func(ctx context.Context, c net.Conn) {
		entered <- struct{}{}
		<-ctx.Done()
	}))
	if err := s.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	addr := s.Addr().String()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var clients sync.WaitGroup
	for range count {
		clients.Go(func() {
			c, err := net.DialTimeout("tcp", addr, 3*time.Second)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			_ = c.SetReadDeadline(time.Now().Add(4 * time.Second))
			if _, err := c.Read(make([]byte, 1)); err == nil || isTimeout(err) {
				t.Error("socket did not close", err)
			}
		})
	}
	for range count {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if s.ActiveConnections() != count {
		t.Fatal(s.ActiveConnections())
	}
	var stops sync.WaitGroup
	for range 8 {
		stops.Go(func() {
			if err := s.Stop(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	stops.Wait()
	clients.Wait()
	if s.ActiveConnections() != 0 || s.Addr() != nil {
		t.Fatal("connections or listener left open")
	}
}
