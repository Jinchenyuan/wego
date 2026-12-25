package direct

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

func TestPeakEWMA(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p peakEWMA
		p.observe(time.Now(), time.Millisecond, time.Second)
		p.observe(time.Now(), 100*time.Millisecond, time.Second)
		if p.value != 1e8 {
			t.Fatal(p)
		}
		time.Sleep(time.Second)
		if got := p.score(time.Now(), time.Second, 2); math.Abs(got-3e8/math.E) > 1 {
			t.Fatal(got)
		}
		p.observe(time.Now(), time.Millisecond, time.Second)
		if math.Abs(p.value-(1e6+99e6/math.E)) > 1 {
			t.Fatal(p)
		}
		time.Sleep(100 * time.Second)
		if p.score(time.Now(), time.Second, 0) != 1 {
			t.Fatal("idle estimate did not decay")
		}
		p.observe(time.Now(), 2*time.Millisecond, time.Second)
		if math.Abs(p.value-2e6) > 1 {
			t.Fatal(p)
		}
	})
}

func twoTargets(t *testing.T, policy selector.Selector, opts ...Option) (*ServiceClient, *serviceState) {
	t.Helper()
	c, s := outlierClient(t, append(opts, WithSelector(policy))...)
	c.update("svc", s, []discovery.Instance{s.nodes[0].instance, {Service: "svc", ID: "b", Address: "localhost:5678", Weight: 100}})
	return c, s
}

func TestP2CReservation(t *testing.T) {
	c, s := twoTargets(t, selector.P2C())
	a, err := c.pick(t.Context(), "get", s)
	must(t, err)
	for range 100 {
		b, err := c.pick(t.Context(), "other", s)
		must(t, err)
		if b.target == a.target || b.method != nil || b.methods != nil {
			t.Fatal("P2C must use only instance load")
		}
		c.release(s, b, nodeReached)
	}
	c.release(s, a, nodeReached)
}

func TestAdaptiveSampling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		policy := selector.Adaptive(selector.WithDecay(-time.Second))
		c, s := twoTargets(t, policy)
		if c.cfg.decay != 10*time.Second || c.cfg.outliers != nil {
			t.Fatal("bad defaults")
		}
		take := func() reservation {
			t.Helper()
			r, err := c.pick(t.Context(), "m", s)
			must(t, err)
			return r
		}
		slow, fast := take(), take()
		if fast.target == slow.target {
			t.Fatal("missing first sample")
		}
		fast.rtt = time.Millisecond
		c.release(s, fast, nodeReached)
		pending := take()
		if pending.target != fast.target {
			t.Fatal("piled onto cold target")
		}
		c.release(s, pending, healthUnknown)
		slow.rtt = 10 * time.Millisecond
		c.release(s, slow, nodeReached)
		// Explore occasionally, and switch preference when the fast
		// endpoint has enough outstanding work on a different method.
		checkPreference := func(want *target) {
			t.Helper()
			var other int
			for range 4096 {
				r := take()
				if r.target != want {
					other++
				}
				c.release(s, r, healthUnknown)
			}
			if other == 0 || other > 150 {
				t.Fatalf("unexpected exploration: %d", other)
			}
		}
		checkPreference(fast.target)
		var held []reservation
		for range 12 {
			held = append(held, c.reserve(s, fast.target, "other"))
		}
		checkPreference(slow.target)
		for _, r := range held {
			r.rtt = time.Second
			c.release(s, r, nodeReached)
		}
		checkPreference(fast.target)
		if fast.method.active != 0 || fast.active != 0 || fast.method.latency.value != 1e6 {
			t.Fatal("method interference")
		}
		second, ns := twoTargets(t, policy)
		r, err := second.pick(t.Context(), "m", ns)
		must(t, err)
		if r.method.latency.value != 0 {
			t.Fatal("selector leaked state")
		}
		second.release(ns, r, healthUnknown)
		// Changes of weight retain history. Replacements do not.
		items := []discovery.Instance{slow.instance, fast.instance}
		items[0].Weight++
		c.update("svc", s, items)
		if slow.retired || slow.method.latency.value != 1e7 {
			t.Fatal("lost latency")
		}
		items[0].Address = "localhost:7890"
		c.update("svc", s, items)
		fresh := take()
		if !slow.retired || fresh.instance.ID != slow.instance.ID || fresh.method.latency.value != 0 {
			t.Fatal("stale replacement latency")
		}
		c.release(s, fresh, healthUnknown)
	})
}

func TestAdaptiveProbeRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, s := twoTargets(t, selector.Adaptive(), WithOutlierDetection(WithFailureThreshold(1)))
		take := func() reservation {
			t.Helper()
			r, err := c.pick(t.Context(), "m", s)
			must(t, err)
			return r
		}
		a, b := take(), take()
		old := c.reserve(s, a.target, "m")
		b.rtt = time.Millisecond
		c.release(s, b, nodeReached)
		a.rtt = 100 * time.Millisecond
		c.release(s, a, methodTimeout)
		if a.method.latency.value != 1e8 {
			t.Fatal("timeout not recorded")
		}
		other := take()
		if other.target == a.target {
			t.Fatal("isolated target selected")
		}
		c.release(s, other, nodeReached)
		time.Sleep(time.Second)
		for range 2 {
			probe := take()
			if probe.target != a.target {
				t.Fatal("stale score starved probe")
			}
			held := take()
			if held.target == a.target {
				t.Fatal("exceeded half-open limit")
			}
			c.release(s, held, nodeReached)
			probe.rtt = 2 * time.Millisecond
			c.release(s, probe, nodeReached)
		}
		old.rtt = time.Second
		c.release(s, old, nodeReached)
		if a.method.latency.value != 2e6 || !a.method.retryAt.IsZero() {
			t.Fatal(a.method)
		}
	})
}

func TestAdaptiveNeutralSamples(t *testing.T) {
	c, s := twoTargets(t, selector.Adaptive())
	a, b := s.nodes[0], s.nodes[1]
	observe := func(health nodeHealth, rtt time.Duration) {
		r := c.reserve(s, a, "get")
		r.rtt = rtt
		c.release(s, r, health)
	}
	observe(healthUnknown, time.Second)
	if a.methods["get"].latency.value != 0 {
		t.Fatal("unknown result used as a sample")
	}
	// A peer that always rejects calls should not retain first-sample priority.
	r := c.reserve(s, b, "get")
	r.rtt = time.Millisecond
	c.release(s, r, nodeReached)
	held := c.reserve(s, a, "other")
	if got := c.pickPair(s.nodes, "get"); got != b {
		t.Fatal("rejected peer got cold priority")
	}
	c.release(s, held, healthUnknown)
	observe(methodTimeout, 20*time.Millisecond)
	observe(methodTimeout, time.Millisecond)
	if a.methods["get"].latency.value < 1.9e7 {
		t.Fatal("short timeout erased a recent peak")
	}
	a.methods["get"].latency.updated = time.Now().Add(-time.Hour)
	observe(methodTimeout, 5*time.Millisecond)
	if a.methods["get"].latency.value != 5e6 {
		t.Fatal("stale peak masked recent timeout")
	}
}

