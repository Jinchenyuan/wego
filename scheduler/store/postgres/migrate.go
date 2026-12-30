package postgres

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
)

//go:embed migrations/*.sql
var migrations embed.FS

// ErrSchema indicates missing or incompatible Scheduler tables or versions.
var ErrSchema = errors.New("scheduler postgres: schema is not ready")

// Migrate applies embedded migrations atomically in the pool's search path.
// The transaction lock serializes concurrent deployers before the first DDL.
func (s *Store) Migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('wego_scheduler_migrations', 0))`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS wego_scheduler_migrations (
		version TEXT COLLATE "C" PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
	)`); err != nil {
		return err
	}
	pending, err := pendingFiles(ctx, tx)
	if err != nil {
		return err
	}
	for _, file := range pending {
		script, err := migrations.ReadFile(file)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, string(script)); err != nil {
			return fmt.Errorf("apply %s: %w", file, err)
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO wego_scheduler_migrations (version) VALUES ($1)`, path.Base(file)); err != nil {
			return err
		}
	}
	if err = checkColumns(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Ping checks the schema without writing or taking a migration lock.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.db.PingContext(ctx); err != nil {
		return err
	}
	pending, err := pendingFiles(ctx, s.db)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSchema, err)
	}
	if len(pending) > 0 {
		return fmt.Errorf("%w: run Migrate to apply %s", ErrSchema, pending[0])
	}
	return checkColumns(ctx, s.db)
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func pendingFiles(ctx context.Context, q queryer) ([]string, error) {
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT version FROM wego_scheduler_migrations ORDER BY version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return nil, err
		}
		if len(files) == 0 || version != path.Base(files[0]) {
			return nil, fmt.Errorf("%w: unexpected migration %q", ErrSchema, version)
		}
		files = files[1:]
	}
	return files, rows.Err()
}

func checkColumns(ctx context.Context, q queryer) error {
	rows, err := q.QueryContext(ctx, `SELECT `+columns+`, worker_id, lease_token, lease_until FROM wego_scheduler_tasks LIMIT 0`)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSchema, err)
	}
	return rows.Close()
}
