package etcd_test

import (
	"net"
	"testing"

	"github.com/Jinchenyuan/wego/third_party/etcd"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
)

func TestLegacyNewCtl(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	defer server.Stop()
	go server.Serve(ln)
	ctl, err := etcd.NewCtl(etcd.ClientConfig{ConnectionType: etcd.ClientNonTLS},
		etcd.WithEndpoints([]string{ln.Addr().String()}), etcd.WithAuth("", ""))
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close()
	if got := ctl.Client().Endpoints(); len(got) != 1 || got[0] != ln.Addr().String() {
		t.Fatalf("unexpected endpoints %v", got)
	}
}

func TestNewCtlWithConfig(t *testing.T) {
	var ctl *etcd.Ctl
	ctl, err := etcd.NewCtlWithConfig(clientv3.Config{DialTimeout: -1})
	if err == nil || ctl != nil {
		t.Fatalf("expected invalid timeout to fail, got %v, %v", ctl, err)
	}
}
