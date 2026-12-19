/**
 * API response shapes for GatewayOps backend.
 * Keep in sync with backend/internal/storage/*.go and backend/internal/api/*.go.
 */

export type ChannelType = "newapi" | "sub2api"

export type CredentialMode = "password" | "token"
export type BalanceMode = "auto" | "manual"

export interface RequestKV {
  key: string
  value: string
}

export type NotificationChannelType =
  | "telegram"
  | "webhook"
  | "email"
  | "wecom"
  | "dingtalk"
  | "feishu"
  | "bark"

export type CaptchaProviderType =
  | "capsolver"
  | "2captcha"
  | "anticaptcha"
  | "yescaptcha"

export type MonitorJob = "login" | "balance" | "rates"

export type NotificationEvent =
  | "channel_profit_negative"
  | "balance_low"
  | "rate_changed"
  | "login_failed"
  | "captcha_failed"
  | "monitor_failed"
  | "admin_login_blocked"

export interface Channel {
  id: number
  name: string
  type: ChannelType
  site_url: string
  site_aliases?: string[]
  username: string
  credential_mode: CredentialMode
  login_headers: RequestKV[]
  login_params: RequestKV[]
  newapi_auth_type?: "cookie" | "access_token"
  newapi_user_id?: string
  newapi_token_headers?: RequestKV[]
  balance_mode: BalanceMode
  manual_balance: number
  recharge_multiplier: number
  remark?: string
  turnstile_enabled: boolean
  captcha_config_id?: number | null
  balance_threshold: number
  monitor_enabled: boolean
  /** Shared backend preference; null means no preference has been saved yet. */
  pinned?: boolean | null
  last_balance?: number | null
  last_balance_at?: string | null
  last_error?: string
  created_at: string
  updated_at: string
  latest_ratio_changed_at?: string | null
	group_names: string[]
	accounts: ChannelAccount[]
}

export interface ChannelPin {
  id: number
  pinned: boolean
}

export interface ChannelAccount {
  id: number
  is_primary: boolean
  username: string
  credential_mode: CredentialMode
  newapi_auth_type?: "cookie" | "access_token"
  newapi_user_id?: string
  newapi_token_headers?: RequestKV[]
  turnstile_enabled: boolean
  captcha_config_id?: number | null
  last_balance?: number | null
  last_balance_at?: string | null
  last_error?: string
  created_at: string
  updated_at: string
}

export interface ChannelMetric {
  channel_id: number
  /** Backend-converted CNY before linked income; omitted by legacy snapshots. */
  gross_consumption_amount?: number
  /** Same-period income bound to this channel, already in CNY. */
  linked_income_amount?: number
  consumption_amount: number
  cumulative_recharge_amount: number
  user_charge_amount: number
  matched_account_count: number
  user_charge_complete: boolean
  current_balance: number
}

export type ChannelStatisticsCollectionIssue =
  | "collecting"
  | "upstream_error"
  | "timeout"
  | "invalid_response"
  | "rate_limited"
  | "missing_amount"
  | "invalid_amount"
  | "local_storage"
  | "invalid_input"
  | "configuration_changed"

/** Backend's range/config-scoped channel statistics snapshot. */
export interface ChannelStatisticsSnapshot {
  range: RelayUsageRange
  configuration_key: string
  /** Stable range identity for showing the last verified capture during collection. */
  display_configuration_key?: string
  /** Backend has validated the stored amounts for historical display only. */
  display_complete?: boolean
  range_start?: string
  range_end?: string
  updated_at?: string
  collection_started_at?: string
  interval_kind?: "calendar" | "closed_24h"
  complete: boolean
  stale: boolean
  refreshing: boolean
  collection_issue?: ChannelStatisticsCollectionIssue
  metrics: ChannelMetric[]
  summary: {
    gross_consumption_amount?: number
    linked_income_amount?: number
    consumption_amount: number
    cumulative_recharge_amount: number
    user_charge_amount: number
    excluded_user_charge_amount: number
    matched_account_count: number
    user_charge_complete: boolean
    user_charge_breakdown: {
      channel_amount: number
      channel_complete: boolean
      unlinked_amount: number | null
    }
  }
}

export interface ChannelProfitCheckResult {
  range: RelayUsageRange
  checked_count: number
  negative_count: number
  skipped_count: number
  dispatch_error_count: number
}

export interface CaptchaConfig {
  id: number
  name: string
  type: CaptchaProviderType
  endpoint?: string
  extra?: string
  enabled: boolean
  created_at: string
  updated_at: string
}

