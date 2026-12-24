// Package tracefields separates W3C fields from application metadata.
// Incoming fields must never be injected directly into a nested call.
package tracefields

import (
	"context"

	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
)

type incoming struct{}
type outgoing struct{}

// Extract consumes the reserved fields even if tracing is disabled.
func Extract(ctx context.Context, md map[string]string) context.Context {
	var fields map[string]string
	for _, key := range [...]string{protocol.TraceParent, protocol.TraceState, protocol.Baggage} {
		if v, ok := md[key]; ok {
			if fields == nil {
				fields = make(map[string]string, 3)
			}
			fields[key] = v
			delete(md, key)
		}
	}
	if len(fields) == 0 {
		return ctx
	}
	return context.WithValue(ctx, incoming{}, fields)
}

func Incoming(ctx context.Context) map[string]string {
	m, _ := ctx.Value(incoming{}).(map[string]string)
	return m
}

func Inject(ctx context.Context, fields map[string]string) context.Context {
	return context.WithValue(ctx, outgoing{}, fields)
}

func Outgoing(ctx context.Context) map[string]string {
	m, _ := ctx.Value(outgoing{}).(map[string]string)
	return m
}
