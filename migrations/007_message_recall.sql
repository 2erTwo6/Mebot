-- Recall notices mark an existing message instead of deleting it, so the
-- model can see that the message was part of the conversation but is no
-- longer available on the platform.
ALTER TABLE messages ADD COLUMN recalled_at INTEGER NOT NULL DEFAULT 0;
