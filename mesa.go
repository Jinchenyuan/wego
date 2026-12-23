package wego

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Jinchenyuan/wego/logger"
	"github.com/Jinchenyuan/wego/pubsub"
	"github.com/Jinchenyuan/wego/reminder"
	"github.com/Jinchenyuan/wego/telemetry"
	"github.com/Jinchenyuan/wego/third_party/etcd"
	"github.com/Jinchenyuan/wego/transport"
	httptransport "github.com/Jinchenyuan/wego/transport/http"
	"github.com/Jinchenyuan/wego/transport/micro"
	"github.com/gin-gonic/gin"
	redis "github.com/redis/go-redis/v9"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"go-micro.dev/v5/client"
)

var log *logger.Logger

var ErrRuntimeStarted = errors.New("mesa runtime already started")
var ErrReminderDBNotConfigured = errors.New("reminder db is not configured")
var ErrReminderNotifierNotConfigured = errors.New("reminder notifier is not configured")
var ErrEtcdNotConfigured = errors.New("etcd is not configured")

var ErrMicroNotConfigured = errors.New("go-micro transport is not configured")

type RuntimeState string

const (
	StateNew      RuntimeState = "new"
	StateStarting RuntimeState = "starting"
	StateRunning  RuntimeState = "running"
	StateStopping RuntimeState = "stopping"
	StateStopped  RuntimeState = "stopped"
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

type stopper interface{ Stop(context.Context) error }

type Mesa struct {
	opts         options
	etcdCtl      *etcd.Ctl
	registryCtl  *etcd.Ctl // owned only when registry settings differ
	DB           *bun.DB
	Redis        *redis.Client
	Metrics      *telemetry.Registry
	Telemetry    *telemetry.Runtime
	microService *micro.Service

	runtimeMu      sync.RWMutex
	state          RuntimeState
	runtimeCtx     context.Context
	runtimeCancel  context.CancelFunc
	components     []Component
	componentIndex map[string]Component
	servers        []transport.Server
	shutdownDone   chan struct{}
	shutdownErr    error
}

func New(opts ...Options) (*Mesa, error) {
	o := options{}
	for _, opt := range opts {
		opt(&o)
	}
	initLogger(o)
	if o.Telemetry.Enabled && strings.TrimSpace(o.Telemetry.ServiceName) == "" {
		o.Telemetry.ServiceName = strings.TrimSpace(o.profile.Name)
	}

	tracing, telemetryErr := telemetry.New(context.Background(), o.Telemetry)
	if telemetryErr != nil {
		return nil, fmt.Errorf("initialize telemetry: %w", telemetryErr)
	}
	m := &Mesa{opts: o, state: StateNew, componentIndex: make(map[string]Component), shutdownDone: make(chan struct{}), Metrics: telemetry.NewRegistry(), Telemetry: tracing}
	var err error
	if o.dsn != "" {
		m.DB, err = newDB(o.dsn, m.Telemetry, m.Metrics)
		if err != nil {
			_ = m.Telemetry.Shutdown(context.Background())
			return nil, fmt.Errorf("connect postgres: %w", err)
		}
	}
	if o.RedisConfig.Addr != "" {
		m.Redis, err = newRedis(o.RedisConfig, m.Telemetry, m.Metrics)
		if err != nil {
			_ = m.closeDB()
			_ = m.Telemetry.Shutdown(context.Background())
			return nil, fmt.Errorf("connect redis: %w", err)
		}
	}
	if len(o.EtcdConfig.Endpoints) > 0 {
		m.etcdCtl, err = etcd.NewCtl(etcd.ClientConfig{ConnectionType: etcd.ClientNonTLS}, etcd.WithEndpoints(o.EtcdConfig.Endpoints), etcd.WithAuth(o.EtcdConfig.Username, o.EtcdConfig.Password))
		if err != nil {
			_ = m.closeRedis()
			_ = m.closeDB()
			_ = m.Telemetry.Shutdown(context.Background())
			return nil, fmt.Errorf("connect etcd: %w", err)
		}
	}
	if o.HttpPort > 0 {
		hcfg := o.HTTPConfig
		hs := httptransport.NewHTTPServer(httptransport.WithHost(net.ParseIP("0.0.0.0")), httptransport.WithPort(o.HttpPort), httptransport.WithType(transport.HTTP), httptransport.WithTimeouts(hcfg.ReadHeaderTimeout, hcfg.ReadTimeout, hcfg.WriteTimeout, hcfg.IdleTimeout), httptransport.WithMaxHeaderBytes(hcfg.MaxHeaderBytes), httptransport.WithMaxBodyBytes(hcfg.MaxBodyBytes), httptransport.WithRequestTimeout(hcfg.RequestTimeout), httptransport.WithAccessLog(hcfg.DisableAccessLog, hcfg.AccessLogSampleRate, hcfg.SlowRequestThreshold), httptransport.WithTelemetry(m.Telemetry, m.Metrics))
		m.registerHealthRoutes(hs)
		m.servers = append(m.servers, hs)
	}
	if o.serviceScheme.Name != "" {
		if len(o.EtcdConfig.Endpoints) == 0 {
			_ = m.closeResources()
			_ = m.Telemetry.Shutdown(context.Background())
			return nil, ErrEtcdNotConfigured
		}
		ctl, err := m.rpcController()
		if err != nil {
			_ = m.closeResources()
			_ = m.Telemetry.Shutdown(context.Background())
			return nil, fmt.Errorf("connect RPC registry: %w", err)
		}
		m.microService = micro.NewMicroServer(micro.WithRegistry(ctl.Registry()), micro.WithType(transport.MICRO_SERVER), micro.WithServiceScheme(o.serviceScheme), micro.WithTelemetry(m.Telemetry))
		m.servers = append(m.servers, m.microService)
	}
	for _, server := range o.Servers {
		if m.microService == nil {
			m.microService, _ = server.(*micro.Service)
		}
		m.servers = append(m.servers, server)
	}
	if err := m.registerDefaultComponents(); err != nil {
		_ = m.closeResources()
		_ = m.Telemetry.Shutdown(context.Background())
		return nil, err
	}
	SetGlobalMesa(m)
	return m, nil
}

// Preserve go-micro's registry-only environment overrides. The common
// path shares Mesa's existing connection, including its shutdown.
func (m *Mesa) rpcController() (*etcd.Ctl, error) {
	cfg := m.opts.EtcdConfig
	addrs := cfg.Endpoints
	if addr := os.Getenv("MICRO_REGISTRY_ADDRESS"); addr != "" {
		addrs = []string{addr}
	}
	user, password := os.Getenv("ETCD_USERNAME"), os.Getenv("ETCD_PASSWORD")
	if user == "" || password == "" {
		user, password = cfg.Username, cfg.Password
	}
	if slices.Equal(addrs, cfg.Endpoints) && user == cfg.Username && password == cfg.Password {
		return m.etcdCtl, nil
	}
	ctl, err := etcd.NewCtl(etcd.ClientConfig{ConnectionType: etcd.ClientNonTLS}, etcd.WithEndpoints(addrs), etcd.WithAuth(user, password))
	if err == nil {
		m.registryCtl = ctl
	}
	return ctl, err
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
	m.state = StateStarting
	signalCtx, stopSignals := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	m.runtimeCtx, m.runtimeCancel = context.WithCancel(signalCtx)
	servers := append([]transport.Server(nil), m.servers...)
	components := append([]Component(nil), m.components...)
	m.runtimeMu.Unlock()
	defer stopSignals()

	started := make([]any, 0, len(servers)+len(components))
	for _, server := range servers {
		if m.runtimeCtx.Err() != nil {
			m.rollbackStartup(started)
			return m.shutdownErr
		}
		if err := server.Start(m.runtimeCtx); err != nil {
			m.runtimeCancel()
			m.rollbackStartup(started)
			return fmt.Errorf("start server type %d: %w", server.GetType(), err)
		}
		started = append(started, server)
	}
	for _, component := range components {
		if m.runtimeCtx.Err() != nil {
			m.rollbackStartup(started)
			return m.shutdownErr
		}
		if err := component.Start(m.runtimeCtx); err != nil {
			m.runtimeCancel()
			m.rollbackStartup(started)
			return fmt.Errorf("start component %s: %w", component.Name(), err)
		}
		started = append(started, component)
	}
	m.runtimeMu.Lock()
	m.state = StateRunning
	m.runtimeMu.Unlock()
	<-m.runtimeCtx.Done()
	return m.Shutdown(context.Background())
}

func (m *Mesa) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.runtimeMu.Lock()
	if m.state == StateStopped {
		err := m.shutdownErr
		m.runtimeMu.Unlock()
		return err
	}
	// Run owns rollback while a server or component is starting. Cancel
	// startup and let Run signal completion after all resources are released.
	if m.state == StateStarting || m.state == StateStopping {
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
	if m.runtimeCancel != nil {
		m.runtimeCancel()
	}
	items := make([]any, 0, len(m.components)+len(m.servers))
	for i := len(m.components) - 1; i >= 0; i-- {
		items = append(items, m.components[i])
	}
	for i := len(m.servers) - 1; i >= 0; i-- {
		items = append(items, m.servers[i])
	}
	m.runtimeMu.Unlock()

	err := stopItems(ctx, items)
	err = errors.Join(err, m.closeResources())
	err = errors.Join(err, m.Telemetry.Shutdown(ctx))
	m.runtimeMu.Lock()
	m.shutdownErr = err
	m.state = StateStopped
	close(m.shutdownDone)
	m.runtimeMu.Unlock()
	return err
}

func stopItems(ctx context.Context, items []any) error {
	var result error
	for _, item := range items {
		if ctx.Err() != nil {
			// Micro services have no independent context watcher. Even when
			// out of time, close each listener and cancel its active requests.
			if _, ok := item.(*micro.Service); !ok {
				continue
			}
		}
		if s, ok := item.(stopper); ok {
			result = errors.Join(result, s.Stop(ctx))
		}
	}
	if err := ctx.Err(); err != nil && !errors.Is(result, err) {
		return errors.Join(result, err)
	}
	return result
}

func (m *Mesa) rollbackStartup(started []any) {
	m.runtimeMu.Lock()
	m.state = StateStopping
	m.runtimeMu.Unlock()
	ctx := context.Background()
	err := stopItems(ctx, started)
	// A proxy may already have initialized the selector before Start ran.
	if m.microService != nil {
		err = errors.Join(err, m.microService.Stop(ctx))
	}
	err = errors.Join(err, m.closeResources(), m.Telemetry.Shutdown(ctx))
	m.runtimeMu.Lock()
	m.shutdownErr = err
	m.state = StateStopped
	close(m.shutdownDone)
	m.runtimeMu.Unlock()
}

func (m *Mesa) State() RuntimeState { m.runtimeMu.RLock(); defer m.runtimeMu.RUnlock(); return m.state }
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
	state, db, rdb, etcdCtl := m.state, m.DB, m.Redis, m.etcdCtl
	m.runtimeMu.RUnlock()
	status := HealthStatus{OK: state == StateRunning, State: state, Checks: map[string]HealthCheck{}}
	check := func(name string, err error) {
		item := HealthCheck{OK: err == nil}
		if err != nil {
			item.Error = err.Error()
			status.OK = false
		}
		status.Checks[name] = item
	}
	if db != nil {
		check("postgres", db.PingContext(checkCtx))
	}
	if rdb != nil {
		check("redis", rdb.Ping(checkCtx).Err())
	}
	if etcdCtl != nil {
		_, err := etcdCtl.Get(checkCtx, "__wego_health__")
		check("etcd", err)
	}
	rpcCount := 0
	for _, srv := range m.servers {
		if s, ok := srv.(*micro.Service); ok {
			rpcCount++
			key := "rpc"
			if rpcCount > 1 {
				key = fmt.Sprintf("rpc.%d", rpcCount)
			}
			check(key, s.CheckRegistration(checkCtx))
		}
	}
	return status
}

