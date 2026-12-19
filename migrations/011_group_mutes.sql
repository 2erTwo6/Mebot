-- Active group mutes learned from group_ban notices. The notice itself is
-- persisted as a conversation message so prompts can recall who muted whom;
-- this table only answers whether a member is still muted and when the mute is
-- expected to expire, which lets a lift_ban notice report an early unmute even
-- after a Mebot restart.
CREATE TABLE IF NOT EXISTS group_mutes (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    target_id INTEGER NOT NULL,
    duration_seconds INTEGER NOT NULL DEFAULT 0,
    expires_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (session_id, target_id)
);
