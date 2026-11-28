-- Bash invocations recorded per task so the frontdesk can inspect progress.
CREATE TABLE task_bash_calls (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    command TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL
);

CREATE INDEX ix_task_bash_calls_task ON task_bash_calls(task_id, id);
