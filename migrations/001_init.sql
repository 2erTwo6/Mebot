-- Mebot initial schema.
-- All timestamps are Unix milliseconds (UTC). Text IDs are UUIDv7 generated
-- by the application; message IDs are SQLite AUTOINCREMENT so snapshots are a
-- simple max(id) boundary.

CREATE TABLE IF NOT EXISTS sessions (
    id TEXT PRIMARY KEY,
    platform TEXT NOT NULL DEFAULT 'qq',
    kind TEXT NOT NULL CHECK (kind IN ('group', 'private')),
    peer_id INTEGER NOT NULL,
    display_name TEXT NOT NULL DEFAULT '',
    active_conversation_id TEXT NOT NULL DEFAULT '',
    last_message_at INTEGER NOT NULL DEFAULT 0,
    last_bot_reply_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    UNIQUE (platform, kind, peer_id)
);

CREATE TABLE IF NOT EXISTS conversations (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('group', 'private')),
    title TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);

-- A group session may only ever have one conversation.
CREATE UNIQUE INDEX IF NOT EXISTS ux_conversations_group
    ON conversations(session_id) WHERE kind = 'group';

CREATE INDEX IF NOT EXISTS ix_conversations_session
    ON conversations(session_id, updated_at);

CREATE TABLE IF NOT EXISTS messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('user', 'assistant')),
    sender_id INTEGER,
    sender_name TEXT NOT NULL DEFAULT '',
    content TEXT NOT NULL,
    platform_message_id INTEGER,
    event_time INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    raw TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS ix_messages_conversation_id
    ON messages(conversation_id, id);

CREATE UNIQUE INDEX IF NOT EXISTS ux_messages_platform
    ON messages(session_id, platform_message_id)
    WHERE platform_message_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS image_assets (
    id TEXT PRIMARY KEY,
    sha256 TEXT UNIQUE,
    phash INTEGER,
    dhash INTEGER,
    canonical_id TEXT REFERENCES image_assets(id),
    status TEXT NOT NULL CHECK (status IN (
        'pending_download', 'downloading', 'pending_caption',
        'captioning', 'done', 'duplicate', 'failed'
    )),
    local_path TEXT NOT NULL DEFAULT '',
    vision_path TEXT NOT NULL DEFAULT '',
    source_url TEXT NOT NULL DEFAULT '',
    source_message_id INTEGER NOT NULL DEFAULT 0,
    mime TEXT NOT NULL DEFAULT '',
    width INTEGER NOT NULL DEFAULT 0,
    height INTEGER NOT NULL DEFAULT 0,
    size_bytes INTEGER NOT NULL DEFAULT 0,
    caption TEXT NOT NULL DEFAULT '',
    caption_model TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS ix_image_assets_status
    ON image_assets(status, created_at);

CREATE INDEX IF NOT EXISTS ix_image_assets_phash
    ON image_assets(phash, dhash);

CREATE TABLE IF NOT EXISTS message_images (
    message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    position INTEGER NOT NULL,
    image_id TEXT NOT NULL REFERENCES image_assets(id),
    PRIMARY KEY (message_id, position)
);

CREATE INDEX IF NOT EXISTS ix_message_images_image
    ON message_images(image_id);

CREATE TABLE IF NOT EXISTS tasks (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    conversation_id TEXT NOT NULL,
    title TEXT NOT NULL DEFAULT '',
    instructions TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN (
        'queued', 'running', 'succeeded', 'failed', 'cancelled', 'interrupted'
    )),
    result TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    artifacts TEXT NOT NULL DEFAULT '[]',
    created_at INTEGER NOT NULL,
    started_at INTEGER NOT NULL DEFAULT 0,
    finished_at INTEGER NOT NULL DEFAULT 0,
    delivered_at INTEGER NOT NULL DEFAULT 0,
    delivery_error TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS ix_tasks_session_status
    ON tasks(session_id, status, created_at);

CREATE TABLE IF NOT EXISTS agent_runs (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL,
    task_id TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL,
    model TEXT NOT NULL DEFAULT '',
    transcript TEXT NOT NULL DEFAULT '[]',
    status TEXT NOT NULL DEFAULT 'running',
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    error TEXT NOT NULL DEFAULT '',
    started_at INTEGER NOT NULL,
    finished_at INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS ix_agent_runs_task
    ON agent_runs(task_id, started_at);
