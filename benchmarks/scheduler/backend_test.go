// Package schedulerbench exercises Scheduler through its public API.
package schedulerbench

import (
	"context"
	"crypto/rand"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/memory"
	"github.com/Jinchenyuan/wego/scheduler/store/postgres"
	"github.com/uptrace/bun/driver/pgdriver"
)

const namespace = "orders"

var backends = []string{"Memory", "Postgres"}

func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type backend struct {
	scheduler.Store
	scheduler.StatsProvider
	db     *sql.DB
	schema string
}

func (b backend) pool() sql.DBStats {
	if b.db == nil {
		return sql.DBStats{}
	}
	return b.db.Stats()
}

func open(t testing.TB, name string, opts ...memory.Option) backend {
	t.Helper()
	if name == "Memory" {
		s, err := memory.New(opts...)
		check(t, err)
		t.Cleanup(func() { check(t, s.Close(context.Background())) })
		return backend{Store: s, StatsProvider: s}
	}
	dsn := os.Getenv("WEGO_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("set WEGO_POSTGRES_TEST_DSN to a dedicated test database")
	}
	return isolated(t, dsn)
}

// Never reuse an application's schema, including on new pool connections.
func isolated(t testing.TB, dsn string) backend {
	t.Helper()
	schema := "scheduler_bench_" + strings.ToLower(rand.Text())
	admin := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn)))
	defer admin.Close()
	_, err := admin.ExecContext(t.Context(), "CREATE SCHEMA "+schema)
	check(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		db := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn)))
		defer db.Close()
		_, err := db.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		check(t, err)
	})
	b := connect(t, dsn, schema)
	check(t, b.Store.(*postgres.Store).Migrate(t.Context()))
	return b
}

func connect(t testing.TB, dsn, schema string) backend {
	db := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn), pgdriver.WithConnParams(map[string]any{"search_path": schema})))
	db.SetMaxOpenConns(32)
	db.SetMaxIdleConns(16)
	t.Cleanup(func() { check(t, db.Close()) })
	s, err := postgres.New(db)
	check(t, err)
	return backend{Store: s, StatsProvider: s, db: db, schema: schema}
}

func service(t testing.TB, store scheduler.Store, workers int, opts ...scheduler.Option) *scheduler.Service {
	t.Helper()
	defaults := []scheduler.Option{scheduler.WithStore(store), scheduler.WithNamespace(namespace), scheduler.WithConcurrency(workers), scheduler.WithPollInterval(5 * time.Millisecond),
		scheduler.WithErrorHandler(func(e scheduler.RuntimeError) {
			if e.Operation != "handle" {
				t.Error(e)
			}
		})}
	s, err := scheduler.New(append(defaults, opts...)...)
	check(t, err)
	return s
}

func start(t testing.TB, s *scheduler.Service) {
	t.Helper()
	check(t, s.Start(t.Context()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		check(t, s.Stop(ctx))
	})
}

func waitFor(t testing.TB, timeout time.Duration, ready func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatal("condition timed out", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func drained(t testing.TB, b backend) {
	t.Helper()
	stats, err := b.StoreStats(t.Context(), namespace)
	check(t, err)
	if stats != (scheduler.StoreStats{}) {
		t.Fatal("active tasks after drain", stats)
	}
	// database/sql can still be completing a canceled poll's rollback.
	waitFor(t, time.Second, func() bool { return b.pool().InUse == 0 })
}

// Read after drain, so pagination sees a stable set. Discard verified keys to
// detect both missing and repeated rows without retaining another ID index.
func verifyIDs(t testing.TB, b backend, ids map[string]string, attempts, failures int, status scheduler.Status) {
	t.Helper()
	verify := func(item scheduler.Task) {
		if item.ID == "" || ids[item.Key] != item.ID || item.Status != status || item.Attempt != attempts || item.FailureCount != failures {
			t.Fatalf("unexpected task %s %s %s %d/%d", item.Key, item.ID, item.Status, item.Attempt, item.FailureCount)
		}
		delete(ids, item.Key)
	}
	if b.db == nil {
		// A page of Memory.List scans the whole namespace. Avoid profiling
		// repeated full scans during the untimed verification pass.
		for key := range ids {
			item, err := b.Get(t.Context(), namespace, key)
			check(t, err)
			verify(*item)
		}
		if len(ids) > 0 {
			t.Fatal("missing tasks", len(ids))
		}
		return
	}
	opts := scheduler.ListOptions{Limit: 200}
	for {
		page, err := b.List(t.Context(), namespace, opts)
		check(t, err)
		for _, item := range page.Items {
			verify(item)
		}
		if page.NextCursor == "" {
			break
		}
		opts.Cursor = page.NextCursor
	}
	if len(ids) > 0 {
		t.Fatal("missing tasks", len(ids))
	}
}