export interface RateSnapshot {
  id: number
  channel_id: number
  model_name: string
  description?: string
  ratio: number
  completion_ratio: number
  source?: "upstream" | "manual" | "relay_account" | string
  relay_station_id?: number | null
  relay_account_external_id?: number | null
  first_seen_at: string
  last_seen_at: string
  bound_accounts?: RateBoundAccount[]
  latest_ratio_change?: RateChangeLog | null
}

export interface RateBoundAccount {
  relay_station_id: number
  relay_station_name: string
  relay_account_external_id: number
  relay_account_name: string
}

export interface RateChangeLog {
  id: number
  channel_id: number
  model_name: string
  old_ratio: number | null
  new_ratio: number
  old_completion_ratio?: number | null
  new_completion_ratio?: number
  changed_at: string
}

export interface BalanceSnapshot {
  id: number
  channel_id: number
  balance: number
  sampled_at: string
}

export interface NotificationSubscription {
  channel_id: number
  mode: "all" | "groups"
  groups?: string[]
}

export interface NotificationChannel {
  id: number
  name: string
  type: NotificationChannelType
  enabled: boolean
  subscriptions?: string
  created_at: string
  updated_at: string
}

export interface NotificationLog {
  id: number
  channel_id: number
  event: NotificationEvent
  subject: string
  body: string
  success: boolean
  error_message?: string
  sent_at: string
}

export interface MonitorLog {
  id: number
  channel_id: number
  job: MonitorJob
  success: boolean
  error_message?: string
  duration_ms: number
  started_at: string
  finished_at: string
}

export interface DashboardLowest {
  channel_id: number
  name: string
  balance: number | null
}

export interface DashboardChannelStat {
  id: number
  name: string
  type: string
  site_url: string
  monitor_enabled: boolean
  last_balance?: number | null
  last_error?: string
}

export interface DashboardSummary {
  range: RelayUsageRange
  total_channels: number
  active_channels: number
  failed_channels: number
  total_balance: number
  cumulative_recharge_amount: number
  gross_consumption_amount?: number
  linked_income_amount?: number
  consumption_amount: number
  user_charge_amount: number
  excluded_user_charge_amount: number
  matched_account_count: number
  user_charge_complete: boolean
  user_charge_breakdown: {
    channel_amount: number
    channel_complete: boolean
    unlinked_amount: number | null
  }
  lowest_balance: DashboardLowest | null
  channels: DashboardChannelStat[]
  rate_change_count: number
  recent_rate_changes: RateChangeLog[]
  recent_groups: RateSnapshot[]
  recent_notification_logs: NotificationLog[]
  relay: RelayDashboardStat[]
  recent_relay_adjustments: RelayAdjustmentView[]
}

export type DashboardRange = "today" | "yesterday" | "24h" | "7d" | "30d"
export type RelayUsageRange = DashboardRange | "all"

/** 首页“未关联渠道账号扣费”的单账号构成明细。 */
export interface UnlinkedAccountCharge {
  station_id: number
  station_name: string
  account_external_id: number
  account_name: string
  user_charge: number
  user_charge_excluded: boolean
  failed: boolean
}

export interface UnlinkedAccountsResult {
  range: RelayUsageRange
  accounts: UnlinkedAccountCharge[]
  /** 计入首页 KPI 的金额：已剔除“不计入用户扣费统计”的账号。 */
  total_amount: number
  /** 未关联账号的原始扣费合计，保留被排除账号的原值。 */
  raw_amount: number
  complete: boolean
}

export interface RelayPricingChange {
  station_id: number
  station_name: string
  channel_external_id: number
  channel_name: string
  old_model_count: number
  new_model_count: number
  old_rule_count: number
  new_rule_count: number
  changed_at: string
}

export interface RelayDashboardStat {
  station_id: number
  station_name: string
  group_count: number
  account_count: number
  assignment_count: number
  mapped_account_count: number
  matched_assignment_count: number
  pricing_account_count: number
  profit_ratio_total: number
  profit_ratio_average: number
  negative_margin_count: number
  risk_account_count: number
  no_profit_account_count: number
  no_safe_candidate_count: number
  unknown_cost_count: number
  protected_account_count: number
  auto_adjust_enabled: boolean
  auto_adjust_no_profit_enabled: boolean
  auto_priority_enabled: boolean
  recent_pricing_changes: RelayPricingChange[]
}

export interface BalanceTrendPoint {
  day: string
  balance: number
}

export interface RelayStation {
  id: number
  name: string
  base_url: string
  api_key_configured: boolean
  auto_adjust_enabled: boolean
  auto_adjust_no_profit_enabled: boolean
  auto_priority_enabled: boolean
  auto_priority_recall_enabled: boolean
  auto_priority_recall_minutes: number
  new_account_model_type_match_mode: "keyword" | "regex"
  new_account_model_type_match_pattern: string
  last_synced_at?: string | null
  last_error?: string
}

