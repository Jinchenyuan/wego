// Package comparison contains isolated RPC benchmarks and generated clients.
package comparison

import (
	"context"

	"github.com/Jinchenyuan/wego/benchmarks/rpc/comparison/kratos/pb"
)

//go:generate protoc --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative pb/orders.proto
//go:generate go run github.com/Jinchenyuan/wego/cmd/wego-gen -type OrdersRemote -service orders -transport wego -codec protobuf

type OrdersRemote interface {
	Get(context.Context, *pb.ID) (*pb.Order, error)
	Cancel(context.Context, *pb.ID) (*pb.Empty, error)
	Preview(context.Context, *pb.Order) (*pb.Order, error)
	Rows(context.Context, *pb.Details) (*pb.Details, error)
	Track(context.Context, *pb.ID) (*pb.ID, error)
	Echo(context.Context, *pb.Label) (*pb.Label, error)
}
