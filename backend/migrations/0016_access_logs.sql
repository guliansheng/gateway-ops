-- Inbound access audit. The server applies the same structure with AutoMigrate.
-- No request bodies, query strings, authorization headers or cookies are stored.
BEGIN;
CREATE TABLE IF NOT EXISTS access_logs (
    id BIGSERIAL PRIMARY KEY,
    occurred_at TIMESTAMPTZ NOT NULL,
    scope VARCHAR(16) NOT NULL,
    kind VARCHAR(24) NOT NULL,
    source VARCHAR(16) NOT NULL,
    client_ip VARCHAR(64) NOT NULL,
    peer_ip VARCHAR(64) NOT NULL,
    domain VARCHAR(253) NOT NULL,
    method VARCHAR(16) NOT NULL,
    path VARCHAR(2048) NOT NULL,
    status_code BIGINT NOT NULL,
    outcome VARCHAR(24) NOT NULL,
    block_reason VARCHAR(64) NOT NULL DEFAULT '',
    matched_rule VARCHAR(253) NOT NULL DEFAULT '',
    auth_status VARCHAR(24) NOT NULL,
    auth_subject VARCHAR(128) NOT NULL DEFAULT '',
    attempt_username VARCHAR(128) NOT NULL DEFAULT '',
    fingerprint VARCHAR(64) NOT NULL,
    fingerprint_source VARCHAR(16) NOT NULL,
    user_agent VARCHAR(1024) NOT NULL,
    browser VARCHAR(64) NOT NULL,
    os VARCHAR(64) NOT NULL,
    device VARCHAR(24) NOT NULL,
    accept_language VARCHAR(128) NOT NULL,
    timezone VARCHAR(64) NOT NULL DEFAULT '',
    screen VARCHAR(32) NOT NULL DEFAULT '',
    origin_domain VARCHAR(253) NOT NULL DEFAULT '',
    referer_domain VARCHAR(253) NOT NULL DEFAULT '',
    duration_ms BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_access_occurred_at ON access_logs (occurred_at);
CREATE INDEX IF NOT EXISTS idx_access_scope_at ON access_logs (scope, occurred_at);
CREATE INDEX IF NOT EXISTS idx_access_client_ip ON access_logs (client_ip);
CREATE INDEX IF NOT EXISTS idx_access_fingerprint ON access_logs (fingerprint);
CREATE INDEX IF NOT EXISTS idx_access_outcome ON access_logs (outcome);
-- Access policy is one atomically persisted JSON value in app_settings under
-- security.access_policy. Absence uses permissive ACL + admin-only audit defaults.
COMMIT;
