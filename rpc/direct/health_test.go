package direct

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/routing"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

func TestRoutingSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		var events []RoutingEvent
		var c *ServiceClient
		var s *serviceState
		c, s = outlierClient(t, WithSelector(selector.Adaptive()), WithOutlierDetection(WithFailureThreshold(1)), WithRoutingObserver(func(ctx context.Context, e RoutingEvent) {
			// Inspecting state inside a callback must never deadlock.
			if _, err := c.HealthSnapshot(ctx, "svc", "m"); err != nil {
				t.Error(err)
			}
			events = append(events, e)
		}))
		c.services["svc"] = s
		status := func(method string) InstanceHealth {
			t.Helper()
			ns, err := c.HealthSnapshot(ctx, "svc", method)
			must(t, err)
			if len(ns) != 1 {
				t.Fatal(ns)
			}
			return ns[0]
		}
		take := func() reservation {
			t.Helper()
			r, err := c.pick(ctx, "m", s)
			must(t, err)
			return r
		}
		finish := func(r reservation, h routing.Outcome) {
			r.RTT = time.Millisecond
			for _, e := range c.release(s, r, h) {
				c.cfg.routing.emit(ctx, e)
			}
		}
		if h := status("m"); h.MethodTracked || h.Transport.State != Closed {
			t.Fatal(h)
		}
		late, r := take(), take()
		if h := status("m"); !h.MethodTracked || h.InFlight != 2 || !h.LastSample.IsZero() {
			t.Fatal(h)
		}
		finish(r, routing.Timeout)
		finish(late, routing.Reached)
		h := status("m")
		if h.Method.State != Open || h.PeakEWMA != time.Millisecond || h.LastSample != time.Now() || h.Method.Cooldown != 500*time.Millisecond || h.InFlight != 0 {
			t.Fatal(h)
		}
		if status("").MethodTracked || status("other").MethodTracked {
			t.Fatal("read created state")
		}
		if _, err := c.pick(ctx, "m", s); err != discovery.ErrUnavailable {
			t.Fatal(err)
		}
		time.Sleep(time.Until(h.Method.RetryAt))
		h = status("m")
		if h.Method.State != HalfOpen || h.Method.Probes != 0 || h.PeakEWMA >= time.Millisecond || h.PeakEWMA == 0 {
			t.Fatal(h)
		}
		probe := take()
		if status("m").Method.Probes != 1 {
			t.Fatal(status("m"))
		}
		finish(probe, routing.Neutral)
		finish(take(), routing.Timeout)
		if status("m").Method.State != Open {
			t.Fatal("probe did not reopen")
		}
		time.Sleep(time.Until(status("m").Method.RetryAt))
		finish(take(), routing.Reached)
		if status("m").Method.Successes != 1 {
			t.Fatal(status("m"))
		}
		finish(take(), routing.Reached)
		if h := status("m"); h.Method != (CircuitHealth{}) || h.PeakEWMA != time.Millisecond {
			t.Fatal(h)
		}
		var got []string
		for _, e := range events {
			if e.Kind == RouteSelected {
				if e.Selector != "adaptive" || e.InstanceID != "a" || e.Probe != (e.PeakEWMA > 0) {
					t.Fatal(e)
				}
				continue
			}
			got = append(got, string(e.Kind)+e.Result+e.Reason)
		}
		want := []string{"isolatedtimeout", "no_eligible", "probeneutral", "probefailure", "isolatedtimeout", "probesuccess", "probesuccess", "recovered"}
		if !slices.Equal(got, want) {
			t.Fatal(got)
		}
		// Replacement keeps only the new generation in the snapshot.
		old := take()
		a := old.Instance()
		a.Address = "localhost:2345"
		c.update("svc", s, []discovery.Instance{{Service: "svc", ID: "z", Address: "localhost:3456"}, a})
		count := len(events)
		finish(old, routing.Timeout)
		if len(events) != count {
			t.Fatal("retired provider emitted a new isolation")
		}
		ns, err := c.HealthSnapshot(ctx, "svc", "m")
		must(t, err)
		if len(ns) != 2 || ns[0].Instance != a || ns[0].MethodTracked || ns[1].Instance.ID != "z" {
			t.Fatal(ns)
		}
		ns[0].Instance.ID = "changed"
		if s.routes.Instances()[0] != a {
			t.Fatal("shared state")
		}
	})
}

