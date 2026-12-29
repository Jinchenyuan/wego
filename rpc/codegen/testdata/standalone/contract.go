package standalone

import (
	"context"

	"google.golang.org/protobuf/types/known/wrapperspb"
)

//go:generate go run github.com/Jinchenyuan/wego/rpc/cmd/wego-gen -type Echo -transport wego

type Echo interface {
	Text(context.Context, string) (string, error)
	Message(context.Context, *wrapperspb.StringValue) (*wrapperspb.StringValue, error)
	Bytes(context.Context, []byte) ([]byte, error)
}
