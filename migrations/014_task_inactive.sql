DROP INDEX IF EXISTS ix_tasks_session_status;
DROP INDEX IF EXISTS ix_tasks_pending_report;
ALTER TABLE tasks RENAME TO tasks_old;
CREATE TABLE tasks (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    title TEXT NOT NULL DEFAULT '',
    instructions TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN ('running', 'inactive', 'abnormal')),
    result TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    artifacts TEXT NOT NULL DEFAULT '[]',
    created_at INTEGER NOT NULL,
    started_at INTEGER NOT NULL DEFAULT 0,
    finished_at INTEGER NOT NULL DEFAULT 0,
    schedule_id TEXT NOT NULL DEFAULT '',
    scheduled_for INTEGER NOT NULL DEFAULT 0,
    report_at INTEGER NOT NULL DEFAULT 0,
    reported_at INTEGER NOT NULL DEFAULT 0,
    interruption_notice_at INTEGER NOT NULL DEFAULT 0,
    abnormal_notified_at INTEGER NOT NULL DEFAULT 0
);
INSERT INTO tasks(
    id, session_id, title, instructions, status, result, error, artifacts,
    created_at, started_at, finished_at, schedule_id, scheduled_for, report_at, reported_at,
    interruption_notice_at, abnormal_notified_at
)
SELECT
    id, session_id, title, instructions,
    CASE status WHEN 'finished' THEN 'inactive' ELSE status END,
    result, error, artifacts, created_at, started_at, finished_at,
    schedule_id, scheduled_for, report_at, reported_at,
    interruption_notice_at, abnormal_notified_at
FROM tasks_old;
DROP TABLE tasks_old;
CREATE INDEX ix_tasks_session_status ON tasks(session_id, status, created_at);
CREATE INDEX ix_tasks_pending_report ON tasks(schedule_id, reported_at, report_at);
UPDATE agent_runs SET status = 'inactive' WHERE kind = 'worker' AND status = 'finished';
