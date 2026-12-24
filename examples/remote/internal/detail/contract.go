// Package detail contains the multi-field RPC used by the Orders benchmarks.
package detail

import "context"

//go:generate go run ../../../../cmd/wego-gen -type Details -service orders -fast-json
//go:generate go run ../../../../cmd/wego-gen -type Details -service orders -fast-json -transport wego

type Details interface {
	Preview(context.Context, DetailedOrder) (DetailedOrder, error)
}

type DetailedOrder struct {
	ID     string      `json:"id"`
	Status string      `json:"status"`
	Items  []OrderItem `json:"items"`
}

type OrderItem struct {
	SKU       string `json:"sku"`
	Name      string `json:"name"`
	Quantity  int    `json:"quantity"`
	Cents     int    `json:"cents"`
	Available bool   `json:"available"`
}