export interface RelayGroupOption {
  external_id: number
  name: string
  platform?: string
  status?: string
  is_exclusive?: boolean
  require_oauth_only?: boolean
  sort_order?: number
  account_types?: string[]
  model_types?: string[]
  rate_multiplier: number
}

export type RelayRiskState = "inactive" | "cost_unknown" | "unassigned" | "protected" | "no_profit" | "risk" | "no_safe_candidate"

export interface RelayAccountView {
  external_id: number
  name: string
  base_url?: string
  platform?: string
  type?: string
  status?: string
  schedulable: boolean
  concurrency: number
  current_concurrency: number
  priority: number
  pool_mode: boolean
  pool_mode_retry_count: number
  account_plan?: string
  model_type?: string
  /** Hub 侧标记：true 表示该账号的扣费不计入用户扣费汇总。 */
  user_charge_excluded: boolean
  /** 上游账号创建时间，旧快照可能没有。 */
  created_at?: string | null
  last_used_at?: string | null
  cost_multiplier?: number | null
  cost_source?: "upstream_probe" | "local_group" | "channel_group" | "auto_link" | "" | string
  cost_observed_at?: string | null
  cost_override_mode?: "channel_group" | "manual" | "auto_link" | string
  cost_override_channel_id?: number | null
  cost_override_group?: string
  latency_samples: RelayLatencySample[]
  current_groups: RelayGroupOption[]
  unsafe_groups: RelayGroupOption[]
  no_profit_groups: RelayGroupOption[]
  recommended_group?: RelayGroupOption | null
  downgrade_group?: RelayGroupOption | null
  downgrade_groups: RelayGroupOption[]
  suggested_group_ids: number[]
  current_min_multiplier?: number | null
  margin?: number | null
  risk_state: RelayRiskState
  can_apply: boolean
  usage_total_tokens: number | null
  user_charge_amount: number | null
  account_cost_amount: number | null
  /** 近 1 小时缓存命中率（0-1），null 表示该窗口无数据。 */
  cache_hit_rate?: number | null
  /** 近 1 小时成功率（0-1），null 表示该窗口无数据。 */
  success_rate?: number | null
  /** 上面两个指标的统计时刻（上次快照同步时间）。 */
  metrics_observed_at?: string | null
}

export interface RelayAccountBatchActionResult {
  requested: number
  applied: number
  skipped: number
  failed: number
  errors?: string[]
}

export interface RelayAccountBatchCloneAccount {
  name: string
  api_key: string
  base_url: string
  model_type?: string
}

export interface RelayAccountBatchCloneGroup {
  source_account_external_id: number
  accounts: RelayAccountBatchCloneAccount[]
}

export interface RelayAccountBatchCloneResultItem {
  source_account_external_id: number
  source_account_name: string
  name: string
  external_id?: number
  success: boolean
  error?: string
}

export interface RelayAccountBatchCloneResult {
  requested: number
  succeeded: number
  failed: number
  results: RelayAccountBatchCloneResultItem[]
  sync_error?: string
}

export interface RelayAccountCopyResultItem {
  source_account_external_id: number
  source_account_name: string
  target_station_id: number
  target_station_name: string
  external_id?: number
  success: boolean
  error?: string
}

export interface RelayAccountCopyResult {
  requested: number
  succeeded: number
  failed: number
  results: RelayAccountCopyResultItem[]
  sync_errors?: string[]
}

export interface RelayUsageAccountView {
  external_id: number
  usage_total_tokens: number
  user_charge_amount: number
  account_cost_amount: number | null
  request_count: number
}

export interface RelayUsageView {
  range: RelayUsageRange
  accounts: RelayUsageAccountView[]
  complete: boolean
  failed_accounts: number
}

/** Immutable capture evidence; overlapping query intervals must not be summed. */
export interface RelayAccountUsageArchive {
  id: number
  account_external_id: number
  channel_id: number | null
  upstream_group: string
  cost_multiplier: number | null
  user_charge_excluded: boolean
  since: string
  until: string
  query_timezone: string
  query_start_date: string
  query_end_date: string
  captured_at: string
  user_charge: number
  base_cost: number
  account_cost: number
  costs_complete: boolean
  binding_id: number | null
  evidence: string
}

export interface RelayRecentUsage {
  id: number
  user_id: number
  user_email: string
  user_name: string
  ip_address: string
  ip_location: string
  group_id: number
  group_name: string
  account_id: number
  account_name: string
  model: string
  request_type: string
  input_tokens: number
  output_tokens: number
  cache_read_tokens: number
  cache_creation_tokens: number
  cache_creation_5m_tokens: number
  cache_creation_1h_tokens: number
  cache_ttl_overridden: boolean
  user_charge: number
  original_cost: number
  first_token_ms: number
  duration_ms: number
  created_at: string
}

