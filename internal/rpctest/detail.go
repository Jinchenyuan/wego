package rpctest

import (
	"context"
	"fmt"
	"strings"

	"github.com/Jinchenyuan/wego/internal/rpctest/detail"
)

type DetailsService struct{}

func (DetailsService) Preview(_ context.Context, order detail.DetailedOrder) (detail.DetailedOrder, error) {
	return order, nil
}

func NewDetailedOrder() detail.DetailedOrder {
	v := detail.DetailedOrder{ID: "order-1", Status: "accepted", Items: make([]detail.OrderItem, 512)}
	for i := range v.Items {
		v.Items[i] = detail.OrderItem{
			SKU: fmt.Sprintf("SKU-%05d", i), Name: strings.Repeat("item", 11),
			Quantity: i%10 + 1, Cents: 1000 + i, Available: i%3 != 0,
		}
	}
	return v
}
