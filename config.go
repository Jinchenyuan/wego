package wego

import (
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
	"time"

	"github.com/Jinchenyuan/wego/logger"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/telemetry"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// Config is the validated, typed configuration surface for a Mesa runtime.
// Loading files, environment variables, and secrets remains the application's responsibility.
type Config struct {
	ShutdownTimeout time.Duration
	Profile         Profile
	LogLevel        string
	Telemetry       telemetry.Config
	HTTP            HTTPConfig
	RPC             RPCConfig
	Etcd            clientv3.Config
}

// ConfigError identifies an invalid configuration field.
type ConfigError struct {
	Field   string
	Message string
}

func (e *ConfigError) Error() string { return fmt.Sprintf("config %s: %s", e.Field, e.Message) }

// prepare validates the final option values before New changes global state
// or opens any resources. A registry can be supplied after Config.Options.
func (o *options) prepare() error {
	if o.shutdownTimeout == 0 {
		o.shutdownTimeout = 30 * time.Second
	}
	o.HTTPConfig.Port = o.HttpPort
	if strings.TrimSpace(o.Telemetry.ServiceName) == "" {
		o.Telemetry.ServiceName = strings.TrimSpace(o.profile.Name)
	}
	cfg := Config{
		ShutdownTimeout: o.shutdownTimeout,
		Profile:         o.profile,
		Telemetry:       o.Telemetry,
		HTTP:            o.HTTPConfig,
		RPC:             o.rpc,
		Etcd:            o.EtcdConfig,
	}
	result := errors.Join(cfg.Validate(), o.validateExtensions())
	if o.LogLevel.String() == "" {
		result = errors.Join(result, &ConfigError{Field: "log_level", Message: "invalid log level"})
	}
	for i, s := range o.Servers {
		if rpc.IsNil(s) {
			result = errors.Join(result, &ConfigError{Field: fmt.Sprintf("servers[%d]", i), Message: "nil server"})
		}
	}
	for i, opt := range o.nativeOptions {
		if opt == nil {
			result = errors.Join(result, &ConfigError{Field: fmt.Sprintf("rpc.options[%d]", i), Message: "nil option"})
		}
	}
	if o.registrySet {
		if rpc.IsNil(o.nativeRegistry) {
			result = errors.Join(result, fmt.Errorf("%w: nil registry", ErrWegoRPCNotConfigured))
		}
	} else if len(o.EtcdConfig.Endpoints) == 0 && (o.rpc != (RPCConfig{}) || len(o.nativeOptions) != 0 || o.routingTelemetry) {
		result = errors.Join(result, ErrEtcdNotConfigured)
	}
	return result
}

// ValidateOptions applies the same checks as New without opening resources
// or publishing a runtime. Include registry overrides and all integrations.
func ValidateOptions(opts ...Options) error {
	_, err := prepareOptions(opts)
	return err
}

func prepareOptions(opts []Options) (options, error) {
	o := options{LogLevel: logger.Info}
	for _, opt := range opts {
		if opt == nil {
			return o, &ConfigError{Field: "options", Message: "nil option"}
		}
		opt(&o)
	}
	err := o.prepare()
	return o, err
}

func (c Config) Validate() error {
	result := c.RPC.validate()
	invalid := func(field, message string) {
		result = errors.Join(result, &ConfigError{Field: field, Message: message})
	}
	if level := strings.TrimSpace(c.LogLevel); level != "" && !strings.EqualFold(level, logger.ParseLevel(level).String()) {
		invalid("log_level", "must be debug, info, warn, error or fatal")
	}
	if c.HTTP.Host != "" && net.ParseIP(c.HTTP.Host) == nil {
		invalid("http.host", "must be an IPv4 or IPv6 address")
	}
	if c.HTTP.MaxConcurrentRequests < 0 {
		invalid("http.max_concurrent_requests", "must not be negative")
	}
	if c.HTTP.Port < 0 || c.HTTP.Port > 65535 {
		invalid("http.port", "must be between 0 and 65535")
	}
	if math.IsNaN(c.Telemetry.TraceSampleRatio) || c.Telemetry.TraceSampleRatio < 0 || c.Telemetry.TraceSampleRatio > 1 {
		invalid("telemetry.trace_sample_ratio", "must be between 0 and 1")
	}
	if c.Telemetry.Enabled {
		if strings.TrimSpace(c.Telemetry.ServiceName) == "" && strings.TrimSpace(c.Profile.Name) == "" {
			invalid("telemetry.service_name", "is required when telemetry is enabled")
		}
		if strings.TrimSpace(c.Telemetry.OTLPEndpoint) == "" {
			invalid("telemetry.otlp_endpoint", "is required when telemetry is enabled")
		}
	}
	duration := func(field string, value time.Duration) {
		if value < 0 {
			invalid(field, "must not be negative")
		}
	}
	duration("shutdown_timeout", c.ShutdownTimeout)
	duration("http.read_header_timeout", c.HTTP.ReadHeaderTimeout)
	duration("http.read_timeout", c.HTTP.ReadTimeout)
	duration("http.write_timeout", c.HTTP.WriteTimeout)
	duration("http.idle_timeout", c.HTTP.IdleTimeout)
	duration("http.request_timeout", c.HTTP.RequestTimeout)
	if c.HTTP.MaxHeaderBytes < 0 {
		invalid("http.max_header_bytes", "must not be negative")
	}
	if c.HTTP.MaxBodyBytes < 0 {
		invalid("http.max_body_bytes", "must not be negative")
	}
	if math.IsNaN(c.HTTP.AccessLogSampleRate) || c.HTTP.AccessLogSampleRate < 0 || c.HTTP.AccessLogSampleRate > 1 {
		invalid("http.access_log_sample_rate", "must be between 0 and 1")
	}
	duration("http.slow_request_threshold", c.HTTP.SlowRequestThreshold)
	duration("etcd.dial_timeout", c.Etcd.DialTimeout)
	duration("etcd.auto_sync_interval", c.Etcd.AutoSyncInterval)
	if c.Etcd.MaxCallRecvMsgSize > 0 && c.Etcd.MaxCallSendMsgSize > c.Etcd.MaxCallRecvMsgSize {
		invalid("etcd.max_call_recv_msg_size", "must be at least the send limit")
	}
	for i, opt := range c.Etcd.DialOptions {
		if rpc.IsNil(opt) {
			invalid(fmt.Sprintf("etcd.dial_options[%d]", i), "nil option")
		}
	}
	for i, endpoint := range c.Etcd.Endpoints {
		if strings.TrimSpace(endpoint) == "" {
			invalid(fmt.Sprintf("etcd.endpoints[%d]", i), "must not be empty")
		}
	}
	if (c.Etcd.Username == "") != (c.Etcd.Password == "") {
		invalid("etcd.auth", "username and password must be configured together")
	}
	return result
}

// Options validates c and converts it into Mesa options.
func (c Config) Options() ([]Options, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return []Options{
		WithProfile(c.Profile),
		WithShutdownTimeout(c.ShutdownTimeout),
		WithLogLevel(logger.ParseLevel(strings.TrimSpace(c.LogLevel))),
		WithTelemetry(c.Telemetry),
		WithHTTPConfig(c.HTTP),
		WithRPCConfig(c.RPC),
		WithEtcdConfig(c.Etcd),
	}, nil
}