export type RelayUserRiskLevel = "all" | "normal" | "low" | "medium" | "high"
export type RelayUserSortKey = "id" | "balance" | "usage" | "risk_score" | "registration_ip_count" | "current_concurrency" | "last_used_at" | "created_at"

export interface RelayUserManagementItem {
  id: number
  email: string
  username: string
  role: string
  balance: number
  usage: number
  usage_total_tokens: number
  concurrency: number
  current_concurrency: number
  rpm_limit: number
  status: "active" | "disabled"
  last_used_at?: string
  created_at: string
  registration_ip?: string
  registration_ip_count: number
  registration_burst_count: number
  risk_score: number
  risk_level: "normal" | "low" | "medium" | "high"
  risk_reasons?: string[]
}

export interface RelayUserManagementPage {
  items: RelayUserManagementItem[]
  total: number
  total_balance: number
  page: number
  page_size: number
  pages: number
  range: RelayUsageRange
  complete: boolean
  failed_users: number
  risk_data_complete: boolean
}

export interface UserRiskConfig {
  enabled: boolean
  lookback_minutes: number
  concurrency_window_seconds: number
  registration_ip_weight: number
  registration_ip_increment_weight: number
  same_ip_concurrent_weight: number
  same_ip_concurrent_increment_weight: number
  same_user_multi_ip_weight: number
  same_user_multi_ip_increment_weight: number
  suspicious_email_weight: number
  new_account_no_usage_weight: number
  registration_ip_min_accounts: number
  same_ip_concurrent_min_users: number
  same_user_multi_ip_min_ips: number
  auto_disable_enabled: boolean
  auto_disable_threshold: number
  auto_disable_whitelist_user_ids: number[]
}

export interface UserRiskExample {
  name: string
  scenario: string
  score: number
  recommendation: string
}

export interface RelayUserRiskConfigResponse {
  config: UserRiskConfig
  examples: UserRiskExample[]
}

export interface UserRiskReason {
  key: string
  label: string
  condition: string
  observed?: number
  observed_value?: string
  threshold?: number
  base_score?: number
  increment_score?: number
  score: number
  calculation: string
  /** 同注册 IP 风险命中时保存的关联证据，旧记录可能缺失。 */
  registration_ip?: string
  /** 同 IP 并发时已确认关联的其他用户 ID，不代表这些用户已被封禁。 */
  related_user_ids?: number[]
}

export interface UserAssociationEvidenceSource {
  kind: string
  status: string
  reference_ids?: number[]
  window_seconds?: number
}

export interface UserAssociationEvidence {
  version: number
  status: "complete" | "none" | "partial" | "unavailable" | "legacy" | string
  registration?: {
    ip: string
    audit_log_ids?: number[]
    match_method: string
  }
  concurrent_user_ids?: number[]
  sources?: UserAssociationEvidenceSource[]
}

export interface RelayUserAutoDisableLog {
  id: number
  user_id: number
  email: string
  username?: string
  risk_score: number
  threshold: number
  reasons: UserRiskReason[]
  /** 成功记录仍可读取，但原有计分明细无法解析。 */
  reasons_unavailable?: boolean
  triggered_at: string
  /** 触发时保存的关联证据投影；当前历史读取不会从审计缓存补建关联。 */
  registration_ip?: string
  association_evidence?: UserAssociationEvidence
}

export interface RelayUserAutoDisableLogResponse {
  logs: RelayUserAutoDisableLog[]
  config: UserRiskConfig
  examples: UserRiskExample[]
  /** 历史关联信息查询失败不影响成功封禁记录的读取。 */
  association_data_complete?: boolean
  total?: number
  has_more?: boolean
  next_cursor?: string
  history_kind?: "auto_disable_success" | string
  /** 当前页之后仍有记录；客户端汇总后也可标识读取异常或截断。 */
  history_incomplete?: boolean
  /** 是否证明所有读取来自同一个历史快照；缺失时不得当作已验证。 */
  history_consistency_verified?: boolean
  preview?: boolean
  writes?: number
}

export interface RelayUserBalanceHistoryItem {
  id: number
  type: string
  value: number
  notes?: string
  code?: string
  used_at?: string
  created_at: string
  validity_days?: number
  group?: { name?: string }
}

export interface RelayUserBalanceHistory {
  user: { id: number; email: string; username?: string; balance?: number; created_at?: string }
  items: RelayUserBalanceHistoryItem[]
  page: number
  pages: number
  total: number
  total_recharged: number
}

export interface RelayAccountTestResult {
  status_code: number
  duration_ms: number
  output: string
}

