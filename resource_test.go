package wego

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Jinchenyuan/wego/telemetry"
)

func TestResourcePreflight(t *testing.T) {
	for _, name := range []string{" ", "etcd", "rpc", "rpc.2"} {
		err := ValidateOptions(WithResource(ResourceFactory{Name: name, Open: func(*telemetry.Runtime, *telemetry.Registry) (Resource, error) { return Resource{}, nil }}))
		var field *ConfigError
		if !errors.As(err, &field) || field.Field != "resources.name" {
			t.Fatalf("name %q: %v", name, err)
		}
	}
	for _, opt := range []Options{nil, WithResource(ResourceFactory{Name: "cache"}), WithComponentFactory(ComponentFactory{})} {
		if ValidateOptions(opt) == nil {
			t.Fatal("accepted incomplete option")
		}
	}
	badResource, badComponent := errors.New("bad resource"), errors.New("bad component")
	opts := []Options{
		WithComponentFactory(ComponentFactory{
			Validate: func(has func(string) bool) error {
				if !has("pool") || has("unused") {
					t.Error("validation did not see final resources")
				}
				return badComponent
			},
			New: func(*Mesa) (Component, error) { t.Fatal("unexpected component build"); return nil, nil },
		}),
		WithResource(ResourceFactory{Name: " pool ", Validate: func() error { return badResource }, Open: func(*telemetry.Runtime, *telemetry.Registry) (Resource, error) {
			t.Fatal("unexpected open")
			return Resource{}, nil
		}}),
		WithResource(ResourceFactory{Name: "unused"}),
		WithResource(ResourceFactory{Name: "unused", Disabled: true}),
	}
	prev := GetGlobalMesa()
	preflight := ValidateOptions(opts...)
	m, err := New(opts...)
	for _, e := range []error{preflight, err} {
		if !errors.Is(e, badResource) || !errors.Is(e, badComponent) {
			t.Fatalf("validation: %v", e)
		}
	}
	if m != nil || GetGlobalMesa() != prev {
		t.Fatal("published invalid runtime")
	}
}

func TestResourceRollback(t *testing.T) {
	openErr, closeErr := errors.New("open failed"), errors.New("close failed")
	for _, mode := range []string{"partial", "nil", "duplicate", "build"} {
		t.Run(mode, func(t *testing.T) {
			var closed []string
			resource := func(name string) Options {
				return WithResource(ResourceFactory{Name: name, Open: func(*telemetry.Runtime, *telemetry.Registry) (Resource, error) {
					r := Resource{Value: name, Close: func() error { closed = append(closed, name); return closeErr }}
					if name == "second" {
						switch mode {
						case "partial":
							return r, openErr
						case "nil":
							r.Value = (*int)(nil)
						}
					}
					return r, nil
				}})
			}
			factory := WithComponentFactory(ComponentFactory{New: func(*Mesa) (Component, error) {
				if mode == "build" {
					return nil, openErr
				}
				if mode != "duplicate" {
					t.Fatal("component built with invalid resource")
				}
				return &testComponent{}, nil
			}})
			prev := GetGlobalMesa()
			m, err := New(resource("first"), resource("second"), factory, factory)
			if m != nil || GetGlobalMesa() != prev || !errors.Is(err, closeErr) || !slices.Equal(closed, []string{"second", "first"}) {
				t.Fatalf("rollback: %v, closed %v", err, closed)
			}
			if mode == "duplicate" && !errors.Is(err, ErrComponentExists) || (mode == "partial" || mode == "build") && !errors.Is(err, openErr) {
				t.Fatalf("lost initialization error: %v", err)
			}
		})
	}
}

