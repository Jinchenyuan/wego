package tcp

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

func TestTCPRestart(t *testing.T) {
	s := NewTCPServer(WithHost(net.IPv4(127, 0, 0, 1)), WithHandler(func(context.Context, net.Conn) {}))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err == nil {
		_ = s.listener.Close()
		t.Fatal("server restarted after Stop")
	}
}

func TestSlidingIdle(t *testing.T) {
	s := NewTCPServer(WithHost(net.IPv4(127, 0, 0, 1)), WithIdleTimeout(250*time.Millisecond), WithHandler(func(_ context.Context, c net.Conn) { _, _ = io.Copy(c, c) }))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(t.Context())
	c, err := net.DialTimeout("tcp", s.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	for i := range 10 {
		if err := roundTrip(c, []byte{1}); err != nil {
			t.Fatalf("exchange %d: %v", i, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := c.Read(make([]byte, 1)); err == nil || isTimeout(err) {
		t.Fatalf("idle connection left open: %v", err)
	}
}

func isTimeout(err error) bool {
	e, ok := err.(net.Error)
	return ok && e.Timeout()
}
