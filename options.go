package wego

import (
	"slices"
	"time"

	"github.com/Jinchenyuan/wego/logger"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/telemetry"
	"github.com/Jinchenyuan/wego/transport"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type Options func(o *options)

type HTTPConfig struct {
	Host                  string // Optional IPv4 or IPv6 address. Empty listens on all interfaces.
	MaxConcurrentRequests int    // Zero disables the business request limit.
	Port                  int
	ReadHeaderTimeout     time.Duration
	ReadTimeout           time.Duration
	WriteTimeout          time.Duration
	IdleTimeout           time.Duration
	MaxHeaderBytes        int
	MaxBodyBytes          int64
	RequestTimeout        time.Duration
	DisableAccessLog      bool
	AccessLogSampleRate   float64 // 0 uses the default 10%; 1 logs every successful request.
	SlowRequestThreshold  time.Duration
}

type Profile struct {
	Name string
}

type options struct {
	shutdownTimeout time.Duration
	LogLevel        logger.Level
	Telemetry       telemetry.Config

	HttpPort   int
	HTTPConfig HTTPConfig

	EtcdConfig clientv3.Config

	Servers []transport.Server

	resources []ResourceFactory
	factories []ComponentFactory

	rpc              RPCConfig
	nativeRegistry   RPCRegistry
	registrySet      bool
	nativeOptions    []direct.Option
	routingTelemetry bool

	profile Profile
}

// WithShutdownTimeout bounds graceful shutdown, including startup rollback.
// Zero uses 30 seconds. A shorter Shutdown context takes precedence.
func WithShutdownTimeout(d time.Duration) Options {
	return func(o *options) { o.shutdownTimeout = d }
}

func WithProfile(p Profile) Options {
	return func(o *options) {
		o.profile = p
	}
}

func WithTelemetry(cfg telemetry.Config) Options {
	return func(o *options) { o.Telemetry = cfg }
}

func WithServiceScheme(scheme ServiceScheme) Options {
	return func(o *options) {
		o.rpc.Service = scheme
	}
}

func WithHttpPort(port int) Options {
	return func(o *options) {
		o.HttpPort = port
	}
}

func WithHTTPConfig(cfg HTTPConfig) Options {
	return func(o *options) {
		o.HTTPConfig = cfg
		if cfg.Port != 0 {
			o.HttpPort = cfg.Port
		}
	}
}

func WithLogLevel(level logger.Level) Options {
	return func(o *options) {
		o.LogLevel = level
	}
}

// WithServers replaces the additional servers. Mesa snapshots the list and
// starts them in order after its built-in servers.
func WithServers(servers ...transport.Server) Options {
	servers = slices.Clone(servers)
	return func(o *options) {
		o.Servers = servers
	}
}

// WithEtcdConfig configures Mesa's shared etcd client. All native fields
// are forwarded. Dialing blocks with a default timeout of five seconds.
func WithEtcdConfig(config clientv3.Config) Options {
	return func(o *options) {
		o.EtcdConfig = config
	}
}
