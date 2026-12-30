// Package postgres connects Scheduler to Mesa's existing PostgreSQL pool.
package postgres

import (
	"errors"

	"github.com/Jinchenyuan/wego"
	mesapg "github.com/Jinchenyuan/wego/integration/postgres"
	mesascheduler "github.com/Jinchenyuan/wego/integration/scheduler"
	"github.com/Jinchenyuan/wego/scheduler"
	pgstore "github.com/Jinchenyuan/wego/scheduler/store/postgres"
)

var ErrPostgresNotConfigured = errors.New("scheduler: requires Mesa PostgreSQL resource")

// Backend borrows the shared SQL pool. Deployments must apply migrations
// separately. Both workers and producers check schema readiness at Start.
func Backend() mesascheduler.Backend {
	return mesascheduler.Backend{
		Validate: func(has func(string) bool) (scheduler.Store, error) {
			if !has(mesapg.ResourceName) {
				return nil, ErrPostgresNotConfigured
			}
			// Preflight checks options and handler registration only.
			return &pgstore.Store{}, nil
		},
		Open: func(m *wego.Mesa) (scheduler.Store, error) {
			db, ok := mesapg.DB(m)
			if !ok || db == nil {
				return nil, ErrPostgresNotConfigured
			}
			return pgstore.New(db.DB)
		},
	}
}
