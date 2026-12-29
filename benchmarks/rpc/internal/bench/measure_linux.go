package bench

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Measure verifies the first call, warms up all callers and records timed windows.
func Measure(t *testing.T, kind string, call func(int) error) {
	workers, _ := strconv.Atoi(os.Getenv("WEGO_WORKERS"))
	n, _ := strconv.Atoi(os.Getenv("WEGO_CALLS"))
	if workers < 1 || n < workers {
		t.Fatal("invalid workers or calls")
	}
	start := time.Now()
	if err := call(1); err != nil {
		t.Fatal(err)
	}
	first := time.Since(start)
	warm := make([]func() error, workers)
	for i := range warm {
		warm[i] = func() error { return call(i + 1) }
	}
	RunCalls(t, warm, 20*workers, nil)
	windows := 1
	if kind == "steady" {
		windows = 5
	}
	for window := 1; window <= windows; window++ {
		result := measureMesa(t, kind, workers, n, call)
		result["window"] = window
		result["first_us"] = float64(first) / 1e3
		b, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("MESA_SAMPLE %s\n", b)
	}
}

func processCPU(t *testing.T) int64 {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		t.Fatal(err)
	}
	return usage.Utime.Nano() + usage.Stime.Nano()
}

func measureMesa(t *testing.T, kind string, workers, n int, call func(int) error) map[string]any {
	latency := make([]time.Duration, n)
	var scheduled []time.Duration
	if kind == "paced" {
		scheduled = make([]time.Duration, n)
	}
	var next, failed atomic.Int64
	var firstFailure sync.Once
	var ready, done sync.WaitGroup
	var start time.Time
	gate := make(chan struct{})
	ready.Add(workers)
	for range workers {
		done.Go(func() {
			ready.Done()
			<-gate
			for {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				var due time.Time
				if scheduled != nil {
					// Offer ten calls every millisecond. Carry over any backlog
					// and keep its queue time in the scheduled latency.
					due = start.Add(time.Duration(i/10) * time.Millisecond)
					time.Sleep(time.Until(due))
				}
				begin := time.Now()
				err := call(i)
				end := time.Now()
				latency[i] = end.Sub(begin)
				if scheduled != nil {
					scheduled[i] = end.Sub(due)
				}
				if err != nil {
					failed.Add(1)
					firstFailure.Do(func() { t.Errorf("call %d: %v", i, err) })
				}
			}
		})
	}
	ready.Wait()
	runtime.GC()
	var before, after runtime.MemStats
	gc, cycles := GCWork()
	runtime.ReadMemStats(&before)
	cpu := processCPU(t)
	start = time.Now()
	close(gate)
	done.Wait()
	elapsed := time.Since(start)
	cpu = processCPU(t) - cpu
	runtime.ReadMemStats(&after)
	endGC, endCycles := GCWork()
	count := float64(n)
	result := map[string]any{
		"elapsed_s": elapsed.Seconds(), "success_rps": float64(int64(n)-failed.Load()) / elapsed.Seconds(),
		"errors": failed.Load(), "bytes_op": float64(after.TotalAlloc-before.TotalAlloc) / count,
		"allocs_op": float64(after.Mallocs-before.Mallocs) / count, "cpu_us_op": float64(cpu) / 1e3 / count,
		"gc_us_op": (endGC - gc) * 1e6 / count, "auto_gc": endCycles - cycles,
	}
	percentiles := func(prefix string, times []time.Duration) {
		slices.Sort(times)
		for _, p := range []int{50, 95, 99, 100} {
			result[fmt.Sprintf("%sp%d_us", prefix, p)] = float64(times[(len(times)*p+99)/100-1]) / 1e3
		}
	}
	if scheduled != nil {
		percentiles("scheduled_", scheduled)
	}
	if kind == "mixed" {
		fast := make([]time.Duration, 0, n)
		for i, d := range latency {
			if i%20 != 0 {
				fast = append(fast, d)
			}
		}
		percentiles("fast_", fast)
	}
	percentiles("", latency)
	if kind == "steady" {
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&after)
		result["heap_bytes"] = after.HeapAlloc
		result["goroutines"] = runtime.NumGoroutine()
		files, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		result["fds"] = len(files)
	}
	return result
}
