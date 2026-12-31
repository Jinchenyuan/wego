package main

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestHistogram(t *testing.T) {
	var h histogram
	for i := 1; i <= 1000; i++ {
		h.add(time.Duration(i))
	}
	q := h.quantiles()
	for i, n := range []uint64{500, 950, 990, 999} {
		if q[i] > n || q[i]*64 < n*63 {
			t.Fatalf("bad lower edge: %v", q)
		}
	}
}

func TestMemoryWindows(t *testing.T) {
	for _, backend := range []string{"wego-memory", "channel", "watermill-memory"} {
		for _, scenario := range []string{"ack", "fanout", "retry", "burst"} {
			if backend == "channel" && scenario == "retry" {
				continue
			}
			t.Run(backend+"/"+scenario, func(t *testing.T) {
				var r run
				r.setup(config{Backend: backend, Scenario: scenario, Size: 128, Workers: 4})
				defer r.close()
				seq := make([]int, 4)
				for i := 1; i <= 2; i++ {
					m := r.window(20*time.Millisecond, i, seq)
					if m.Count == 0 || m.Acks != m.Count*r.groups() || m.Final[0] == 0 {
						t.Fatal(m)
					}
					if scenario == "burst" {
						if m.Count != burst || m.DrainSeconds <= 0 {
							t.Fatal(m)
						}
						break
					}
				}
			})
		}
	}
}

type ackStub struct {
	redis.UniversalClient
	entered, release chan struct{}
	value            int64
}

func (s *ackStub) XAck(ctx context.Context, _ string, _ string, _ ...string) *redis.IntCmd {
	close(s.entered)
	<-s.release
	return redis.NewIntResult(s.value, nil)
}
func TestAckBarrier(t *testing.T) {
	var r run
	r.setup(config{Backend: "channel", Scenario: "ack", Size: 128, Workers: 1})
	defer r.close()
	r.slots[0].state[0].Store(1 << 2)
	r.handle(1, 0, 0, r.data)
	stub := &ackStub{entered: make(chan struct{}), release: make(chan struct{}), value: 1}
	client := &ackClient{UniversalClient: stub, r: &r, pending: event{id: 1, start: time.Now()}}
	done := make(chan struct{})
	go func() { defer close(done); client.XAck(r.ctx, r.key, groups[0], "1-0") }()
	<-stub.entered
	if len(r.slots[0].done) != 0 {
		t.Error("counted an unconfirmed XACK")
	}
	before := time.Now()
	close(stub.release)
	<-done
	select {
	case e := <-r.slots[0].done:
		if e.id != 1 || e.end.Before(before) {
			t.Error("incorrect XACK completion", e)
		}
	default:
		t.Error("acknowledgement not observed")
	}
}

func TestInvalidDelivery(t *testing.T) {
	for _, cause := range []string{"duplicate", "late", "corrupt", "zero-ack"} {
		t.Run(cause, func(t *testing.T) {
			var r run
			r.setup(config{Backend: "channel", Scenario: "ack", Size: 128, Workers: 1})
			defer r.close()
			defer func() {
				if recover() == nil {
					t.Error("accepted invalid delivery")
				}
			}()
			r.slots[0].state[0].Store(1 << 2)
			switch cause {
			case "duplicate":
				r.handle(1, 0, 0, r.data)
				r.handle(1, 0, 0, r.data)
			case "late":
				r.handle(2, 0, 0, r.data)
			case "corrupt":
				r.handle(1, 0, 0, nil)
			case "zero-ack":
				stub := &ackStub{entered: make(chan struct{}), release: make(chan struct{})}
				close(stub.release)
				r.handle(1, 0, 0, r.data)
				client := &ackClient{UniversalClient: stub, r: &r, pending: event{id: 1, start: time.Now()}}
				client.XAck(r.ctx, r.key, groups[0], "1-0")
			}
		})
	}
}
