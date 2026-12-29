package direct

import (
	"context"

	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/routing"
)

type reservation struct {
	routing.Reservation
	pool *Pool
}

// Pool ownership stays with the client. Creating an idle pool never dials
// or takes a pool lock while the client lock is held.
func (c *ServiceClient) reserve(s *serviceState, n *routing.Target, method string) reservation {
	p := s.pools[n.Index()]
	if p == nil {
		p = newPool(n.Instance().Address, c.cfg)
		c.pools[n] = p
		s.pools[n.Index()] = p
		if c.cfg.outliers != nil {
			p.onFailure = func(err error) func() { return c.connectionFailed(s, n, err) }
		}
	}
	return reservation{Reservation: s.routes.Reserve(n, method), pool: p}
}

func (c *ServiceClient) pick(ctx context.Context, method string, s *serviceState) (reservation, error) {
	c.mu.Lock()
	if err := c.usable(s); err != nil {
		c.mu.Unlock()
		return reservation{}, err
	}
	n, pending, err := s.routes.Pick(method)
	if err != nil {
		if err == discovery.ErrUnavailable && c.cfg.routing != nil {
			e := s.routes.NoEligible(method)
			c.mu.Unlock()
			c.cfg.routing.emit(ctx, e)
		} else {
			c.mu.Unlock()
		}
		return reservation{}, err
	}
	if pending != nil {
		snapshot := s.routes.Prepare(pending, method)
		c.mu.Unlock()
		i, err := snapshot.Run(ctx, c.ctx)
		if ctx.Err() != nil {
			return reservation{}, ctx.Err()
		}
		if c.ctx.Err() != nil {
			return reservation{}, ErrClosed
		}
		if err != nil {
			return reservation{}, err
		}
		c.mu.Lock()
		if err := c.usable(s); err != nil {
			c.mu.Unlock()
			return reservation{}, err
		}
		n, err = s.routes.Confirm(&snapshot, i, method)
		if err != nil {
			c.mu.Unlock()
			return reservation{}, err
		}
	}
	// Reserve in the same critical section as selection, then notify outside it.
	r := c.reserve(s, n, method)
	if c.cfg.routing == nil {
		c.mu.Unlock()
		return r, nil
	}
	e := s.routes.Selected(&r.Reservation, method)
	c.mu.Unlock()
	c.cfg.routing.emit(ctx, e)
	return r, nil
}