func TestRoutingConcurrentRead(t *testing.T) {
	observer := WithRoutingObserver(func(_ context.Context, e RoutingEvent) {
		if e.Kind != RouteSelected || e.InstanceID != "a" || e.Method != "m" {
			t.Error(e)
		}
	})
	c, s := outlierClient(t, WithSelector(selector.Adaptive()), WithOutlierDetection(), observer)
	c.services["svc"] = s
	n := s.routes.Instances()[0]
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 256 {
				if _, err := c.HealthSnapshot(t.Context(), "svc", "m"); err != nil && !errors.Is(err, ErrClosed) {
					t.Error(err)
				}
				r, err := c.pick(t.Context(), "m", s)
				if err == nil {
					r.RTT = time.Millisecond
					c.release(s, r, routing.Reached)
				} else if !errors.Is(err, ErrClosed) {
					t.Error(err)
				}
			}
		})
	}
	for i := range 100 {
		n.Weight = uint16(i)
		c.update("svc", s, []discovery.Instance{n})
	}
	must(t, c.Close())
	wg.Wait()
	if _, err := c.HealthSnapshot(t.Context(), "svc", "m"); err != ErrClosed {
		t.Fatal(err)
	}
}

func TestRoutingSelectorNames(t *testing.T) {
	ctx := selector.WithHashKey(selector.WithTarget(t.Context(), "a"), "key")
	for name, policy := range map[string]selector.Selector{
		"round_robin": selector.RoundRobin(), "random": selector.Random(),
		"weighted_round_robin": selector.WeightedRoundRobin(), "least_in_flight": selector.LeastInFlight(),
		"p2c": selector.P2C(), "adaptive": selector.Adaptive(),
		"by_id": selector.ByID(), "consistent_hash": selector.ConsistentHash(),
		"custom": selector.Func(func(_ context.Context, nodes []discovery.Instance) (discovery.Instance, error) {
			return nodes[0], nil
		}),
	} {
		var selected RoutingEvent
		c, s := outlierClient(t, WithSelector(policy), WithRoutingObserver(func(_ context.Context, e RoutingEvent) {
			selected = e
		}))
		r, err := c.pick(ctx, "m", s)
		must(t, err)
		c.release(s, r, routing.Reached)
		if selected.Kind != RouteSelected || selected.Selector != name || selected.InstanceID != "a" {
			t.Fatalf("%s: %+v", name, selected)
		}
	}
}

func TestRoutingSnapshotDiscovery(t *testing.T) {
	ctx := t.Context()
	c := serviceClient(t, &discovery.Memory{})
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.HealthSnapshot(cancelled, "svc", ""); err != context.Canceled {
		t.Fatal(err)
	}
	if _, err := c.HealthSnapshot(ctx, "", "m"); err != discovery.ErrInvalidInstance {
		t.Fatal(err)
	}
	ns, err := c.HealthSnapshot(ctx, "svc", "get")
	must(t, err)
	if len(ns) != 0 {
		t.Fatal(ns)
	}
	lost := errors.New("resolver failed")
	offline := serviceClient(t, watchFunc(func(context.Context, string, func([]discovery.Instance)) error {
		return lost
	}))
	if _, err := offline.HealthSnapshot(ctx, "svc", "m"); !errors.Is(err, lost) || !errors.Is(err, discovery.ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestRoutingObserverPanic(t *testing.T) {
	var reg discovery.Memory
	s := NewMuxServer(WithRegistry(&reg))
	must(t, Register(s, "svc", "m", codec.JSON, echo[int]))
	must(t, s.Start(t.Context(), loopback))
	defer s.Stop(context.Background())
	c := serviceClient(t, &reg, WithRoutingObserver(func(context.Context, RoutingEvent) { panic("observer") }))
	var got int
	must(t, c.Call(t.Context(), "svc", "m", 42, &got))
	ns, err := c.HealthSnapshot(t.Context(), "svc", "m")
	must(t, err)
	if got != 42 || len(ns) != 1 || ns[0].InFlight != 0 || ns[0].MethodTracked {
		t.Fatal(got, ns)
	}
}
