-- 成功自动禁用历史记录的独立关联证据与注册审计详情最小投影缓存。
-- 全部为 additive schema：旧二进制忽略新增列/表即可回滚，不 DROP、不改历史原因/分数/时间。
-- 本迁移不访问上游、不批量回填历史、不更新远端用户。

-- 关联证据与 ReasonsJSON 相互独立：旧记录默认空对象，读取时按只读 legacy 投影处理。
ALTER TABLE relay_user_auto_disable_logs
    ADD COLUMN IF NOT EXISTS association_evidence_json TEXT NOT NULL DEFAULT '{}';

-- 稳定游标 (triggered_at, id) DESC 读取历史，避免同一时间戳下跳页或重复。
CREATE INDEX IF NOT EXISTS idx_relay_user_auto_disable_log_cursor
    ON relay_user_auto_disable_logs (relay_station_id, triggered_at DESC, id DESC);

-- 注册审计详情最小投影：不保存邮箱与完整请求体，仅保留可复查的匹配状态。
CREATE TABLE IF NOT EXISTS relay_registration_audit_evidence (
    id bigserial PRIMARY KEY,
    relay_station_id bigint NOT NULL,
    audit_log_id bigint NOT NULL,
    action varchar(64) NOT NULL,
    audit_created_at timestamptz NOT NULL,
    status_code integer NOT NULL DEFAULT 0,
    client_ip varchar(64) NOT NULL DEFAULT '',
    matched_user_id bigint NOT NULL DEFAULT 0,
    match_status varchar(32) NOT NULL DEFAULT '',
    -- 仅保存带站点作用域的密钥摘要，不保存邮箱或请求体。
    email_fingerprint varchar(64) NOT NULL DEFAULT '',
    scan_complete boolean NOT NULL DEFAULT false,
    detail_fetched_at timestamptz,
    last_seen_at timestamptz NOT NULL,
    retry_after timestamptz,
    last_error_code varchar(64) NOT NULL DEFAULT '',
    created_at timestamptz,
    updated_at timestamptz
);
-- 已创建投影表的环境也需安全补齐新列；旧行默认不可信。
ALTER TABLE relay_registration_audit_evidence
    ADD COLUMN IF NOT EXISTS email_fingerprint varchar(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS scan_complete boolean NOT NULL DEFAULT false;
CREATE UNIQUE INDEX IF NOT EXISTS idx_relay_registration_audit_evidence_scope
    ON relay_registration_audit_evidence (relay_station_id, audit_log_id);
CREATE INDEX IF NOT EXISTS idx_relay_registration_audit_evidence_created
    ON relay_registration_audit_evidence (audit_created_at);
CREATE INDEX IF NOT EXISTS idx_relay_registration_audit_evidence_user
    ON relay_registration_audit_evidence (matched_user_id);
