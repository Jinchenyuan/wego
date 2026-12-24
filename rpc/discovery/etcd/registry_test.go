package etcd

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc/discovery"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestRegistryConfigAndRecords(t *testing.T) {
	if _, err := New(nil); err == nil {
		t.Fatal("nil client")
	}
	for _, opt := range []Option{WithTTL(time.Second), WithTimeout(0)} {
		if _, err := New(&clientv3.Client{}, opt); err == nil {
			t.Fatal("invalid option")
		}
	}
	n := discovery.Instance{Service: "orders/v1", ID: "a/b", Address: "127.0.0.1:123"}
	data, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	k := key(n)
	if k != "/wego/rpc/v1/orders%2Fv1/a%2Fb" {
		t.Fatal(k)
	}
	items := map[string]discovery.Instance{}
	apply(items, n.Service, k, data, 1)
	if items[k] != n {
		t.Fatal(items)
	}
	for _, bad := range []struct {
		value []byte
		lease int64
	}{
		{data, 0}, {[]byte("{"), 1}, {[]byte(`{"service":"orders/v1","id":"other","address":"localhost:42"}`), 1},
	} {
		items[k] = n
		apply(items, n.Service, k, bad.value, bad.lease)
		if len(items) != 0 {
			t.Fatal(items)
		}
	}
}

func integration(t *testing.T) (*Registry, discovery.Instance) {
	t.Helper()
	endpoint := os.Getenv("WEGO_TEST_ETCD")
	if endpoint == "" {
		t.Skip("set WEGO_TEST_ETCD to a dedicated test endpoint")
	}
	cli, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	r, err := New(cli, WithTTL(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return r, discovery.Instance{Service: "check/" + rand.Text(), ID: "a/b", Address: "127.0.0.1:5555"}
}

func TestEtcdLeaseOwnership(t *testing.T) {
	r, n := integration(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	h, err := r.Register(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close(ctx)
	if _, err := r.Register(ctx, n); !errors.Is(err, discovery.ErrConflict) {
		t.Fatal(err)
	}
	lease := func() clientv3.LeaseID {
		t.Helper()
		resp, err := r.client.Get(ctx, key(n))
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.Kvs) == 0 {
			return 0
		}
		return clientv3.LeaseID(resp.Kvs[0].Lease)
	}
	if err := h.(*registration).Check(ctx); err != nil {
		t.Fatal(err)
	}
	id := lease()
	time.Sleep(4 * time.Second)
	if id == 0 || lease() != id || h.Err() != nil {
		t.Fatalf("lease not renewed: %v", h.Err())
	}
	if _, err := r.client.Revoke(ctx, id); err != nil {
		t.Fatal(err)
	}
	for lease() == 0 && ctx.Err() == nil {
		time.Sleep(25 * time.Millisecond)
	}
	if next := lease(); next == 0 || next == id {
		t.Fatal("no replacement lease", next)
	}
	other, err := r.client.Grant(ctx, 15)
	if err != nil {
		t.Fatal(err)
	}
	defer r.client.Revoke(ctx, other.ID)
	data, _ := json.Marshal(n)
	if _, err := r.client.Put(ctx, key(n), string(data), clientv3.WithLease(other.ID)); err != nil {
		t.Fatal(err)
	}
	if err := h.(*registration).Check(ctx); !errors.Is(err, discovery.ErrConflict) {
		t.Fatal(err)
	}
	for !errors.Is(h.Err(), discovery.ErrConflict) && ctx.Err() == nil {
		time.Sleep(25 * time.Millisecond)
	}
	if h.Err() != discovery.ErrConflict {
		t.Fatal(h.Err())
	}
	if err := h.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if lease() != other.ID {
		t.Fatal("old owner removed competing registration")
	}
}

func TestEtcdSnapshotWatchGap(t *testing.T) {
	r, n := integration(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	events := make(chan []discovery.Instance)
	done := make(chan error, 1)
	resume := make(chan struct{})
	go func() {
		done <- r.Watch(ctx, n.Service, func(ns []discovery.Instance) {
			select {
			case events <- ns:
			case <-ctx.Done():
			}
			select {
			case <-resume:
			case <-ctx.Done():
			}
		})
	}()
	expect := func(want ...discovery.Instance) {
		t.Helper()
		select {
		case got := <-events:
			if !slices.Equal(got, want) {
				t.Fatalf("got %v want %v", got, want)
			}
		case err := <-done:
			t.Fatal("watch ended", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	expect()
	// Change membership after the first Get but before the watch opens.
	h, err := r.Register(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close(ctx)
	close(resume)
	expect(n)
	if err := h.Close(ctx); err != nil {
		t.Fatal(err)
	}
	expect()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestEtcdProviderDisconnect(t *testing.T) {
	observer, n := integration(t)
	cli, err := clientv3.New(clientv3.Config{Endpoints: observer.client.Endpoints(), DialTimeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := New(cli, WithTTL(3*time.Second))
	if err != nil {
		cli.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	reg, err := writer.Register(ctx, n)
	if err != nil {
		cli.Close()
		t.Fatal(err)
	}
	// Disconnect the provider before it can withdraw the key. The independent
	// observer must first see the live registration, then its TTL expiration.
	if err := cli.Close(); err != nil {
		t.Fatal(err)
	}
	seen, expired := false, false
	err = observer.Watch(ctx, n.Service, func(ns []discovery.Instance) {
		if !seen {
			if !slices.Equal(ns, []discovery.Instance{n}) {
				t.Fatalf("missing initial registration: %v", ns)
			}
			seen = true
		} else if len(ns) == 0 {
			expired = true
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || !expired || reg.Err() != discovery.ErrClosed {
		t.Fatal(err, expired, reg.Err())
	}
}
