import type { Channel, ChannelMetric } from "./api-types"

// 与后端负收益检测一致，忽略浮点加减造成的极小尾差。
export const CHANNEL_PROFIT_EPSILON = 1e-9

/** 与页面实付金额口径一致，小额收益保留必要精度，不能把真实亏损显示成负零。 */
export function formatChannelProfit(value: number | null | undefined): string {
  if (value == null || !Number.isFinite(value)) return "—"
  const amount = Math.abs(value) <= CHANNEL_PROFIT_EPSILON ? 0 : value
  const absolute = Math.abs(amount)
  return `${amount < 0 ? "-" : ""}¥${absolute.toLocaleString("zh-CN", {
    minimumFractionDigits: 2,
    maximumFractionDigits: absolute > 0 && absolute < 0.005 ? 9 : 2,
  })}`
}

export interface ChannelBusinessRow {
  channel: Channel
  metric?: ChannelMetric
  profit: number | null
  negative: boolean
  alertEligible: boolean
  unavailableReason: string | null
}

export type ChannelBusinessSort = "revenue_desc" | "revenue_asc" | "profit_desc" | "profit_asc" | "consumption_desc" | "consumption_asc"

const sortMetric = (row: ChannelBusinessRow, sort: ChannelBusinessSort): number | null => {
  if (row.profit == null || row.metric == null) return null
  switch (sort) {
    case "revenue_desc":
    case "revenue_asc": return row.metric.user_charge_amount
    case "profit_desc":
    case "profit_asc": return row.profit
    case "consumption_desc":
    case "consumption_asc": return row.metric.consumption_amount
  }
}

const ascendingSort = (sort: ChannelBusinessSort) => sort.endsWith("_asc")

export function channelBusinessRow(channel: Channel, metric?: ChannelMetric): ChannelBusinessRow {
  let unavailableReason: string | null = null
  if (!metric) unavailableReason = "统计缺失"
  else if (!Number.isFinite(channel.recharge_multiplier) || channel.recharge_multiplier < 0) unavailableReason = "充值倍率异常"
  else if (!Number.isFinite(metric.consumption_amount) || !Number.isFinite(metric.user_charge_amount) || metric.consumption_amount < 0 || metric.user_charge_amount < 0) unavailableReason = "金额异常"
  else if (!(metric.matched_account_count > 0)) unavailableReason = "未关联账号"
  else if (metric.user_charge_complete !== true) unavailableReason = "扣费统计不完整"
  const difference = metric && !unavailableReason ? metric.user_charge_amount - metric.consumption_amount : null
  const profit = difference != null && Math.abs(difference) <= CHANNEL_PROFIT_EPSILON ? 0 : difference
  const negative = profit != null && profit < -CHANNEL_PROFIT_EPSILON
  return { channel, metric, profit, negative, alertEligible: negative && channel.monitor_enabled === true, unavailableReason }
}

export function channelBusinessReport(channels: Channel[], metrics: ChannelMetric[], sort: ChannelBusinessSort = "profit_desc") {
  const metricMap = new Map(metrics.map((metric) => [metric.channel_id, metric]))
  const rows = channels
    .filter((channel) => channel.monitor_enabled === true)
    .map((channel) => channelBusinessRow(channel, metricMap.get(channel.id)))
  const direction = ascendingSort(sort) ? 1 : -1
  rows.sort((a, b) => {
    const aValue = sortMetric(a, sort)
    const bValue = sortMetric(b, sort)
    if (aValue == null || bValue == null) return aValue == null ? (bValue == null ? a.channel.id - b.channel.id : 1) : -1
    return direction * (aValue - bValue) || a.channel.id - b.channel.id
  })
  return {
    rows,
    negativeCount: rows.filter((row) => row.negative).length,
    alertCount: rows.filter((row) => row.alertEligible).length,
  }
}
