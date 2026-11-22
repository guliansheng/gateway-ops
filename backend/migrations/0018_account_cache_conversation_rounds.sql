-- Snapshot the authorized number of conversation rounds for each once-only job.
-- Existing queued tasks keep the previous three-request budget.
ALTER TABLE account_cache_tasks
    ADD COLUMN IF NOT EXISTS rounds INTEGER NOT NULL DEFAULT 3;
