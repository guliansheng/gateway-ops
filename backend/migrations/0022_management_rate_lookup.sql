-- Management lists need only the newest real transition into each current
-- group ratio. Match the lateral lookup's scope and newest-first order, and
-- leave completion-only/new-group observations out of the index.
CREATE INDEX IF NOT EXISTS idx_rate_change_latest_ratio
    ON rate_change_logs (channel_id, model_name, changed_at DESC, id DESC)
    WHERE old_ratio IS NOT NULL AND old_ratio <> new_ratio;
