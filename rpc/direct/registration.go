package direct

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/discovery"
)

func (s *Server) publish(ctx context.Context) ([]discovery.Registration, error) {
	if s.cfg.registry == nil {
		return nil, nil
	}
	address := s.listener.Addr().String()
	if s.cfg.advertise != "" {
		host, port, err := net.SplitHostPort(s.cfg.advertise)
		if err != nil {
			return nil, discovery.ErrInvalidInstance
		}
		if port == "0" {
			_, port, _ = net.SplitHostPort(address)
		}
		address = net.JoinHostPort(host, port)
	}
	id := s.cfg.instanceID
	if id == "" {
		id = rand.Text()
	}
	var registrations []discovery.Registration
	for _, service := range slices.Sorted(maps.Keys(s.routes)) {
		n := discovery.Instance{Service: service, ID: id, Address: address, Weight: s.cfg.weight}
		if err := n.Validate(); err != nil {
			return registrations, err
		}
		reg, err := s.cfg.registry.Register(ctx, n)
		if err != nil {
			return registrations, fmt.Errorf("register %s: %w", service, err)
		}
		if rpc.IsNil(reg) {
			return registrations, ErrRegistration
		}
		registrations = append(registrations, reg)
	}
	return registrations, nil
}

// RegistrationError reports startup or renewal state for the published
// services. A server without discovery has no registrations to check.
func (s *Server) RegistrationError() error {
	return s.checkRegistration(nil)
}

// CheckRegistration also probes backends that support a live ownership
// check. It never uses client discovery caches or modifies registrations.
func (s *Server) CheckRegistration(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.checkRegistration(ctx)
}

func (s *Server) checkRegistration(ctx context.Context) error {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return ErrClosed
	}
	if s.cfg.registrySet && len(s.registrations) == 0 {
		s.mu.Unlock()
		return ErrRegistration
	}
	regs := s.registrations
	s.mu.Unlock()
	for _, r := range regs {
		if err := r.Err(); err != nil {
			return err
		}
		if probe, ok := r.(interface{ Check(context.Context) error }); ok && ctx != nil {
			if err := probe.Check(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) withdraw() {
	if len(s.registrations) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, reg := range s.registrations {
		s.stopErr = errors.Join(s.stopErr, reg.Close(ctx))
	}
}
