-- Latest complete, aggregate-only operation statistics for each supported range.
-- One unique range key bounds this table to six rows without history or pruning.
CREATE TABLE IF NOT EXISTS operation_statistics_snapshots (
    id BIGSERIAL PRIMARY KEY,
    range_key VARCHAR(16) NOT NULL,
    snapshot_version BIGINT NOT NULL DEFAULT 1,
    snapshot_json TEXT NOT NULL,
    snapshot_at TIMESTAMPTZ NOT NULL,
    CONSTRAINT chk_operation_statistics_range CHECK (range_key IN ('today','yesterday','24h','7d','30d','all')),
    CONSTRAINT chk_operation_statistics_version CHECK (snapshot_version = 1),
    CONSTRAINT chk_operation_statistics_json CHECK (octet_length(snapshot_json) BETWEEN 1 AND 1048576 AND json_typeof(snapshot_json::json) = 'object'),
    CONSTRAINT chk_operation_statistics_time CHECK (snapshot_at > TIMESTAMPTZ '0001-01-01 00:00:00+00' AND snapshot_at < TIMESTAMPTZ '10000-01-01 00:00:00+00' AND snapshot_at <= CURRENT_TIMESTAMP)
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_operation_statistics_range
    ON operation_statistics_snapshots (range_key);
CREATE INDEX IF NOT EXISTS idx_operation_statistics_snapshots_snapshot_at
    ON operation_statistics_snapshots (snapshot_at);
