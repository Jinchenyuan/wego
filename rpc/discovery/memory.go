package discovery

import (
	"context"
	"sync"
)

// Memory is a process-local registry and resolver. The zero value is usable.
type Memory struct {
	mu       sync.Mutex
	services map[string]*memoryService
}

type memoryService struct {
	members  map[string]*memoryRegistration
	changed  chan struct{}
	watchers int
}

type memoryRegistration struct {
	owner    *Memory
	instance Instance
	stop     func() bool
	closed   bool
}

func (r *Memory) service(name string) *memoryService {
	if r.services == nil {
		r.services = make(map[string]*memoryService)
	}
	s := r.services[name]
	if s == nil {
		s = &memoryService{members: make(map[string]*memoryRegistration), changed: make(chan struct{})}
		r.services[name] = s
	}
	return s
}

func (s *memoryService) notify() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (r *Memory) prune(name string, s *memoryService) {
	if s.watchers == 0 && len(s.members) == 0 {
		delete(r.services, name)
	}
}

func (r *Memory) Register(ctx context.Context, n Instance) (Registration, error) {
	if err := n.Validate(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := r.service(n.Service)
	if s.members[n.ID] != nil {
		return nil, ErrConflict
	}
	handle := &memoryRegistration{owner: r, instance: n}
	handle.stop = context.AfterFunc(ctx, func() { handle.Close(context.Background()) })
	s.members[n.ID] = handle
	s.notify()
	return handle, nil
}

func (h *memoryRegistration) Err() error {
	h.owner.mu.Lock()
	defer h.owner.mu.Unlock()
	if h.closed {
		return ErrClosed
	}
	return nil
}

func (h *memoryRegistration) Close(context.Context) error {
	r := h.owner
	r.mu.Lock()
	defer r.mu.Unlock()
	if !h.closed {
		h.closed = true
		h.stop()
		n := h.instance
		s := r.services[n.Service]
		delete(s.members, n.ID)
		s.notify()
		r.prune(n.Service, s)
	}
	return nil
}

func (r *Memory) Watch(ctx context.Context, name string, publish func([]Instance)) error {
	if !ValidName(name) || publish == nil {
		return ErrInvalidInstance
	}
	r.mu.Lock()
	s := r.service(name)
	s.watchers++
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		s.watchers--
		r.prune(name, s)
		r.mu.Unlock()
	}()
	for ctx.Err() == nil {
		r.mu.Lock()
		snapshot := make([]Instance, 0, len(s.members))
		for _, member := range s.members {
			snapshot = append(snapshot, member.instance)
		}
		changed := s.changed
		r.mu.Unlock()
		publish(snapshot)
		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
	return ctx.Err()
}
