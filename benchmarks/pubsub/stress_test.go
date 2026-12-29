package pubsubbench

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ps "github.com/Jinchenyuan/wego/pubsub"
)

// Hold one group at its handler while another drains the same burst. After
// release every message must complete exactly once in each healthy group.
func TestBurst(t *testing.T) {
	for _, name := range []string{"Memory", "Redis"} {
		t.Run(name, func(t *testing.T) {
			b := open(t, name)
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			const count = 4096
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			var completed [2]atomic.Int32
			var seen [2][count]atomic.Bool
			hook := func(ctx context.Context, info ps.OperationInfo) (context.Context, ps.Finish, error) {
				group := 0
				if info.Group == "slow" {
					group = 1
				}
				return ctx, func(r ps.Result) {
					id, err := strconv.Atoi(info.MessageID)
					if err != nil || id < 0 || id >= count || r.Err != nil || r.Settlement != "ack" || seen[group][id].Swap(true) {
						t.Errorf("invalid completion %v: %+v", info, r)
						cancel()
						return
					}
					completed[group].Add(1)
				}, nil
			}
			svc, err := ps.New(ps.WithStream(b.Stream), ps.WithConsumeMiddleware(hook))
			check(t, err)
			for _, group := range []string{"fast", "slow"} {
				svc.MustSubscribe(ps.Subscription{Topic: "orders", Group: group, Concurrency: 16,
					Handler: ps.HandlerFunc(func(ctx context.Context, d *ps.Delivery) error {
						if d.Group == "slow" {
							select {
							case <-gate:
							case <-ctx.Done():
								return ctx.Err()
							}
						}
						return nil
					})})
			}
			check(t, svc.Start(ctx))
			defer svc.Stop(context.Background())
			defer release()
			var wg sync.WaitGroup
			start := time.Now()
			for i := range 32 {
				wg.Go(func() {
					for j := i; j < count; j += 32 {
						if _, err := svc.Publish(ctx, "orders", ps.Message{MessageID: strconv.Itoa(j), Type: "burst"}); err != nil {
							t.Error(err)
							cancel()
							return
						}
					}
				})
			}
			wg.Wait()
			wait := func(group int) {
				for completed[group].Load() != count {
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err(), completed[group].Load())
					case <-time.After(time.Millisecond):
					}
				}
			}
			wait(0)
			fast := time.Since(start)
			if name == "Memory" {
				_, err := svc.Publish(ctx, "orders", ps.Message{MessageID: "overflow", Type: "burst"})
				if !errors.Is(err, ps.ErrStreamFull) {
					t.Fatal(err)
				}
			}
			stats := b.Stream.(ps.StatsProvider)
			slow, err := stats.GroupStats(ctx, "orders", "slow")
			check(t, err)
			if slow.Pending > 16 || slow.Lag+slow.Pending != count {
				t.Fatal(slow)
			}
			start = time.Now()
			release()
			wait(1)
			drain := time.Since(start)
			check(t, svc.Stop(ctx))
			for _, group := range []string{"fast", "slow"} {
				got, err := stats.GroupStats(ctx, "orders", group)
				check(t, err)
				if got != (ps.GroupStats{}) {
					t.Fatal(group, got)
				}
			}
			t.Logf("count=%d fast=%v slow_lag=%d slow_pending=%d drain=%v drain_s=%.0f", count, fast, slow.Lag, slow.Pending, drain, count/drain.Seconds())
		})
	}
}

func TestConcurrentStop(t *testing.T) {
	s := open(t, "Memory")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const workers = 32
	entered := make(chan struct{}, workers)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	var handled atomic.Int32
	svc, err := ps.New(ps.WithStream(s.Stream))
	check(t, err)
	svc.MustSubscribe(ps.Subscription{Topic: "orders", Group: "g", Concurrency: workers, Handler: ps.HandlerFunc(func(context.Context, *ps.Delivery) error {
		entered <- struct{}{}
		<-gate
		handled.Add(1)
		return nil
	})})
	check(t, svc.Start(ctx))
	defer svc.Stop(context.Background())
	defer release()
	for i := range workers {
		_, err := svc.Publish(ctx, "orders", ps.Message{MessageID: strconv.Itoa(i), Type: "stop"})
		check(t, err)
	}
	for range workers {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	var wg sync.WaitGroup
	for range 128 {
		wg.Go(func() {
			if err := svc.Stop(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	for !errors.Is(svc.CheckReady(ctx), ps.ErrRuntimeStopped) {
		check(t, ctx.Err())
		time.Sleep(time.Millisecond)
	}
	release()
	wg.Wait()
	stats, err := s.Stream.(ps.StatsProvider).GroupStats(ctx, "orders", "g")
	check(t, err)
	if stats != (ps.GroupStats{}) || handled.Load() != workers {
		t.Fatal(stats, handled.Load())
	}
}