func (m *Mesa) registerHealthRoutes(server *httptransport.Server) {
	server.GetEngine().GET("/livez", func(c *gin.Context) {
		status := m.Liveness()
		code := 200
		if !status.OK {
			code = 503
		}
		c.JSON(code, status)
	})
	server.GetEngine().GET("/readyz", func(c *gin.Context) {
		status := m.Readiness(c.Request.Context())
		code := 200
		if !status.OK {
			code = 503
		}
		c.JSON(code, status)
	})
	server.GetEngine().GET("/metrics", gin.WrapH(m.Metrics.Handler()))
}

func (m *Mesa) GetServerByType(typ transport.NetType) transport.Server {
	m.runtimeMu.RLock()
	defer m.runtimeMu.RUnlock()
	for _, s := range m.servers {
		if s.GetType() == typ {
			return s
		}
	}
	return nil
}

// RegisterRemote publishes one generated handler before Run.
func (m *Mesa) RegisterRemote(handler any) error {
	if m == nil || m.microService == nil {
		return ErrMicroNotConfigured
	}
	m.runtimeMu.RLock()
	defer m.runtimeMu.RUnlock()
	if m.state != StateNew {
		return ErrRuntimeStarted
	}
	return m.microService.RegisterRemote(handler)
}

// RemoteClient returns the shared client used by generated proxies.
func (m *Mesa) RemoteClient() (client.Client, error) {
	if m == nil || m.microService == nil {
		return nil, ErrMicroNotConfigured
	}
	m.runtimeMu.RLock()
	defer m.runtimeMu.RUnlock()
	if m.state == StateStopping || m.state == StateStopped {
		return nil, micro.ErrStopped
	}
	return m.microService.RemoteClient()
}

