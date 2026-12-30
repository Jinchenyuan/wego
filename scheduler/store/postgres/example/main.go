// Example runs a persistent one-shot task against an application-owned pool.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"os/signal"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/postgres"
	"github.com/uptrace/bun/driver/pgdriver"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	dsn := os.Getenv("WEGO_POSTGRES_DSN")
	if dsn == "" || len(os.Args) != 2 {
		return fmt.Errorf("set WEGO_POSTGRES_DSN and choose migrate, schedule or worker")
	}
	db := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn)))
	defer db.Close()
	store, err := postgres.New(db)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	s, err := scheduler.New(scheduler.WithStore(store), scheduler.WithNamespace("example"))
	if err != nil {
		return err
	}
	switch os.Args[1] {
	case "migrate":
		return store.Migrate(ctx)
	case "schedule":
		task, err := s.Schedule(ctx, scheduler.TaskSpec{Key: fmt.Sprint(time.Now().UnixNano()), Type: "greet", RunAt: time.Now().Add(time.Second), Payload: []byte("hello")})
		if err == nil {
			fmt.Println("scheduled", task.ID)
		}
		return err
	case "worker":
		s.MustHandle("greet", scheduler.HandlerFunc(func(_ context.Context, t *scheduler.Task) error {
			fmt.Println("executing", t.ID, string(t.Payload))
			return nil
		}))
		if err := s.Start(ctx); err != nil {
			return err
		}
		return s.Wait(context.Background())
	default:
		return fmt.Errorf("unknown command %q", os.Args[1])
	}
}
