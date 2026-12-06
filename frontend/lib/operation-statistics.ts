import type { OperationRange, OperationSummary } from "./api-types"

const ranges = new Set<OperationRange>(["today", "yesterday", "24h", "7d", "30d", "all"])
const configurationKey = /^[a-f0-9]{64}$/
const rfc3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/

function record(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function timestamp(value: unknown) {
  return typeof value === "string" && rfc3339.test(value) && Number.isFinite(Date.parse(value))
}

function amount(value: unknown) {
  return typeof value === "number" && Number.isFinite(value) && value >= 0
}

function count(value: unknown) {
  return amount(value) && Number.isSafeInteger(value)
}

/** Only the explicit snapshot contract is accepted; legacy totals are not a capture. */
export function validateOperationStatisticsSnapshot(value: unknown, range: OperationRange): asserts value is OperationSummary {
  if (!record(value) || !ranges.has(range) || value.range !== range) throw new Error("成本统计响应区间不匹配")
  if (typeof value.configuration_key !== "string" || !configurationKey.test(value.configuration_key)
    || typeof value.display_configuration_key !== "string" || !configurationKey.test(value.display_configuration_key)) {
    throw new Error("成本统计响应配置标识无效")
  }
  for (const key of ["complete", "display_complete", "stale", "refreshing"]) {
    if (typeof value[key] !== "boolean") throw new Error("成本统计响应快照标识缺失")
  }
  if (value.complete && !value.display_complete) throw new Error("成本统计响应完整性无效")
  for (const key of ["updated_at", "source_updated_at", "range_start", "range_end"]) {
    if (value[key] !== undefined && !timestamp(value[key])) throw new Error("成本统计响应时间无效")
  }
  if (value.display_complete && !timestamp(value.updated_at)) throw new Error("成本统计响应缺少完整快照时间")
  if (typeof value.range_start === "string" && typeof value.range_end === "string" && Date.parse(value.range_start) > Date.parse(value.range_end)) {
    throw new Error("成本统计响应实际区间无效")
  }
  if (value.interval_kind !== undefined && value.interval_kind !== "calendar" && value.interval_kind !== "closed_24h") {
    throw new Error("成本统计响应区间类型无效")
  }
  const ledger = value.ledger
  const pool = value.local_pool
  if (!record(ledger) || !record(pool) || !Array.isArray(value.breakdown)) throw new Error("成本统计响应金额不完整")
  for (const key of ["income_amount", "expense_amount", "account_purchase_amount", "upstream_recharge_amount", "relay_revenue_amount"]) {
    if (!amount(ledger[key])) throw new Error("成本统计响应金额无效")
  }
  if (typeof ledger.net_amount !== "number" || !Number.isFinite(ledger.net_amount) || !count(ledger.entry_count)) {
    throw new Error("成本统计响应账本汇总无效")
  }
  for (const key of ["total_count", "ready_count", "deployed_count", "disabled_count", "unlinked_count"]) {
    if (!count(pool[key])) throw new Error("成本统计响应号池汇总无效")
  }
  for (const key of ["purchase_cost", "active_purchase_cost", "expected_quota"]) {
    if (!amount(pool[key])) throw new Error("成本统计响应号池金额无效")
  }
  for (const row of value.breakdown) {
    if (!record(row) || (row.direction !== "income" && row.direction !== "expense")
      || typeof row.category !== "string" || !amount(row.amount) || !count(row.count)) {
      throw new Error("成本统计响应账本分类无效")
    }
  }
}

export function operationStatisticsHasDisplay(snapshot: OperationSummary | null): snapshot is OperationSummary & { display_complete: true; updated_at: string } {
  return Boolean(snapshot?.display_complete && snapshot.updated_at && timestamp(snapshot.updated_at))
}

/** Keep the whole original projection until a strictly newer complete capture arrives. */
export function selectOperationStatisticsSnapshot(previous: OperationSummary | null, next: OperationSummary): OperationSummary {
  if (!previous || previous.range !== next.range || !operationStatisticsHasDisplay(previous)) return next
  if (!next.complete || !operationStatisticsHasDisplay(next) || Date.parse(next.updated_at) < Date.parse(previous.updated_at)) {
    return { ...previous, complete: false, stale: true, refreshing: next.refreshing }
  }
  if (Date.parse(next.updated_at) === Date.parse(previous.updated_at)) {
    // An equal capture time cannot rename an old projection or replace its amounts.
    return { ...previous, refreshing: next.refreshing, stale: previous.stale || next.stale }
  }
  return next
}
