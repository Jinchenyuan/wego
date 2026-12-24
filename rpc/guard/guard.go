// Package guard provides opt-in, process-local unary admission controls.
// Reuse an interceptor to share its budget, or construct separate instances
// for independent clients and servers. No policy queues or retries a call.
package guard

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/direct"
)

// MaxConcurrent rejects new calls when limit calls are already outstanding.
// A nonpositive limit disables this guard.
func MaxConcurrent(limit int) rpc.Interceptor {
	if limit <= 0 {
		return disabled
	}
	slots := make(chan struct{}, limit)
	release := func(error) { <-slots }
	return func(ctx context.Context, _ rpc.CallInfo) (context.Context, rpc.Finish, error) {
		select {
		case slots <- struct{}{}:
			return ctx, release, nil
		default:
			return ctx, nil, direct.ErrBusy
		}
	}
}

// RateLimit admits up to burst calls immediately and replenishes rate
// tokens each second. A nonpositive rate disables it. Burst defaults to one.
func RateLimit(rate, burst int) rpc.Interceptor {
	if rate <= 0 {
		return disabled
	}
	capacity := float64(max(1, burst))
	tokens, last := capacity, time.Now()
	var mu sync.Mutex
	return func(ctx context.Context, _ rpc.CallInfo) (context.Context, rpc.Finish, error) {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		tokens = min(capacity, tokens+now.Sub(last).Seconds()*float64(rate))
		last = now
		if tokens < 1 {
			return ctx, nil, direct.ErrRateLimited
		}
		tokens--
		return ctx, nil, nil
	}
}

func disabled(ctx context.Context, _ rpc.CallInfo) (context.Context, rpc.Finish, error) {
	return ctx, nil, nil
}

type route struct{ service, method string }
type circuit struct {
	failures  int
	openUntil time.Time
	probing   bool
}

// CircuitBreaker opens a client route after consecutive transport, deadline
// or remote availability/internal errors. Missing targets and local routing
// failures cannot trip the entire service. One caller probes after cooldown.
// A nonpositive threshold or cooldown disables the breaker.
func CircuitBreaker(threshold int, cooldown time.Duration) rpc.Interceptor {
	if threshold <= 0 || cooldown <= 0 {
		return disabled
	}
	var mu sync.Mutex
	circuits := make(map[route]*circuit)
	return func(ctx context.Context, info rpc.CallInfo) (context.Context, rpc.Finish, error) {
		if info.Server {
			return ctx, nil, nil
		}
		key := route{info.Service, info.Method}
		mu.Lock()
		state := circuits[key]
		if state == nil {
			state = &circuit{}
			circuits[key] = state
		}
		if state.probing || time.Now().Before(state.openUntil) {
			mu.Unlock()
			return ctx, nil, direct.ErrCircuitOpen
		}
		probe := !state.openUntil.IsZero()
		state.probing = probe
		mu.Unlock()

		return ctx, func(err error) {
			status := direct.Status(err)
			// Only remote statuses represent server failures. Local vetoes,
			// selector errors and a lack of eligible nodes are not remote failures.
			var remote *direct.Error
			if (status == "internal" || status == "unavailable") && !errors.As(err, &remote) {
				status = "ignored"
			}
			mu.Lock()
			defer mu.Unlock()
			// Results of calls admitted before a trip cannot close a newer circuit.
			if circuits[key] != state {
				return
			}
			switch status {
			case "transport_error", "unavailable", "deadline_exceeded", "internal":
				state.failures++
				if probe || state.failures >= threshold {
					circuits[key] = &circuit{openUntil: time.Now().Add(cooldown)}
				}
			case "ok", "application_error":
				state.probing = false
				state.openUntil = time.Time{}
				state.failures = 0
			default:
				// A canceled or locally rejected probe carries no health information.
				state.probing = false
			}
		}, nil
	}
}
