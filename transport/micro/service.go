package micro

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/Jinchenyuan/wego/remote"
	"github.com/Jinchenyuan/wego/transport"
	"github.com/google/uuid"
	goMicro "go-micro.dev/v5"
	"go-micro.dev/v5/broker"
	"go-micro.dev/v5/client"
	"go-micro.dev/v5/registry"
	"go-micro.dev/v5/selector"
	"go-micro.dev/v5/server"
	otelmicro "go-micro.dev/v5/wrapper/trace/opentelemetry"
)

type RegisterHandler func(goMicro.Service) error
type NewServiceClients func(reg registry.Registry) map[string]any

var ErrStopped = errors.New("go-micro service is stopped")

type Service struct {
	lifecycle sync.Mutex
	running   bool
	listener  *rpcListener
	stopDone  chan struct{}
	registry  *serviceRegistry
	stopped   bool
	selector  selector.Selector
	outbound  *rpcClient
	opts      options
	clients   map[string]any
	service   goMicro.Service
	mu        sync.Mutex
	handlers  *rpcHandlers
}

func NewMicroServer(opts ...Options) *Service {
	o := options{reg: registry.DefaultRegistry}
	for _, opt := range opts {
		opt(&o)
	}

	if o.serviceScheme.InstanceID == "" {
		o.serviceScheme.InstanceID = uuid.NewString()
	}

	ms := &Service{
		opts: o,
	}

	return ms
}

func (s *Service) GetServiceClient(service string) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clients[service]
}

func (s *Service) NewServiceClients(nsc NewServiceClients) {
	clients := nsc(s.opts.reg)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clients = clients
}

// The caller holds mu. Set an instance-local selector before Registry, which
// reinitializes the client's selector in go-micro.
func (s *Service) serviceLocked() (goMicro.Service, error) {
	if s.stopped {
		return nil, ErrStopped
	}
	if s.service != nil {
		return s.service, nil
	}
	s.handlers = new(rpcHandlers)
	s.selector = &rpcSelector{Selector: selector.NewSelector(selector.Registry(s.opts.reg))}
	serviceOptions := []goMicro.Option{
		goMicro.Selector(s.selector),
		goMicro.Broker(broker.NewHttpBroker()),
		goMicro.Address(fmt.Sprintf(":%d", s.opts.serviceScheme.Port)),
		goMicro.Registry(s.opts.reg),
		goMicro.WrapCall(withCallDeadline),
		goMicro.WrapHandler(s.handlers.withRPCDeadline),
	}
	if version := s.opts.serviceScheme.Version; version != "" {
		serviceOptions = append(serviceOptions, goMicro.Version(version))
	}
	if s.opts.telemetry != nil {
		tracing := newRPCTracing(s.opts.telemetry)
		traceOptions := otelmicro.WithTraceProvider(s.opts.telemetry.TracerProvider())
		serviceOptions = append(serviceOptions,
			goMicro.WrapClient(tracing.wrapClient(otelmicro.NewClientWrapper(traceOptions))),
			goMicro.WrapHandler(tracing.wrapHandler(otelmicro.NewHandlerWrapper(traceOptions))),
			goMicro.WrapSubscriber(otelmicro.NewSubscriberWrapper(traceOptions)),
		)
	}

	// Reject calls through retained clients before any instrumentation runs.
	serviceOptions = append(serviceOptions, goMicro.WrapClient(func(c client.Client) client.Client {
		s.outbound = &rpcClient{Client: c}
		return s.outbound
	}))
	svc := goMicro.New(s.opts.serviceScheme.Name, serviceOptions...)
	srv := svc.Server()
	s.registry = &serviceRegistry{Registry: srv.Options().Registry}
	if err := srv.Init(
		server.Id(s.opts.serviceScheme.InstanceID),
		server.Registry(s.registry),
		server.Transport(&rpcTransport{Transport: srv.Options().Transport}),
		server.Codec("application/json", newRPCJSONCodec),
	); err != nil {
		_ = s.selector.Close()
		s.selector = nil
		return nil, fmt.Errorf("install RPC transport: %w", err)
	}
	if err := svc.Client().Init(
		client.Codec("application/json", newRPCJSONCodec),
		client.Transport(rpcOutbound(svc.Client().Options().Transport)),
	); err != nil {
		_ = s.selector.Close()
		s.selector = nil
		return nil, fmt.Errorf("install RPC client: %w", err)
	}
	s.service = svc
	return s.service, nil
}

