// Package defaultselector installs Kratos's own WRR before its gRPC package
// captures the global builder. In v3.0.0 balancer.go initializes before
// client.go. Without this step the first ready connection uses a nil builder.
package defaultselector

import (
	"github.com/go-kratos/kratos/v3/selector"
	"github.com/go-kratos/kratos/v3/selector/wrr"
)

func init() {
	if selector.GlobalSelector() == nil {
		selector.SetGlobalSelector(wrr.NewBuilder())
	}
}
