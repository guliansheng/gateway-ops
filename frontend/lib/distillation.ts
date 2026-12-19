export type DistillationReviewStatus = "pending" | "dismissed" | "reviewed"

export type DistillationGroupOption = {
  id: number
  name: string
}

export type DistillationConfigGroup = {
  group_id: number
  enabled: boolean
  min_requests: number
  min_output_tokens: number
  whitelist_user_ids: number[]
}

export type DistillationConfig = {
  groups: DistillationConfigGroup[]
}

export type DistillationConfigResponse = {
  config: DistillationConfig
  groups: DistillationGroupOption[]
  enforcement_available: false
}

export type DistillationEvidenceWindow = {
  start: string
  end: string
  requests: number
  active_minutes: number
  input_tokens: number
  output_tokens: number
  cache_read_tokens: number
}

export type DistillationObservation = {
  id: number
  group_id: number
  user_id: number
  window_start: string
  window_end: string
  evidence: {
    version: 1
    windows: DistillationEvidenceWindow[]
    min_requests: number
    min_output_tokens: number
  }
  review_status: DistillationReviewStatus
  reviewed_at?: string
  created_at: string
}

export type DistillationObservationsResponse = {
  items: DistillationObservation[]
  has_more: boolean
  enforcement_available: false
}

export type DistillationScanResponse = {
  complete: boolean
  issue: "disabled" | "incomplete" | "upstream_unavailable" | "configuration_changed" | "busy" | "none" | string
  recorded: number
  window_start: string
  window_end: string
  reused?: boolean
}

export type DistillationReviewResponse = {
  item: DistillationObservation
}

export const MAX_DISTILLATION_GROUPS = 16
export const MIN_DISTILLATION_MIN_REQUESTS = 120
export const MAX_DISTILLATION_MIN_REQUESTS = 100_000
export const MIN_DISTILLATION_MIN_OUTPUT_TOKENS = 240_000
export const MAX_DISTILLATION_MIN_OUTPUT_TOKENS = 1_000_000_000
const MAX_SAFE_ID = Number.MAX_SAFE_INTEGER
const MAX_WHITELIST_USERS = 1000

/** Parse a per-group user whitelist without accepting partial numbers or unsafe IDs. */
export function parseDistillationWhitelist(input: string): number[] {
  const trimmed = input.trim()
  if (!trimmed) return []

  const tokens = trimmed.split(/[\s,，、;；]+/).filter(Boolean)
  const ids: number[] = []
  const seen = new Set<number>()
  for (const token of tokens) {
    if (!/^\d+$/.test(token)) throw new Error(`白名单用户 ID「${token}」不是正整数`)
    const id = Number(token)
    if (!Number.isSafeInteger(id) || id <= 0 || id > MAX_SAFE_ID) {
      throw new Error(`白名单用户 ID「${token}」超出安全正整数范围`)
    }
    if (!seen.has(id)) {
      seen.add(id)
      ids.push(id)
    }
  }
  if (ids.length > MAX_WHITELIST_USERS) throw new Error("每组白名单最多 1000 个用户 ID")
  return ids
}

export function formatDistillationWhitelist(ids: number[]): string {
  return ids.join(", ")
}

export function distillationReviewStatusLabel(status: DistillationReviewStatus): string {
  switch (status) {
    case "pending": return "待复核"
    case "dismissed": return "正常业务（已忽略）"
    case "reviewed": return "已复核（未拦截）"
  }
}

export function distillationReviewStatusTone(status: DistillationReviewStatus): "warning" | "muted" | "brand" {
  switch (status) {
    case "pending": return "warning"
    case "dismissed": return "muted"
    case "reviewed": return "brand"
  }
}
