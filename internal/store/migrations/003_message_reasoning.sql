-- Private chat keeps each assistant turn's reasoning so it can be echoed back
-- to the provider on later requests. Group chat leaves this empty.
ALTER TABLE messages ADD COLUMN reasoning TEXT NOT NULL DEFAULT '';
