package etcd

type ClientConnType int

const (
	ClientNonTLS ClientConnType = iota
	ClientTLS
	ClientTLSAndNonTLS
)

// ClientConfig is retained for NewCtl compatibility. Use NewCtlWithConfig
// and set clientv3.Config.TLS to configure TLS.
type ClientConfig struct {
	ConnectionType ClientConnType
	CertAuthority  bool
	AutoTLS        bool
	RevokeCerts    bool
}

type AuthConfig struct {
	Username string
	Password string
}

func (cfg AuthConfig) Empty() bool {
	return cfg.Username == "" && cfg.Password == ""
}

type ClientOption func(any)