func (m *Mesa) RegisterComponent(items ...Component) error {
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	if m.state != "" && m.state != StateNew {
		return ErrRuntimeStarted
	}
	for _, c := range items {
		if c == nil {
			return errors.New("component is nil")
		}
		name := normalizeComponentName(c.Name())
		if name == "" {
			return errors.New("component name is empty")
		}
		if _, ok := m.componentIndex[name]; ok {
			return fmt.Errorf("%w: %s", ErrComponentExists, name)
		}
		m.components = append(m.components, c)
		m.componentIndex[name] = c
	}
	return nil
}
func (m *Mesa) GetComponent(name string) (Component, bool) {
	if m == nil {
		return nil, false
	}
	m.runtimeMu.RLock()
	defer m.runtimeMu.RUnlock()
	c, ok := m.componentIndex[normalizeComponentName(name)]
	return c, ok
}
func (m *Mesa) MustGetComponent(name string) Component {
	c, ok := m.GetComponent(name)
	if !ok {
		panic(fmt.Sprintf("%v: %s", ErrComponentNotFound, name))
	}
	return c
}
func (m *Mesa) GetPubSub() (*pubsub.Service, bool) {
	return GetComponentAs[*pubsub.Service](m, "pubsub")
}
func (m *Mesa) MustGetPubSub() *pubsub.Service {
	return MustGetComponentAs[*pubsub.Service](m, "pubsub")
}
func (m *Mesa) GetReminder() (*reminder.Service, bool) {
	return GetComponentAs[*reminder.Service](m, "reminder")
}
func (m *Mesa) MustGetReminder() *reminder.Service {
	return MustGetComponentAs[*reminder.Service](m, "reminder")
}
func (m *Mesa) Components() []Component {
	if m == nil {
		return nil
	}
	m.runtimeMu.RLock()
	defer m.runtimeMu.RUnlock()
	return append([]Component(nil), m.components...)
}

