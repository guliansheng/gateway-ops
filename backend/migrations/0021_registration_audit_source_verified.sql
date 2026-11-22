-- 旧缓存可能含合成的动作或时间，不能据此还原历史关联。
-- 新列只标记真实来源元数据经核验，默认 false；不回填或改动已有缓存。
-- source_verified 不证明当前用户存在或邮箱唯一，不能单独用于补齐关联。
ALTER TABLE relay_registration_audit_evidence
    ADD COLUMN IF NOT EXISTS source_verified boolean NOT NULL DEFAULT false;
