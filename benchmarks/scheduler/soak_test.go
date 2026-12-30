package schedulerbench

import (
	"context"
	"os"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

func TestSoak(t *testing.T) {
	if os.Getenv("WEGO_SCHEDULER_RUN") != "soak" {
		t.Skip("run.sh soak")
	}
	for _, name := range backends {
		t.Run(name, func(t *testing.T) {
			rate := 100
			if name == "Postgres" {
				rate = 50
			}
			const duration = 10 * time.Minute
			const window = 10 * time.Second
			n := rate * int(duration/time.Second)
			b := open(t, name)
			s := service(t, b.Store, 8)
			ids := make(map[string]string, n)
			var handled atomic.Int64
			s.MustHandle("job", scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
				if task.Attempt != 1 || len(task.Payload) != 256 {
					t.Error("unexpected attempt", task.Key, task.Attempt)
				}
				handled.Add(1)
				return nil
			}))
			start(t, s)
			ctx, cancel := context.WithTimeout(t.Context(), duration+time.Minute)
			defer cancel()
			payload := make([]byte, 256)
			begin := time.Now()
			interval := time.Second / time.Duration(rate)
			for i := range n {
				at := begin.Add(time.Duration(i) * interval)
				time.Sleep(time.Until(at))
				key := strconv.Itoa(i)
				item, err := s.Schedule(ctx, scheduler.TaskSpec{Key: key, Type: "job", RunAt: at, Payload: payload})
				check(t, err)
				ids[key] = item.ID
				if (i+1)%(int(window/time.Second)*rate) == 0 {
					time.Sleep(time.Until(at.Add(interval)))
					check(t, s.CheckReady(ctx))
					stats, err := b.StoreStats(ctx, namespace)
					check(t, err)
					var mem runtime.MemStats
					runtime.ReadMemStats(&mem)
					p := b.pool()
					t.Logf("sample elapsed_ms=%d retained=%d handled=%d pending=%d running=%d expired=%d heap=%d gc=%d goroutines=%d pool_in_use=%d pool_waits=%d", time.Since(begin).Milliseconds(), i+1, handled.Load(), stats.Pending, stats.Running, stats.Expired, mem.HeapAlloc, mem.NumGC, runtime.NumGoroutine(), p.InUse, p.WaitCount)
					if stats.Expired != 0 {
						t.Fatal("unexpected expiry")
					}
				}
			}
			waitFor(t, 45*time.Second, func() bool { return handled.Load() >= int64(n) })
			check(t, s.Stop(ctx))
			drained(t, b)
			verifyIDs(t, b, ids, 1, 0, scheduler.StatusSucceeded)
			if handled.Load() != int64(n) {
				t.Fatal("unexpected attempts", handled.Load())
			}
			t.Logf("verified %d terminal tasks", n)
		})
	}
}