func newDB(dsn string, tracing *telemetry.Runtime, metrics *telemetry.Registry) (*bun.DB, error) {
	conn := pgdriver.NewConnector(pgdriver.WithDSN(dsn), pgdriver.WithDialTimeout(5*time.Second))
	sqldb := sql.OpenDB(conn)
	sqldb.SetMaxOpenConns(50)
	sqldb.SetMaxIdleConns(25)
	sqldb.SetConnMaxLifetime(30 * time.Minute)
	sqldb.SetConnMaxIdleTime(5 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := sqldb.PingContext(ctx); err != nil {
		_ = sqldb.Close()
		return nil, err
	}
	db := bun.NewDB(sqldb, pgdialect.New())
	db.AddQueryHook(telemetry.NewBunQueryHook(tracing, metrics))
	return db, nil
}
func newRedis(cfg RedisConfig, tracing *telemetry.Runtime, metrics *telemetry.Registry) (*redis.Client, error) {
	rdb := redis.NewClient(&redis.Options{Addr: cfg.Addr, Password: cfg.Password, DB: cfg.DB, TLSConfig: cfg.TLSConfig, DialTimeout: 5 * time.Second, ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second, PoolSize: 50, MinIdleConns: 10})
	rdb.AddHook(telemetry.NewRedisHook(tracing, metrics))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, err
	}
	return rdb, nil
}
func (m *Mesa) closeDB() error {
	if m.DB != nil {
		err := m.DB.Close()
		m.DB = nil
		return err
	}
	return nil
}
func (m *Mesa) closeRedis() error {
	if m.Redis != nil {
		err := m.Redis.Close()
		m.Redis = nil
		return err
	}
	return nil
}
func (m *Mesa) closeResources() error {
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	return m.closeResourcesLocked()
}

func (m *Mesa) closeResourcesLocked() error {
	if m.registryCtl != nil {
		m.registryCtl.Close()
		m.registryCtl = nil
	}
	if m.etcdCtl != nil {
		m.etcdCtl.Close()
		m.etcdCtl = nil
	}
	return errors.Join(m.closeRedis(), m.closeDB())
}
func initLogger(opts options) {
	l := logger.GetLogger(opts.profile.Name)
	l.SetLevel(opts.LogLevel)
	SetGlobalLogger(l)
	log = l
}
func (m *Mesa) registerDefaultComponents() error {
	for _, registrar := range defaultComponentRegistrars {
		if registrar.enabled != nil && registrar.enabled(m.opts) {
			if err := registrar.register(m); err != nil {
				return fmt.Errorf("register default component %s: %w", registrar.name, err)
			}
		}
	}
	return nil
}
