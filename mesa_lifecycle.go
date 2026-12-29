package wego

import (
	"context"
	"errors"
	"fmt"
	"os/signal"
	"syscall"
)

type RuntimeState string

const (
	StateNew      RuntimeState = "new"
	StateStarting RuntimeState = "starting"
	StateRunning  RuntimeState = "running"
	StateStopping RuntimeState = "stopping"
	StateStopped  RuntimeState = "stopped"
)

type stopper interface{ Stop(context.Context) error }

// Components that continue cleanup after a Stop timeout expose Wait so Mesa
// can keep shared resources alive until their workers have exited.
type drainingComponent interface {
	Component
	stopper
	Wait(context.Context) error
}

func (m *Mesa) State() RuntimeState {
	m.runtimeMu.RLock()
	defer m.runtimeMu.RUnlock()
	return m.state
}

func (m *Mesa) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.runtimeMu.Lock()
	if m.state != "" && m.state != StateNew {
		m.runtimeMu.Unlock()
		return ErrRuntimeStarted
	}
	signalCtx, stopSignals := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stopSignals()
	runCtx, cancel := context.WithCancel(signalCtx)
	m.runtimeCancel = cancel
	m.state = StateStarting
	m.runtimeMu.Unlock()

	startErr := m.start(runCtx)
	m.runtimeMu.Lock()
	if startErr == nil {
		startErr = runCtx.Err()
	}
	if startErr != nil {
		m.state = StateStopping
		m.runtimeMu.Unlock()
		cancel()
		if err := m.finishShutdown(context.Background()); err != nil {
			return errors.Join(startErr, err)
		}
		return startErr
	}
	m.state = StateRunning
	m.runtimeMu.Unlock()
	<-runCtx.Done()
	return m.Shutdown(context.Background())
}

// Registration is frozen at StateStarting. Run alone owns the list of
// successful starts until it publishes StateRunning or rolls back.
func (m *Mesa) start(ctx context.Context) error {
	for _, srv := range m.servers {
		if err := ctx.Err(); err != nil {
			return err
		}
		serverCtx := ctx
		if srv == m.httpServer {
			// Mesa supplies the shutdown deadline and waits for HTTP to drain.
			serverCtx = context.WithoutCancel(ctx)
		}
		if err := srv.Start(serverCtx); err != nil {
			return fmt.Errorf("start server type %d: %w", srv.GetType(), err)
		}
		if s, ok := srv.(stopper); ok {
			m.started = append(m.started, s)
		}
	}
	for _, component := range m.components {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := component.Start(ctx); err != nil {
			return fmt.Errorf("start component %s: %w", component.Name(), err)
		}
		if s, ok := component.(stopper); ok {
			m.started = append(m.started, s)
		}
	}
	return nil
}

func (m *Mesa) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.runtimeMu.Lock()
	switch m.state {
	case StateStopped:
		err := m.shutdownErr
		m.runtimeMu.Unlock()
		return err
	case StateStarting, StateStopping:
		// Only Run can safely roll back an in-progress Start.
		if m.state == StateStarting {
			m.runtimeCancel()
		}
		done := m.shutdownDone
		m.runtimeMu.Unlock()
		select {
		case <-done:
			return m.shutdownErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.state = StateStopping
	cancel := m.runtimeCancel
	m.runtimeMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return m.finishShutdown(ctx)
}

// Only the caller that transitioned to StateStopping executes cleanup.
// A startup failure is reported by Run, not by subsequent Shutdown calls.
func (m *Mesa) finishShutdown(ctx context.Context) error {
	var result error
	var draining []drainingComponent
	for i := len(m.started) - 1; i >= 0; i-- {
		s := m.started[i]
		// Signal forced cancellation even if an earlier stop used the budget.
		component, canDrain := s.(drainingComponent)
		if ctx.Err() != nil && !canDrain && s != m.native && s != m.httpServer {
			continue
		}
		if err := s.Stop(ctx); err != nil {
			result = errors.Join(result, err)
			if canDrain && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				draining = append(draining, component)
			}
			if s == m.httpServer && ctx.Err() != nil {
				// Shutdown stops accepting connections but leaves active
				// requests running when the drain deadline expires.
				result = errors.Join(result, m.httpServer.Close())
			}
		}
	}
	m.started = nil
	if len(draining) != 0 {
		go func(result error) {
			background := context.WithoutCancel(ctx)
			for _, component := range draining {
				result = errors.Join(result, component.Wait(background))
			}
			m.completeShutdown(background, result)
		}(result)
		return result
	}
	return m.completeShutdown(ctx, result)
}

func (m *Mesa) completeShutdown(ctx context.Context, result error) error {
	if err := m.releaseResources(ctx); err != nil {
		result = errors.Join(result, err)
	}
	if err := ctx.Err(); err != nil && !errors.Is(result, err) {
		result = errors.Join(result, err)
	}
	m.runtimeMu.Lock()
	m.runtimeCancel = nil
	m.shutdownErr = result
	m.state = StateStopped
	close(m.shutdownDone)
	m.runtimeMu.Unlock()
	return result
}
