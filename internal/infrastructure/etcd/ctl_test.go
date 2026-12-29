package etcd

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"reflect"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
)

func TestClientConfig(t *testing.T) {
	defaults := clientConfig(clientv3.Config{})
	if defaults.DialTimeout != 5*time.Second || len(defaults.DialOptions) != 1 {
		t.Fatal("missing blocking dial defaults")
	}

	opts := []grpc.DialOption{grpc.WithUserAgent("test"), nil}
	cfg := clientv3.Config{
		Endpoints: []string{"localhost:2379"},
		Username:  "user", Password: "pass",
		TLS:     &tls.Config{ServerName: "localhost"},
		Context: t.Context(), DialOptions: opts[:1],
		DialTimeout: 2 * time.Second, DialKeepAliveTime: time.Minute,
		DialKeepAliveTimeout: time.Second, PermitWithoutStream: true,
		AutoSyncInterval: time.Minute, RejectOldCluster: true,
		MaxCallSendMsgSize: 1024, MaxCallRecvMsgSize: 2048,
		MaxUnaryRetries: 2, BackoffWaitBetween: time.Millisecond,
	}
	got := clientConfig(cfg)
	if len(got.DialOptions) != 2 || opts[1] != nil {
		t.Fatal("dial options were dropped or appended into caller storage")
	}
	got.DialOptions = got.DialOptions[1:]
	if !reflect.DeepEqual(got, cfg) {
		t.Fatal("native client configuration changed")
	}
	got.Endpoints[0] = "other"
	got.DialOptions[0] = nil
	if cfg.Endpoints[0] != "localhost:2379" || opts[0] == nil {
		t.Fatal("client shares caller slice storage")
	}
}

func TestNewCtlWithConfigBlocksUntilTimeout(t *testing.T) {
	cfg := clientv3.Config{
		Endpoints:   []string{"localhost:2379"},
		DialTimeout: 100 * time.Millisecond,
		DialOptions: []grpc.DialOption{
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}),
		},
	}
	ctl, err := NewCtlWithConfig(cfg)
	if ctl != nil {
		ctl.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected blocking dial timeout, got %v", err)
	}
}
