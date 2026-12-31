package wego

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math"
	"net"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/logger"
	"github.com/Jinchenyuan/wego/telemetry"
	"github.com/Jinchenyuan/wego/transport"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
)

func TestConfigValidateReportsField(t *testing.T) {
	cfg := Config{
		HTTP: HTTPConfig{Port: 70000},
	}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error")
	}
	var configErr *ConfigError
	if !errors.As(err, &configErr) {
		t.Fatalf("expected ConfigError, got %T", err)
	}
}

func TestConfigOptions(t *testing.T) {
	cfg := Config{
		HTTP:    HTTPConfig{Port: 8080},
		Profile: Profile{Name: "test"},
	}
	opts, err := cfg.Options()
	if err != nil {
		t.Fatalf("Options() error = %v", err)
	}
	var applied options
	for _, opt := range opts {
		opt(&applied)
	}
	if applied.HttpPort != 8080 || applied.profile != cfg.Profile {
		t.Fatalf("options not applied: %+v", applied)
	}
}

func TestConfigValidationParity(t *testing.T) {
	badHTTP := HTTPConfig{Port: -1}
	badTelemetry := telemetry.Config{TraceSampleRatio: 2}
	badLimits := clientv3.Config{MaxCallRecvMsgSize: 1024, MaxCallSendMsgSize: 2048}
	badSync := clientv3.Config{AutoSyncInterval: -1}
	badRPC := RPCConfig{ListenAddress: "localhost:invalid"}
	for _, tc := range []struct {
		field string
		cfg   Config
		opt   Options
	}{
		{"http.access_log_sample_rate", Config{HTTP: HTTPConfig{AccessLogSampleRate: math.NaN()}}, WithHTTPConfig(HTTPConfig{AccessLogSampleRate: math.NaN()})},
		{"telemetry.trace_sample_ratio", Config{Telemetry: telemetry.Config{TraceSampleRatio: math.NaN()}}, WithTelemetry(telemetry.Config{TraceSampleRatio: math.NaN()})},
		{"log_level", Config{LogLevel: "verbose"}, WithLogLevel(logger.Level(42))},
		{"etcd.dial_options[0]", Config{Etcd: clientv3.Config{DialOptions: []grpc.DialOption{nil}}}, WithEtcdConfig(clientv3.Config{DialOptions: []grpc.DialOption{nil}})},
		{"shutdown_timeout", Config{ShutdownTimeout: -1}, WithShutdownTimeout(-1)},
		{"http.host", Config{HTTP: HTTPConfig{Host: "not-an-ip"}}, WithHTTPConfig(HTTPConfig{Host: "not-an-ip"})},
		{"http.max_concurrent_requests", Config{HTTP: HTTPConfig{MaxConcurrentRequests: -1}}, WithHTTPConfig(HTTPConfig{MaxConcurrentRequests: -1})},
		{"http.port", Config{HTTP: badHTTP}, WithHTTPConfig(badHTTP)},
		{"http.port", Config{HTTP: badHTTP}, WithHttpPort(-1)},
		{"http.request_timeout", Config{HTTP: HTTPConfig{RequestTimeout: -1}}, WithHTTPConfig(HTTPConfig{RequestTimeout: -1})},
		{"telemetry.trace_sample_ratio", Config{Telemetry: badTelemetry}, WithTelemetry(badTelemetry)},
		{"etcd.auth", Config{Etcd: clientv3.Config{Username: "user"}}, WithEtcdConfig(clientv3.Config{Username: "user"})},
		{"etcd.auto_sync_interval", Config{Etcd: badSync}, WithEtcdConfig(badSync)},
		{"etcd.max_call_recv_msg_size", Config{Etcd: badLimits}, WithEtcdConfig(badLimits)},
		{"etcd.dial_timeout", Config{Etcd: clientv3.Config{DialTimeout: -1}}, WithEtcdConfig(clientv3.Config{DialTimeout: -1})},
		{"rpc.listen_address", Config{RPC: badRPC}, WithRPCConfig(badRPC)},
	} {
		t.Run(tc.field, func(t *testing.T) {
			_, optionsErr := tc.cfg.Options()
			m, newErr := New(tc.opt)
			if m != nil {
				defer m.Shutdown(t.Context())
			}
			for _, err := range []error{tc.cfg.Validate(), optionsErr, newErr} {
				var field *ConfigError
				if !errors.As(err, &field) || field.Field != tc.field {
					t.Fatalf("want %s, got %v", tc.field, err)
				}
			}
		})
	}
}

