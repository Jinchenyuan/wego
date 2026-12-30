package integration_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/integration/postgres"
	"github.com/Jinchenyuan/wego/integration/redis"
	"github.com/Jinchenyuan/wego/telemetry"
	goredis "github.com/redis/go-redis/v9"
	"github.com/uptrace/bun"
)

type testComponent string

func (c testComponent) Name() string              { return string(c) }
func (testComponent) Start(context.Context) error { return nil }

func TestComponentValidation(t *testing.T) {
	missing := errors.New("missing PostgreSQL resource")
	opts := []wego.Options{
		wego.WithComponentFactory(wego.ComponentFactory{
			Validate: func(has func(string) bool) error {
				if !has(postgres.ResourceName) {
					return missing
				}
				return nil
			},
			New: func(*wego.Mesa) (wego.Component, error) {
				t.Fatal("factory ran despite failed validation")
				return nil, nil
			},
		}),
		postgres.WithDSN("postgres://localhost/test"), postgres.WithDSN(""),
	}
	m, err := wego.New(opts...)
	if m != nil || !errors.Is(err, missing) || !errors.Is(wego.ValidateOptions(opts...), missing) {
		t.Fatalf("expected disabled PostgreSQL resource, got %v, %v", m, err)
	}
}

func TestDriverValidation(t *testing.T) {
	opts := []wego.Options{postgres.WithDSN("postgres://user:secret@localhost:invalid/db"), redis.WithConfig(redis.Config{Addr: "localhost:invalid", DB: -1})}
	_, err := wego.New(opts...)
	for _, e := range []error{wego.ValidateOptions(opts...), err} {
		var field *wego.ConfigError
		if !errors.As(e, &field) || strings.Contains(e.Error(), "secret") {
			t.Fatalf("expected sanitized configuration error, got %v", e)
		}
		for _, name := range []string{"postgres_dsn", "redis.addr", "redis.db"} {
			if !strings.Contains(e.Error(), name) {
				t.Fatalf("missing %s in %v", name, e)
			}
		}
	}
	if err := wego.ValidateOptions(postgres.WithDSN("postgres://localhost/test?sslmode=disable"), redis.WithConfig(redis.Config{Addr: "[::1]:6379"})); err != nil {
		t.Fatal(err)
	}
}

func TestComponentAssembly(t *testing.T) {
	db := &bun.DB{}
	client := goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:0"})
	defer client.Close()
	borrow := func(name string, value any) wego.Options {
		return wego.WithResource(wego.ResourceFactory{Name: name, Open: func(*telemetry.Runtime, *telemetry.Registry) (wego.Resource, error) {
			return wego.Resource{Value: value}, nil
		}})
	}
	component := func(name string) wego.Options {
		return wego.WithComponentFactory(wego.ComponentFactory{
			New: func(m *wego.Mesa) (wego.Component, error) {
				if postgres.MustDB(m) != db || redis.MustClient(m) != client {
					t.Fatal("resources unavailable during assembly")
				}
				return testComponent(name), nil
			},
		})
	}
	m, err := wego.New(
		component("events"), component("jobs"),
		borrow(redis.ResourceName, client), borrow(postgres.ResourceName, db),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown(t.Context())
	if redis.MustClient(m) != client || postgres.MustDB(m) != db || len(m.Components()) != 2 {
		t.Fatal("unexpected resource or component registration")
	}
	for _, name := range []string{"events", "jobs"} {
		if svc, ok := wego.GetComponentAs[testComponent](m, name); !ok || svc.Name() != name {
			t.Fatalf("missing component %s", name)
		}
	}
	if err := m.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := redis.Client(m); ok {
		t.Fatal("redis still attached")
	}
	if _, ok := postgres.DB(m); ok {
		t.Fatal("postgres still attached")
	}
}
