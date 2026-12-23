package etcd

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go-micro.dev/v5/registry"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/client/v3/concurrency"
)

// Registry borrows the controller's client. Ctl.Close ends all watches
// and keepalives, including those left behind by a failed startup.
func (c *Ctl) Registry() registry.Registry {
	return &serviceRegistry{
		client:        c.client,
		opts:          *registry.NewOptions(registry.Addrs(c.client.Endpoints()...), registry.Timeout(5*time.Second)),
		registrations: make(map[string]registration),
	}
}

type registration struct {
	ttl      time.Duration
	session  *concurrency.Session
	revision int64
}

type serviceRegistry struct {
	client *clientv3.Client
	optsMu sync.RWMutex
	opts   registry.Options
	// Serialize changes to the registrations owned by this instance. Lookups and
	// watches do not need this lock.
	mu            sync.Mutex
	registrations map[string]registration
}

func (r *serviceRegistry) String() string { return "etcd" }

func (r *serviceRegistry) Options() registry.Options {
	r.optsMu.RLock()
	defer r.optsMu.RUnlock()
	return r.opts
}

func (r *serviceRegistry) Init(opts ...registry.Option) error {
	r.optsMu.Lock()
	defer r.optsMu.Unlock()
	o := r.opts
	for _, opt := range opts {
		opt(&o)
	}
	if o.Secure || o.TLSConfig != nil || !slices.Equal(o.Addrs, r.client.Endpoints()) {
		return errors.New("configure etcd connection settings on the owning controller")
	}
	r.opts = o
	return nil
}

func (r *serviceRegistry) operation(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = r.client.Ctx()
	}
	return context.WithTimeout(ctx, r.Options().Timeout)
}

// Keep the go-micro v5.19.1 key layout and one JSON service per node.
const registryPrefix = "/micro/registry/"

func servicePrefix(name string) string {
	return registryPrefix + strings.ReplaceAll(name, "/", "-") + "/"
}

func nodeKey(name, id string) string {
	return servicePrefix(name) + strings.ReplaceAll(id, "/", "-")
}

