package direct

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"github.com/Jinchenyuan/wego/rpc/internal/routing"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

func outlierClient(t *testing.T, opts ...Option) (*ServiceClient, *serviceState) {
	t.Helper()
	c := serviceClient(t, &discovery.Memory{}, opts...)
	s := c.newService()
	c.update("svc", s, []discovery.Instance{{Service: "svc", ID: "a", Address: "localhost:1234"}})
	return c, s
}

func TestOutlierConcurrentProbes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s := outlierClient(t, WithOutlierDetection(WithHalfOpenRequests(2), WithFailureThreshold(1), WithSuccessThreshold(1)))
		admit := func() reservation {
			r, err := c.pick(t.Context(), "m", s)
			must(t, err)
			return r
		}
		r := admit()
		c.release(s, r, routing.Timeout)
		time.Sleep(time.Second)
		probes := make(chan reservation, 32)
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				p, err := c.pick(t.Context(), "m", s)
				if err == nil {
					probes <- p
				} else if err != discovery.ErrUnavailable {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if len(probes) != 2 {
			t.Fatal(len(probes))
		}
		c.release(s, <-probes, routing.Timeout)
		c.release(s, <-probes, routing.Reached)
		if _, err := c.pick(t.Context(), "m", s); err != discovery.ErrUnavailable {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		a, b := admit(), admit()
		c.release(s, a, routing.Reached)
		c.release(s, b, routing.Timeout)
		if h := s.routes.Health(0, "m", time.Now()); h.InFlight != 0 || !h.Method.RetryAt.IsZero() {
			t.Fatal(h)
		}
	})
}

func TestOutlierSelection(t *testing.T) {
	firstNode := selector.Func(func(_ context.Context, ns []discovery.Instance) (discovery.Instance, error) { return ns[0], nil })
	for name, policy := range map[string]selector.Selector{
		"byID": selector.ByID(), "hash": selector.ConsistentHash(),
		"roundRobin": selector.RoundRobin(), "random": selector.Random(),
		"p2c": selector.P2C(), "adaptive": selector.Adaptive(),
		"weighted": selector.WeightedRoundRobin(), "least": selector.LeastInFlight(), "custom": firstNode,
	} {
		c, s := outlierClient(t, WithSelector(policy), WithOutlierDetection(WithFailureThreshold(1)))
		items := []discovery.Instance{s.routes.Instances()[0], {ID: "b", Service: "svc", Address: "localhost:5555"}}
		c.update("svc", s, items)
		ctx := selector.WithHashKey(selector.WithTarget(t.Context(), "a"), "room")
		first, err := c.pick(ctx, "m", s)
		must(t, err)
		c.release(s, first, routing.Timeout)
		again, err := c.pick(ctx, "m", s)
		if name == "byID" {
			if err != discovery.ErrUnavailable {
				t.Fatal(err)
			}
		} else {
			must(t, err)
			if first.Target == again.Target {
				t.Fatal("isolated method selected")
			}
			c.release(s, again, routing.Reached)
		}
		for i := range items {
			if items[i].ID == first.Instance().ID {
				items[i].Address = "localhost:9001"
			}
		}
		c.update("svc", s, items)
		if !first.Drained() || s.routes.Len() != 2 {
			t.Fatal("old generation still active")
		}
		for i := range s.routes.Len() {
			if h := s.routes.Health(i, "m", time.Now()); h.Method.State != routing.Closed {
				t.Fatalf("isolation carried to new address: %+v", h)
			}
		}
	}
}

