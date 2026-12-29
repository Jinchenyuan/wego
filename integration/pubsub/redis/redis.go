// Package redis supplies a Pub/Sub backend backed by Mesa's Redis resource.
package redis

import (
	"errors"
	"slices"

	"github.com/Jinchenyuan/wego"
	mesapubsub "github.com/Jinchenyuan/wego/integration/pubsub"
	mesaredis "github.com/Jinchenyuan/wego/integration/redis"
	"github.com/Jinchenyuan/wego/pubsub"
	redisstream "github.com/Jinchenyuan/wego/pubsub/stream/redis"
)

var ErrRedisNotConfigured = errors.New("pubsub: requires Mesa Redis resource")

// Backend borrows the shared client. Mesa's Redis resource owns its health
// check, connection pool and shutdown.
func Backend(opts ...redisstream.Option) mesapubsub.Backend {
	opts = slices.Clone(opts)
	return mesapubsub.Backend{
		Validate: func(has func(string) bool) (pubsub.Stream, error) {
			var missing error
			if !has(mesaredis.ResourceName) {
				missing = ErrRedisNotConfigured
			}
			// Only static capabilities and optional interfaces are inspected.
			return &redisstream.Stream{}, errors.Join(missing, redisstream.ValidateOptions(opts...))
		},
		Open: func(m *wego.Mesa) (pubsub.Stream, error) {
			client, ok := mesaredis.Client(m)
			if !ok || client == nil {
				return nil, ErrRedisNotConfigured
			}
			return redisstream.New(client, opts...)
		},
	}
}
