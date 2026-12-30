package consumer

import (
	"context"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/memory"
)

func TestMemory(t *testing.T) {
	ctx := t.Context()
	store, err := memory.New(memory.WithCapacity(100))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close(context.Background())
	service := func(name string) *scheduler.Service {
		s, err := scheduler.New(scheduler.WithName(name), scheduler.WithNamespace("orders"), scheduler.WithStore(store))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	producer, worker := service("api"), service("worker")
	task, err := producer.Schedule(ctx, scheduler.TaskSpec{Key: "42", Type: "expire", RunAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	called := false
	handler := scheduler.HandlerFunc(func(_ context.Context, got *scheduler.Task) error {
		if got.ID != task.ID || got.Attempt != 1 {
			t.Fatalf("unexpected claim: %+v", got)
		}
		called = true
		return nil
	})
	worker.MustHandle("expire", handler)
	claims, err := store.ClaimDue(ctx, scheduler.ClaimRequest{
		Namespace: worker.Namespace(), Types: worker.Types(), WorkerID: "w1", Limit: 1, LeaseDuration: time.Minute,
	})
	if err != nil || len(claims) != 1 || called {
		t.Fatal(claims, err, called)
	}
	c := claims[0]
	if err := handler.Handle(ctx, &c.Task); err != nil {
		t.Fatal(err)
	}
	if err := c.Lease.Complete(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := producer.Get(ctx, task.Key)
	if err != nil || !called || got.Status != scheduler.StatusSucceeded {
		t.Fatal(got, err)
	}
}

func TestAutomaticExecution(t *testing.T) {
	store, err := memory.New()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close(context.Background())
	s, err := scheduler.New(scheduler.WithStore(store), scheduler.WithConcurrency(2), scheduler.WithPollInterval(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	handled := make(chan string, 1)
	s.MustHandle("expire", scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
		handled <- task.ID
		return nil
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	task, err := s.Schedule(ctx, scheduler.TaskSpec{Type: "expire", Key: "42", RunAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-handled:
		if id != task.ID {
			t.Fatal(id)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, task.Key)
	if err != nil || got.Status != scheduler.StatusSucceeded || got.Attempt != 1 {
		t.Fatal(got, err)
	}
}
