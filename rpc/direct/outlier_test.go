package direct

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/Jinchenyuan/wego/rpc/selector"
)

func outlierClient(t *testing.T, opts ...Option) (*ServiceClient, *serviceState) {
	t.Helper()
	c := serviceClient(t, &discovery.Memory{}, opts...)
	s := &serviceState{ready: make(chan struct{})}
	c.update("svc", s, []discovery.Instance{{Service: "svc", ID: "a", Address: "localhost:1234"}})
	return c, s
}

func TestOutlierTransitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s := outlierClient(t, WithOutlierDetection(WithMaxCooldown(1500*time.Millisecond)))
		pick := func(method string) reservation {
			t.Helper()
			r, err := c.pick(t.Context(), method, s)
			must(t, err)
			return r
		}
		blocked := func(method string) {
			t.Helper()
			if _, err := c.pick(t.Context(), method, s); err != discovery.ErrUnavailable {
				t.Fatalf("%s: %v", method, err)
			}
		}
		for _, health := range []nodeHealth{methodTimeout, methodTimeout, nodeReached, methodTimeout, healthUnknown, methodTimeout} {
			c.release(s, pick("get"), health)
		}
		late := pick("get")
		c.release(s, pick("get"), methodTimeout)
		m := late.method
		c.release(s, late, nodeReached)
		for _, want := range []time.Duration{500 * time.Millisecond, time.Second, 1500 * time.Millisecond, 1500 * time.Millisecond} {
			blocked("get")
			c.release(s, pick("other"), nodeReached)
			blocked("get")
			delay := time.Until(m.retryAt)
			if m.cooldown != want || delay < want*4/5 || delay > min(want*6/5, c.cfg.outliers.maximum) {
				t.Fatal(m.cooldown, delay)
			}
			time.Sleep(delay)
			probe := pick("get")
			blocked("get")
			c.release(s, probe, healthUnknown)
			c.release(s, pick("get"), nodeReached)
			probe = pick("get")
			blocked("get")
			c.release(s, probe, methodTimeout)
		}
		time.Sleep(time.Until(m.retryAt))
		for range 2 {
			c.release(s, pick("get"), nodeReached)
		}
		if !m.retryAt.IsZero() || m.cooldown != 0 || len(s.isolated) != 0 {
			t.Fatal(m)
		}
		a, b := pick("get"), pick("other")
		c.release(s, a, nodeFailed)
		c.release(s, b, nodeReached)
		blocked("get")
		blocked("other")
		time.Sleep(time.Until(a.transport.retryAt))
		probe := pick("other")
		blocked("get")
		c.release(s, probe, nodeReached)
		c.release(s, pick("get"), nodeReached)
		if !a.transport.retryAt.IsZero() {
			t.Fatal(a.transport)
		}
	})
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
		c.release(s, r, methodTimeout)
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
		c.release(s, <-probes, methodTimeout)
		c.release(s, <-probes, nodeReached)
		if _, err := c.pick(t.Context(), "m", s); err != discovery.ErrUnavailable {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		a, b := admit(), admit()
		c.release(s, a, nodeReached)
		c.release(s, b, methodTimeout)
		if len(s.isolated) != 0 || a.method.active != 0 || !a.method.retryAt.IsZero() {
			t.Fatal(a.method)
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
		items := []discovery.Instance{s.nodes[0].instance, {ID: "b", Service: "svc", Address: "localhost:5555"}}
		c.update("svc", s, items)
		ctx := selector.WithHashKey(selector.WithTarget(t.Context(), "a"), "room")
		first, err := c.pick(ctx, "m", s)
		must(t, err)
		c.release(s, first, methodTimeout)
		again, err := c.pick(ctx, "m", s)
		if name == "byID" {
			if err != discovery.ErrUnavailable {
				t.Fatal(err)
			}
		} else {
			must(t, err)
			if first.target == again.target {
				t.Fatal("isolated method selected")
			}
			c.release(s, again, nodeReached)
		}
		for i := range items {
			if items[i].ID == first.instance.ID {
				items[i].Address = "localhost:9001"
			}
		}
		c.update("svc", s, items)
		if !first.retired || len(s.eligible("m", c.cfg.outliers).nodes) != 2 {
			t.Fatal("isolation carried to new address")
		}
	}
}

func TestOutlierBoundedMethods(t *testing.T) {
	c, s := outlierClient(t, WithOutlierDetection(WithFailureThreshold(1)))
	call := func(method string, health nodeHealth) reservation {
		r, err := c.pick(t.Context(), method, s)
		must(t, err)
		c.release(s, r, health)
		return r
	}
	held, err := c.pick(t.Context(), "held", s)
	must(t, err)
	for i := range maxMethodCircuits - 1 {
		call(fmt.Sprint(i), methodTimeout)
	}
	if call("overflow", nodeReached).method != nil || len(held.methods) != maxMethodCircuits {
		t.Fatal("evicted protected state")
	}
	c.release(s, held, nodeReached)
	if call("new", nodeReached).method == nil || held.methods["held"] != nil || len(held.methods) != maxMethodCircuits {
		t.Fatal("failed to reclaim idle state")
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
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.services["svc"].nodes[0]
	if n.transport.epoch != 1 || n.transport.cooldown != 5*time.Second || n.active != 0 || len(c.services["svc"].isolated) != 0 {
		t.Fatal(n.transport)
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

func TestOutlierMethodSnapshots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s := outlierClient(t, WithOutlierDetection(WithFailureThreshold(1)))
		items := []discovery.Instance{s.nodes[0].instance, {Service: "svc", ID: "b", Address: "localhost:5678"}}
		c.update("svc", s, items)
		for range 2 {
			r, err := c.pick(t.Context(), "slow", s)
			must(t, err)
			c.release(s, r, methodTimeout)
		}
		if s.isolated["slow"] != 2 {
			t.Fatal(s.isolated)
		}
		base := s.available.nodes
		for _, method := range []string{"fast", "ping", "fast"} {
			if _, err := c.pick(t.Context(), "slow", s); err != discovery.ErrUnavailable {
				t.Fatal(err)
			}
			r, err := c.pick(t.Context(), method, s)
			must(t, err)
			c.release(s, r, nodeReached)
			if len(s.available.nodes) != 2 || &s.available.nodes[0] != &base[0] {
				t.Fatal("healthy snapshot rebuilt")
			}
		}
		// Late completion on a replaced address must not mask the other
		// instance's open circuit or carry over to the new generation.
		time.Sleep(time.Second)
		probe, err := c.pick(t.Context(), "slow", s)
		must(t, err)
		for i := range items {
			if items[i].ID == probe.instance.ID {
				items[i].Address = "localhost:9001"
			}
		}
		c.update("svc", s, items)
		c.release(s, probe, methodTimeout)
		if s.isolated["slow"] != 1 || !probe.retired {
			t.Fatal(s.isolated)
		}
	})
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
		c.release(s, r, methodTimeout)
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
		c.release(s, probe, nodeReached)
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
	c.release(s, r, nodeReached)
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
	c.release(s, r, nodeReached)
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
	if session.written.Load() != 0 || len(s.isolated) != 0 {
		t.Fatal("unsent timeout counted")
	}
	must(t, p.Close())
}
