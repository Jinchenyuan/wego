//go:build integration

package integration_test

import (
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/integration/postgres"
	"github.com/Jinchenyuan/wego/integration/redis"
)

func TestMesaPostgresResource(t *testing.T) {
	dsn := os.Getenv("WEGO_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("set WEGO_POSTGRES_TEST_DSN to an isolated PostgreSQL database")
	}
	m, err := wego.New(postgres.WithDSN(dsn))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown(t.Context())
	db := postgres.MustDB(m)
	requireProbe(t, m, postgres.ResourceName)
	if got := db.DB.Stats().MaxOpenConnections; got != 50 {
		t.Fatalf("max open connections = %d", got)
	}
	if _, err := db.ExecContext(t.Context(), "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	requireResourceMetric(t, m, "wego_postgres_queries_total")
	if err := m.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := postgres.DB(m); ok || db.PingContext(t.Context()) == nil {
		t.Fatal("PostgreSQL pool still available after shutdown")
	}
}

func TestMesaRedisResource(t *testing.T) {
	addr := os.Getenv("WEGO_REDIS_TEST_ADDR")
	if addr == "" {
		t.Skip("set WEGO_REDIS_TEST_ADDR to an isolated Redis instance")
	}
	cfg := redis.Config{Addr: addr, Password: os.Getenv("WEGO_REDIS_TEST_PASSWORD"), DB: 15}
	if raw := os.Getenv("WEGO_REDIS_TEST_DB"); raw != "" {
		db, err := strconv.Atoi(raw)
		if err != nil {
			t.Fatalf("invalid WEGO_REDIS_TEST_DB: %v", err)
		}
		cfg.DB = db
	}
	m, err := wego.New(redis.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown(t.Context())
	client := redis.MustClient(m)
	requireProbe(t, m, redis.ResourceName)
	opts := client.Options()
	if opts.Addr != addr || opts.DB != cfg.DB || opts.PoolSize != 50 || opts.MinIdleConns != 10 ||
		opts.DialTimeout != 5*time.Second || opts.ReadTimeout != 3*time.Second || opts.WriteTimeout != 3*time.Second {
		t.Fatal("unexpected Redis settings")
	}
	requireResourceMetric(t, m, "wego_redis_commands_total")
	if err := m.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := redis.Client(m); ok || client.Ping(t.Context()).Err() == nil {
		t.Fatal("Redis client still available after shutdown")
	}
}

func requireResourceMetric(t *testing.T, m *wego.Mesa, metric string) {
	t.Helper()
	w := httptest.NewRecorder()
	m.Metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if !strings.Contains(w.Body.String(), metric+"{") {
		t.Fatalf("missing %s metric", metric)
	}
}

func requireProbe(t *testing.T, m *wego.Mesa, name string) {
	t.Helper()
	if checks := m.Readiness(t.Context()).Checks; len(checks) != 1 || !checks[name].OK {
		t.Fatalf("unexpected health checks: %+v", checks)
	}
}
