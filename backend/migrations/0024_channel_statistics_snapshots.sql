CREATE TABLE IF NOT EXISTS channel_statistics_snapshots (
    id BIGSERIAL PRIMARY KEY,
    range_key VARCHAR(16) NOT NULL,
    scope_hash VARCHAR(64) NOT NULL,
    snapshot_version BIGINT NOT NULL DEFAULT 1,
    snapshot_json TEXT NOT NULL,
    snapshot_at TIMESTAMPTZ NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_channel_statistics_range_scope
    ON channel_statistics_snapshots (range_key, scope_hash);
CREATE INDEX IF NOT EXISTS idx_channel_statistics_snapshots_snapshot_at
    ON channel_statistics_snapshots (snapshot_at);
