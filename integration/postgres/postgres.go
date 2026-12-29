// Package postgres connects a Bun PostgreSQL pool to Mesa's lifecycle.
package postgres

import (
	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/internal/infrastructure/postgres"
	"github.com/Jinchenyuan/wego/telemetry"
	"github.com/uptrace/bun"
)

const ResourceName = "postgres"

// WithDSN enables a shared pool. An empty DSN disables the integration.
func WithDSN(dsn string) wego.Options {
	return wego.WithResource(wego.ResourceFactory{
		Name: ResourceName, Disabled: dsn == "",
		Validate: func() error {
			if err := postgres.ValidateDSN(dsn); err != nil {
				return &wego.ConfigError{Field: "postgres_dsn", Message: err.Error()}
			}
			return nil
		},
		Open: func(rt *telemetry.Runtime, metrics *telemetry.Registry) (wego.Resource, error) {
			db, err := postgres.Open(dsn, NewBunQueryHook(rt, metrics))
			if err != nil {
				return wego.Resource{}, err
			}
			return wego.Resource{Value: db, Check: db.PingContext, Close: db.Close}, nil
		},
	})
}

// DB borrows the pool owned by m.
func DB(m *wego.Mesa) (*bun.DB, bool) { return wego.GetResourceAs[*bun.DB](m, ResourceName) }

// MustDB panics when no pool is available.
func MustDB(m *wego.Mesa) *bun.DB { return wego.MustGetResourceAs[*bun.DB](m, ResourceName) }