func TestResourceLifetime(t *testing.T) {
	var stopped []string
	probing, resume := make(chan struct{}), make(chan struct{})
	var owner *Mesa
	m, err := New(
		WithResource(ResourceFactory{Name: "pool"}),
		WithComponentFactory(ComponentFactory{New: func(m *Mesa) (Component, error) {
			owner = m
			if MustGetResourceAs[int](m, " pool ") != 42 {
				t.Error("wrong handle")
			}
			return &recordedItem{name: "worker", stopped: &stopped}, nil
		}}),
		WithResource(ResourceFactory{Name: "pool", Open: func(rt *telemetry.Runtime, metrics *telemetry.Registry) (Resource, error) {
			if rt == nil || metrics == nil {
				t.Error("missing telemetry")
			}
			return Resource{Value: 42, Check: func(ctx context.Context) error {
				close(probing)
				select {
				case <-resume:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}, Close: func() error {
				if _, ok := GetResourceAs[int](owner, "pool"); ok {
					t.Error("still attached during close")
				}
				stopped = append(stopped, "pool")
				return nil
			}}, nil
		}}),
		WithResource(ResourceFactory{Name: "unprobed", Open: func(*telemetry.Runtime, *telemetry.Registry) (Resource, error) { return Resource{Value: true}, nil }}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := GetResourceAs[string](m, "pool"); ok {
		t.Fatal("accepted wrong handle type")
	}
	done := runMesa(t, m)
	status := make(chan HealthStatus, 1)
	go func() { status <- m.Readiness(t.Context()) }()
	select {
	case <-probing:
	case <-done:
		t.Fatal("probe never started")
	}
	err = m.Shutdown(t.Context())
	close(resume)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := <-status; got.OK || len(got.Checks) != 1 || !got.Checks["pool"].OK {
		t.Fatalf("readiness: %+v", got)
	}
	if !slices.Equal(stopped, []string{"worker", "pool"}) || len(m.Readiness(t.Context()).Checks) != 0 {
		t.Fatalf("after shutdown: %v", stopped)
	}
}

func TestReadinessDuringForcedStop(t *testing.T) {
	calls := 0
	m, err := New(WithResource(ResourceFactory{Name: "db", Open: func(*telemetry.Runtime, *telemetry.Registry) (Resource, error) {
		return Resource{Value: 1, Check: func(context.Context) error {
			calls++
			return errors.New("private connection details")
		}}, nil
	}}))
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	defer close(release)
	if err := m.RegisterComponent(&shutdownProbe{"worker", func(context.Context) error { <-release; return nil }}); err != nil {
		t.Fatal(err)
	}
	done := runMesa(t, m)
	status := m.Readiness(t.Context())
	if status.OK || status.Checks["db"].Error != "resource unavailable" || !m.Liveness().OK {
		t.Fatal(status)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	status = m.Readiness(t.Context())
	if status.State != StateStopping || status.OK || m.Liveness().OK || calls != 1 || len(status.Checks) != 0 {
		t.Fatalf("checks=%d status=%+v", calls, status)
	}
	release <- struct{}{}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestFailedAssemblyFinalizesMesa(t *testing.T) {
	buildErr, closeErr := errors.New("build failed"), errors.New("close failed")
	var captured *Mesa
	var calls int
	m, err := New(WithComponentFactory(ComponentFactory{New: func(m *Mesa) (Component, error) {
		captured = m
		if err := m.OnCleanup(func() error {
			calls++
			if err := m.OnCleanup(func() error { return nil }); !errors.Is(err, ErrRuntimeStarted) {
				t.Errorf("accepted cleanup during rollback: %v", err)
			}
			return closeErr
		}); err != nil {
			t.Fatal(err)
		}
		return nil, buildErr
	}}))
	if m != nil || !errors.Is(err, buildErr) || !errors.Is(err, closeErr) {
		t.Fatalf("New: %v", err)
	}
	if captured.State() != StateStopped {
		t.Fatalf("failed runtime state %s", captured.State())
	}
	if err := captured.Shutdown(t.Context()); !errors.Is(err, closeErr) || calls != 1 {
		t.Fatalf("Shutdown: %v, calls=%d", err, calls)
	}
}
