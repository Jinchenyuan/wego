// Run with "memory", or use "produce" and "worker" against a migrated
// PostgreSQL database specified by WEGO_POSTGRES_DSN.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/integration/postgres"
	mesascheduler "github.com/Jinchenyuan/wego/integration/scheduler"
	schedulerpg "github.com/Jinchenyuan/wego/integration/scheduler/postgres"
	"github.com/Jinchenyuan/wego/scheduler"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("choose memory, produce or worker")
	}
	if err := run(os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

func run(mode string) error {
	cfg := mesascheduler.Config{Namespace: "orders", ProducerOnly: mode == "produce"}
	var opts []wego.Options
	switch mode {
	case "memory":
		cfg.Backend = mesascheduler.Memory()
	case "produce", "worker":
		dsn := os.Getenv("WEGO_POSTGRES_DSN")
		if dsn == "" {
			return errors.New("set WEGO_POSTGRES_DSN")
		}
		opts = append(opts, postgres.WithDSN(dsn))
		cfg.Backend = schedulerpg.Backend()
	default:
		return fmt.Errorf("unknown mode %q", mode)
	}
	m, err := wego.New(append(opts, mesascheduler.WithConfig(cfg))...)
	if err != nil {
		return err
	}
	defer m.Shutdown(context.Background())
	s := mesascheduler.MustGet(m)
	if !cfg.ProducerOnly {
		s.MustHandle("order.expire", scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
			fmt.Println("handled", task.ID, string(task.Payload))
			return nil
		}))
	}
	if mode == "worker" {
		return m.Run(context.Background())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	for m.State() != wego.StateRunning {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
	task, err := s.Schedule(ctx, scheduler.TaskSpec{
		Key: rand.Text(), Type: "order.expire", Payload: []byte("order-42"), RunAt: time.Now(),
	})
	if err != nil {
		return err
	}
	fmt.Println("scheduled", task.ID)
	// The in-memory store disappears at shutdown, so wait for settlement.
	for mode == "memory" {
		got, err := s.Get(ctx, task.Key)
		if err != nil {
			return err
		}
		if got.Status == scheduler.StatusSucceeded {
			break
		}
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := m.Shutdown(ctx); err != nil {
		return err
	}
	return <-done
}
