package messaging

import (
	"context"
	"testing"
	"time"
)

func BenchmarkIdleLeaseScan(b *testing.B) {
	ctx, cancel := context.WithCancel(b.Context())
	defer cancel()
	runner := subscriptionRunner{run: &consumerRuntime{work: ctx}, leaseDuration: time.Minute}
	slots := make([]leaseSlot, 128)
	b.ReportAllocs()
	for b.Loop() {
		runner.renewActive(slots, 20*time.Second)
	}
}
