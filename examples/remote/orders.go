package remoteexample

import (
	"context"

	"github.com/Jinchenyuan/wego/remote"
)

//go:generate go run ../../cmd/wego-gen -type OrdersRemote -service orders

type Order struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// OrdersRemote is the RPC contract. The generator creates a typed client and
// an adapter that registers an OrdersService implementation with Mesa.
type OrdersRemote interface {
	Preview(ctx context.Context, order Order) (Order, error)
	Get(ctx context.Context, id string) (Order, error)
	Cancel(ctx context.Context, id string) error
}

type OrdersService struct{}

func (OrdersService) Get(_ context.Context, id string) (Order, error) {
	if id == "" {
		return Order{}, remote.NewError("invalid_argument", "order id is required")
	}
	return Order{ID: id, Status: "accepted"}, nil
}

func (OrdersService) Cancel(_ context.Context, id string) error {
	if id == "" {
		return remote.NewError("invalid_argument", "order id is required")
	}
	return nil
}

func (OrdersService) Preview(_ context.Context, order Order) (Order, error) {
	return order, nil
}
