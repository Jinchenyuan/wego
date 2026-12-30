CREATE TABLE wego_scheduler_tasks (
    id TEXT COLLATE "C" PRIMARY KEY,
    namespace TEXT COLLATE "C" NOT NULL,
    task_key TEXT COLLATE "C" NOT NULL,
    task_type TEXT COLLATE "C" NOT NULL,
    payload BYTEA,
    headers JSONB NOT NULL,
    run_at TIMESTAMPTZ NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'running', 'succeeded', 'failed', 'canceled')),
    attempt BIGINT NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    failure_count BIGINT NOT NULL DEFAULT 0 CHECK (failure_count BETWEEN 0 AND attempt),
    retry_policy JSONB NOT NULL,
    last_error TEXT NOT NULL DEFAULT '',
    worker_id TEXT,
    lease_token TEXT,
    lease_until TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp(),
    completed_at TIMESTAMPTZ,
    canceled_at TIMESTAMPTZ,
    UNIQUE (namespace, task_key),
    CHECK ((status = 'running' AND worker_id IS NOT NULL AND lease_token IS NOT NULL
            AND lease_until IS NOT NULL AND attempt > failure_count)
        OR (status <> 'running' AND worker_id IS NULL AND lease_token IS NULL AND lease_until IS NULL)),
    CHECK ((status IN ('succeeded', 'failed')) = (completed_at IS NOT NULL)),
    CHECK ((status = 'canceled') = (canceled_at IS NOT NULL))
);

CREATE INDEX wego_scheduler_pending ON wego_scheduler_tasks (namespace, task_type, run_at, id)
    WHERE status = 'pending';
CREATE INDEX wego_scheduler_leased ON wego_scheduler_tasks (namespace, task_type, lease_until, run_at, id)
    WHERE status = 'running';
CREATE INDEX wego_scheduler_list ON wego_scheduler_tasks (namespace, run_at, id);
