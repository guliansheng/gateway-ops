ALTER TABLE channel_statistics_snapshots
    ADD COLUMN IF NOT EXISTS configuration_hash VARCHAR(64) NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_channel_statistics_range_configuration
    ON channel_statistics_snapshots (range_key, configuration_hash, snapshot_at DESC);
