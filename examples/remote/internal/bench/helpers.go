// Package bench shares measurement code between RPC test modules.
package bench

import (
	"runtime/metrics"
	"sync"
	"testing"
	"time"
)

// Each worker owns disjoint samples. Throughput runs omit per-call timing.
func RunCalls(t testing.TB, calls []func() error, n int, samples []time.Duration) {
	var ready, done sync.WaitGroup
	ready.Add(len(calls))
	for i, call := range calls {
		done.Go(func() {
			ready.Done()
			ready.Wait()
			for j := i; j < n; j += len(calls) {
				var start time.Time
				if samples != nil {
					start = time.Now()
				}
				err := call()
				if samples != nil {
					samples[j] = time.Since(start)
				}
				if err != nil {
					t.Errorf("call %d: %v", j, err)
					return
				}
			}
		})
	}
	done.Wait()
	if t.Failed() {
		t.FailNow()
	}
}

// GC CPU time excludes marking on otherwise idle processors. Read outside
// the timed loop and normalize process-wide deltas by completed calls.
func GCWork() (float64, uint64) {
	s := []metrics.Sample{
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
		{Name: "/cpu/classes/gc/mark/idle:cpu-seconds"},
		{Name: "/gc/cycles/automatic:gc-cycles"},
	}
	metrics.Read(s)
	return s[0].Value.Float64() - s[1].Value.Float64(), s[2].Value.Uint64()
}
