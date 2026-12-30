package postgres_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/postgres"
	"github.com/Jinchenyuan/wego/scheduler/storetest"
	"github.com/uptrace/bun/driver/pgdriver"
)

func check(t testing.TB, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

type database struct {
	dsn, schema string
}

func isolated(t testing.TB) database {
	t.Helper()
	dsn := os.Getenv("WEGO_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("set WEGO_POSTGRES_TEST_DSN for PostgreSQL integration tests")
	}
	// The schema name contains only a fixed prefix and random base32 digits.
	d := database{dsn, "scheduler_test_" + strings.ToLower(rand.Text())}
	admin := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn)))
	t.Cleanup(func() { admin.Close() })
	_, err := admin.ExecContext(t.Context(), "CREATE SCHEMA "+d.schema)
	check(t, err, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP SCHEMA "+d.schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	return d
}

func (d database) open(t testing.TB) (*postgres.Store, *sql.DB) {
	t.Helper()
	db := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(d.dsn), pgdriver.WithConnParams(map[string]any{"search_path": d.schema})))
	t.Cleanup(func() { db.Close() })
	s, err := postgres.New(db)
	check(t, err, nil)
	return s, db
}

func setup(t testing.TB) (*postgres.Store, *sql.DB) {
	t.Helper()
	s, db := isolated(t).open(t)
	check(t, s.Migrate(t.Context()), nil)
	return s, db
}

func task(key string) scheduler.Task {
	return scheduler.Task{Namespace: "orders", Type: "expire", Key: key, ID: rand.Text(), RunAt: time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond),
		Status: scheduler.StatusPending, Retry: scheduler.RetryPolicy{MaxAttempts: 3, Backoff: []time.Duration{time.Nanosecond, 5 * time.Minute}}}
}

func create(t testing.TB, s *postgres.Store, item scheduler.Task) *scheduler.Task {
	t.Helper()
	got, err := s.Create(t.Context(), item)
	check(t, err, nil)
	return got
}

func request() scheduler.ClaimRequest {
	return scheduler.ClaimRequest{Namespace: "orders", Types: []string{"expire"}, WorkerID: "w", Limit: 1, LeaseDuration: time.Minute}
}

func claim(t testing.TB, s *postgres.Store, r scheduler.ClaimRequest) scheduler.Claim {
	t.Helper()
	cs, err := s.ClaimDue(t.Context(), r)
	check(t, err, nil)
	if len(cs) != 1 {
		t.Fatalf("got %d claims, want 1", len(cs))
	}
	return cs[0]
}

func TestContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T) scheduler.Store {
		s, _ := setup(t)
		return s
	})
}

