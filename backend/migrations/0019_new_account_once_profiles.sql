-- Per-feature GPT/OpenAI and Claude/Anthropic authorization. Empty means legacy
-- templates: application normalization safely infers their former API-key scope.
ALTER TABLE new_account_tests_settings ADD COLUMN IF NOT EXISTS profiles_json text NOT NULL DEFAULT '';
ALTER TABLE account_cache_tasks ADD COLUMN IF NOT EXISTS account_platform varchar(24) NOT NULL DEFAULT '';

-- No FK to replaceable relay_accounts snapshots and no recurring configuration.
CREATE TABLE IF NOT EXISTS account_degradation_tasks (
 id bigserial PRIMARY KEY, station_id bigint NOT NULL, account_external_id bigint NOT NULL,
 account_platform varchar(24) NOT NULL DEFAULT '', model varchar(256) NOT NULL,
 protocol varchar(16) NOT NULL, template_json text NOT NULL, status varchar(24) NOT NULL,
 reason text, result_id bigint NOT NULL DEFAULT 0, result_json text,
 created_at timestamptz, started_at timestamptz, finished_at timestamptz, updated_at timestamptz
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_account_degradation_task_scope ON account_degradation_tasks(station_id, account_external_id);
CREATE INDEX IF NOT EXISTS idx_account_degradation_task_pending ON account_degradation_tasks(status);

-- Never infer provenance or disable existing manual periodic settings. Old
-- pending cache intents without a type snapshot fail closed when claimed.
-- Running tasks are never reset/reclaimed; interrupted paid work becomes a
-- terminal unknown failure after its bounded run budget, not a retry.
