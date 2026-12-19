-- Aggregate-only relay monitor journal and exact half-open coverage intervals.
-- Request, client and upstream source identifiers are persisted only as 64-hex digests.
CREATE TABLE IF NOT EXISTS relay_monitor_metric_facts (
    id BIGSERIAL PRIMARY KEY,
    station_id BIGINT NOT NULL CHECK (station_id > 0),
    source_hash VARCHAR(64) NOT NULL CHECK (source_hash ~ '^[0-9a-f]{64}$'),
    group_id BIGINT NOT NULL CHECK (group_id > 0),
    kind SMALLINT NOT NULL CHECK (kind IN (0, 1)),
    identity VARCHAR(64) NOT NULL CHECK (identity ~ '^[0-9a-f]{64}$'),
    request_hash VARCHAR(64) NOT NULL DEFAULT '' CHECK (request_hash = '' OR request_hash ~ '^[0-9a-f]{64}$'),
    client_hash VARCHAR(64) NOT NULL DEFAULT '' CHECK (client_hash = '' OR client_hash ~ '^[0-9a-f]{64}$'),
    created_at_ns BIGINT NOT NULL,
    collected_at TIMESTAMPTZ NOT NULL CHECK (collected_at <= CURRENT_TIMESTAMP),
    success BOOLEAN NOT NULL,
    model TEXT NOT NULL DEFAULT '',
    stream BOOLEAN NOT NULL DEFAULT FALSE,
    first_token_ms BIGINT CHECK (first_token_ms IS NULL OR first_token_ms >= 0),
    duration_ms BIGINT CHECK (duration_ms IS NULL OR duration_ms >= 0),
    failure_reason TEXT NOT NULL DEFAULT '',
    input_tokens BIGINT NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    cache_read_tokens BIGINT NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_creation_tokens BIGINT NOT NULL DEFAULT 0 CHECK (cache_creation_tokens >= 0),
    CONSTRAINT idx_relay_monitor_fact_identity UNIQUE (station_id, source_hash, group_id, kind, identity)
);
CREATE INDEX IF NOT EXISTS idx_relay_monitor_fact_time
    ON relay_monitor_metric_facts (station_id, source_hash, created_at_ns);
CREATE INDEX IF NOT EXISTS idx_relay_monitor_fact_request
    ON relay_monitor_metric_facts (station_id, source_hash, group_id, request_hash)
    WHERE request_hash <> '';
CREATE INDEX IF NOT EXISTS idx_relay_monitor_fact_client
    ON relay_monitor_metric_facts (station_id, source_hash, group_id, client_hash)
    WHERE client_hash <> '';

CREATE TABLE IF NOT EXISTS relay_monitor_coverage (
    id BIGSERIAL PRIMARY KEY,
    station_id BIGINT NOT NULL CHECK (station_id > 0),
    source_hash VARCHAR(64) NOT NULL CHECK (source_hash ~ '^[0-9a-f]{64}$'),
    group_id BIGINT NOT NULL CHECK (group_id > 0),
    kind SMALLINT NOT NULL CHECK (kind IN (0, 1)),
    start_ns BIGINT NOT NULL,
    end_ns BIGINT NOT NULL CHECK (end_ns > start_ns),
    collected_at TIMESTAMPTZ NOT NULL CHECK (collected_at <= CURRENT_TIMESTAMP),
    latest_collected_at TIMESTAMPTZ NOT NULL CHECK (latest_collected_at >= collected_at AND latest_collected_at <= CURRENT_TIMESTAMP),
    CONSTRAINT idx_relay_monitor_coverage_scope UNIQUE (station_id, source_hash, group_id, kind, start_ns, end_ns)
);
CREATE INDEX IF NOT EXISTS idx_relay_monitor_coverage_lookup
    ON relay_monitor_coverage (station_id, source_hash, group_id, kind, start_ns, end_ns);
