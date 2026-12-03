CREATE TABLE IF NOT EXISTS relay_public_monitor_snapshots (
    id BIGSERIAL PRIMARY KEY,
    relay_station_id BIGINT NOT NULL,
    range_key VARCHAR(16) NOT NULL,
    scope_hash VARCHAR(64) NOT NULL,
    snapshot_version INTEGER NOT NULL DEFAULT 1,
    snapshot_json TEXT NOT NULL,
    snapshot_at TIMESTAMPTZ NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_relay_public_monitor_station_range_scope
    ON relay_public_monitor_snapshots (relay_station_id, range_key, scope_hash);

CREATE INDEX IF NOT EXISTS idx_relay_public_monitor_snapshots_snapshot_at
    ON relay_public_monitor_snapshots (snapshot_at);
