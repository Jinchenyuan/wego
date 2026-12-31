package main

import (
	"os"
	"strconv"
	"testing"
	"time"
)

// TestMemoryProfile drives the same workload under go test's pprof flags.
// Profile timings are diagnostic and never enter the throughput tables.
func TestMemoryProfile(t *testing.T) {
	value := os.Getenv("WEGO_PROFILE_WORKERS")
	if value == "" {
		t.Skip("set WEGO_PROFILE_WORKERS to profile the memory workload")
	}
	workers, err := strconv.Atoi(value)
	if err != nil || workers < 1 {
		t.Fatal("invalid WEGO_PROFILE_WORKERS")
	}
	size := 65536
	if v := os.Getenv("WEGO_PROFILE_SIZE"); v != "" {
		size, err = strconv.Atoi(v)
		if err != nil || size < 1 {
			t.Fatal("invalid WEGO_PROFILE_SIZE")
		}
	}
	var r run
	r.setup(config{Backend: "wego-memory", Scenario: "ack", Size: size, Workers: workers})
	defer r.close()
	r.window(5*time.Second, 1, make([]int, workers))
}
