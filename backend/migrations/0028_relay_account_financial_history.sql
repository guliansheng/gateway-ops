-- Durable financial ownership and explicit native date-query evidence. These
-- tables intentionally have no foreign keys to ephemeral relay_accounts,
-- channels or stations, and no cascade cleanup. Tombstones remain readable.
-- Empty is the legacy bootstrap state; non-empty pins the replaceable account
-- mirror to its credential-independent source until the next successful sync.
ALTER TABLE relay_stations ADD COLUMN IF NOT EXISTS financial_source_key VARCHAR(64) NOT NULL DEFAULT '';
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'chk_relay_station_financial_source'
        AND conrelid = 'relay_stations'::regclass) THEN
        ALTER TABLE relay_stations ADD CONSTRAINT chk_relay_station_financial_source
            CHECK (financial_source_key = '' OR financial_source_key ~ '^[0-9a-f]{64}$');
    END IF;
END;
$$;

CREATE TABLE IF NOT EXISTS relay_account_financial_bindings (
    id BIGSERIAL PRIMARY KEY,
    relay_station_id BIGINT NOT NULL CONSTRAINT chk_relay_fin_binding_station CHECK (relay_station_id > 0),
    source_key VARCHAR(64) NOT NULL CONSTRAINT chk_relay_fin_binding_source CHECK (source_key ~ '^[0-9a-f]{64}$'),
    account_external_id BIGINT NOT NULL CONSTRAINT chk_relay_fin_binding_account CHECK (account_external_id > 0),
    monitor_channel_id BIGINT CONSTRAINT chk_relay_fin_binding_channel CHECK (monitor_channel_id IS NULL OR monitor_channel_id > 0),
    upstream_group TEXT NOT NULL CONSTRAINT chk_relay_fin_binding_group CHECK (octet_length(upstream_group) <= 256 AND upstream_group !~ '[[:cntrl:]]'),
    cost_multiplier DOUBLE PRECISION CONSTRAINT chk_relay_fin_binding_multiplier CHECK (cost_multiplier IS NULL OR (cost_multiplier >= 0 AND cost_multiplier < 'Infinity'::double precision)),
    user_charge_excluded BOOLEAN NOT NULL,
    evidence VARCHAR(128) NOT NULL CONSTRAINT chk_relay_fin_binding_evidence CHECK (evidence ~ '^[-A-Za-z0-9_.:]{0,128}$'),
    valid_from TIMESTAMPTZ NOT NULL CONSTRAINT chk_relay_fin_binding_from CHECK (isfinite(valid_from) AND valid_from >= '0001-01-01'::timestamptz AND valid_from <= now()),
    valid_until TIMESTAMPTZ CONSTRAINT chk_relay_fin_binding_until CHECK (valid_until IS NULL OR (isfinite(valid_until) AND valid_until > valid_from AND valid_until <= now())),
    deleted_at TIMESTAMPTZ CONSTRAINT chk_relay_fin_binding_deleted CHECK (deleted_at IS NULL OR (isfinite(deleted_at) AND deleted_at >= valid_from AND deleted_at <= now())),
    last_observed_at TIMESTAMPTZ NOT NULL CONSTRAINT chk_relay_fin_binding_observed CHECK (isfinite(last_observed_at) AND last_observed_at >= valid_from AND last_observed_at <= now() AND (valid_until IS NULL OR last_observed_at <= valid_until))
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_relay_financial_binding_current
    ON relay_account_financial_bindings (relay_station_id, source_key, account_external_id)
    WHERE valid_until IS NULL;

-- Even an empty authoritative live list has a source-scoped observation time.
CREATE TABLE IF NOT EXISTS relay_account_financial_observations (
    relay_station_id BIGINT NOT NULL CONSTRAINT chk_relay_fin_observation_station CHECK (relay_station_id > 0),
    source_key VARCHAR(64) NOT NULL CONSTRAINT chk_relay_fin_observation_source CHECK (source_key ~ '^[0-9a-f]{64}$'),
    last_observed_at TIMESTAMPTZ NOT NULL CONSTRAINT chk_relay_fin_observation_time CHECK (isfinite(last_observed_at) AND last_observed_at >= '0001-01-01'::timestamptz AND last_observed_at <= now()),
    PRIMARY KEY (relay_station_id, source_key)
);

CREATE TABLE IF NOT EXISTS relay_account_usage_archives (
    id BIGSERIAL PRIMARY KEY,
    relay_station_id BIGINT NOT NULL CONSTRAINT chk_relay_usage_archive_station CHECK (relay_station_id > 0),
    source_key VARCHAR(64) NOT NULL CONSTRAINT chk_relay_usage_archive_source CHECK (source_key ~ '^[0-9a-f]{64}$'),
    account_external_id BIGINT NOT NULL CONSTRAINT chk_relay_usage_archive_account CHECK (account_external_id > 0),
    binding_id BIGINT CONSTRAINT chk_relay_usage_archive_binding CHECK (binding_id IS NULL OR binding_id > 0),
    query_key VARCHAR(64) NOT NULL CONSTRAINT chk_relay_usage_archive_query CHECK (query_key ~ '^[0-9a-f]{64}$'),
    since TIMESTAMPTZ NOT NULL CONSTRAINT chk_relay_usage_archive_since CHECK (isfinite(since) AND since >= '0001-01-01'::timestamptz),
    until TIMESTAMPTZ NOT NULL CONSTRAINT chk_relay_usage_archive_until CHECK (isfinite(until) AND until > since AND until <= captured_at),
    query_timezone VARCHAR(128) NOT NULL CONSTRAINT chk_relay_usage_archive_timezone CHECK (query_timezone <> '' AND query_timezone <> 'Local' AND query_timezone ~ '^[-A-Za-z0-9_+/]+$'),
    query_start_date VARCHAR(10) NOT NULL CONSTRAINT chk_relay_usage_archive_start CHECK (query_start_date ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$' AND query_start_date::date::text = query_start_date),
    query_end_date VARCHAR(10) NOT NULL CONSTRAINT chk_relay_usage_archive_end CHECK (query_end_date ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$' AND query_end_date::date::text = query_end_date AND query_end_date >= query_start_date),
    captured_at TIMESTAMPTZ NOT NULL CONSTRAINT chk_relay_usage_archive_capture CHECK (isfinite(captured_at) AND captured_at >= '0001-01-01'::timestamptz AND captured_at <= now()),
    user_charge DOUBLE PRECISION NOT NULL CONSTRAINT chk_relay_usage_archive_charge CHECK (user_charge >= 0 AND user_charge < 'Infinity'::double precision),
    base_cost DOUBLE PRECISION NOT NULL CONSTRAINT chk_relay_usage_archive_base CHECK (base_cost >= 0 AND base_cost < 'Infinity'::double precision),
    account_cost DOUBLE PRECISION NOT NULL CONSTRAINT chk_relay_usage_archive_cost CHECK (account_cost >= 0 AND account_cost < 'Infinity'::double precision),
    costs_complete BOOLEAN NOT NULL,
    monitor_channel_id BIGINT CONSTRAINT chk_relay_usage_archive_channel CHECK (monitor_channel_id IS NULL OR monitor_channel_id > 0),
    upstream_group TEXT NOT NULL CONSTRAINT chk_relay_usage_archive_group CHECK (octet_length(upstream_group) <= 256 AND upstream_group !~ '[[:cntrl:]]'),
    cost_multiplier DOUBLE PRECISION CONSTRAINT chk_relay_usage_archive_multiplier CHECK (cost_multiplier IS NULL OR (cost_multiplier >= 0 AND cost_multiplier < 'Infinity'::double precision)),
    user_charge_excluded BOOLEAN NOT NULL,
    evidence VARCHAR(128) NOT NULL CONSTRAINT chk_relay_usage_archive_evidence CHECK (evidence ~ '^[-A-Za-z0-9_.:]{0,128}$')
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_relay_usage_archive_capture
    ON relay_account_usage_archives (relay_station_id, source_key, account_external_id, query_key, captured_at);
CREATE INDEX IF NOT EXISTS idx_relay_usage_archive_account_captured
    ON relay_account_usage_archives (relay_station_id, source_key, account_external_id, captured_at DESC, id DESC);

-- Guard against accidental future ORM Save/Updates/Delete calls. Only binding
-- lifecycle metadata may change; immutable query amounts must be appended.
CREATE OR REPLACE FUNCTION gatewayops_guard_account_financial_binding() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'account financial bindings are durable history';
    END IF;
    IF ROW(NEW.id, NEW.relay_station_id, NEW.source_key, NEW.account_external_id,
        NEW.monitor_channel_id, NEW.upstream_group, NEW.cost_multiplier,
        NEW.user_charge_excluded, NEW.evidence, NEW.valid_from)
        IS DISTINCT FROM ROW(OLD.id, OLD.relay_station_id, OLD.source_key, OLD.account_external_id,
        OLD.monitor_channel_id, OLD.upstream_group, OLD.cost_multiplier,
        OLD.user_charge_excluded, OLD.evidence, OLD.valid_from) THEN
        RAISE EXCEPTION 'account financial binding values are immutable';
    END IF;
    IF OLD.valid_until IS NOT NULL AND NEW.valid_until IS DISTINCT FROM OLD.valid_until THEN
        RAISE EXCEPTION 'closed account financial bindings cannot be reopened';
    END IF;
    IF NEW.last_observed_at < OLD.last_observed_at THEN
        RAISE EXCEPTION 'account financial observation cannot move backwards';
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS trg_relay_account_financial_binding_guard ON relay_account_financial_bindings;
CREATE TRIGGER trg_relay_account_financial_binding_guard
    BEFORE UPDATE OR DELETE ON relay_account_financial_bindings
    FOR EACH ROW EXECUTE FUNCTION gatewayops_guard_account_financial_binding();

CREATE OR REPLACE FUNCTION gatewayops_guard_account_usage_archive() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'account usage archives are durable history';
    END IF;
    IF NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'account usage archives are immutable';
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS trg_relay_account_usage_archive_guard ON relay_account_usage_archives;
CREATE TRIGGER trg_relay_account_usage_archive_guard
    BEFORE UPDATE OR DELETE ON relay_account_usage_archives
    FOR EACH ROW EXECUTE FUNCTION gatewayops_guard_account_usage_archive();
