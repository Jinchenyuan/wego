package wego

import (
	"context"
	"fmt"
	"time"
)

type HealthCheck struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

type HealthStatus struct {
	OK     bool                   `json:"ok"`
	State  RuntimeState           `json:"state"`
	Checks map[string]HealthCheck `json:"checks,omitempty"`
}

func (m *Mesa) Liveness() HealthStatus {
	state := m.State()
	return HealthStatus{OK: state != StateStopping && state != StateStopped, State: state}
}

func (m *Mesa) Readiness(ctx context.Context) HealthStatus {
	if ctx == nil {
		ctx = context.Background()
	}
	checkCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	m.runtimeMu.RLock()
	state, handles, etcdCtl := m.state, m.handles, m.etcdCtl
	// Registration is frozen before the runtime becomes ready.
	components := m.components
	m.runtimeMu.RUnlock()
	status := HealthStatus{OK: state == StateRunning, State: state, Checks: map[string]HealthCheck{}}
	// A slow probe can span the transition to shutdown. Avoid starting
	// another dependency check after observing that transition.
	stopping := func() bool {
		status.State = m.State()
		if status.State == StateStopping || status.State == StateStopped {
			status.OK = false
			return true
		}
		return false
	}
	check := func(name string, err error, publicFailure string) {
		item := HealthCheck{OK: err == nil}
		if err != nil {
			// ReadyComponent explicitly promises a public error. Driver and
			// registry errors can include private connection details.
			item.Error = publicFailure
			if item.Error == "" {
				item.Error = err.Error()
			}
			status.OK = false
		}
		status.Checks[name] = item
	}
	// Handles are immutable after initialization. Shutdown detaches the map.
	for _, f := range m.opts.resources {
		if probe := handles[f.Name].Check; probe != nil {
			if stopping() {
				return status
			}
			check(f.Name, probe(checkCtx), "resource unavailable")
		}
	}
	if etcdCtl != nil {
		if stopping() {
			return status
		}
		_, err := etcdCtl.Get(checkCtx, "__wego_health__")
		check("etcd", err, "etcd unavailable")
	}
	rpcCount := 0
	for _, srv := range m.servers {
		if native, ok := srv.(*nativeRPC); ok && !native.serving.Load() {
			continue
		}
		if s, ok := srv.(interface{ CheckRegistration(context.Context) error }); ok {
			rpcCount++
			key := "rpc"
			if rpcCount > 1 {
				key = fmt.Sprintf("rpc.%d", rpcCount)
			}
			if stopping() {
				return status
			}
			check(key, s.CheckRegistration(checkCtx), "RPC registration unavailable")
		}
	}
	if state == StateRunning {
		for _, c := range components {
			if probe, ok := c.(ReadyComponent); ok {
				if stopping() {
					return status
				}
				check("component."+normalizeComponentName(c.Name()), probe.CheckReady(checkCtx), "")
			}
		}
	}
	status.State = m.State()
	status.OK = status.OK && status.State == StateRunning
	return status
}
