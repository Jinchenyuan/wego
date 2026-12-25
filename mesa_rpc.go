package wego

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync/atomic"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/direct"
	rpcetcd "github.com/Jinchenyuan/wego/rpc/discovery/etcd"
	"github.com/Jinchenyuan/wego/rpc/observe"
	"github.com/Jinchenyuan/wego/transport"
)

var ErrWegoRPCNotConfigured = errors.New("Wego RPC transport is not configured")

// RPCClient returns the shared native client. Mesa owns its lifetime.
func (m *Mesa) RPCClient() (rpc.Client, error) {
	if m == nil || m.native == nil {
		return nil, ErrWegoRPCNotConfigured
	}
	m.runtimeMu.RLock()
	defer m.runtimeMu.RUnlock()
	if m.state == StateStopping || m.state == StateStopped {
		return nil, direct.ErrClosed
	}
	return m.native.client, nil
}

// RPCHealth returns the shared discovery client's local health snapshot.
func (m *Mesa) RPCHealth(ctx context.Context, service, method string) ([]direct.InstanceHealth, error) {
	if _, err := m.RPCClient(); err != nil {
		return nil, err
	}
	return m.native.client.HealthSnapshot(ctx, service, method)
}

// RegisterRPC installs a complete native contract before Run. Multiple
// services can share the listener, each with its own discovery registration.
func (m *Mesa) RegisterRPC(service string, methods ...rpc.Method) error {
	if m == nil || m.native == nil {
		return ErrWegoRPCNotConfigured
	}
	m.runtimeMu.RLock()
	defer m.runtimeMu.RUnlock()
	if m.state != StateNew {
		return ErrRuntimeStarted
	}
	if err := m.native.server.RegisterRPC(service, methods...); err != nil {
		return err
	}
	m.native.serving.Store(true)
	return nil
}

func (m *Mesa) configureRPC() error {
	cfg := m.opts.rpc
	scheme := cfg.Service
	// Applications without RPC configuration can run without a registry.
	if m.etcdCtl == nil && !m.opts.registrySet {
		if cfg != (RPCConfig{}) || len(m.opts.nativeOptions) != 0 || m.opts.routingTelemetry {
			return ErrEtcdNotConfigured
		}
		return nil
	}

	reg := m.opts.nativeRegistry
	if !m.opts.registrySet {
		r, err := rpcetcd.New(m.etcdCtl.Client())
		if err != nil {
			return err
		}
		reg = r
	}
	if rpc.IsNil(reg) {
		return fmt.Errorf("%w: nil registry", ErrWegoRPCNotConfigured)
	}
	hooks := []rpc.Interceptor{observe.Tracing(m.Telemetry.TracerProvider()), observe.Metrics(m.Metrics)}
	opts := []direct.Option{direct.WithClientInterceptor(hooks...), direct.WithServerInterceptor(hooks...), direct.WithInstanceID(scheme.InstanceID)}
	if m.opts.routingTelemetry {
		opts = append(opts, direct.WithRoutingObserver(observe.Routing(m.Metrics)))
	}
	opts = append(opts, m.opts.nativeOptions...)
	opts = append(opts, direct.WithRegistry(reg))
	client, err := direct.NewServiceClient(reg, opts...)
	if err != nil {
		return fmt.Errorf("create Wego RPC client: %w", err)
	}
	addr := cfg.ListenAddress
	if addr == "" {
		addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(scheme.Port))
	}
	m.native = &nativeRPC{address: addr, server: direct.NewMuxServer(opts...), client: client}
	m.servers = append(m.servers, m.native)
	return nil
}

type nativeRPC struct {
	address string
	server  *direct.Server
	client  *direct.ServiceClient
	serving atomic.Bool
	cancel  context.CancelFunc
}

func (n *nativeRPC) GetType() transport.NetType { return transport.WEGO_RPC }
func (n *nativeRPC) Addr() net.Addr             { return n.server.Addr() }

func (n *nativeRPC) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !n.serving.Load() {
		return nil
	}
	// Cancellation interrupts a blocked registration. Once started, Mesa
	// drives graceful draining via Stop, including when Run's context ends.
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	n.cancel = cancel
	stop := context.AfterFunc(ctx, cancel)
	err := n.server.Start(lifetime, n.address)
	stop()
	if err != nil {
		cancel()
	}
	return err
}

func (n *nativeRPC) Stop(ctx context.Context) error {
	if n.cancel != nil {
		defer n.cancel()
	}
	return n.server.Stop(ctx)
}

func (n *nativeRPC) CheckRegistration(ctx context.Context) error {
	if !n.serving.Load() {
		return nil
	}
	if err := n.server.CheckRegistration(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Wego RPC instance is not registered")
	}
	return nil
}

// Proxies can be created before Run. Also release their resources on
// rollback, even when this transport never entered the startup loop.
func (m *Mesa) closeRPCClient() error {
	if m.native == nil {
		return nil
	}
	return m.native.client.Close()
}
