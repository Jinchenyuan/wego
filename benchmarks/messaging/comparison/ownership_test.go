package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strconv"
	"testing"
	"time"
)

// TestOwnership is a separate binary entry point for the sensitivity study.
// Leave the main matrix binary untouched. A single subscriber will only read
// the payload, but the publisher must be free to overwrite its buffer.
func TestOwnership(t *testing.T) {
	output := os.Getenv("OWNERSHIP_RESULT")
	if output == "" {
		t.Skip("use run.sh ownership")
	}
	size, err := strconv.Atoi(os.Getenv("OWNERSHIP_SIZE"))
	check(err)
	rep, err := strconv.Atoi(os.Getenv("OWNERSHIP_REPEAT"))
	check(err)
	var r run
	r.setup(config{Backend: os.Getenv("OWNERSHIP_BACKEND"), Scenario: "ownership", Size: size, Workers: 8, Repeat: rep})
	defer r.close()
	if r.Backend != "wego-memory" {
		publish := r.publish
		r.publish = func(id string, data []byte) error { return publish(id, bytes.Clone(data)) }
	}
	seq := make([]int, r.Workers)
	r.window(time.Second, 0, seq)
	sample := r.window(3*time.Second, 1, seq)
	f, err := os.Create(output)
	check(err)
	check(json.NewEncoder(f).Encode(sample))
	check(f.Close())
}
