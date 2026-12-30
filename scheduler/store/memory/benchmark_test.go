package memory

import (
	"strconv"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

const batchSize = 1024

func benchmarkTasks() []scheduler.Task {
	tasks := make([]scheduler.Task, batchSize)
	at := time.Now().Add(-time.Minute)
	for i := range tasks {
		tasks[i] = task(strconv.Itoa(i), at)
		tasks[i].Payload = make([]byte, 256)
	}
	return tasks
}

func populated(b *testing.B) *Store {
	s := newStore(b)
	for _, task := range benchmarkTasks() {
		if _, err := s.Create(b.Context(), task); err != nil {
			b.Fatal(err)
		}
	}
	return s
}

func BenchmarkCreate(b *testing.B) {
	tasks := benchmarkTasks()
	ctx := b.Context()
	s := newStore(b)
	i := 0
	for b.Loop() {
		if i == len(tasks) {
			s = newStore(b)
			i = 0
		}
		if _, err := s.Create(ctx, tasks[i]); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

func BenchmarkGet(b *testing.B) {
	s := populated(b)
	ctx := b.Context()
	for b.Loop() {
		if _, err := s.Get(ctx, "orders", "42"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkClaimDue(b *testing.B) {
	s := populated(b)
	ctx := b.Context()
	r := request()
	var leases [batchSize]scheduler.Lease
	i := 0
	for b.Loop() {
		if i == len(leases) {
			b.StopTimer()
			for _, l := range leases {
				check(b, l.Release(ctx), nil)
			}
			i = 0
			b.StartTimer()
		}
		cs, err := s.ClaimDue(ctx, r)
		if err != nil || len(cs) != 1 {
			b.Fatal(cs, err)
		}
		leases[i] = cs[0].Lease
		i++
	}
}

func BenchmarkComplete(b *testing.B) {
	ctx := b.Context()
	r := request()
	r.Limit = batchSize
	var cs []scheduler.Claim
	for b.Loop() {
		if len(cs) == 0 {
			b.StopTimer()
			var err error
			cs, err = populated(b).ClaimDue(ctx, r)
			if err != nil || len(cs) != batchSize {
				b.Fatal(len(cs), err)
			}
			b.StartTimer()
		}
		if err := cs[0].Lease.Complete(ctx); err != nil {
			b.Fatal(err)
		}
		cs = cs[1:]
	}
}

func BenchmarkParallelClaimRelease(b *testing.B) {
	s := populated(b)
	ctx := b.Context()
	r := request()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			cs, err := s.ClaimDue(ctx, r)
			if err != nil || len(cs) != 1 {
				b.Error(len(cs), err)
				return
			}
			if err := cs[0].Lease.Release(ctx); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