func (s *Service) RegisterHandler(handler RegisterHandler) error {
	if handler == nil {
		return errors.New("go-micro handler callback is nil")
	}
	// Serialize registration with Start/Stop while allowing callbacks to get a client.
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	if s.running {
		return errors.New("cannot register handler after go-micro start")
	}
	s.mu.Lock()
	service, err := s.serviceLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return handler(service)
}

func (s *Service) RegisterRemote(handler any) error {
	if remote.IsNil(handler) {
		return remote.ErrInvalidHandler
	}
	return s.RegisterHandler(func(service goMicro.Service) error {
		if err := service.Handle(handler); err != nil {
			return fmt.Errorf("register remote %T: %w", handler, err)
		}
		return nil
	})
}

func (s *Service) RemoteClient() (client.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	service, err := s.serviceLocked()
	if err != nil {
		return nil, err
	}
	return service.Client(), nil
}

func (s *Service) GetType() transport.NetType { return s.opts.Type }

// Mesa owns shutdown. A standalone caller must pair Start with Stop.
func (s *Service) Start(ctx context.Context) error {
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	if s.running {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	service, err := s.serviceLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	tr, _ := service.Server().Options().Transport.(*rpcTransport)
	err = service.Start()
	if tr != nil {
		// In v5.19.1 broker.Connect can fail after Listen, before the
		// server is marked started. Server.Stop then skips the listener.
		if err != nil && tr.pending != nil {
			err = errors.Join(err, tr.pending.Close())
		}
		if err == nil {
			s.listener = tr.pending
		}
		tr.pending = nil
	}
	if err != nil {
		return err
	}
	s.running = true
	return nil
}

func (s *Service) Stop(ctx context.Context) error {
	s.lifecycle.Lock()
	s.mu.Lock()
	if s.stopped {
		done := s.stopDone
		s.mu.Unlock()
		s.lifecycle.Unlock()
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			select {
			case <-done:
				return nil
			default:
				return ctx.Err()
			}
		}
	}
	s.stopped = true
	s.stopDone = make(chan struct{})
	defer close(s.stopDone)
	if s.handlers != nil {
		s.handlers.stopAccepting()
	}
	if s.outbound != nil {
		s.outbound.stopAccepting()
	}
	running := s.running
	s.running = false
	s.mu.Unlock()
	s.lifecycle.Unlock()
	var err error
	if running {
		err = s.stopServer(ctx)
	}
	if s.handlers != nil {
		err = errors.Join(err, s.handlers.wait(ctx))
	}
	if s.outbound != nil {
		err = errors.Join(err, s.outbound.shutdown(ctx))
	}
	if s.selector != nil {
		err = errors.Join(err, s.selector.Close())
	}
	return err
}

// go-micro's Stop has no context and waits for deregistration before
// closing the listener. Let cooperative registries use the stop budget,
// and still release our port if an external registry ignores it.
func (s *Service) stopServer(ctx context.Context) error {
	if ctx.Done() == nil {
		return s.service.Stop()
	}
	s.registry.setContext(ctx)
	done := make(chan error, 1)
	go func() {
		err := s.service.Stop()
		s.registry.setContext(nil)
		done <- err
	}()
	select {
	case err := <-done:
		return errors.Join(err, ctx.Err())
	case <-ctx.Done():
		if s.listener != nil {
			return errors.Join(ctx.Err(), s.listener.Close())
		}
		return ctx.Err()
	}
}
