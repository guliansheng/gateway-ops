CREATE TABLE IF NOT EXISTS relay_public_pricing_snapshots (
    id BIGSERIAL PRIMARY KEY,
    relay_station_id BIGINT NOT NULL CONSTRAINT chk_relay_public_pricing_station CHECK (relay_station_id > 0),
    group_id BIGINT NOT NULL CONSTRAINT chk_relay_public_pricing_group CHECK (group_id >= 0),
    scope_hash VARCHAR(64) NOT NULL CONSTRAINT chk_relay_public_pricing_scope CHECK (scope_hash ~ '^[0-9A-Fa-f]{64}$'),
    version INTEGER NOT NULL DEFAULT 1 CONSTRAINT chk_relay_public_pricing_version CHECK (version = 1),
    payload JSONB NOT NULL CONSTRAINT chk_relay_public_pricing_payload CHECK (jsonb_typeof(payload) = 'object' AND octet_length(payload::text) BETWEEN 1 AND 1048576),
    snapshot_at TIMESTAMPTZ NOT NULL
);

-- Group zero is the station projection; positive values are local relay_groups.id.
-- Ownership is validated by repository reads/writes, without a foreign key that
-- would prevent the station projection or couple cleanup to snapshot syncs.
CREATE UNIQUE INDEX IF NOT EXISTS idx_relay_public_pricing_station_group_scope
    ON relay_public_pricing_snapshots (relay_station_id, group_id, scope_hash);

CREATE INDEX IF NOT EXISTS idx_relay_public_pricing_snapshots_snapshot_at
    ON relay_public_pricing_snapshots (snapshot_at);
