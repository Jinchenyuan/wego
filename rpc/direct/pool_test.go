package direct

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func startMux(t testing.TB, s *Server, opts ...Option) *Pool {
	t.Helper()
	must(t, s.Start(t.Context(), loopback))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		must(t, s.Stop(ctx))
	})
	p, err := DialPool(t.Context(), s.Addr().String(), opts...)
	must(t, err)
	t.Cleanup(func() { must(t, p.Close()) })
	return p
}

func eventually(t *testing.T, f func() bool) {
	t.Helper()
	end := time.Now().Add(2 * time.Second)
	for !f() {
		if time.Now().After(end) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

func assertEcho(t *testing.T, p *Pool, n int) {
	t.Helper()
	var got int
	must(t, p.Call(t.Context(), "svc", "echo", n, &got, rpc.WithTimeout(time.Second)))
	if got != n {
		t.Fatalf("echo %d: got %d", n, got)
	}
}

func TestMuxCancelAndOutOfOrder(t *testing.T) {
	s := NewMuxServer()
	started, stopped := make(chan struct{}), make(chan error, 1)
	must(t, Register(s, "svc", "slow", codec.JSON, func(ctx context.Context, n *int) (*int, error) {
		close(started)
		<-ctx.Done()
		stopped <- ctx.Err()
		return n, nil
	}))
	must(t, Register(s, "svc", "echo", codec.JSON, echo[int]))
	p := startMux(t, s, WithPoolSize(1))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	got := 43
	go func() { done <- p.Call(ctx, "svc", "slow", 1, &got) }()
	waitFor(t, started)
	assertEcho(t, p, 2)
	cancel()
	if err := waitFor(t, done); err != context.Canceled || got != 43 {
		t.Fatal(err, got)
	}
	if err := waitFor(t, stopped); err != context.Canceled {
		t.Fatal(err)
	}
	eventually(t, func() bool { return p.Stats().LateResponses == 1 })
	assertEcho(t, p, 3)
	if stats := p.Stats(); stats.Dials != 1 || stats.InFlight != 0 {
		t.Fatal(stats)
	}
}

func TestMuxConcurrentCodecs(t *testing.T) {
	s := NewMuxServer()
	must(t, Register(s, "svc", "echo", codec.JSON, echo[int]))
	must(t, Register(s, "svc", "pb", codec.Protobuf, echo[wrapperspb.BytesValue]))
	must(t, Register(s, "svc", "raw", codec.Raw, echo[[]byte]))
	must(t, Register(s, "svc", "panic", codec.JSON, func(context.Context, *int) (*int, error) { panic("private") }))
	p := startMux(t, s, WithPoolSize(1))
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			for j := range 8 {
				data := bytes.Repeat([]byte{byte(i), byte(j)}, 1+j*1000)
				var got []byte
				var err error
				switch i % 3 {
				case 0:
					err = p.Call(t.Context(), "svc", "raw", data, &got, rpc.WithCodec(codec.Raw))
				case 1:
					var pb wrapperspb.BytesValue
					err = p.Call(t.Context(), "svc", "pb", wrapperspb.Bytes(data), &pb, rpc.WithCodec(codec.Protobuf))
					got = pb.Value
				case 2:
					var n int
					err = p.Call(t.Context(), "svc", "echo", i*10+j, &n)
					if err != nil || n != i*10+j {
						t.Errorf("JSON %d/%d: %d %v", i, j, n, err)
					}
					continue
				}
				if err != nil || !bytes.Equal(got, data) {
					t.Errorf("worker %d/%d: %v", i, j, err)
				}
			}
		})
	}
	wg.Wait()
	checkCode(t, p.Call(t.Context(), "svc", "panic", 1, new(int)), "internal")
	checkCode(t, p.Call(t.Context(), "svc", "raw", 1, new(int)), "unsupported_codec")
	if err := p.Call(t.Context(), "svc", "echo", 1, new(int), rpc.WithMetadata(map[string]string{"service": "x"})); err != rpc.ErrInvalidMetadata {
		t.Fatal(err)
	}
	assertEcho(t, p, 123)
	if stats := p.Stats(); stats.Dials != 1 || stats.InFlight != 0 {
		t.Fatal(stats)
	}
}

