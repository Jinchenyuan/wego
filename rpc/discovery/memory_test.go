package discovery

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestInstance(t *testing.T) {
	n := Instance{Service: "svc/v2", ID: "a", Address: "[::1]:1234"}
	if err := n.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", ".", "..", "white space", "\x00", "\xff"} {
		if ValidName(name) {
			t.Errorf("accepted name %q", name)
		}
	}
	for _, addr := range []string{"", ":80", "a:0", "host:65536", "host:abc", "0.0.0.0:1", "[::]:22", "a/b:123", "tcp://host:80"} {
		n.Address = addr
		if n.Validate() != ErrInvalidInstance {
			t.Errorf("accepted address %q", addr)
		}
	}
}

func TestMemoryMembership(t *testing.T) {
	var r Memory
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan []Instance, 4)
	done := make(chan error, 1)
	go func() { done <- r.Watch(ctx, "svc", func(ns []Instance) { events <- ns }) }()
	expect := func(want ...Instance) {
		t.Helper()
		select {
		case ns := <-events:
			if !slices.Equal(ns, want) {
				t.Fatalf("got %v, want %v", ns, want)
			}
		case <-time.After(time.Second):
			t.Fatal("missing snapshot")
		}
	}
	expect()
	n := Instance{Service: "svc", ID: "1", Address: "localhost:1234"}
	life, end := context.WithCancel(ctx)
	defer end()
	h, err := r.Register(life, n)
	if err != nil {
		t.Fatal(err)
	}
	expect(n)
	if _, err := r.Register(ctx, n); err != ErrConflict {
		t.Fatal(err)
	}
	end()
	expect()
	if h.Err() != ErrClosed {
		t.Fatal(h.Err())
	}
	n.Address = "localhost:4321"
	replacement, err := r.Register(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	expect(n)
	if h.Close(ctx) != nil || replacement.Err() != nil {
		t.Fatal("old owner affected replacement")
	}
	if err := replacement.Close(ctx); err != nil {
		t.Fatal(err)
	}
	expect()
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatal(err)
	}
	if _, err := r.Register(ctx, n); err != context.Canceled {
		t.Fatal(err)
	}
	if len(r.services) != 0 {
		t.Fatal("retained empty service")
	}
}
