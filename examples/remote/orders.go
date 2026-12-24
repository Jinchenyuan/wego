package remoteexample

import (
	"context"

	"github.com/Jinchenyuan/wego/remote"
)

//go:generate go run ../../cmd/wego-gen -type OrdersRemote -service orders
//go:generate go run ../../cmd/wego-gen -type OrdersRemote -service orders -transport wego

type Order struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// OrdersRemote is the RPC contract. The generators create separate proxies
// for Mesa and the standalone Wego TCP runtime.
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
