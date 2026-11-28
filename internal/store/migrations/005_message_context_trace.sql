-- Frontdesk turns interrupted by /stop keep their partial tool-call
-- transcript so the next model request can see what happened. The trace is
-- attached to the user message that started the interrupted turn.
ALTER TABLE messages ADD COLUMN context_trace TEXT NOT NULL DEFAULT '';