func TestPoolBoundedAndClose(t *testing.T) {
	s := NewMuxServer()
	entered := make(chan struct{}, 2)
	must(t, Register(s, "svc", "slow", codec.JSON, func(ctx context.Context, n *int) (*int, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return n, ctx.Err()
	}))
	p := startMux(t, s, WithPoolSize(2), WithMaxInFlight(1), WithMaxWaiters(1))
	done := make(chan error, 3)
	invoke := func() { done <- p.Call(t.Context(), "svc", "slow", 1, new(int)) }
	for range 2 {
		go invoke()
		waitFor(t, entered)
	}
	if err := p.Call(t.Context(), "svc", "slow", 2, new(int), rpc.WithTimeout(5*time.Millisecond)); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	go invoke()
	eventually(t, func() bool { return p.Stats().Waiting == 1 })
	if err := p.Call(t.Context(), "svc", "slow", 1, new(int)); err != ErrBusy {
		t.Fatal(err)
	}
	if stats := p.Stats(); stats.Dials != 2 || stats.Open != 2 || stats.InFlight != 2 {
		t.Fatal(stats)
	}
	must(t, p.Close())
	for range 3 {
		if err := waitFor(t, done); err != ErrClosed {
			t.Fatal(err)
		}
	}
	if stats := p.Stats(); stats.Open != 0 || stats.InFlight != 0 || stats.Waiting != 0 {
		t.Fatal(stats)
	}
	if err := p.Call(t.Context(), "svc", "slow", 1, new(int)); err != ErrClosed {
		t.Fatal(err)
	}
}

func TestMuxOverload(t *testing.T) {
	for _, scope := range []string{"connection", "server"} {
		t.Run(scope, func(t *testing.T) {
			s := NewMuxServer(WithMaxInFlight(1))
			size := 1
			if scope == "server" {
				s = NewMuxServer(WithMaxHandlers(1))
				size = 2
			}
			entered := make(chan struct{})
			must(t, Register(s, "svc", "slow", codec.JSON, func(ctx context.Context, n *int) (*int, error) {
				close(entered)
				<-ctx.Done()
				return n, nil
			}))
			must(t, Register(s, "svc", "echo", codec.JSON, echo[int]))
			p := startMux(t, s, WithPoolSize(size))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- p.Call(ctx, "svc", "slow", 1, new(int)) }()
			waitFor(t, entered)
			checkCode(t, p.Call(t.Context(), "svc", "echo", 2, new(int)), "resource_exhausted")
			cancel()
			if err := waitFor(t, done); err != context.Canceled {
				t.Fatal(err)
			}
			eventually(t, func() bool { return p.Stats().LateResponses == 1 })
			assertEcho(t, p, 3)
		})
	}
}

func TestMuxNoReplay(t *testing.T) {
	s := NewMuxServer()
	var count atomic.Int32
	entered := make(chan struct{}, 6)
	must(t, Register(s, "svc", "mutate", codec.JSON, func(ctx context.Context, n *int) (*int, error) {
		count.Add(1)
		entered <- struct{}{}
		<-ctx.Done()
		return n, nil
	}))
	must(t, Register(s, "svc", "echo", codec.JSON, echo[int]))
	p := startMux(t, s, WithPoolSize(1))
	done := make(chan error, 6)
	for range 6 {
		go func() { done <- p.Call(t.Context(), "svc", "mutate", 1, new(int)) }()
	}
	for range 6 {
		waitFor(t, entered)
	}
	s.mu.Lock()
	for c := range s.conns {
		c.Close()
	}
	s.mu.Unlock()
	for range 6 {
		if err := waitFor(t, done); err == nil {
			t.Fatal("lost request succeeded")
		}
	}
	assertEcho(t, p, 12)
	if stats := p.Stats(); stats.Dials != 2 || count.Load() != 6 {
		t.Fatal(stats, count.Load())
	}
}

