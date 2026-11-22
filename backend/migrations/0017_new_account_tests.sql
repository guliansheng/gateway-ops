-- Independent future-new-account authorization. No FK to replaceable snapshots.
CREATE TABLE IF NOT EXISTS new_account_tests_settings (
 station_id bigint PRIMARY KEY,
 degradation_enabled boolean NOT NULL DEFAULT false,
 cache_enabled boolean NOT NULL DEFAULT false,
 degradation_json text NOT NULL,
 cache_json text NOT NULL,
 baseline_initialized boolean NOT NULL DEFAULT false,
 created_at timestamptz, updated_at timestamptz
);
CREATE TABLE IF NOT EXISTS seen_relay_accounts (
 station_id bigint NOT NULL, account_external_id bigint NOT NULL,
 created_at timestamptz, PRIMARY KEY(station_id, account_external_id)
);
CREATE TABLE IF NOT EXISTS account_cache_tasks (
 id bigserial PRIMARY KEY, station_id bigint NOT NULL, account_external_id bigint NOT NULL,
 model varchar(256) NOT NULL, protocol varchar(16) NOT NULL, status varchar(24) NOT NULL,
 reason text, result_json text, created_at timestamptz, started_at timestamptz, finished_at timestamptz, updated_at timestamptz
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_account_cache_task_scope ON account_cache_tasks(station_id, account_external_id);
CREATE INDEX IF NOT EXISTS idx_account_cache_task_pending ON account_cache_tasks(status);
-- Existing accounts are baselined transactionally on the first policy save or
-- snapshot. Never enqueue paid work during migration. Running tasks are never
-- reclaimed automatically: their upstream completion may be uncertain.