export interface RelayAccountModelTestItem {
  model_id: string
  success: boolean
  unavailable: boolean
  status_code: number
  duration_ms: number
  output: string
}

export interface RelayAccountModelTestResult {
  requested: number
  concurrency: number
  succeeded: number
  failed: number
  removed_models: string[]
  results: RelayAccountModelTestItem[]
}

export interface RelayGroupTestCallResult {
  index: number
  success: boolean
  status_code: number
  duration_ms: number
  output: string
}

export interface RelayGroupTestResult {
  model: string
  requested: number
  succeeded: number
  failed: number
  results: RelayGroupTestCallResult[]
}

export type OperationRange = DashboardRange | "all"

export interface OperationLedgerEntry {
  id: number
  direction: "income" | "expense"
  category: string
  amount: number
  currency: string
  description: string
  source: "manual" | "local_account" | string
  channel_id?: number | null
  channel_name?: string
  relay_station_id?: number | null
  relay_station_name?: string
  local_account_id?: number | null
  occurred_at: string
  created_at: string
  updated_at: string
}

export interface OperationLedgerSummary {
  income_amount: number
  expense_amount: number
  net_amount: number
  account_purchase_amount: number
  upstream_recharge_amount: number
  entry_count: number
  relay_revenue_amount: number
}

export interface OperationLedgerBreakdown {
  direction: "income" | "expense"
  category: string
  amount: number
  count: number
}

export interface LocalAccountSummary {
  total_count: number
  ready_count: number
  deployed_count: number
  disabled_count: number
  unlinked_count: number
  purchase_cost: number
  active_purchase_cost: number
  expected_quota: number
}

export type LocalAccountStatus = "pending" | "ready" | "deployed" | "disabled" | "retired"

export interface LocalAccountView {
  id: number
  name: string
  identifier: string
  platform: string
  account_type: string
  status: LocalAccountStatus
  purchase_cost: number
  expected_quota: number
  purchased_at: string
  expires_at?: string | null
  notes?: string
  relay_station_id?: number | null
  relay_account_external_id?: number | null
  linked_at?: string | null
  relay_station_name?: string
  relay_account_name?: string
  relay_status?: string
  relay_schedulable?: boolean | null
  relay_concurrency?: number | null
  relay_priority?: number | null
  relay_cost?: number | null
  relay_group_names?: string
  relay_snapshot_missing: boolean
  created_at: string
  updated_at: string
}

export interface LocalAccountListResponse {
  accounts: LocalAccountView[]
  summary: LocalAccountSummary
  platforms: string[]
}

export interface OperationSummary {
  range: OperationRange
  /** Opaque identity of the original complete projection, never recomputed for history. */
  configuration_key: string
  /** Stable presentation scope for the selected range. */
  display_configuration_key: string
  range_start?: string
  range_end?: string
  interval_kind?: "calendar" | "closed_24h"
  /** Actual local projection completion time, not the time of this GET. */
  updated_at?: string
  /** Completion time of the complete channel financial snapshot used as input. */
  source_updated_at?: string
  complete: boolean
  display_complete: boolean
  stale: boolean
  refreshing: boolean
  ledger: OperationLedgerSummary
  breakdown: OperationLedgerBreakdown[]
  local_pool: LocalAccountSummary
}

export interface OperationLinkAccount {
  external_id: number
  name: string
  platform: string
  account_type: string
  status: string
  schedulable: boolean
  cost?: number | null
}

export interface OperationLinkStation {
  id: number
  name: string
  accounts: OperationLinkAccount[]
}

export interface RelayLatencySample {
  first_token_ms: number
  duration_ms: number
  created_at: string
  model?: string
  platform?: string
  request_type?: string
  user_email?: string
  input_tokens?: number
  output_tokens?: number
  cache_read_tokens?: number
  cache_creation_tokens?: number
  cache_creation_5m_tokens?: number
  cache_creation_1h_tokens?: number
  group_id?: number
  group_name?: string
  group_multiplier?: number | null
  channel_group_multiplier?: number | null
}

export interface ChannelLatencyTrend {
  channel_id: number
  samples: RelayLatencySample[]
}

export interface RelayRiskSummary {
  account_count: number
  risk_account_count: number
  no_profit_account_count: number
  no_safe_candidate_count: number
  unknown_cost_count: number
  auto_adjusted_count: number
  last_adjustment_at?: string | null
}

export interface RelayAdjustmentView {
  id: number
  relay_station_id: number
  relay_station_name?: string
  relay_account_external_id: number
  account_name: string
  account_platform?: string
  cost_multiplier?: number | null
  old_group_ids: number[]
  new_group_ids: number[]
  old_group_names: string[]
  new_group_names: string[]
  recommended_group_id?: number | null
  old_concurrency?: number | null
  new_concurrency?: number | null
  old_priority?: number | null
  new_priority?: number | null
  old_pool_mode_retry_count?: number | null
  new_pool_mode_retry_count?: number | null
  source: "manual" | "auto" | "dynamic"
  action: "group_update" | "enable_scheduling" | "disable_scheduling" | string
  success: boolean
  error_message?: string
  applied_at: string
}

