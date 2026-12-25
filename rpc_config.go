package wego

import (
	"net"
	"slices"
	"strconv"

	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
)

// ServiceScheme sets the listener port and optional stable instance ID.
// Generated contracts supply the service names published in discovery.
type ServiceScheme struct {
	Name       string // Deprecated: generated contracts determine service names.
	Version    string // Deprecated: Wego RPC does not route by version.
	Port       int
	InstanceID string
}

type RPCConfig struct {
	Service ServiceScheme
	// ListenAddress overrides the loopback listener, including its port.
	ListenAddress string
}

func (cfg RPCConfig) validate() error {
	if cfg.Service.Port < 0 || cfg.Service.Port > 65535 {
		return &ConfigError{Field: "rpc.service.port", Message: "must be between 0 and 65535"}
	}
	if cfg.ListenAddress != "" {
		_, port, err := net.SplitHostPort(cfg.ListenAddress)
		_, pErr := strconv.ParseUint(port, 10, 16)
		if err != nil || pErr != nil {
			return &ConfigError{Field: "rpc.listen_address", Message: "must be a TCP host:port"}
		}
	}
	return nil
}

func WithRPCConfig(cfg RPCConfig) Options {
	return func(o *options) { o.rpc = cfg }
}

// WithWegoRPCAddress sets the native TCP bind address. Wildcard listeners
// also need direct.WithAdvertiseAddress in WithWegoRPCOptions.
func WithWegoRPCAddress(address string) Options {
	return func(o *options) { o.rpc.ListenAddress = address }
}

// RPCRegistry is a shared native registration and discovery backend.
type RPCRegistry interface {
	discovery.Registry
	discovery.Resolver
}

// WithWegoRPCRegistry borrows a registry such as *discovery.Memory. When
// omitted, native RPC shares Mesa's etcd connection.
func WithWegoRPCRegistry(r RPCRegistry) Options {
	return func(o *options) { o.nativeRegistry = r; o.registrySet = true }
}

// WithWegoRPCRoutingTelemetry records discovery client routing metrics and
// annotates existing client spans. An explicit routing observer overrides it.
func WithWegoRPCRoutingTelemetry() Options {
	return func(o *options) { o.routingTelemetry = true }
}

// WithWegoRPCOptions passes native options to the client and mux server.
// Mesa owns registry selection and appends its registry last.
func WithWegoRPCOptions(opts ...direct.Option) Options {
	opts = slices.Clone(opts)
	return func(o *options) { o.nativeOptions = append(o.nativeOptions, opts...) }
}
