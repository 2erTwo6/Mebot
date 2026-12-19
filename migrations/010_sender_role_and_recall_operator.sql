-- Group messages carry the sender's role in the platform event, and recall
-- notices carry the QQ that performed the recall. Both are snapshotted per
-- message so later prompts can say who is an owner/admin and who recalled
-- what, even after the member leaves or changes role.
ALTER TABLE messages ADD COLUMN sender_role TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN recall_operator_id INTEGER;
ALTER TABLE messages ADD COLUMN recall_operator_name TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN recall_operator_role TEXT NOT NULL DEFAULT '';
