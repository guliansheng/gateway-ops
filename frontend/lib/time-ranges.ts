import type { DashboardRange, RelayUsageRange } from "./api-types"

export const dashboardRangeOptions = [
  { value: "today", label: "今天" },
  { value: "yesterday", label: "昨天" },
  { value: "24h", label: "24小时" },
  { value: "7d", label: "7 天" },
  { value: "30d", label: "30 天" },
] as const satisfies readonly { value: DashboardRange; label: string }[]

export const statisticsRangeOptions = [
  ...dashboardRangeOptions,
  { value: "all", label: "全部" },
] as const satisfies readonly { value: RelayUsageRange; label: string }[]

export const statisticsRangeLabels: Record<RelayUsageRange, string> = {
  today: "今日",
  yesterday: "昨天",
  "24h": "24小时",
  "7d": "7 天",
  "30d": "30 天",
  all: "全部时间",
}

/** Preserve the API's named range semantics, including its closed-hour 24h window. */
export function withTimeRange(path: string, range: RelayUsageRange): string {
  return `${path}${path.includes("?") ? "&" : "?"}${new URLSearchParams({ range })}`
}

export const accessLogRangeOptions = [
  { value: "yesterday", label: "昨天" },
  { value: "24", label: "24小时" },
  { value: "168", label: "最近 7 天" },
  { value: "720", label: "最近 30 天" },
  { value: "all", label: "全部" },
] as const

export type AccessLogRange = (typeof accessLogRangeOptions)[number]["value"]

export interface AccessLogFilterDraft {
  scope: string
  kind: string
  outcome: string
  source: string
  ip: string
  fingerprint: string
  q: string
  range: AccessLogRange
  page: number
}

export function accessLogQuery(filters: AccessLogFilterDraft, now = new Date()): URLSearchParams {
  const query = new URLSearchParams({ scope: filters.scope, kind: filters.kind, outcome: filters.outcome,
    source: filters.source, page: String(filters.page), page_size: "20" })
  for (const key of ["ip", "fingerprint", "q"] as const) if (filters[key]) query.set(key, filters[key])
  if (filters.range === "yesterday") {
    // The server resolves the complete prior calendar day with an exclusive end.
    query.set("range", "yesterday")
  } else if (filters.range !== "all") {
    query.set("from", new Date(now.getTime() - Number(filters.range) * 3_600_000).toISOString())
  }
  return query
}
