package micro

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"go-micro.dev/v5/registry"
)

type blockedLookup struct {
	registry.Registry
	calls   atomic.Int32
	release chan struct{}
}

func (r *blockedLookup) GetService(string, ...registry.GetOption) ([]*registry.Service, error) {
	r.calls.Add(1)
	<-r.release
	return nil, errors.New("private registry details")
}

func TestRPCRegistrationBlocked(t *testing.T) {
	reg := &blockedLookup{Registry: registry.NewMemoryRegistry(), release: make(chan struct{})}
	s := NewMicroServer(WithRegistry(reg), WithServiceScheme(ServiceScheme{Name: "probe"}))
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(context.Background())
	for range 2 {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		err := s.CheckRegistration(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			close(reg.release)
			t.Fatalf("blocked lookup: %v", err)
		}
	}
	close(reg.release)
	if reg.calls.Load() != 1 {
		t.Fatalf("started %d blocked lookups", reg.calls.Load())
	}
	// The first lookup retains its expired context until it completes.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for ctx.Err() == nil {
		err := s.CheckRegistration(ctx)
		if errors.Is(err, errLookup) {
			return
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unexpected public error: %v", err)
		}
	}
	t.Fatal("registry probe did not recover")
}
