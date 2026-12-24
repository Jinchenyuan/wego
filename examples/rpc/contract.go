// Package rpcexample demonstrates a generated Wego contract without Mesa.
package rpcexample

import (
	"context"

	"google.golang.org/protobuf/types/known/wrapperspb"
)

//go:generate go run ../../cmd/wego-gen -type Echo -service echo -transport wego

// Echo mixes ordinary JSON methods with binary Protobuf and Raw methods.
type Echo interface {
	Ping(context.Context) error
	Join(ctx context.Context, left, right string) (string, error)
	Message(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error)
	Bytes(context.Context, []byte) ([]byte, error)
}
