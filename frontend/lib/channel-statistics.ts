import type { ChannelMetric, ChannelStatisticsSnapshot, RelayUsageRange } from "./api-types"

export interface ChannelStatisticsScope {
  range: RelayUsageRange
  configurationKey: string
}

/** The backend token includes the site, configuration and logical time window. */
export function channelStatisticsScope(snapshot: ChannelStatisticsSnapshot): ChannelStatisticsScope {
  return { range: snapshot.range, configurationKey: snapshot.display_configuration_key || snapshot.configuration_key }
}

export function channelStatisticsScopeIdentity(snapshot: ChannelStatisticsSnapshot): string {
  return `${snapshot.range}:${snapshot.display_configuration_key || snapshot.configuration_key}`
}

export function sameChannelStatisticsScope(a: ChannelStatisticsSnapshot, b: ChannelStatisticsSnapshot): boolean {
  // The optional display token intentionally omits window boundaries but still
  // includes the true source and configuration. Never fall back across ranges.
  return channelStatisticsScopeIdentity(a) === channelStatisticsScopeIdentity(b)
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

export function channelStatisticsStatus(_snapshot: ChannelStatisticsSnapshot | null, _refreshing = false, _error: string | null = null): string | null {
  // Collection and refresh state is deliberately silent. Consumers may keep
  // the original snapshot timestamp and amounts visible without adding status UI.
  return null
}