// A single socket failure wakes 64 calls, but advances only one epoch.
func TestOutlierDisconnect(t *testing.T) {
	l, err := net.Listen("tcp", loopback)
	must(t, err)
	defer l.Close()
	var reg discovery.Memory
	_, err = reg.Register(t.Context(), discovery.Instance{Service: "svc", ID: "a", Address: l.Addr().String()})
	must(t, err)
	var disconnects atomic.Int32
	observer := WithRoutingObserver(func(_ context.Context, e RoutingEvent) {
		if e.Kind == RouteIsolated {
			if e.Scope != "transport" || e.Reason != "disconnect" || e.Method != "" {
				t.Error(e)
			}
			disconnects.Add(1)
		}
	})
	c := serviceClient(t, &reg, WithOutlierDetection(WithInitialCooldown(5*time.Second)), WithPoolSize(1), observer)
	done := make(chan error, 64)
	for i := range 64 {
		go func() { done <- c.Call(t.Context(), "svc", "m", i, new(int)) }()
	}
	peer, err := l.Accept()
	must(t, err)
	defer peer.Close()
	must(t, peer.SetDeadline(time.Now().Add(3*time.Second)))
	for range 64 {
		_, err = protocol.ReadFrame(peer, nil, protocol.Limits{})
		must(t, err)
	}
	must(t, peer.Close())
	for range 64 {
		if err := waitFor(t, done); !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	}
	if err := c.Call(t.Context(), "svc", "other", 1, new(int)); err != discovery.ErrUnavailable {
		t.Fatal(err)
	}
	eventually(t, func() bool { return disconnects.Load() == 1 })
	nodes, err := c.HealthSnapshot(t.Context(), "svc", "m")
	must(t, err)
	if h := nodes[0]; h.Transport.State != Open || h.Transport.Cooldown != 5*time.Second || h.InFlight != 0 || h.Method.State != Closed {
		t.Fatal(h)
	}
}

func TestOutlierLocalTimeoutAndCancel(t *testing.T) {
	var reg discovery.Memory
	s := NewMuxServer(WithRegistry(&reg))
	entered := make(chan struct{})
	must(t, Register(s, "svc", "echo", codec.JSON, func(ctx context.Context, i *int) (*int, error) {
		if *i == 0 {
			close(entered)
			<-ctx.Done()
		}
		return i, nil
	}))
	must(t, s.Start(t.Context(), loopback))
	defer s.Stop(context.Background())
	c := serviceClient(t, &reg, WithPoolSize(1), WithMaxInFlight(1), WithOutlierDetection(WithFailureThreshold(1)))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, "svc", "echo", 0, new(int)) }()
	waitFor(t, entered)
	if err := c.Call(t.Context(), "svc", "echo", 1, new(int), rpc.WithTimeout(10*time.Millisecond)); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	cancel()
	if err := waitFor(t, done); err != context.Canceled {
		t.Fatal(err)
	}
	if err := c.Call(t.Context(), "svc", "echo", brokenJSON{}, new(int)); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	must(t, c.Call(t.Context(), "svc", "echo", 2, new(int)))
}

func TestOutlierWireResults(t *testing.T) {
	var reg discovery.Memory
	var status atomic.Value
	status.Store("")
	reject := func(ctx context.Context, _ rpc.CallInfo) (context.Context, rpc.Finish, error) {
		if code := status.Load().(string); code != "" {
			return ctx, nil, &Error{Code: code}
		}
		return ctx, nil, nil
	}
	s := NewMuxServer(WithRegistry(&reg), WithServerInterceptor(reject))
	must(t, Register(s, "svc", "echo", codec.Raw, func(ctx context.Context, req *[]byte) (*[]byte, error) {
		return nil, rpc.NewError("deadline_exceeded", "business")
	}))
	must(t, s.Start(t.Context(), loopback))
	defer s.Stop(context.Background())
	c := serviceClient(t, &reg, WithOutlierDetection(WithFailureThreshold(2)))
	call := func(code string) error {
		status.Store(code)
		return c.Call(t.Context(), "svc", "echo", []byte("test"), new([]byte), rpc.WithCodec(codec.Raw))
	}
	checkCode(t, call("deadline_exceeded"), "deadline_exceeded")
	var app *rpc.Error
	if err := call(""); !errors.As(err, &app) {
		t.Fatal(err)
	}
	checkCode(t, call("deadline_exceeded"), "deadline_exceeded")
	checkCode(t, call("resource_exhausted"), "resource_exhausted")
	checkCode(t, call("deadline_exceeded"), "deadline_exceeded")
	if err := call(""); err != discovery.ErrUnavailable {
		t.Fatal(err)
	}
}

func TestOutlierRecheckAfterCustomSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		pause, resume := make(chan struct{}), make(chan struct{})
		choose := selector.Func(func(_ context.Context, ns []discovery.Instance) (discovery.Instance, error) {
			if calls.Add(1) == 2 {
				close(pause)
				<-resume
			}
			return ns[0], nil
		})
		c, s := outlierClient(t, WithSelector(choose), WithOutlierDetection(WithFailureThreshold(1)))
		r, err := c.pick(t.Context(), "m", s)
		must(t, err)
		c.release(s, r, routing.Timeout)
		time.Sleep(time.Second)
		done := make(chan error, 1)
		go func() { _, err := c.pick(t.Context(), "m", s); done <- err }()
		<-pause
		probe, err := c.pick(t.Context(), "m", s)
		must(t, err)
		close(resume)
		if err := <-done; err != discovery.ErrUnavailable {
			t.Fatal(err)
		}
		c.release(s, probe, routing.Reached)
	})
}

func TestOutlierIdleHeartbeat(t *testing.T) {
	var pool *Pool
	var failure RoutingEvent
	c, s := outlierClient(t, WithOutlierDetection(), WithRoutingObserver(func(_ context.Context, e RoutingEvent) {
		if e.Kind == RouteIsolated {
			_ = pool.Stats()
			failure = e
		}
	}))
	r, err := c.pick(t.Context(), "m", s)
	must(t, err)
	c.release(s, r, routing.Reached)
	a, b := net.Pipe()
	defer b.Close()
	session := newSession(r.pool, a)
	r.pool.sessions[session] = struct{}{}
	session.pingAt = time.Now().Add(-time.Minute)
	err = session.maintain(time.Now())
	if err != ErrHeartbeat {
		t.Fatal(err)
	}
	pool = r.pool
	session.fail(err)
	if failure.Reason != "heartbeat" || failure.Scope != "transport" {
		t.Fatal(failure)
	}
	if _, err = c.pick(t.Context(), "other", s); err != discovery.ErrUnavailable {
		t.Fatal(err)
	}
}

func TestOutlierQueuedBeforeFlush(t *testing.T) {
	c, s := outlierClient(t, WithOutlierDetection(WithFailureThreshold(1)), WithPoolSize(1))
	r, err := c.pick(t.Context(), "m", s)
	must(t, err)
	c.release(s, r, routing.Reached)
	a, b := net.Pipe()
	defer b.Close()
	p := r.pool
	session := newSession(p, a)
	p.sessions[session] = struct{}{}
	p.workers.Go(session.readLoop)
	p.workers.Go(session.writeLoop)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	invoke := func(ctx context.Context) error {
		r, err := c.pick(ctx, "m", s)
		if err != nil {
			return err
		}
		health, err := p.call(ctx, "svc", "m", 1, new(int), rpc.CallOptions{Codec: codec.JSON}, time.Now().Add(time.Second), nil)
		c.release(s, r, health)
		return err
	}
	go func() { done <- invoke(ctx) }()
	must(t, b.SetDeadline(time.Now().Add(2*time.Second)))
	var one [1]byte
	_, err = b.Read(one[:])
	must(t, err)
	// The first batch has an ID but is stuck in Write. The next request
	// expires in the writer queue without ever receiving an ID.
	short, stop := context.WithTimeout(t.Context(), 5*time.Millisecond)
	defer stop()
	if err := invoke(short); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	cancel()
	if err := waitFor(t, done); err != context.Canceled {
		t.Fatal(err)
	}
	if session.written.Load() != 0 || !s.routes.Health(0, "m", time.Now()).Method.RetryAt.IsZero() {
		t.Fatal("unsent timeout counted")
	}
	must(t, p.Close())
}
