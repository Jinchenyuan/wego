// Run a one-shot task using only Scheduler and the in-memory store.
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/memory"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	store, err := memory.New(memory.WithCapacity(100))
	if err != nil {
		return err
	}
	defer store.Close(context.Background())

	svc, err := scheduler.New(scheduler.WithStore(store))
	if err != nil {
		return err
	}
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	svc.MustHandle("order.expire", scheduler.HandlerFunc(func(_ context.Context, task *scheduler.Task) error {
		fmt.Println("handling", task.Key)
		stop() // Stop intake. The worker still settles the active task.
		return nil
	}))
	task, err := svc.Schedule(ctx, scheduler.TaskSpec{
		Key: "order-42", Type: "order.expire", RunAt: time.Now(),
	})
	if err != nil {
		return err
	}
	if err := svc.Start(ctx); err != nil {
		return err
	}
	if err := svc.Wait(context.Background()); err != nil {
		return err
	}
	result, err := svc.Get(context.Background(), task.Key)
	if err != nil {
		return err
	}
	if result.Status != scheduler.StatusSucceeded {
		return fmt.Errorf("unexpected task status %s", result.Status)
	}
	fmt.Println(result.Status)
	return nil
}
