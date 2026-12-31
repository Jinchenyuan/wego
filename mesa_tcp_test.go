package wego

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/transport/tcp"
)

func TestMesaTCPForcedDrain(t *testing.T) {
	entered, canceled, release, closed := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	s := tcp.NewTCPServer(tcp.WithHost(net.IPv4(127, 0, 0, 1)), tcp.WithHandler(func(ctx context.Context, c net.Conn) {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-release
	}))
	m, err := New(WithServers(s), WithShutdownTimeout(20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.OnCleanup(func() error { close(closed); return nil }); err != nil {
		t.Fatal(err)
	}
	run := runMesa(t, m)
	client, err := net.DialTimeout("tcp", s.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("handler never started")
	}
	if err := m.Shutdown(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("handler was not canceled")
	}
	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	_, err = client.Read(make([]byte, 1))
	var ne net.Error
	if err == nil || errors.As(err, &ne) && ne.Timeout() {
		t.Fatal("connection survived deadline", err)
	}
	select {
	case <-closed:
		t.Fatal("released resources early")
	default:
	}
	if m.State() != StateStopping {
		t.Fatal(m.State())
	}
	unblock()
	if err := <-run; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if s.ActiveConnections() != 0 {
		t.Fatal("connection not released")
	}
	select {
	case <-closed:
	default:
		t.Fatal("resources still open")
	}
}
