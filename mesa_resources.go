package wego

import (
	"context"
	"errors"
	"fmt"

	"github.com/Jinchenyuan/wego/internal/infrastructure/etcd"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/telemetry"
)

type cleanup func(context.Context) error

// OnCleanup gives Mesa ownership of a cleanup callback during assembly.
// Callbacks run in reverse acquisition order after components stop, including
// on construction failure or shutdown before Run.
func (m *Mesa) OnCleanup(closeFn func() error) error {
	if closeFn == nil {
		return errors.New("nil cleanup callback")
	}
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	if m.state != StateNew {
		return ErrRuntimeStarted
	}
	m.own(closeFn)
	return nil
}

// Capture the acquired handle, not a public field that can be reassigned.
func (m *Mesa) own(release func() error) {
	m.resources = append(m.resources, func(context.Context) error { return release() })
}

func (m *Mesa) openResources() error {
	tracing, err := telemetry.New(context.Background(), m.opts.Telemetry)
	if err != nil {
		return fmt.Errorf("initialize telemetry: %w", err)
	}
	m.Telemetry = tracing
	m.resources = append(m.resources, tracing.Shutdown)

	if len(m.opts.resources) > 0 {
		m.handles = make(map[string]Resource, len(m.opts.resources))
	}
	for _, f := range m.opts.resources {
		handle, err := f.Open(tracing, m.Metrics)
		if handle.Close != nil {
			m.own(handle.Close)
		}
		if err != nil {
			return fmt.Errorf("open resource %s: %w", f.Name, err)
		}
		if rpc.IsNil(handle.Value) {
			return fmt.Errorf("open resource %s: nil value", f.Name)
		}
		m.handles[f.Name] = handle
	}
	if len(m.opts.EtcdConfig.Endpoints) > 0 {
		ctl, err := etcd.NewCtlWithConfig(m.opts.EtcdConfig)
		if err != nil {
			return fmt.Errorf("connect etcd: %w", err)
		}
		m.etcdCtl = ctl
		m.resources = append(m.resources, func(context.Context) error {
			ctl.Close()
			return nil
		})
	}
	return nil
}

// Detach the handles under the same lock used by Readiness. Closing them
// may block or call back into Mesa, so never hold runtimeMu across cleanup.
func (m *Mesa) releaseResources(ctx context.Context) error {
	m.runtimeMu.Lock()
	resources := m.resources
	m.resources = nil
	m.handles, m.etcdCtl = nil, nil
	m.runtimeMu.Unlock()

	var result error
	for i := len(resources) - 1; i >= 0; i-- {
		if err := resources[i](ctx); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}
