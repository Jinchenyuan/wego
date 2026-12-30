// Package redis supplies a Messaging backend backed by Mesa's Redis resource.
package redis

import (
	"errors"
	"slices"

	"github.com/Jinchenyuan/wego"
	mesamessaging "github.com/Jinchenyuan/wego/integration/messaging"
	mesaredis "github.com/Jinchenyuan/wego/integration/redis"
	"github.com/Jinchenyuan/wego/messaging"
	redisstream "github.com/Jinchenyuan/wego/messaging/stream/redis"
)

var ErrRedisNotConfigured = errors.New("messaging: requires Mesa Redis resource")

// Backend borrows the shared client. Mesa's Redis resource owns its health
// check, connection pool and shutdown.
func Backend(opts ...redisstream.Option) mesamessaging.Backend {
	opts = slices.Clone(opts)
	return mesamessaging.Backend{
		Validate: func(has func(string) bool) (messaging.Stream, error) {
			var missing error
			if !has(mesaredis.ResourceName) {
				missing = ErrRedisNotConfigured
			}
			// Only static capabilities and optional interfaces are inspected.
			return &redisstream.Stream{}, errors.Join(missing, redisstream.ValidateOptions(opts...))
		},
		Open: func(m *wego.Mesa) (messaging.Stream, error) {
			client, ok := mesaredis.Client(m)
			if !ok || client == nil {
				return nil, ErrRedisNotConfigured
			}
			return redisstream.New(client, opts...)
		},
	}
}