func TestMigration(t *testing.T) {
	d := isolated(t)
	s, db := d.open(t)
	ctx := t.Context()
	check(t, s.Ping(ctx), postgres.ErrSchema)
	svc, err := scheduler.New(scheduler.WithStore(s))
	check(t, err, nil)
	svc.MustHandle("expire", scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error { return nil }))
	check(t, svc.Start(ctx), postgres.ErrSchema)

	// Force a DDL failure after creating the version table. Rollback must
	// leave neither a migration record nor a partial task table.
	_, err = db.ExecContext(ctx, "CREATE TABLE wego_scheduler_pending (x int)")
	check(t, err, nil)
	if err = s.Migrate(ctx); err == nil {
		t.Fatal("migration succeeded despite index conflict")
	}
	var rolledBack bool
	check(t, db.QueryRowContext(ctx, `SELECT to_regclass('wego_scheduler_migrations') IS NULL AND to_regclass('wego_scheduler_tasks') IS NULL`).Scan(&rolledBack), nil)
	if !rolledBack {
		t.Fatal("migration was not atomic")
	}
	_, err = db.ExecContext(ctx, "DROP TABLE wego_scheduler_pending")
	check(t, err, nil)
	var wg sync.WaitGroup
	for range 5 {
		other, _ := d.open(t)
		wg.Go(func() {
			if err := other.Migrate(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	check(t, s.Migrate(ctx), nil)
	check(t, s.Ping(ctx), nil)
	check(t, svc.Start(ctx), nil)
	check(t, svc.Stop(ctx), nil)
	_, err = db.ExecContext(ctx, "INSERT INTO wego_scheduler_migrations (version) VALUES ('999_future.sql')")
	check(t, err, nil)
	check(t, s.Ping(ctx), postgres.ErrSchema)
	check(t, s.Migrate(ctx), postgres.ErrSchema)
}

func TestPersistence(t *testing.T) {
	d := isolated(t)
	s, db := d.open(t)
	ctx := t.Context()
	check(t, s.Migrate(ctx), nil)
	item := task("order ' $1 ?")
	item.Payload = []byte{0, 255, 42, 0}
	item.Headers = map[string]string{"语言": "中文", "k": "a'b"}
	item.RunAt = item.RunAt.Add(999 * time.Nanosecond).In(time.FixedZone("local", 3600))
	created := create(t, s, item)
	if !created.RunAt.Equal(item.RunAt.Truncate(time.Microsecond)) || created.RunAt.Location() != time.UTC {
		t.Fatal(created)
	}
	check(t, db.Close(), nil)
	s, _ = d.open(t)
	got, err := s.Get(ctx, item.Namespace, item.Key)
	check(t, err, nil)
	if !reflect.DeepEqual(created, got) || !reflect.DeepEqual(got.Payload, item.Payload) || !reflect.DeepEqual(got.Headers, item.Headers) || !reflect.DeepEqual(got.Retry, item.Retry) {
		t.Fatal(created, got)
	}
	item.Key = "different"
	_, err = s.Create(ctx, item)
	check(t, err, scheduler.ErrAlreadyExists)
	c := claim(t, s, request())
	check(t, c.Lease.Fail(ctx, "bad\x00message"), nil)
	got, err = s.Get(ctx, item.Namespace, created.Key)
	check(t, err, nil)
	if got.LastError != "bad�message" {
		t.Fatal(got)
	}
}

func TestValidation(t *testing.T) {
	_, err := postgres.New(nil)
	check(t, err, scheduler.ErrInvalidOption)
	// No live server required for client-side validation.
	db := sql.OpenDB(pgdriver.NewConnector())
	defer db.Close()
	s, err := postgres.New(db)
	check(t, err, nil)
	ctx := t.Context()
	for _, key := range []string{"", " invalid", "a\x00b", "\xff"} {
		_, err = s.Create(ctx, task(key))
		check(t, err, scheduler.ErrInvalidTask)
		_, err = s.Get(ctx, "orders", key)
		check(t, err, scheduler.ErrInvalidTask)
	}
	item := task("key")
	item.Headers = map[string]string{"bad": "\x00"}
	_, err = s.Create(ctx, item)
	check(t, err, scheduler.ErrInvalidTask)
	_, err = s.List(ctx, "orders", scheduler.ListOptions{Limit: -1})
	check(t, err, scheduler.ErrInvalidList)
	_, err = s.List(ctx, "orders", scheduler.ListOptions{Cursor: "bad"})
	check(t, err, scheduler.ErrInvalidList)
	check(t, s.Reschedule(ctx, "orders", "key", time.Time{}), scheduler.ErrInvalidTask)
	r := request()
	r.Types = nil
	cs, err := s.ClaimDue(ctx, r)
	check(t, err, nil)
	if len(cs) != 0 {
		t.Fatal(cs)
	}
}

func TestBatchRollback(t *testing.T) {
	s, db := setup(t)
	ctx := t.Context()
	for _, key := range []string{"good", "broken"} {
		create(t, s, task(key))
	}
	_, err := db.ExecContext(ctx, `UPDATE wego_scheduler_tasks SET retry_policy='{}' WHERE task_key='broken'`)
	check(t, err, nil)
	r := request()
	r.Limit = 2
	cs, err := s.ClaimDue(ctx, r)
	check(t, err, scheduler.ErrInvalidStoreResult)
	if len(cs) != 0 {
		t.Fatal("returned partial batch")
	}
	got, err := s.Get(ctx, "orders", "good")
	check(t, err, nil)
	if got.Attempt != 0 || got.Status != scheduler.StatusPending {
		t.Fatal(got)
	}
}

func TestListAndTypes(t *testing.T) {
	s, db := setup(t)
	seed(t, db, 220)
	ctx := t.Context()
	o := scheduler.ListOptions{Limit: 300, Statuses: []scheduler.Status{scheduler.StatusRunning, scheduler.StatusPending}}
	p, err := s.List(ctx, "orders", o)
	check(t, err, nil)
	if len(p.Items) != 200 || p.NextCursor == "" || o.Statuses[0] != scheduler.StatusRunning {
		t.Fatal("incorrect page or mutated filters")
	}
	o.Cursor = p.NextCursor
	o.Limit = 0
	q, err := s.List(ctx, "orders", o)
	check(t, err, nil)
	if len(q.Items) != 20 || q.NextCursor != "" || q.Items[0].ID <= p.Items[199].ID {
		t.Fatal("wrong last page")
	}
	item := task("special")
	item.Type = "order's $1"
	create(t, s, item)
	r := request()
	r.Types = []string{item.Type, "another"}
	c := claim(t, s, r)
	if c.Task.ID != item.ID {
		t.Fatal(c.Task)
	}
	check(t, c.Lease.Complete(ctx), nil)
}
