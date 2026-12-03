import type { ChannelMetric, ChannelStatisticsSnapshot, RelayUsageRange } from "./api-types"

export interface ChannelStatisticsScope {
  range: RelayUsageRange
  configurationKey: string
}

/** The backend token includes the site, configuration and logical time window. */
export function channelStatisticsScope(snapshot: ChannelStatisticsSnapshot): ChannelStatisticsScope {
  return { range: snapshot.range, configurationKey: snapshot.configuration_key }
}

export function sameChannelStatisticsScope(a: ChannelStatisticsSnapshot, b: ChannelStatisticsSnapshot): boolean {
  if (a.range !== b.range || a.configuration_key !== b.configuration_key) return false
  // The backend token already contains the source, configuration and calendar
  // start (including its time zone). Exact capture boundaries can move during a
  // refresh, and cold responses may omit them, without changing that identity.
  return true
}

/** A partial response can update live collection flags but never replace completed values. */
export function selectChannelStatisticsSnapshot(
  previous: ChannelStatisticsSnapshot | null,
  next: ChannelStatisticsSnapshot,
): ChannelStatisticsSnapshot {
  if (!previous || !sameChannelStatisticsScope(previous, next)) return next
  const previousComplete = previous.complete
  const nextComplete = next.complete
  if (previousComplete && !nextComplete) {
    return {
      ...previous,
      stale: previous.stale || next.stale || next.refreshing || !nextComplete,
      refreshing: next.refreshing,
      collection_issue: next.collection_issue,
    }
  }
  if (previousComplete && nextComplete && previous.updated_at && next.updated_at) {
    const previousTime = Date.parse(previous.updated_at)
    const nextTime = Date.parse(next.updated_at)
    if (Number.isFinite(previousTime) && Number.isFinite(nextTime) && nextTime < previousTime) {
      return { ...previous, stale: previous.stale || next.stale, refreshing: next.refreshing, collection_issue: next.collection_issue }
    }
  }
  return next
}

export function channelStatisticsDisplayMetrics(snapshot: ChannelStatisticsSnapshot | null): ChannelMetric[] {
  if (!snapshot) return []
  // Never render synthetic zero amounts from a cold/partial snapshot as completed values.
  return snapshot.complete ? snapshot.metrics : []
}

export function channelStatisticsIsFresh(snapshot: ChannelStatisticsSnapshot | null): boolean {
  return Boolean(snapshot && snapshot.complete && !snapshot.stale && !snapshot.refreshing)
}

export function channelStatisticsStatus(snapshot: ChannelStatisticsSnapshot | null, refreshing = false, error: string | null = null): string | null {
  if (!snapshot) return refreshing ? "后台采集中，金额暂不可用" : "统计暂不可用"
  if (!snapshot.complete) {
    return snapshot.refreshing || refreshing ? "后台更新中，金额暂不可用" : "统计暂不可用"
  }
  if (error) return "历史统计 · 后台读取失败，保留上次数据"
  if (snapshot.refreshing || refreshing) return snapshot.stale ? "历史统计 · 后台更新中" : "后台更新中"
  if (snapshot.collection_issue) return "历史统计 · 后台采集暂不可用"
  return snapshot.stale ? "历史统计 · 等待完整快照" : null
}
