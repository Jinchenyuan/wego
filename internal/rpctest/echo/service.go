// Package echo provides the Echo handler for standalone RPC tests and benchmarks.
package echo

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Jinchenyuan/wego/rpc"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type Service struct{}

func (Service) Ping(context.Context) error { return nil }
func (Service) Join(ctx context.Context, left, right string) (string, error) {
	if left == "private" {
		return "partial", errors.New("private details")
	}
	if left == "metadata" {
		return rpc.Metadata(ctx)["tenant"], nil
	}
	return left + right, nil
}
func (Service) Message(_ context.Context, m *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
	if m.Value == "error" {
		return nil, fmt.Errorf("private details: %w", rpc.NewError("invalid", "invalid input"))
	}
	return m, nil
}
func (Service) Bytes(_ context.Context, data []byte) ([]byte, error) {
	switch string(data) {
	case "private":
		return nil, errors.New("private details")
	case "oversize":
		return nil, rpc.NewError("bad", strings.Repeat("x", 9000))
	case "panic":
		panic("private details")
	case "error":
		return nil, rpc.NewError("internal", "explicit public message")
	}
	return data, nil
}
