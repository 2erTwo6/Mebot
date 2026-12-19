-- Scheduled tasks: recurring rules owned by the private session. The manager
-- dispatches a normal worker task when next_run_at is due.
CREATE TABLE scheduled_tasks (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    title TEXT NOT NULL DEFAULT '',
    instructions TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL CHECK (kind IN ('once', 'daily', 'weekly', 'interval')),
    time_of_day TEXT NOT NULL DEFAULT '',
    weekdays TEXT NOT NULL DEFAULT '[]',
    once_at INTEGER NOT NULL DEFAULT 0,
    interval_seconds INTEGER NOT NULL DEFAULT 0,
    report_delay_seconds INTEGER NOT NULL DEFAULT 0,
    enabled INTEGER NOT NULL DEFAULT 1,
    next_run_at INTEGER NOT NULL DEFAULT 0,
    last_run_at INTEGER NOT NULL DEFAULT 0,
    last_task_id TEXT NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);

CREATE INDEX ix_scheduled_tasks_due
    ON scheduled_tasks(enabled, next_run_at);

-- A task remembers its schedule so the result can be held until the requested
-- report time. reported_at turns the delayed notification into a retryable
-- at-least-once delivery.
ALTER TABLE tasks ADD COLUMN schedule_id TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN scheduled_for INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN report_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN reported_at INTEGER NOT NULL DEFAULT 0;

CREATE INDEX ix_tasks_pending_report
    ON tasks(schedule_id, reported_at, report_at);
