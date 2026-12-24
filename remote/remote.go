// Package remote defines the dependencies of generated Mesa RPC contracts.
package remote

import "github.com/Jinchenyuan/wego/rpc"

type Registrar = rpc.Registrar

type ClientProvider interface {
	RPCClient() (rpc.Client, error)
}

var (
	ErrInvalidClient  = rpc.ErrInvalidClient
	ErrInvalidHandler = rpc.ErrInvalidHandler
)

func IsNil(v any) bool { return rpc.IsNil(v) }