export interface RelayChannelView {
  external_id: number
  name: string
  description?: string
  status?: string
  monitor_channel_id?: number | null
  upstream_group?: string
  upstream_ratio?: number | null
  upstream_last_seen_at?: string | null
  ratio_delta?: number | null
  profit_ratio?: number | null
  profit_source?: string
  billing_model_source?: string
  apply_pricing_to_account_stats: boolean
  pricing_model_count: number
  pricing_rule_count: number
  pricing_models: string[]
  pricing_changed_at?: string | null
}

export interface RelayGroupView {
  id: number
  external_id: number
  name: string
  description?: string
  platform?: string
  status?: string
  is_exclusive?: boolean
  require_oauth_only?: boolean
  account_types: string[]
  model_types: string[]
  rate_multiplier: number
  monitor_enabled: boolean
  model_pricing_enabled: boolean
  account_count: number
  priced_account_count: number
  channels: RelayChannelView[]
}

export type PublicGroupMonitorStatus = "available" | "degraded" | "unavailable" | "idle" | "disabled" | "unknown"

export interface PublicGroupMonitorCall {
	success: boolean
	created_at: string
	model?: string
	first_token_ms?: number | null
	duration_ms?: number | null
}

export interface PublicGroupMonitorBucket {
  start_at: string
  end_at: string
  total: number
  success_count: number
  failure_count: number
  availability?: number | null
  first_token_ms?: number | null
  duration_ms?: number | null
  data_complete: boolean
}

export interface PublicGroupMonitorGroup {
	external_id: number
	name: string
	description?: string
	platform?: string
	rate_multiplier: number
	enabled: boolean
	group_status?: string
	status: PublicGroupMonitorStatus
	data_complete: boolean
	/** This group's original completed metrics are being shown as history. */
	stale?: boolean
	collection_issue?: "timeout" | "pagination_limit" | "upstream_error" | "invalid_response" | "rate_limited" | "collecting"
	updated_at: string
	latest_call_at?: string | null
	success_count: number
	failure_count: number
	consecutive_failures: number
	calls: PublicGroupMonitorCall[]
	buckets?: PublicGroupMonitorBucket[]
	cache_rate?: number | null
	cache_sample_count: number
	cache_prompt_tokens: number
	cache_read_tokens: number
	cache_rate_prompt_tokens: number
	cache_rate_read_tokens: number
	cache_sample_status: "ready" | "insufficient" | "incomplete"
	first_token_ms?: number | null
	source_collected_at?: string | null
	source_updated_at?: string | null
}

export interface PublicGroupMonitorSummary {
	total: number
	available: number
	degraded: number
	unavailable: number
	idle: number
	disabled: number
	unknown: number
}

export interface PublicGroupMonitorLastCompleteSummary {
	station_id: number
	range: PublicGroupMonitorView["range"]
	configuration_key?: string
	group_ids: number[]
	updated_at: string
	group_count: number
	summary: PublicGroupMonitorSummary
	availability: number | null
	cache_rate: number | null
	cache_group_count: number
}

export interface PublicGroupMonitorView {
	station_id: number
	station_name: string
	range: "90m" | "yesterday" | "24h"
	configuration_key?: string
	updated_at: string
	stale?: boolean
	refreshing?: boolean
	/** False when independent group histories cannot form a single station snapshot. */
	summary_complete?: boolean
	/** Last coherent station summary, with its own original collection time. */
	last_complete_summary?: PublicGroupMonitorLastCompleteSummary
	groups: PublicGroupMonitorGroup[]
	summary: PublicGroupMonitorSummary
}

export interface PublicModelPricingValues {
	billing_mode?: string
	input_price?: number | null
	output_price?: number | null
	cache_write_price?: number | null
	cache_read_price?: number | null
	image_input_price?: number | null
	image_output_price?: number | null
	per_request_price?: number | null
	image_price_1k?: number | null
	image_price_2k?: number | null
	image_price_4k?: number | null
}

