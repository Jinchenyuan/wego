// Package postgres implements a persistent Scheduler store using PostgreSQL
// and a caller-owned database/sql connection pool.
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/internal/storeutil"
)

var (
	_ scheduler.Store         = (*Store)(nil)
	_ scheduler.HealthChecker = (*Store)(nil)
)

// Store borrows its pool and is safe for concurrent use.
type Store struct{ db *sql.DB }

// New performs no I/O. Run Migrate explicitly before starting workers.
func New(db *sql.DB) (*Store, error) {
	if db == nil {
		return nil, scheduler.ErrInvalidOption
	}
	return &Store{db: db}, nil
}

// PostgreSQL text cannot represent NUL. Reject it before a driver can
// silently strip it and alias a different namespace, key or worker.
func textOK(v string) bool { return utf8.ValidString(v) && !strings.ContainsRune(v, 0) }
func nameOK(v string) bool { return storeutil.ValidName(v) && textOK(v) }

func instant(at time.Time) time.Time { return at.UTC().Truncate(time.Microsecond) }

const columns = `id, namespace, task_key, task_type, payload, headers, run_at, status,
	attempt, failure_count, retry_policy, last_error, created_at, updated_at, completed_at, canceled_at`

type scanner interface{ Scan(...any) error }

func scanTask(row scanner, token *string) (*scheduler.Task, error) {
	var t scheduler.Task
	var headers, policy []byte
	var completed, canceled sql.NullTime
	fields := []any{&t.ID, &t.Namespace, &t.Key, &t.Type, &t.Payload, &headers, &t.RunAt, &t.Status,
		&t.Attempt, &t.FailureCount, &policy, &t.LastError, &t.CreatedAt, &t.UpdatedAt, &completed, &canceled}
	if token != nil {
		fields = append(fields, token)
	}
	if err := row.Scan(fields...); err != nil {
		return nil, err
	}
	if json.Unmarshal(headers, &t.Headers) != nil || json.Unmarshal(policy, &t.Retry) != nil || t.Retry.Validate() != nil {
		return nil, scheduler.ErrInvalidStoreResult
	}
	t.RunAt, t.CreatedAt, t.UpdatedAt = t.RunAt.UTC(), t.CreatedAt.UTC(), t.UpdatedAt.UTC()
	t.CompletedAt, t.CanceledAt = completed.Time.UTC(), canceled.Time.UTC()
	return &t, nil
}

// Create inserts a pending task and returns the database timestamps.
func (s *Store) Create(ctx context.Context, t scheduler.Task) (*scheduler.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := storeutil.ValidateNew(t); err != nil {
		return nil, err
	}
	if !textOK(t.ID) || !textOK(t.Namespace) || !textOK(t.Key) || !textOK(t.Type) {
		return nil, scheduler.ErrInvalidTask
	}
	for k, v := range t.Headers {
		if !textOK(k) || !textOK(v) {
			return nil, scheduler.ErrInvalidTask
		}
	}
	headers, err := json.Marshal(t.Headers)
	if err != nil {
		return nil, err
	}
	policy, err := json.Marshal(t.Retry)
	if err != nil {
		return nil, err
	}
	row := s.db.QueryRowContext(ctx, `INSERT INTO wego_scheduler_tasks
		(id, namespace, task_key, task_type, payload, headers, run_at, retry_policy)
		VALUES ($1,$2,$3,$4,$5,$6::jsonb,$7,$8::jsonb)
		ON CONFLICT DO NOTHING RETURNING `+columns,
		t.ID, t.Namespace, t.Key, t.Type, t.Payload, string(headers), instant(t.RunAt), string(policy))
	got, err := scanTask(row, nil)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, scheduler.ErrAlreadyExists
	}
	return got, err
}

// Get retrieves one task by namespace and key.
func (s *Store) Get(ctx context.Context, ns, key string) (*scheduler.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !nameOK(ns) || !nameOK(key) {
		return nil, scheduler.ErrInvalidTask
	}
	t, err := scanTask(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM wego_scheduler_tasks WHERE namespace=$1 AND task_key=$2`, ns, key), nil)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, scheduler.ErrNotFound
	}
	return t, err
}

// Cancel leaves an already canceled task untouched.
func (s *Store) Cancel(ctx context.Context, ns, key string) error {
	return s.change(ctx, ns, key, nil)
}

// Reschedule resets the retry budget and preserves the task identity.
func (s *Store) Reschedule(ctx context.Context, ns, key string, at time.Time) error {
	return s.change(ctx, ns, key, &at)
}

func (s *Store) change(ctx context.Context, ns, key string, at *time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !nameOK(ns) || !nameOK(key) || (at != nil && at.IsZero()) {
		return scheduler.ErrInvalidTask
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status scheduler.Status
	err = tx.QueryRowContext(ctx, `SELECT status FROM wego_scheduler_tasks WHERE namespace=$1 AND task_key=$2 FOR UPDATE`, ns, key).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return scheduler.ErrNotFound
	}
	if err != nil {
		return txError(ctx, err)
	}
	switch {
	case at == nil && status == scheduler.StatusCanceled:
		return txError(ctx, tx.Commit())
	case at == nil && status.CanCancel():
		_, err = tx.ExecContext(ctx, `UPDATE wego_scheduler_tasks SET status='canceled', completed_at=NULL,
			canceled_at=statement_timestamp(), updated_at=statement_timestamp()
			WHERE namespace=$1 AND task_key=$2`, ns, key)
	case at != nil && status.CanReschedule():
		_, err = tx.ExecContext(ctx, `UPDATE wego_scheduler_tasks SET status='pending', attempt=0, failure_count=0,
			last_error='', completed_at=NULL, canceled_at=NULL, updated_at=statement_timestamp(), run_at=$3
			WHERE namespace=$1 AND task_key=$2`, ns, key, instant(*at))
	default:
		return scheduler.ErrStateConflict
	}
	if err != nil {
		return txError(ctx, err)
	}
	return txError(ctx, tx.Commit())
}

// BeginTx arranges a rollback when ctx is canceled. If rollback wins
// the race with a query or Commit, database/sql returns ErrTxDone.
func txError(ctx context.Context, err error) error {
	if errors.Is(err, sql.ErrTxDone) && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
