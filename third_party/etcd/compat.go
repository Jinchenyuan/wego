// Package etcd preserves the original Wego etcd controller API.
//
// Deprecated: For Mesa use wego.WithEtcdConfig. For standalone clients use
// go.etcd.io/etcd/client/v3.
package etcd

import (
	"github.com/Jinchenyuan/wego/internal/infrastructure/etcd"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type (
	ClientConnType = etcd.ClientConnType
	ClientConfig   = etcd.ClientConfig
	AuthConfig     = etcd.AuthConfig
	ClientOption   = etcd.ClientOption
	Ctl            = etcd.Ctl
)

const (
	ClientNonTLS       = etcd.ClientNonTLS
	ClientTLS          = etcd.ClientTLS
	ClientTLSAndNonTLS = etcd.ClientTLSAndNonTLS
)

func NewCtl(cfg ClientConfig, opts ...ClientOption) (*Ctl, error) {
	return etcd.NewCtl(cfg, opts...)
}

func NewCtlWithConfig(cfg clientv3.Config) (*Ctl, error) {
	return etcd.NewCtlWithConfig(cfg)
}

func WithEndpoints(endpoints []string) ClientOption {
	return etcd.WithEndpoints(endpoints)
}

func WithAuth(username, password string) ClientOption {
	return etcd.WithAuth(username, password)
}
