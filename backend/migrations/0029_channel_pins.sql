-- Channel pin preferences are nullable for safe migration from browser-only state.
-- NULL means not configured and is read as false; explicit false must remain durable.
ALTER TABLE channels ADD COLUMN IF NOT EXISTS pinned BOOLEAN;

-- Down migration (manual rollback):
-- ALTER TABLE channels DROP COLUMN IF EXISTS pinned;