export interface PublicModelPricingItem {
	model: string
	billing_model?: string
	company: string
	provider?: string
	platform?: string
	billing_mode?: string
	billing_model_source?: string
	price_source: "system_default" | "channel_override" | "channel_override_with_default" | "group_image_pricing" | "unavailable"
	official_pricing?: PublicModelPricingValues | null
	official_pricing_source?: string
	channel_id: number
	channel_name: string
	station_id: number
	station_name: string
	groups?: string[]
	input_price?: number | null
	output_price?: number | null
	cache_write_price?: number | null
	cache_read_price?: number | null
	image_input_price?: number | null
	image_output_price?: number | null
	per_request_price?: number | null
	image_price_1k?: number | null
	image_price_2k?: number | null
	image_price_4k?: number | null
	fast_multiplier?: number | null
	flex_multiplier?: number | null
	intervals?: unknown[]
	time_pricing?: unknown
}

export interface PublicPricingGroup {
	id?: number
	name: string
	rate_multiplier: number
	updated_at?: string
	stale?: boolean
}

export interface PublicModelPricingView {
	station_id: number
	station_name: string
	updated_at: string
	refreshing?: boolean
	stale?: boolean
	data_complete?: boolean
	currency?: "USD" | "CNY"
	items: PublicModelPricingItem[]
	public_groups?: PublicPricingGroup[]
	public_groups_authoritative?: boolean
	warnings?: string[]
	summary: {
		models: number
		companies: number
		channels: number
		companies_list: string[]
		platforms: string[]
		billing_modes: string[]
	}
}

export type PublicServiceStatusIndicator = "none" | "minor" | "major" | "critical" | "unknown" | string

export interface PublicServiceStatusSummary {
	indicator: PublicServiceStatusIndicator
	description: string
}

export interface PublicServiceStatusComponent {
	id: string
	name: string
	status: string
	description?: string
	updated_at?: string | null
	history: PublicServiceStatusDay[]
}

export interface PublicServiceStatusBlip {
	id: string
	name: string
	status: string
	impact: string
}

export interface PublicServiceStatusDay {
  date: string
  status: string
  incidents?: PublicServiceStatusBlip[]
}

export interface PublicServiceStatusGroup {
  id: string
  name: string
  description?: string
  status: string
  uptime: number
  history: PublicServiceStatusDay[]
  components: PublicServiceStatusComponent[]
}

export interface PublicServiceStatusIncidentUpdate {
  body: string
  status: string
  created_at?: string | null
  updated_at?: string | null
  display_at?: string | null
  affected_components?: {
    code: string
    name: string
    old_status: string
    new_status: string
  }[]
}

export interface PublicServiceStatusIncident {
  id: string
  name: string
  status: string
  impact: string
  shortlink?: string
  created_at?: string | null
  updated_at?: string | null
  resolved_at?: string | null
  components?: { id: string; name: string }[]
  incident_updates?: PublicServiceStatusIncidentUpdate[]
}

export interface PublicServiceStatus {
  id: "openai" | "claude" | string
  name: string
  url: string
  history_url: string
  updated_at?: string | null
  status: PublicServiceStatusSummary
  components: PublicServiceStatusComponent[]
  groups: PublicServiceStatusGroup[]
  incidents: PublicServiceStatusIncident[]
  past_incidents: PublicServiceStatusIncident[]
  scheduled_maintenances: PublicServiceStatusIncident[]
  error?: string
}

export interface PublicServiceStatusView {
  updated_at: string
  days: number
  services: PublicServiceStatus[]
}

export interface RelayMonitorChannelOption {
  id: number
  name: string
  type: string
  groups: string[]
}

// 账号动态监测规则：只保存在中转站上，仅对这个功能生效，不写入分组配置。
// 阈值与超标次数按规则组各自设置；补开相关的三项是整个中转站通用设置。
export interface RelayDynamicMonitorRuleGroup {
  /** 规则组名称，仅用于界面展示。 */
  name: string
  /** 首字延迟超过该秒数记为一次超标。 */
  first_token_seconds: number
  /** 连续超标多少次后关闭账号。 */
  consecutive_count: number
  /** 单次首字延迟超过该秒数直接关闭；0 表示不启用这条规则。 */
  single_timeout_seconds: number
  /** 该规则组参与监测的账号；同一账号最多出现在一个规则组里。 */
  account_external_ids: number[]
}

