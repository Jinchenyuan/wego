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
type waiter interface {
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
	m.startup.Add(1)
	m.state = StateStarting
	m.runtimeMu.Unlock()

	startErr := m.start(runCtx)
	m.runtimeMu.Lock()
	if startErr == nil {
		startErr = runCtx.Err()
	}
	if startErr == nil && m.state == StateStopping {
		// Shutdown won the lock before it could signal the run context.
		startErr = context.Canceled
	}
	if startErr == nil {
		m.state = StateRunning
	}
	m.runtimeMu.Unlock()
	m.startup.Done()

	if startErr == nil {
		<-runCtx.Done()
	}
	// Run owns the lifetime of resources even after the grace period ends.
	// Only Run reports startup failures, including an interrupted Start.
	m.beginShutdown(context.Background())
	<-m.shutdownDone
	if startErr != nil {
		if m.shutdownErr != nil {
			return errors.Join(startErr, m.shutdownErr)
		}
		return startErr
	}
	return m.shutdownErr
}

// Registration is frozen at StateStarting. Run alone owns the list of
// successful starts until it signals startup completion.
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

// Shutdown starts cleanup once. The first caller sets the shared grace period.
// Other callers may bound their own wait without changing that period. After
// a timeout, call Shutdown again to wait for the final cleanup result.
func (m *Mesa) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	wait := m.beginShutdown(ctx)
	select {
	case <-m.shutdownDone:
		return m.shutdownErr
	case <-wait.Done():
		// Prefer an already published result, even for an expired caller.
		select {
		case <-m.shutdownDone:
			return m.shutdownErr
		default:
			return wait.Err()
		}
	}
}

func (m *Mesa) beginShutdown(ctx context.Context) context.Context {
	m.runtimeMu.Lock()
	if m.state == StateStopping || m.state == StateStopped {
		m.runtimeMu.Unlock()
		return ctx
	}
	m.state = StateStopping
	stopCtx, cancel := context.WithTimeout(ctx, m.opts.shutdownTimeout)
	stopRun := m.runtimeCancel
	m.runtimeMu.Unlock()

	if stopRun != nil {
		stopRun()
	}
	go func() {
		defer cancel()
		// Start may still be publishing successful starts. Its context has
		// already been canceled, but an uncooperative Start can take longer.
		m.startup.Wait()
		m.finishShutdown(stopCtx)
	}()
	return stopCtx
}

// Graceful stops run in reverse order. Once the budget expires, signal
// every remaining stopper without waiting for a blocked callback. Join
// all of them before detaching the resources they may still be using.
func (m *Mesa) finishShutdown(ctx context.Context) {
	var result error
	var pending []<-chan error
	for i := len(m.started) - 1; i >= 0; i-- {
		s := m.started[i]
		stopped := make(chan error, 1)
		go func() { stopped <- m.stop(ctx, s) }()
		select {
		case err := <-stopped:
			result = errors.Join(result, err)
		case <-ctx.Done():
			pending = append(pending, stopped)
		}
	}
	m.started = nil
	for _, stopped := range pending {
		result = errors.Join(result, <-stopped)
	}
	m.httpHandlers.Wait()
	result = errors.Join(result, m.releaseResources(ctx))
	if err := ctx.Err(); err != nil && !errors.Is(result, err) {
		result = errors.Join(result, err)
	}
	m.runtimeMu.Lock()
	m.runtimeCancel = nil
	m.shutdownErr = result
	m.state = StateStopped
	close(m.shutdownDone)
	m.runtimeMu.Unlock()
}

func (m *Mesa) stop(ctx context.Context, s stopper) error {
	err := s.Stop(ctx)
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		if w, ok := s.(waiter); ok {
			return errors.Join(err, w.Wait(context.WithoutCancel(ctx)))
		}
		if s == m.httpServer {
			return errors.Join(err, m.httpServer.Close())
		}
	}
	return err
}
