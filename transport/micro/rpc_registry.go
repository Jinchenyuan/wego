package micro

import (
	"context"
	"errors"
	"sync"

	"go-micro.dev/v5/registry"
)

var (
	errUnregistered = errors.New("RPC instance is not registered")
	errLookup       = errors.New("RPC registry lookup failed")
)

// go-micro can start listening before registration succeeds. Record the
// exact identity advertised by its registrar, including subsequent renewals.
type registration struct {
	name, version, id, address string
}

type serviceRegistry struct {
	registry.Registry
	mu    sync.Mutex
	ctx   context.Context
	node  registration
	probe *registrationProbe
}

func (r *serviceRegistry) Register(s *registry.Service, opts ...registry.RegisterOption) error {
	err := r.Registry.Register(s, opts...)
	var node registration
	if err == nil && len(s.Nodes) == 1 && s.Nodes[0] != nil {
		n := s.Nodes[0]
		node = registration{s.Name, s.Version, n.Id, n.Address}
	}
	r.mu.Lock()
	r.node = node
	r.mu.Unlock()
	return err
}

func (r *serviceRegistry) setContext(ctx context.Context) {
	r.mu.Lock()
	r.ctx = ctx
	r.mu.Unlock()
}

func (r *serviceRegistry) Deregister(s *registry.Service, opts ...registry.DeregisterOption) error {
	r.mu.Lock()
	ctx := r.ctx
	r.node = registration{}
	r.mu.Unlock()
	if ctx != nil {
		opts = append(opts, registry.DeregisterContext(ctx))
	}
	return r.Registry.Deregister(s, opts...)
}

type registrationProbe struct {
	done chan struct{}
	err  error
}

// CheckRegistration verifies this instance against the registry directly.
// The client's selector cache can retain nodes after a lease is lost.
func (s *Service) CheckRegistration(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	r, stopped := s.registry, s.stopped
	s.mu.Unlock()
	if stopped {
		return ErrStopped
	}
	if r == nil {
		return errUnregistered
	}
	r.mu.Lock()
	node := r.node
	if node.id == "" {
		r.mu.Unlock()
		return errUnregistered
	}
	// Coalesce overlapping checks. Even a registry that ignores cancellation
	// can leave at most one lookup running per instance.
	p := r.probe
	if p == nil {
		p = &registrationProbe{done: make(chan struct{})}
		r.probe = p
		go func() {
			err := node.lookup(ctx, r.Registry)
			r.mu.Lock()
			if r.node != node {
				err = errUnregistered
			}
			p.err = err
			r.probe = nil
			close(p.done)
			r.mu.Unlock()
		}()
	}
	r.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		return p.err
	}
}

func (n registration) lookup(ctx context.Context, reg registry.Registry) error {
	services, err := reg.GetService(n.name, registry.GetContext(ctx))
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, registry.ErrNotFound):
		return errUnregistered
	case err != nil:
		// Readiness is exposed over HTTP. Keep provider details private.
		return errLookup
	}
	for _, service := range services {
		if service == nil || service.Name != n.name || service.Version != n.version {
			continue
		}
		for _, node := range service.Nodes {
			if node != nil && node.Id == n.id && node.Address == n.address {
				return nil
			}
		}
	}
	return errUnregistered
}