func TestValidateBeforeInitialization(t *testing.T) {
	before := GetGlobalLogger()
	var dialed atomic.Bool
	cfg := clientv3.Config{
		Endpoints:   []string{"localhost:2379"},
		DialTimeout: time.Second,
		DialOptions: []grpc.DialOption{
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
				dialed.Store(true)
				return nil, errors.New("unexpected dial")
			}),
		},
	}
	missing := errors.New("missing dependency")
	opts := []Options{
		WithProfile(Profile{Name: t.Name()}), WithEtcdConfig(cfg), WithHttpPort(65536),
		WithComponentFactory(ComponentFactory{
			Validate: func(has func(string) bool) error { return missing },
			New: func(*Mesa) (Component, error) {
				t.Fatal("unexpected component initialization")
				return nil, nil
			},
		}),
	}
	_, err := New(opts...)
	for _, got := range []error{err, ValidateOptions(opts...)} {
		if !errors.Is(got, missing) || !strings.Contains(got.Error(), "http.port") {
			t.Fatal(got)
		}
	}
	if dialed.Load() || GetGlobalLogger() != before {
		t.Fatal("invalid options triggered initialization")
	}
	if _, err := New(WithProfile(Profile{Name: t.Name()}), WithWegoRPCRoutingTelemetry()); !errors.Is(err, ErrEtcdNotConfigured) || GetGlobalLogger() != before {
		t.Fatalf("expected registry check before logger initialization, got %v", err)
	}
}

func TestFinalOptionValues(t *testing.T) {
	opts, err := (Config{Profile: Profile{Name: "old"}, HTTP: HTTPConfig{Port: 8080}}).Options()
	if err != nil {
		t.Fatal(err)
	}
	opts = append(opts, WithProfile(Profile{Name: " new "}), WithHttpPort(-1),
		WithHTTPConfig(HTTPConfig{Port: 9090}), WithHTTPConfig(HTTPConfig{ReadTimeout: time.Second}))
	m, err := New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown(t.Context())
	if m.opts.HttpPort != 9090 || m.opts.HTTPConfig.Port != 9090 || m.opts.Telemetry.ServiceName != "new" {
		t.Fatal("expected the final effective port and profile")
	}
	if _, err := New(append(opts, WithHttpPort(-1))...); err == nil {
		t.Fatal("an invalid override bypassed validation")
	}
}

func TestMesaEtcdTLS(t *testing.T) {
	// A real HTTP/2 handshake is sufficient for the etcd client to connect.
	server := httptest.NewUnstartedServer(nil)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	var dialed, verified atomic.Bool
	type key struct{}
	cfg := clientv3.Config{
		Endpoints:   []string{server.URL},
		DialTimeout: 3 * time.Second,
		Context:     context.WithValue(t.Context(), key{}, "client"),
		TLS: &tls.Config{RootCAs: roots, VerifyConnection: func(cs tls.ConnectionState) error {
			verified.Store(len(cs.VerifiedChains) > 0 && cs.NegotiatedProtocol == "h2")
			return nil
		}},
		DialOptions: []grpc.DialOption{
			grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
				dialed.Store(true)
				return new(net.Dialer).DialContext(ctx, "tcp", addr)
			}),
		},
	}
	opts, err := (Config{Etcd: cfg}).Options()
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	clientCtx := m.etcdCtl.Client().Ctx()
	if !dialed.Load() || !verified.Load() || clientCtx.Value(key{}) != "client" {
		t.Error("expected the configured dialer, verified TLS and client context")
	}
	if err := m.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if clientCtx.Err() == nil || cfg.Context.Err() != nil {
		t.Fatal("Mesa must close the shared client without canceling its parent")
	}
}

func TestShutdownTimeoutConfig(t *testing.T) {
	for _, d := range []time.Duration{0, 3 * time.Second} {
		opts, err := (Config{ShutdownTimeout: d}).Options()
		if err != nil {
			t.Fatal(err)
		}
		got, err := prepareOptions(opts)
		if err != nil {
			t.Fatal(err)
		}
		want := d
		if want == 0 {
			want = 30 * time.Second
		}
		if got.shutdownTimeout != want {
			t.Fatalf("timeout=%s, want %s", got.shutdownTimeout, want)
		}
	}
}

func TestRejectNilExtensionsBeforeOpen(t *testing.T) {
	for _, tc := range []struct {
		field string
		opt   Options
	}{
		{"servers[0]", WithServers(nil)},
		{"servers[0]", WithServers((*lifecycleServer)(nil))},
		{"rpc.options[0]", WithWegoRPCOptions(nil)},
	} {
		opts := []Options{tc.opt, WithResource(ResourceFactory{Name: "unused", Open: func(*telemetry.Runtime, *telemetry.Registry) (Resource, error) {
			t.Fatal("resource opened")
			return Resource{}, nil
		}})}
		_, newErr := New(opts...)
		for _, err := range []error{ValidateOptions(opts...), newErr} {
			var field *ConfigError
			if !errors.As(err, &field) || field.Field != tc.field {
				t.Errorf("want %s, got %v", tc.field, err)
			}
		}
	}
}

func TestServerOptionsSnapshot(t *testing.T) {
	server := &lifecycleServer{}
	items := []transport.Server{server}
	opt := WithServers(items...)
	items[0] = nil
	o, err := prepareOptions([]Options{opt})
	if err != nil || o.Servers[0] != server {
		t.Fatalf("server option changed: %v", err)
	}
}

func TestLogLevelDefaults(t *testing.T) {
	for _, tc := range []struct {
		opts []Options
		want logger.Level
	}{
		{nil, logger.Info},
		{[]Options{WithLogLevel(logger.Debug)}, logger.Debug},
	} {
		o, err := prepareOptions(tc.opts)
		if err != nil || o.LogLevel != tc.want {
			t.Errorf("got %v, %v", o.LogLevel, err)
		}
	}
}
