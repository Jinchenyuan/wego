package wego

import (
	"context"
	"errors"
	"sync"

	"github.com/Jinchenyuan/wego/internal/infrastructure/etcd"
	"github.com/Jinchenyuan/wego/telemetry"
	"github.com/Jinchenyuan/wego/transport"
	httptransport "github.com/Jinchenyuan/wego/transport/http"
)

var ErrRuntimeStarted = errors.New("mesa runtime already started")
var ErrEtcdNotConfigured = errors.New("etcd is not configured")

// Mesa owns the servers, components and shared resources of one application.
// Construct it with New and call Run once, or Shutdown if startup is abandoned.
type Mesa struct {
	opts      options
	etcdCtl   *etcd.Ctl
	Metrics   *telemetry.Registry
	Telemetry *telemetry.Runtime
	native    *nativeRPC

	runtimeMu      sync.RWMutex
	state          RuntimeState
	httpServer     *httptransport.Server
	httpHandlers   sync.WaitGroup
	startup        sync.WaitGroup // incremented under runtimeMu before publishing StateStarting
	started        []stopper
	resources      []cleanup
	handles        map[string]Resource
	runtimeCancel  context.CancelFunc
	components     []Component
	componentIndex map[string]Component
	servers        []transport.Server
	shutdownDone   chan struct{}
	shutdownErr    error
}

// New validates all options before acquiring resources. A failed construction
// rolls back acquired resources and leaves the global runtime unchanged.
func New(opts ...Options) (*Mesa, error) {
	o, err := prepareOptions(opts)
	if err != nil {
		return nil, err
	}
	m := &Mesa{
		opts:           o,
		state:          StateNew,
		componentIndex: make(map[string]Component),
		shutdownDone:   make(chan struct{}),
		Metrics:        telemetry.NewRegistry(),
	}
	if err := m.initialize(); err != nil {
		// A factory may have retained m. Freeze registration before cleanup
		// and publish the same final result to subsequent Shutdown calls.
		m.beginShutdown(context.Background())
		<-m.shutdownDone
		if m.shutdownErr != nil {
			return nil, errors.Join(err, m.shutdownErr)
		}
		return nil, err
	}
	initLogger(o)
	SetGlobalMesa(m)
	return m, nil
}

func (m *Mesa) initialize() error {
	if err := m.openResources(); err != nil {
		return err
	}
	m.configureHTTP()
	if err := m.configureRPC(); err != nil {
		return err
	}
	m.servers = append(m.servers, m.opts.Servers...)
	return m.buildComponents()
}

func (m *Mesa) GetServerByType(typ transport.NetType) transport.Server {
	// The server list is immutable after assembly. GetType can call back into Mesa.
	for _, s := range m.servers {
		if s.GetType() == typ {
			return s
		}
	}
	return nil
}
