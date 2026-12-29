package adaptive

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
)

func TestHealthyWithIsolation(t *testing.T) { measure(t, direct.WithOutlierDetection()) }

func TestSlowProvider(t *testing.T) {
	runFault(t, true)
}

func TestSlowProviderControl(t *testing.T) {
	if os.Getenv("WEGO_OUTLIER_BENCH") != "1" {
		t.Skip("set WEGO_OUTLIER_BENCH=1")
	}
	runFault(t, false)
}

func runFault(t *testing.T, enabled bool) {
	r := new(discovery.Memory)
	var slow atomic.Bool
	var hits atomic.Int32
	start(t, r, "a", echo)
	start(t, r, "b", func(ctx context.Context, n *int) (*int, error) {
		hits.Add(1)
		if slow.Load() {
			select {
			case <-time.After(100 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return n, nil
	})
	var opts []direct.Option
	if enabled {
		opts = append(opts, direct.WithOutlierDetection())
	}
	c, err := direct.NewServiceClient(r, opts...)
	check(t, err)
	defer c.Close()
	for i := range 8 {
		check(t, c.Call(t.Context(), "orders", "get", i, new(int)))
	}
	hits.Store(0)
	slow.Store(true)
	call := func() error {
		var got int
		err := c.Call(t.Context(), "orders", "get", 42, &got, rpc.WithTimeout(20*time.Millisecond))
		if err == nil && got != 42 {
			t.Errorf("wrong response: %d", got)
		}
		return err
	}
	// Drive the first three timeouts sequentially, then measure a fresh
	// concurrent window with no pre-isolation requests still outstanding.
	startTime := time.Now()
	var failures int
	for range 6 {
		if err := call(); err != nil {
			if direct.Status(err) != "deadline_exceeded" {
				t.Fatal(err)
			}
			failures++
		}
	}
	isolated := time.Now()
	if failures != 3 || hits.Load() != 3 {
		t.Fatal(failures, hits.Load())
	}
	var wg sync.WaitGroup
	var success atomic.Int32
	for range 8 {
		wg.Go(func() {
			for range 20 {
				if err := call(); err == nil {
					success.Add(1)
				} else if direct.Status(err) != "deadline_exceeded" {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	t.Logf("trigger=%v success=%d/160 B requests after trigger=%d", isolated.Sub(startTime), success.Load(), hits.Load()-3)
	if !enabled {
		if success.Load() != 80 || hits.Load() != 83 {
			t.Fatal("unexpected control distribution")
		}
		return
	}
	if success.Load() != 160 || hits.Load() != 3 {
		t.Fatal("slow provider still receiving traffic")
	}
	slow.Store(false)
	// Two successful probes followed by regular traffic to B.
	until := isolated.Add(2 * time.Second)
	var first time.Duration
	for hits.Load() < 6 {
		if time.Now().After(until) {
			t.Fatal("provider failed to rejoin")
		}
		time.Sleep(5 * time.Millisecond)
		check(t, call())
		if hits.Load() > 3 && first == 0 {
			first = time.Since(isolated)
		}
	}
	t.Logf("first probe=%v resumed=%v", first, time.Since(isolated))
}

// When every instance times out, fast failure applies only to that method
// and only to the observing client.
func TestAllProvidersTimeout(t *testing.T) {
	r := new(discovery.Memory)
	var calls atomic.Int32
	slow := func(ctx context.Context, n *int) (*int, error) {
		calls.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	start(t, r, "a", slow)
	start(t, r, "b", slow)
	detect := direct.WithOutlierDetection(direct.WithFailureThreshold(1), direct.WithInitialCooldown(5*time.Second))
	for range 2 {
		c, err := direct.NewServiceClient(r, detect)
		check(t, err)
		defer c.Close()
		for range 2 {
			check(t, c.Call(t.Context(), "orders", "ping", 1, new(int)))
		}
		for range 2 {
			err := c.Call(t.Context(), "orders", "get", 1, new(int), rpc.WithTimeout(50*time.Millisecond))
			if direct.Status(err) != "deadline_exceeded" {
				t.Fatal(err)
			}
		}
		for range 4 {
			if err := c.Call(t.Context(), "orders", "get", 1, new(int), rpc.WithTimeout(time.Second)); err != discovery.ErrUnavailable {
				t.Fatal(err)
			}
			check(t, c.Call(t.Context(), "orders", "ping", 1, new(int)))
		}
	}
	if calls.Load() != 4 {
		t.Fatal("unexpected retries or shared client state", calls.Load())
	}
}
