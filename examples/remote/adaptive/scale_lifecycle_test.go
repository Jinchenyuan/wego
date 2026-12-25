package adaptive

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

// Run separately from throughput measurements. Include the first timeouts
// and the full cooldown here, then exercise withdrawal and ID reuse.
func TestScaleLifecycle(t *testing.T) {
	if os.Getenv("WEGO_SCALE_LIFECYCLE") != "1" {
		t.Skip("set WEGO_SCALE_LIFECYCLE=1")
	}
	for _, count := range []int{4, 8, 32} {
		t.Run(strconv.Itoa(count), func(t *testing.T) { scaleLifecycle(t, count) })
	}
}

func scaleLifecycle(t *testing.T, count int) {
	ctx := t.Context()
	reg := new(discovery.Memory)
	var fail atomic.Bool
	var hits, recovered atomic.Int64
	var events scaleEvents
	handler := func(ctx context.Context, v *int) (*int, error) {
		hits.Add(1)
		if fail.Load() {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return v, nil
	}
	// Keep one listener alive while changing its independent registration.
	listen := func() string {
		s := direct.NewMuxServer()
		check(t, direct.Register(s, "orders", "get", codec.JSON, handler))
		check(t, s.Start(ctx, "127.0.0.1:0"))
		t.Cleanup(func() { check(t, s.Stop(context.Background())) })
		return s.Addr().String()
	}
	publish := func(address string) discovery.Registration {
		h, err := reg.Register(ctx, discovery.Instance{Service: "orders", ID: "n00", Address: address})
		check(t, err)
		return h
	}
	address := listen()
	h := publish(address)
	for i := 1; i < count; i++ {
		start(t, reg, fmt.Sprintf("n%02d", i), handler)
	}
	c, err := direct.NewServiceClient(reg, direct.WithSelector(selector.Adaptive()),
		direct.WithOutlierDetection(direct.WithFailureThreshold(1), direct.WithInitialCooldown(time.Second)),
		direct.WithRoutingObserver(func(_ context.Context, e direct.RoutingEvent) {
			events.record(e)
			if e.Kind == direct.RouteRecovered {
				recovered.Add(1)
			}
		}))
	check(t, err)
	defer c.Close()
	call := func(limit time.Duration) error {
		var got int
		err := c.Call(ctx, "orders", "get", 42, &got, rpc.WithTimeout(limit))
		if err == nil && got != 42 {
			t.Error(got)
		}
		return err
	}
	for range count * 8 {
		check(t, call(time.Second))
	}
	fail.Store(true)
	started := time.Now()
	for events.isolations.Load() < int64(count) {
		if time.Since(started) > 750*time.Millisecond {
			t.Fatal("failed to isolate all providers")
		}
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				if err := call(40 * time.Millisecond); err != discovery.ErrUnavailable && direct.Status(err) != "deadline_exceeded" {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	}
	all := time.Since(started)
	before := hits.Load()
	begin := time.Now()
	for range 256 {
		if err := call(time.Second); err != discovery.ErrUnavailable {
			t.Fatal(err)
		}
	}
	blocked := time.Since(begin)
	if hits.Load() != before {
		t.Fatal("traffic during isolation")
	}
	fail.Store(false)
	begin = time.Now()
	for recovered.Load() < int64(count) {
		if time.Since(begin) > 4*time.Second {
			t.Fatal("recovery failed")
		}
		for range 32 {
			if err := call(time.Second); err != nil && err != discovery.ErrUnavailable {
				t.Fatal(err)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	recovery := time.Since(begin)
	if events.probes.Load() != 2*int64(count) || events.isolations.Load() != int64(count) {
		t.Fatal(events.probes.Load(), events.isolations.Load())
	}
	wait := func(size int, addr string) direct.InstanceHealth {
		t.Helper()
		until := time.Now().Add(time.Second)
		for time.Now().Before(until) {
			ns, err := c.HealthSnapshot(ctx, "orders", "get")
			check(t, err)
			if len(ns) == size && (addr == "" || ns[0].Instance.Address == addr) {
				return ns[0]
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("discovery update missing")
		return direct.InstanceHealth{}
	}
	if n := wait(count, address); !n.MethodTracked || n.Method.State != direct.Closed {
		t.Fatal(n)
	}
	for _, next := range []string{address, listen()} {
		check(t, h.Close(ctx))
		wait(count-1, "")
		h = publish(next)
		if n := wait(count, next); n.MethodTracked || n.InFlight != 0 {
			t.Fatal("history retained", n)
		}
		for range 64 * count {
			check(t, call(time.Second))
			if wait(count, next).MethodTracked {
				break
			}
		}
		if n := wait(count, next); n.LastSample.IsZero() {
			t.Fatal("replacement not sampled")
		}
	}
	t.Logf("lifecycle %d,%.3f,%.3f,%.3f,%.3f,%d,%d", count, events.firstMillis(started), float64(all)/1e6,
		float64(blocked)/256e3, float64(recovery)/1e6, events.probes.Load(), recovered.Load())
}