func TestMuxGracefulDrain(t *testing.T) {
	s := NewMuxServer()
	entered, release := make(chan struct{}, 4), make(chan struct{})
	must(t, Register(s, "svc", "slow", codec.JSON, func(ctx context.Context, n *int) (*int, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return n, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}))
	p := startMux(t, s, WithPoolSize(1))
	done := make(chan error, 4)
	for i := range 4 {
		go func() {
			var got int
			err := p.Call(t.Context(), "svc", "slow", i, &got)
			if err == nil && got != i {
				err = errors.New("wrong response")
			}
			done <- err
		}()
	}
	for range 4 {
		waitFor(t, entered)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(t.Context()) }()
	eventually(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		for c := range p.sessions {
			return c.draining
		}
		return false
	})
	if err := p.Call(t.Context(), "svc", "slow", 9, new(int)); err != ErrDraining {
		t.Fatal(err)
	}
	close(release)
	for range 4 {
		must(t, waitFor(t, done))
	}
	must(t, waitFor(t, stopped))
	eventually(t, func() bool { return p.Stats().Open == 0 })
}

func TestPoolHeartbeatAndIdle(t *testing.T) {
	s := NewMuxServer()
	must(t, Register(s, "svc", "echo", codec.JSON, echo[int]))
	p := startMux(t, s, WithHeartbeat(5*time.Millisecond, 100*time.Millisecond), WithIdleTimeout(60*time.Millisecond))
	assertEcho(t, p, 1)
	eventually(t, func() bool { return p.Stats().Open == 0 })
	assertEcho(t, p, 2)
	if stats := p.Stats(); stats.HeartbeatTimeouts != 0 || stats.Dials != 2 {
		t.Fatal(stats)
	}
}

func TestPoolPeerErrors(t *testing.T) {
	for _, mode := range []string{"heartbeat", "id", "codec", "truncated"} {
		t.Run(mode, func(t *testing.T) {
			ln, err := net.Listen("tcp", loopback)
			must(t, err)
			defer ln.Close()
			p, err := DialPool(t.Context(), ln.Addr().String(), WithHeartbeat(30*time.Millisecond, 60*time.Millisecond))
			must(t, err)
			defer p.Close()
			peer, err := ln.Accept()
			must(t, err)
			defer peer.Close()
			must(t, peer.SetDeadline(time.Now().Add(2*time.Second)))
			var limits protocol.Limits
			got := 999
			done := make(chan error, 1)
			go func() { done <- p.Call(t.Context(), "a", "b", 1, &got) }()
			req, err := protocol.ReadFrame(peer, nil, limits)
			must(t, err)
			h := req.Header
			h.Type, h.Timeout = protocol.Response, 0
			switch mode {
			case "heartbeat":
				ping, err := protocol.ReadFrame(peer, nil, limits)
				must(t, err)
				if ping.Header.Type != protocol.Ping {
					t.Fatal(ping)
				}
			case "id", "codec":
				if mode == "id" {
					h.RequestID++
				} else {
					h.Flags = protocol.CodecRaw
				}
				must(t, protocol.WriteFrame(peer, protocol.Frame{Header: h, Body: []byte("1")}, limits))
			case "truncated":
				_, err = peer.Write([]byte{1})
				must(t, err)
				peer.Close()
			}
			err = waitFor(t, done)
			if err == nil || got != 999 {
				t.Fatal(err, got)
			}
			if mode == "heartbeat" && (err != ErrHeartbeat || p.Stats().HeartbeatTimeouts != 1) {
				t.Fatal(err, p.Stats())
			}
			if (mode == "id" || mode == "codec") && err != ErrResponse {
				t.Fatal(err)
			}
		})
	}
}

func TestPoolTimeoutIsLocal(t *testing.T) {
	s := NewMuxServer()
	started, release := make(chan struct{}), make(chan struct{})
	must(t, Register(s, "svc", "slow", codec.JSON, func(ctx context.Context, v *int) (*int, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return v, nil
	}))
	must(t, Register(s, "svc", "echo", codec.JSON, echo[int]))
	p := startMux(t, s, WithPoolSize(1))
	done := make(chan error, 1)
	got := 8
	go func() { done <- p.Call(t.Context(), "svc", "slow", 11, &got, rpc.WithTimeout(40*time.Millisecond)) }()
	waitFor(t, started)
	if err := waitFor(t, done); err != context.DeadlineExceeded || got != 8 {
		t.Fatal(err, got)
	}
	close(release)
	assertEcho(t, p, 3)
	if stats := p.Stats(); stats.Dials != 1 || stats.InFlight != 0 {
		t.Fatal(stats)
	}
}

