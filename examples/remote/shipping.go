package remoteexample

import (
	"context"

	"google.golang.org/protobuf/types/known/wrapperspb"
)

//go:generate go run ../../cmd/wego-gen -type ShippingRemote -service shipping

// ShippingRemote shares a Mesa with OrdersRemote on one TCP listener.
// Native clients send Protobuf messages and raw labels without JSON envelopes.
type ShippingRemote interface {
	Track(ctx context.Context, id *wrapperspb.StringValue) (*wrapperspb.StringValue, error)
	Label(ctx context.Context, data []byte) ([]byte, error)
}