// 全局报错规则组：不选择账号，按具体 HTTP 状态码统计所有账号的上游最终失败请求。
export interface RelayDynamicMonitorErrorRuleGroup {
  /** 稳定规则标识，由后端补齐，编辑保存时原样保留。 */
  id?: string
  /** 规则组名称，仅用于界面展示。 */
  name: string
  /** 是否启用；旧配置缺省时视为启用。 */
  enabled?: boolean
  /** 具体 HTTP 状态码，例如 401、429、502；不使用 4xx/5xx 范围。 */
  status_codes: number[]
  /** 统计窗口内达到该错误次数后关闭账号。 */
  threshold: number
  /** 统计时间窗口（分钟）。 */
  lookback_minutes: number
  /** 该组关闭的账号是否允许超时自动开启。 */
  allow_auto_open: boolean
  /** 关闭多久后自动开启，0 表示不启用。 */
  auto_open_minutes: number
}
export interface RelayDynamicMonitorConfig {
  enabled: boolean
  /** 多组规则，每组独立的阈值与超标次数。 */
  groups: RelayDynamicMonitorRuleGroup[]
  /** 全局报错规则组，对未保护账号生效。 */
  error_groups?: RelayDynamicMonitorErrorRuleGroup[]
  /** 免于本功能所有关闭规则的账号，最多 1000 个；不影响手动或其他功能。 */
  protected_account_external_ids?: number[]
  /**
   * 公共值：分组至少保留多少个可用账号，0 表示不设置。
   * 未在 group_min_accounts 中单独设置的分组都使用这个值。
   */
  min_accounts_per_group: number
  /**
   * 按销售分组（external_id 的十进制字符串）单独设置的最少保留账号数。
   * 出现即覆盖公共值；未出现的分组沿用公共值。值为 0 表示该分组不设下限。
   */
  group_min_accounts?: Record<string, number>
  /**
   * 销售分组（external_id 的十进制字符串）关联的规则组下标（0 基，指向 groups）。
   * 同步时该分组下首次出现的新账号会自动加入对应规则组；未出现的分组不自动关联。
   */
  group_rule_groups?: Record<string, number>
  /**
   * 销售分组（external_id 的十进制字符串）是否不参与规则判断，值为 true 表示不参与。
   * 不参与的分组不占用“分组最少保留账号数”，也不会因为下限不足被补开；
   * 未出现的分组（或值为 false）一律视为参与。
   */
  group_rule_excluded?: Record<string, boolean>
  /** 关闭的账号是否允许被动态开启。 */
  allow_auto_open: boolean
  /** 关闭多久后自动开启，0 表示不启用。 */
  auto_open_minutes: number
}

// 被规则关闭、等待按规则开启的账号。
export interface RelayDynamicMonitorClosure {
  account_external_id: number
  account_name: string
  /** first_token / first_token_single / error_rule */
  reason: string
  /** monitor 为监测规则组关闭，error 为报错规则组关闭。 */
  rule_category?: "monitor" | "error" | string
  /** 命中的规则组名称。 */
  rule_group_name?: string
  /** 报错组稳定标识，避免改名、重排或同名组影响自动开启。 */
  rule_group_id?: string
  /** 报错组命中的状态码、次数与统计窗口。 */
  error_status_codes?: number[]
  error_count?: number
  error_window_minutes?: number
  closed_at: string
  /** 该记录允许自动开启的时间；缺省表示只能靠分组保底开启。 */
  auto_open_at?: string | null
}

export interface RelayDynamicMonitorState {
  closed_accounts: RelayDynamicMonitorClosure[]
}

export interface RelayOverview {
  station: RelayStation
  groups: RelayGroupView[]
  accounts: RelayAccountView[]
  summary: RelayRiskSummary
  adjustments: RelayAdjustmentView[]
  monitor_channels: RelayMonitorChannelOption[]
  dynamic_monitor: RelayDynamicMonitorConfig
  dynamic_monitor_state: RelayDynamicMonitorState
  sync_available: boolean
  range: RelayUsageRange
  usage_complete: boolean
  usage_failed_accounts: number
}

export interface SyncSettings {
  channel_configured: boolean
  channel_enabled: boolean
  channel_interval_minutes: number
  channel_rate_enabled: boolean
  channel_rate_interval_seconds: number
  relay_rate_configured: boolean
  relay_rate_enabled: boolean
  relay_rate_interval_minutes: number
  relay_rate_interval_seconds: number
  relay_snapshot_configured: boolean
  relay_snapshot_enabled: boolean
  relay_snapshot_interval_minutes: number
  relay_snapshot_interval_seconds: number
}

// 帮助文档：每个中转站一篇，正文 content 为富文本 HTML。
export interface HelpDocument {
  id: number
  relay_station_id: number
  title: string
  content: string
  content_format: string
  enabled: boolean
  created_at: string
  updated_at: string
}

export interface HelpComment {
  id: number
  author_name: string
  body: string
  created_at: string
}

// 公开页返回的已发布帮助文档。comments 里的 author_name 已由后端遮蔽（邮箱只留 @ 后的域名），
// 管理端留言列表接口返回的才是完整邮箱。
export interface PublicHelpDocument {
  document_id: number
  station_id: number
  station_name: string
  station_url: string
  title: string
  content: string
  updated_at: string
  comments: HelpComment[]
}

// 留言名称默认值：用路由里的 user_id 换来的用户邮箱，查不到用户或邮箱时为空串。
export interface PublicHelpCommenter {
  author_name: string
}