func TestPoolCancellationBeforeSubmission(t *testing.T) {
	s := NewMuxServer()
	must(t, Register(s, "svc", "echo", codec.JSON, echo[int]))
	p := startMux(t, s, WithPoolSize(1))
	input := pausedJSON{make(chan struct{}), make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Call(ctx, "svc", "echo", input, new(int)) }()
	waitFor(t, input.started)
	cancel()
	assertEcho(t, p, 123)
	close(input.release)
	if err := waitFor(t, done); err != context.Canceled {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.sessions {
		if c.last != 1 {
			t.Fatal("canceled call consumed an ID")
		}
	}
}

func TestMuxForcedStop(t *testing.T) {
	s := NewMuxServer()
	started, ended := make(chan struct{}), make(chan error, 1)
	must(t, Register(s, "svc", "slow", codec.JSON, func(ctx context.Context, v *int) (*int, error) {
		close(started)
		<-ctx.Done()
		ended <- ctx.Err()
		return nil, ctx.Err()
	}))
	p := startMux(t, s)
	done := make(chan error, 1)
	go func() { done <- p.Call(t.Context(), "svc", "slow", 1, new(int)) }()
	waitFor(t, started)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := s.Stop(ctx); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	if err := waitFor(t, ended); err != context.Canceled {
		t.Fatal(err)
	}
	if err := waitFor(t, done); err == nil {
		t.Fatal("request succeeded during forced stop")
	}
	must(t, s.Stop(t.Context()))
}

func TestPoolReconnectAfterRestart(t *testing.T) {
	s := NewMuxServer()
	must(t, Register(s, "svc", "echo", codec.JSON, echo[int]))
	p := startMux(t, s, WithPoolSize(1))
	assertEcho(t, p, 1)
	address := s.Addr().String()
	must(t, s.Stop(t.Context()))
	eventually(t, func() bool { return p.Stats().Open == 0 })
	if err := p.Call(t.Context(), "svc", "echo", 1, new(int)); err == nil {
		t.Fatal("dial succeeded after stop")
	}
	replacement := NewMuxServer()
	must(t, Register(replacement, "svc", "echo", codec.JSON, echo[int]))
	must(t, replacement.Start(t.Context(), address))
	defer replacement.Stop(context.Background())
	assertEcho(t, p, 2)
	if stats := p.Stats(); stats.DialErrors != 1 || stats.Dials != 2 {
		t.Fatal(stats)
	}
}

func TestPoolRequestIDRollover(t *testing.T) {
	s := NewMuxServer()
	must(t, Register(s, "svc", "echo", codec.JSON, echo[int]))
	p := startMux(t, s, WithPoolSize(1))
	p.mu.Lock()
	for c := range p.sessions {
		c.last = ^uint64(0) - 1
	}
	p.mu.Unlock()
	assertEcho(t, p, 1)
	assertEcho(t, p, 2)
	if stats := p.Stats(); stats.Dials != 2 {
		t.Fatal(stats)
	}
}

func TestMuxHeartbeatWhileBusy(t *testing.T) {
	s := NewMuxServer(WithIdleTimeout(100 * time.Millisecond))
	started, release := make(chan struct{}), make(chan struct{})
	must(t, Register(s, "svc", "slow", codec.JSON, func(ctx context.Context, v *int) (*int, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return v, nil
	}))
	p := startMux(t, s, WithPoolSize(1), WithHeartbeat(10*time.Millisecond, 100*time.Millisecond))
	done := make(chan error, 1)
	go func() { done <- p.Call(t.Context(), "svc", "slow", 1, new(int)) }()
	waitFor(t, started)
	start := time.Now()
	eventually(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		for c := range p.sessions {
			return c.lastRead.After(start) && c.pingAt.IsZero()
		}
		return false
	})
	close(release)
	must(t, waitFor(t, done))
}