func (r *serviceRegistry) Register(s *registry.Service, opts ...registry.RegisterOption) error {
	if len(s.Nodes) == 0 {
		return errors.New("missing registry node")
	}
	var o registry.RegisterOptions
	for _, opt := range opts {
		opt(&o)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, node := range s.Nodes {
		single := *s
		single.Nodes = []*registry.Node{node}
		data, err := json.Marshal(&single)
		if err != nil {
			return err
		}
		if err := r.put(o, nodeKey(s.Name, node.Id), string(data)); err != nil {
			return err
		}
	}
	return nil
}

func (r *serviceRegistry) put(o registry.RegisterOptions, key, value string) error {
	ctx, cancel := r.operation(o.Context)
	defer cancel()
	old := r.registrations[key]
	var session *concurrency.Session
	if o.TTL > 0 {
		if old.session != nil && old.ttl == o.TTL && old.session.Ctx().Err() == nil {
			session = old.session
		} else {
			// Bound Grant by the operation deadline. KeepAlive belongs to
			// the shared client, not the short-lived Register context.
			lease, err := r.client.Grant(ctx, max(1, int64(o.TTL/time.Second)))
			if err != nil {
				return err
			}
			session, err = concurrency.NewSession(r.client, concurrency.WithLease(lease.ID))
			if err != nil {
				_, _ = r.client.Revoke(ctx, lease.ID)
				return err
			}
		}
	}
	var options []clientv3.OpOption
	if session != nil {
		options = append(options, clientv3.WithLease(session.Lease()))
	}
	resp, err := r.client.Put(ctx, key, value, options...)
	if err != nil {
		if session != nil && session != old.session {
			_ = r.revoke(ctx, session)
		}
		return err
	}
	if old.session != nil && old.session != session {
		_ = r.revoke(ctx, old.session)
	}
	r.registrations[key] = registration{ttl: o.TTL, session: session, revision: resp.Header.Revision}
	return nil
}

func (r *serviceRegistry) revoke(ctx context.Context, s *concurrency.Session) error {
	s.Orphan()
	_, err := r.client.Revoke(ctx, s.Lease())
	return err
}

func (r *serviceRegistry) Deregister(s *registry.Service, opts ...registry.DeregisterOption) error {
	if len(s.Nodes) == 0 {
		return errors.New("missing registry node")
	}
	var o registry.DeregisterOptions
	for _, opt := range opts {
		opt(&o)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx, cancel := r.operation(o.Context)
	defer cancel()
	var result error
	for _, node := range s.Nodes {
		key := nodeKey(s.Name, node.Id)
		entry, ok := r.registrations[key]
		if !ok {
			continue
		}
		// Another instance may have claimed the same explicit ID. Only
		// remove our own lease or the exact revision we wrote without TTL.
		var err error
		if entry.session != nil {
			err = r.revoke(ctx, entry.session)
		} else {
			_, err = r.client.Txn(ctx).
				If(clientv3.Compare(clientv3.ModRevision(key), "=", entry.revision)).
				Then(clientv3.OpDelete(key)).Commit()
		}
		if err == nil {
			delete(r.registrations, key)
		}
		result = errors.Join(result, err)
	}
	return result
}

func (r *serviceRegistry) GetService(name string, opts ...registry.GetOption) ([]*registry.Service, error) {
	var o registry.GetOptions
	for _, opt := range opts {
		opt(&o)
	}
	services, err := r.lookup(o.Context, servicePrefix(name))
	if err == nil && len(services) == 0 {
		return nil, registry.ErrNotFound
	}
	return services, err
}

func (r *serviceRegistry) ListServices(opts ...registry.ListOption) ([]*registry.Service, error) {
	var o registry.ListOptions
	for _, opt := range opts {
		opt(&o)
	}
	return r.lookup(o.Context, registryPrefix)
}

func (r *serviceRegistry) lookup(parent context.Context, prefix string) ([]*registry.Service, error) {
	ctx, cancel := r.operation(parent)
	defer cancel()
	resp, err := r.client.Get(ctx, prefix, clientv3.WithPrefix(), clientv3.WithSerializable())
	if err != nil {
		return nil, err
	}
	versions := make(map[[2]string]*registry.Service)
	services := make([]*registry.Service, 0)
	for _, kv := range resp.Kvs {
		var s registry.Service
		if json.Unmarshal(kv.Value, &s) != nil || len(s.Nodes) == 0 {
			continue
		}
		key := [2]string{s.Name, s.Version}
		if existing := versions[key]; existing != nil {
			existing.Nodes = append(existing.Nodes, s.Nodes...)
		} else {
			versions[key] = &s
			services = append(services, &s)
		}
	}
	sort.Slice(services, func(i, j int) bool { return services[i].Name < services[j].Name })
	return services, nil
}

type serviceWatcher struct {
	ctx     context.Context
	cancel  context.CancelFunc
	stream  clientv3.WatchChan
	pending []*clientv3.Event
}

func (r *serviceRegistry) Watch(opts ...registry.WatchOption) (registry.Watcher, error) {
	o := registry.WatchOptions{Context: r.client.Ctx()}
	for _, opt := range opts {
		opt(&o)
	}
	prefix := registryPrefix
	if o.Service != "" {
		prefix = servicePrefix(o.Service)
	}
	ctx, cancel := context.WithCancel(o.Context)
	w := r.client.Watch(ctx, prefix, clientv3.WithPrefix(), clientv3.WithPrevKV())
	return &serviceWatcher{ctx: ctx, cancel: cancel, stream: w}, nil
}

func (w *serviceWatcher) Stop() { w.cancel() }

func (w *serviceWatcher) Next() (*registry.Result, error) {
	for w.ctx.Err() == nil {
		if len(w.pending) == 0 {
			select {
			case <-w.ctx.Done():
				return nil, registry.ErrWatcherStopped
			case batch, ok := <-w.stream:
				if !ok {
					return nil, registry.ErrWatcherStopped
				}
				if err := batch.Err(); err != nil {
					return nil, err
				}
				w.pending = batch.Events
			}
			continue
		}
		event := w.pending[0]
		w.pending = w.pending[1:]
		action, kv := "update", event.Kv
		if event.Type == clientv3.EventTypeDelete {
			action, kv = "delete", event.PrevKv
		} else if event.IsCreate() {
			action = "create"
		}
		var service registry.Service
		if kv == nil || json.Unmarshal(kv.Value, &service) != nil || len(service.Nodes) == 0 {
			continue
		}
		return &registry.Result{Action: action, Service: &service}, nil
	}
	return nil, registry.ErrWatcherStopped
}
