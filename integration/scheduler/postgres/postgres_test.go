package postgres_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/integration/postgres"
	mesa "github.com/Jinchenyuan/wego/integration/scheduler"
	schedulerpg "github.com/Jinchenyuan/wego/integration/scheduler/postgres"
	"github.com/Jinchenyuan/wego/scheduler"
	pgstore "github.com/Jinchenyuan/wego/scheduler/store/postgres"
	"github.com/Jinchenyuan/wego/telemetry"
	"github.com/uptrace/bun/driver/pgdriver"
)

func check(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func TestPreflight(t *testing.T) {
	opt := mesa.WithConfig(mesa.Config{Backend: schedulerpg.Backend()})
	pool := postgres.WithDSN("postgres://localhost/test?sslmode=disable")
	for _, opts := range [][]wego.Options{{opt, pool}, {pool, opt}} {
		check(t, wego.ValidateOptions(opts...), nil)
	}
	for _, opts := range [][]wego.Options{{opt}, {opt, pool, postgres.WithDSN("")}} {
		_, err := wego.New(opts...)
		for _, e := range []error{wego.ValidateOptions(opts...), err} {
			check(t, e, schedulerpg.ErrPostgresNotConfigured)
			var cfg *wego.ConfigError
			if !errors.As(e, &cfg) {
				t.Fatal(e)
			}
		}
	}
	closed := false
	wrong := wego.WithResource(wego.ResourceFactory{Name: postgres.ResourceName, Open: func(*telemetry.Runtime, *telemetry.Registry) (wego.Resource, error) {
		return wego.Resource{Value: 42, Close: func() error { closed = true; return nil }}, nil
	}})
	_, err := wego.New(wrong, opt)
	check(t, err, schedulerpg.ErrPostgresNotConfigured)
	if !closed {
		t.Fatal("failed assembly left the pool open")
	}
}

// Each test gets its own search path on all connections in every pool.
func isolated(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("WEGO_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("set WEGO_POSTGRES_TEST_DSN for PostgreSQL integration tests")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL test DSN")
	}
	admin := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn)))
	t.Cleanup(func() { admin.Close() })
	schema := "mesa_scheduler_test_" + strings.ToLower(rand.Text())
	_, err = admin.ExecContext(t.Context(), "CREATE SCHEMA "+schema)
	check(t, err, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

func newMesa(t *testing.T, dsn string, cfgs ...mesa.Config) *wego.Mesa {
	t.Helper()
	var opts []wego.Options
	for _, cfg := range cfgs {
		cfg.Backend = schedulerpg.Backend()
		cfg.Namespace = "orders"
		opts = append(opts, mesa.WithConfig(cfg))
	}
	m, err := wego.New(append(opts, postgres.WithDSN(dsn))...)
	check(t, err, nil)
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	return m
}

func start(t *testing.T, m *wego.Mesa) <-chan error {
	t.Helper()
	run := make(chan error, 1)
	go func() { run <- m.Run(t.Context()) }()
	deadline := time.After(5 * time.Second)
	for m.State() != wego.StateRunning {
		select {
		case err := <-run:
			t.Fatalf("unexpected exit: %v", err)
		case <-deadline:
			t.Fatal("startup timeout")
		case <-time.After(time.Millisecond):
		}
	}
	status := m.Readiness(t.Context())
	if !status.OK || !status.Checks["postgres"].OK || !status.Checks["component.scheduler"].OK {
		t.Fatal(status)
	}
	return run
}

func migrate(t *testing.T, m *wego.Mesa) {
	t.Helper()
	store, err := pgstore.New(postgres.MustDB(m).DB)
	check(t, err, nil)
	check(t, store.Migrate(t.Context()), nil)
}

func TestExplicitMigration(t *testing.T) {
	dsn := isolated(t)
	for _, producer := range []bool{true, false} {
		m := newMesa(t, dsn, mesa.Config{ProducerOnly: producer})
		db := postgres.MustDB(m)
		if !producer {
			mesa.MustGet(m).MustHandle("expire", scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error { return nil }))
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		err := m.Run(ctx)
		cancel()
		check(t, err, pgstore.ErrSchema)
		if db.PingContext(t.Context()) == nil || m.State() != wego.StateStopped {
			t.Fatal("startup failure left resources alive")
		}
	}
}

func TestSharedPoolAndDistributedExecution(t *testing.T) {
	dsn := isolated(t)
	producer := newMesa(t, dsn, mesa.Config{ProducerOnly: true}, mesa.Config{Name: "second", ProducerOnly: true})
	migrate(t, producer)
	pool := postgres.MustDB(producer).DB
	pool.SetMaxOpenConns(1)
	runProducer := start(t, producer)
	// Pin the pool's only connection. Both services must wait on that pool.
	conn, err := pool.Conn(t.Context())
	check(t, err, nil)
	defer conn.Close()
	for _, name := range []string{"scheduler", "second"} {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		_, err := mesa.MustGet(producer, name).List(ctx, scheduler.ListOptions{})
		cancel()
		check(t, err, context.DeadlineExceeded)
	}
	check(t, conn.Close(), nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s := mesa.MustGet(producer)
	const total = 24
	for i := range total {
		_, err := s.Schedule(ctx, scheduler.TaskSpec{Key: fmt.Sprint(i), Type: "expire", RunAt: time.Now()})
		check(t, err, nil)
	}
	pending, err := s.List(ctx, scheduler.ListOptions{Statuses: []scheduler.Status{scheduler.StatusPending}})
	check(t, err, nil)
	if len(pending.Items) != total {
		t.Fatal("producer claimed tasks")
	}
	var lock sync.Mutex
	seen := map[string]int{}
	handler := scheduler.HandlerFunc(func(_ context.Context, task *scheduler.Task) error {
		lock.Lock()
		defer lock.Unlock()
		seen[task.ID]++
		return nil
	})
	cfg := mesa.Config{Handlers: map[string]scheduler.Handler{"expire": handler}, Options: []scheduler.Option{scheduler.WithPollInterval(10 * time.Millisecond), scheduler.WithConcurrency(2)}}
	a, b := newMesa(t, dsn, cfg), newMesa(t, dsn, cfg)
	runA, runB := start(t, a), start(t, b)
	for {
		page, err := s.List(ctx, scheduler.ListOptions{Statuses: []scheduler.Status{scheduler.StatusSucceeded}})
		check(t, err, nil)
		if len(page.Items) == total {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	check(t, a.Shutdown(ctx), nil)
	check(t, b.Shutdown(ctx), nil)
	check(t, <-runA, nil)
	check(t, <-runB, nil)
	for _, item := range pending.Items {
		if seen[item.ID] != 1 {
			t.Fatalf("task %s handled %d times", item.ID, seen[item.ID])
		}
	}
	check(t, pool.PingContext(ctx), nil)
	check(t, producer.Shutdown(ctx), nil)
	check(t, <-runProducer, nil)
	if pool.PingContext(ctx) == nil {
		t.Fatal("Mesa did not close its PostgreSQL pool")
	}
}

func TestDrainBeforePoolClose(t *testing.T) {
	m := newMesa(t, isolated(t), mesa.Config{})
	migrate(t, m)
	pool := postgres.MustDB(m).DB
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	s := mesa.MustGet(m)
	s.MustHandle("expire", scheduler.HandlerFunc(func(ctx context.Context, _ *scheduler.Task) error {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-release
		return ctx.Err()
	}))
	run := start(t, m)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	_, err := s.Schedule(ctx, scheduler.TaskSpec{Key: "slow", Type: "expire", RunAt: time.Now()})
	check(t, err, nil)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop, expire := context.WithTimeout(ctx, 20*time.Millisecond)
	defer expire()
	check(t, m.Shutdown(stop), context.DeadlineExceeded)
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	check(t, pool.PingContext(ctx), nil)
	unblock()
	check(t, <-run, context.DeadlineExceeded)
	if pool.PingContext(ctx) == nil {
		t.Fatal("pool left open after drain")
	}
}