func TestMuxSaturatedCancelStorm(t *testing.T) {
	s := NewMuxServer()
	const n = 32
	started := make(chan struct{}, n)
	must(t, Register(s, "svc", "slow", codec.JSON, func(ctx context.Context, v *int) (*int, error) {
		started <- struct{}{}
		<-ctx.Done()
		return v, nil
	}))
	must(t, Register(s, "svc", "echo", codec.JSON, echo[int]))
	p := startMux(t, s, WithPoolSize(1), WithMaxInFlight(n))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, n)
	for i := range n {
		go func() { done <- p.Call(ctx, "svc", "slow", i, new(int)) }()
	}
	for range n {
		waitFor(t, started)
	}
	cancel()
	for range n {
		if err := waitFor(t, done); err != context.Canceled {
			t.Fatal(err)
		}
	}
	eventually(t, func() bool { return p.Stats().LateResponses == n })
	assertEcho(t, p, 3)
	if stats := p.Stats(); stats.Dials != 1 || stats.InFlight != 0 {
		t.Fatal(stats)
	}
}

// A blocked writer may retain an encoded frame, never the response target.
// Cancellation must return without waiting for the peer to read the bytes.
func TestPoolBlockedWriter(t *testing.T) {
	a, peer := net.Pipe()
	defer peer.Close()
	p := &Pool{cfg: configure([]Option{WithPoolSize(1)}), sessions: make(map[*session]struct{})}
	s := newSession(p, a)
	p.sessions[s] = struct{}{}
	p.workers.Go(s.readLoop)
	p.workers.Go(s.writeLoop)
	defer p.Close()
	must(t, peer.SetDeadline(time.Now().Add(2*time.Second)))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	target := 7
	go func() { done <- p.Call(ctx, "a", "b", 1, &target) }()
	var first [1]byte
	_, err := peer.Read(first[:])
	must(t, err)
	cancel()
	if err := waitFor(t, done); err != context.Canceled {
		t.Fatal(err)
	}
	if target != 7 {
		t.Fatal("response overwritten")
	}
	if err := p.Call(t.Context(), "a", "b", 2, &target, rpc.WithTimeout(5*time.Millisecond)); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	if stats := p.Stats(); stats.InFlight != 0 || stats.Waiting != 0 {
		t.Fatal(stats)
	}
	must(t, p.Close())
	if len(s.pending) != 0 || len(s.queue) != 0 {
		t.Fatal("retained requests")
	}
}

func TestMuxSerialClientDrain(t *testing.T) {
	s := NewMuxServer()
	started, release := make(chan struct{}), make(chan struct{})
	must(t, Register(s, "svc", "slow", codec.JSON, func(ctx context.Context, v *int) (*int, error) {
		close(started)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return v, nil
		}
	}))
	c := start(t, s)
	done := make(chan error, 1)
	var got int
	go func() { done <- c.Call(t.Context(), "svc", "slow", 12, &got) }()
	waitFor(t, started)
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(t.Context()) }()
	eventually(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.stopping })
	close(release)
	must(t, waitFor(t, done))
	must(t, waitFor(t, stopped))
	if got != 12 {
		t.Fatal(got)
	}
}

// Race cancellation against the transfer of the only occupied slot. A
// cancellation can observe either an enqueued or an already signaled waiter.
func TestPoolCanceledHandoffs(t *testing.T) {
	srv := NewMuxServer()
	must(t, Register(srv, "svc", "echo", codec.JSON, echo[int]))
	const n = 32
	p := startMux(t, srv, WithPoolSize(1), WithMaxInFlight(1), WithMaxWaiters(n))
	for round := range 4 {
		held, err := p.acquire(t.Context())
		must(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, n)
		for i := range n {
			go func() {
				got := -1
				err := p.Call(ctx, "svc", "echo", i, &got)
				if err == nil && got != i {
					err = ErrResponse
				}
				done <- err
			}()
		}
		eventually(t, func() bool { return p.Stats().Waiting == n })
		// The first caller may be signaled before it observes cancel.
		cancel()
		p.release(held)
		for range n {
			if err := waitFor(t, done); err != context.Canceled {
				t.Fatal(err)
			}
		}
		if stats := p.Stats(); stats.InFlight != 0 || stats.Waiting != 0 {
			t.Fatal(stats)
		}
		assertEcho(t, p, round)
	}
}
