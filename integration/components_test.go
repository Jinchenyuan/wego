package integration_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/integration/postgres"
	mesapubsub "github.com/Jinchenyuan/wego/integration/pubsub"
	"github.com/Jinchenyuan/wego/integration/redis"
	mesareminder "github.com/Jinchenyuan/wego/integration/reminder"
	"github.com/Jinchenyuan/wego/pubsub"
	"github.com/Jinchenyuan/wego/reminder"
	"github.com/Jinchenyuan/wego/telemetry"
	goredis "github.com/redis/go-redis/v9"
	"github.com/uptrace/bun"
)

func TestComponentValidation(t *testing.T) {
	var notifier reminder.NotifierFunc
	opts := []wego.Options{
		mesapubsub.WithConfig(mesapubsub.Config{Options: []pubsub.Option{nil}}),
		mesareminder.WithConfig(mesareminder.Config{Notifier: notifier, DispatchConcurrency: -1, Options: []reminder.Option{nil}}),
		postgres.WithDSN("postgres://localhost/test"), postgres.WithDSN(""),
		redis.WithConfig(redis.Config{Addr: "localhost:6379"}), redis.WithConfig(redis.Config{}),
	}
	m, err := wego.New(opts...)
	if m != nil {
		t.Fatal("created invalid runtime")
	}
	for _, e := range []error{wego.ValidateOptions(opts...), err} {
		for _, want := range []error{pubsub.ErrRedisNotConfigured, mesareminder.ErrDBNotConfigured, mesareminder.ErrNotifierNotConfigured} {
			if !errors.Is(e, want) {
				t.Fatalf("missing %v in %v", want, e)
			}
		}
		for _, field := range []string{"components.reminder.dispatch_concurrency", "components.reminder.options", "components.pubsub.options"} {
			if !strings.Contains(e.Error(), field) {
				t.Fatalf("missing %s in %v", field, e)
			}
		}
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
	notify := reminder.NotifierFunc(func(context.Context, *reminder.Reminder) error { return nil })
	m, err := wego.New(
		mesapubsub.WithConfig(mesapubsub.Config{}),
		mesareminder.WithConfig(mesareminder.Config{Notifier: notify}),
		mesapubsub.WithConfig(mesapubsub.Config{Name: "events", Options: []pubsub.Option{pubsub.WithName("fallback")}}),
		mesareminder.WithConfig(mesareminder.Config{Notifier: notify, Options: []reminder.Option{reminder.WithName("jobs")}}),
		borrow(redis.ResourceName, client), borrow(postgres.ResourceName, db),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown(t.Context())
	if redis.MustClient(m) != client || postgres.MustDB(m) != db || len(m.Components()) != 4 {
		t.Fatal("unexpected resource or component registration")
	}
	if svc, ok := mesapubsub.Get(m); !ok || svc != mesapubsub.MustGet(m) || svc.Name() != "pubsub" {
		t.Fatal("missing default pubsub")
	}
	if svc, ok := mesareminder.Get(m); !ok || svc != mesareminder.MustGet(m) || svc.Name() != "reminder" {
		t.Fatal("missing default reminder")
	}
	if mesapubsub.MustGet(m, "events").Name() != "events" || mesareminder.MustGet(m, "jobs").Name() != "jobs" {
		t.Fatal("custom component names ignored")
	}
	if _, ok := mesapubsub.Get(m, "jobs"); ok {
		t.Fatal("accepted wrong service type")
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
