export type AccessScope = "admin" | "public"
export type AccessKind = "page" | "login_page" | "api" | "login_attempt" | "asset"
export type AccessOutcome = "allowed" | "blocked" | "unauthorized" | "login_failed" | "login_success" | "rate_limited" | "error"
export type AccessSource = "http" | "browser"
export type AccessAuthStatus = "authenticated" | "anonymous" | "disabled"
export type AccessFingerprintSource = "browser" | "headers"

/** PUT /api/access-settings accepts exactly these ten fields. */
export interface AccessSettings {
  logging_enabled: boolean
  record_public: boolean
  retention_days: number
  max_records: number
  blocking_enabled: boolean
  whitelist_scope: "admin" | "all"
  ip_allowlist: string[]
  ip_blocklist: string[]
  domain_allowlist: string[]
  domain_blocklist: string[]
}

export interface AccessWriterStatus {
  pending: number
  dropped: number
  write_errors: number
  suppressed: number
}

/** apiFetch unwraps the endpoint's { data: ... } envelope. */
export interface AccessSettingsView extends AccessSettings {
  current_ip: string
  current_domain: string
  policy_error?: string
  writer: AccessWriterStatus
}

export interface AccessLog {
  id: number
  occurred_at: string
  scope: AccessScope
  kind: AccessKind
  source: AccessSource
  client_ip: string
  peer_ip: string
  domain: string
  method: string
  path: string
  status_code: number
  outcome: AccessOutcome
  block_reason?: string
  matched_rule?: string
  auth_status: AccessAuthStatus
  auth_subject?: string
  attempt_username?: string
  fingerprint: string
  fingerprint_source: AccessFingerprintSource
  user_agent: string
  browser: string
  os: string
  device: string
  accept_language: string
  timezone?: string
  screen?: string
  origin_domain?: string
  referer_domain?: string
  duration_ms: number
}

/** Counts cover all records matching the current filters, not just the page. */
export interface AccessLogStats {
  total: number
  blocked: number
  unauthorized: number
  unique_ips: number
  unique_fingerprints: number
}

export interface AccessLogsResponse {
  items: AccessLog[]
  total: number
  page: number
  page_size: number
  stats: AccessLogStats
}

export interface AccessWarningPath {
  path: string
  requests: number
}

export interface AccessWarning {
  client_ip: string
  total_requests: number
  page_requests: number
  api_requests: number
  unique_paths: number
  first_seen: string
  last_seen: string
  top_paths: AccessWarningPath[]
}

export interface AccessWarningsResponse {
  warnings: AccessWarning[]
  threshold: number
  window_seconds: number
  generated_at: string
}

export interface AccessLogFilters {
  scope: AccessScope | "all"
  kind: AccessKind | "all"
  outcome: AccessOutcome | "all"
  source: AccessSource | "all"
  ip: string
  fingerprint: string
  q: string
  from?: string
  to?: string
  page: number
  page_size: number
}
