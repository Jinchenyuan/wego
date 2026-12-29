// Package redis connects a go-redis client to Mesa's lifecycle.
package redis

import (
	"context"
	"errors"
	"net"
	"strconv"

	"github.com/Jinchenyuan/wego"
	backend "github.com/Jinchenyuan/wego/internal/infrastructure/redis"
	"github.com/Jinchenyuan/wego/telemetry"
	"github.com/redis/go-redis/v9"
)

const ResourceName = "redis"

// Config sets the endpoint, credentials, database number and optional TLS.
type Config backend.Config

func (c Config) Validate() error {
	if c.Addr == "" {
		return nil
	}
	var result error
	host, port, err := net.SplitHostPort(c.Addr)
	_, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || host == "" || portErr != nil {
		result = &wego.ConfigError{Field: "redis.addr", Message: "must use host:port format"}
	}
	if c.DB < 0 {
		result = errors.Join(result, &wego.ConfigError{Field: "redis.db", Message: "must not be negative"})
	}
	return result
}

// WithConfig enables a shared client. An empty address disables the integration.
func WithConfig(cfg Config) wego.Options {
	return wego.WithResource(wego.ResourceFactory{
		Name: ResourceName, Disabled: cfg.Addr == "", Validate: cfg.Validate,
		Open: func(rt *telemetry.Runtime, metrics *telemetry.Registry) (wego.Resource, error) {
			rdb, err := backend.Open(backend.Config(cfg), NewRedisHook(rt, metrics))
			if err != nil {
				return wego.Resource{}, err
			}
			return wego.Resource{
				Value: rdb,
				Check: func(ctx context.Context) error { return rdb.Ping(ctx).Err() },
				Close: rdb.Close,
			}, nil
		},
	})
}

// Client borrows the client owned by m.
func Client(m *wego.Mesa) (*redis.Client, bool) {
	return wego.GetResourceAs[*redis.Client](m, ResourceName)
}

// MustClient panics when no client is available.
func MustClient(m *wego.Mesa) *redis.Client {
	return wego.MustGetResourceAs[*redis.Client](m, ResourceName)
}
