-- Persistent rolling summary for group context compression.
CREATE TABLE IF NOT EXISTS group_context_summaries (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    summary TEXT NOT NULL DEFAULT '',
    covered_until_id INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL
);