func TestAdaptiveWireSamples(t *testing.T) {
	for _, detect := range []bool{false, true} {
		t.Run(fmt.Sprint(detect), func(t *testing.T) {
			var reg discovery.Memory
			s := NewMuxServer(WithRegistry(&reg))
			entered := make(chan struct{})
			must(t, Register(s, "svc", "wait", codec.JSON, func(ctx context.Context, n *int) (*int, error) {
				if *n == 0 {
					close(entered)
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}))
			must(t, Register(s, "svc", "echo", codec.JSON, echo[int]))
			must(t, Register(s, "svc", "app", codec.Raw, func(ctx context.Context, _ *[]byte) (*[]byte, error) {
				return nil, rpc.NewError("business", "rejected")
			}))
			must(t, s.Start(t.Context(), loopback))
			defer s.Stop(context.Background())
			opts := []Option{WithSelector(selector.Adaptive(selector.WithDecay(time.Second))), WithPoolSize(1), WithMaxInFlight(1)}
			if detect {
				opts = append(opts, WithOutlierDetection())
			}
			c := serviceClient(t, &reg, opts...)
			if c.cfg.decay != time.Second {
				t.Fatal(c.cfg.decay)
			}
			value := func(name string) float64 {
				c.mu.Lock()
				defer c.mu.Unlock()
				return c.services["svc"].nodes[0].methods[name].latency.value
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- c.Call(ctx, "svc", "wait", 0, new(int)) }()
			waitFor(t, entered)
			if err := c.Call(t.Context(), "svc", "echo", 1, new(int), rpc.WithTimeout(10*time.Millisecond)); err != context.DeadlineExceeded {
				t.Fatal(err)
			}
			cancel()
			if err := waitFor(t, done); err != context.Canceled {
				t.Fatal(err)
			}
			if err := c.Call(t.Context(), "svc", "echo", brokenJSON{}, new(int)); err == nil {
				t.Fatal("missing encoder failure")
			}
			if err := c.Call(t.Context(), "svc", "echo", 1, new(string)); err == nil {
				t.Fatal("missing decoder failure")
			}
			if value("wait") != 0 || value("echo") != 0 {
				t.Fatal("local error or cancellation polluted RTT")
			}
			must(t, c.Call(t.Context(), "svc", "echo", 1, new(int)))
			var app *rpc.Error
			if err := c.Call(t.Context(), "svc", "app", []byte("a"), new([]byte), rpc.WithCodec(codec.Raw)); !errors.As(err, &app) {
				t.Fatal(err)
			}
			if err := c.Call(t.Context(), "svc", "wait", 1, new(int), rpc.WithTimeout(40*time.Millisecond)); Status(err) != "deadline_exceeded" {
				t.Fatal(err)
			}
			if value("app") <= 0 || value("echo") <= 0 || value("wait") <= 0 {
				t.Fatal("missing feedback")
			}
		})
	}
}

func BenchmarkTwoChoices(b *testing.B) {
	for _, tc := range []struct {
		name   string
		policy selector.Selector
	}{
		{"P2C", selector.P2C()}, {"Adaptive", selector.Adaptive()},
	} {
		for _, count := range []int{2, 8, 32, 128} {
			b.Run(fmt.Sprintf("%s/%d", tc.name, count), func(b *testing.B) {
				c, err := NewServiceClient(&discovery.Memory{}, WithSelector(tc.policy))
				must(b, err)
				defer c.Close()
				var s serviceState
				for i := range count {
					n := &target{instance: discovery.Instance{ID: fmt.Sprint(i), Service: "svc", Address: "localhost:1234"}}
					s.nodes = append(s.nodes, n)
					r := c.reserve(&s, n, "m")
					r.rtt = time.Millisecond
					c.release(&s, r, nodeReached)
				}
				ctx := b.Context()
				b.ReportAllocs()
				for b.Loop() {
					r, err := c.pick(ctx, "m", &s)
					if err != nil {
						b.Fatal(err)
					}
					r.rtt = time.Millisecond
					c.release(&s, r, nodeReached)
				}
			})
		}
	}
}

func TestAdaptiveCapacityFallback(t *testing.T) {
	c, s := twoTargets(t, selector.Adaptive())
	a, b := s.nodes[0], s.nodes[1]
	for i := range maxMethodCircuits {
		a.track(fmt.Sprint(i)).active++
	}
	r := c.reserve(s, b, "overflow")
	r.rtt = time.Millisecond
	c.release(s, r, nodeReached)
	a.active = maxMethodCircuits
	if c.pickPair(s.nodes, "overflow") != b {
		t.Fatal("untracked name favored over idle peer")
	}
	r = c.reserve(s, a, "overflow")
	r.rtt = time.Second
	c.release(s, r, nodeReached)
	if r.method != nil || len(a.methods) != maxMethodCircuits || b.methods["overflow"].latency.value != 1e6 {
		t.Fatal("untracked result leaked into another method")
	}
}
