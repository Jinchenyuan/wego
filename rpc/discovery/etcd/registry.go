// Package etcd provides lease-backed instance registration and revisioned
// discovery for Wego RPC.
package etcd

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/rpc/discovery"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
)

var _ discovery.Registry = (*Registry)(nil)
var _ discovery.Resolver = (*Registry)(nil)

const prefix = "/wego/rpc/v1/"

func servicePrefix(service string) string { return prefix + url.PathEscape(service) + "/" }
func key(n discovery.Instance) string     { return servicePrefix(n.Service) + url.PathEscape(n.ID) }

// Registry borrows its client. Close all service clients and servers before
// closing the shared etcd connection.
type Registry struct {
	client       *clientv3.Client
	ttl, timeout time.Duration
}

type Option func(*Registry)

// WithTTL sets the registration lease lifetime, rounded up to whole seconds.
func WithTTL(ttl time.Duration) Option { return func(r *Registry) { r.ttl = ttl } }

// WithTimeout bounds a registry operation, including the initial snapshot.
func WithTimeout(timeout time.Duration) Option { return func(r *Registry) { r.timeout = timeout } }

func New(client *clientv3.Client, opts ...Option) (*Registry, error) {
	r := &Registry{client: client, ttl: 15 * time.Second, timeout: 3 * time.Second}
	for _, opt := range opts {
		opt(r)
	}
	if client == nil || r.ttl < 3*time.Second || r.timeout <= 0 {
		return nil, errors.New("rpc etcd: require client, TTL >= 3s and positive operation timeout")
	}
	return r, nil
}

type registration struct {
	registry   *Registry
	key, value string
	lease      clientv3.LeaseID // written under mu by the renewal goroutine
	cancel     context.CancelFunc
	done       chan struct{}
	closeErr   error

	mu  sync.Mutex
	err error
}

func (r *Registry) Register(parent context.Context, n discovery.Instance) (discovery.Registration, error) {
	if err := n.Validate(); err != nil {
		return nil, err
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(n)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	h := &registration{registry: r, key: key(n), value: string(data), cancel: cancel, done: make(chan struct{})}
	stop := context.AfterFunc(r.client.Ctx(), cancel)
	if err := h.claim(ctx); err != nil {
		stop()
		cancel()
		return nil, err
	}
	go func() {
		defer stop()
		defer cancel()
		h.run(ctx)
	}()
	return h, nil
}

// claim never overwrites an existing key, including after lease loss.
func (h *registration) claim(parent context.Context) error {
	r := h.registry
	ctx, cancel := context.WithTimeout(parent, r.timeout)
	defer cancel()
	lease, err := r.client.Grant(ctx, int64((r.ttl-1)/time.Second)+1)
	if err != nil {
		return err
	}
	resp, err := r.client.Txn(ctx).
		If(clientv3.Compare(clientv3.Version(h.key), "=", 0)).
		Then(clientv3.OpPut(h.key, h.value, clientv3.WithLease(lease.ID))).Commit()
	if err == nil && resp.Succeeded {
		h.mu.Lock()
		h.lease = lease.ID
		h.mu.Unlock()
		return nil
	}
	// A timed-out commit may have succeeded. Only revoke our own lease.
	_ = r.revoke(lease.ID)
	if err != nil {
		return err
	}
	return discovery.ErrConflict
}

func (r *Registry) revoke(id clientv3.LeaseID) error {
	if r.client.Ctx().Err() != nil {
		return r.client.Ctx().Err()
	}
	ctx, cancel := context.WithTimeout(r.client.Ctx(), r.timeout)
	defer cancel()
	_, err := r.client.Revoke(ctx, id)
	if errors.Is(err, rpctypes.ErrLeaseNotFound) {
		return nil
	}
	return err
}

// Verify ownership independently of lease health. A key can be removed or
// replaced while its old lease is still renewable.
func (h *registration) renew(parent context.Context) error {
	r := h.registry
	ctx, cancel := context.WithTimeout(parent, min(r.timeout, r.ttl/3))
	defer cancel()
	resp, err := r.client.Get(ctx, h.key)
	if err != nil {
		return err
	}
	if len(resp.Kvs) == 0 {
		old := h.lease
		if err := h.claim(parent); err != nil {
			return err
		}
		_ = r.revoke(old)
		return nil
	}
	kv := resp.Kvs[0]
	if kv.Lease != int64(h.lease) || string(kv.Value) != h.value {
		return discovery.ErrConflict
	}
	_, err = r.client.KeepAliveOnce(ctx, h.lease)
	return err
}

func (h *registration) run(ctx context.Context) {
	defer close(h.done)
	delay := h.registry.ttl / 3
	retry := 100 * time.Millisecond
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-time.After(delay):
			err := h.renew(ctx)
			h.mu.Lock()
			h.err = err
			h.mu.Unlock()
			if errors.Is(err, discovery.ErrConflict) {
				h.closeErr = h.registry.revoke(h.lease)
				return
			}
			if err == nil {
				delay = h.registry.ttl / 3
				retry = 100 * time.Millisecond
			} else {
				delay = retry
				retry = min(2*retry, time.Second)
			}
		}
	}
	h.mu.Lock()
	h.err = discovery.ErrClosed
	h.mu.Unlock()
	h.closeErr = h.registry.revoke(h.lease)
}

func (h *registration) Err() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

func (h *registration) Close(ctx context.Context) error {
	h.cancel()
	select {
	case <-h.done:
		return h.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Check verifies that the key is still held by this lease. A replacement
// with the same ID and address must not make the previous owner ready.
func (h *registration) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, h.registry.timeout)
	defer cancel()
	resp, err := h.registry.client.Get(ctx, h.key)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return h.err
	}
	if len(resp.Kvs) != 1 {
		return discovery.ErrUnavailable
	}
	kv := resp.Kvs[0]
	if kv.Lease != int64(h.lease) || string(kv.Value) != h.value {
		return discovery.ErrConflict
	}
	return nil
}
