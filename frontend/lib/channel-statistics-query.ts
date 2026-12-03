import { apiFetch } from "@/lib/api"
import type { ChannelStatisticsSnapshot, RelayUsageRange } from "@/lib/api-types"
import { channelStatisticsScopeIdentity, selectChannelStatisticsSnapshot } from "@/lib/channel-statistics"
import { withTimeRange } from "@/lib/time-ranges"

// Financial snapshots advance independently of the app-wide refresh provider.
// Wait after each read so a slow GET never overlaps the next polling request.
const POLL_INTERVAL_MS = 15_000
const REMOUNT_DEDUPE_MS = 800

interface StatisticsState {
  data: ChannelStatisticsSnapshot | null
  loading: boolean
  reading: boolean
  error: string | null
}

export class ChannelStatisticsQuery {
  private state: StatisticsState = { data: null, loading: true, reading: false, error: null }
  private listeners = new Set<() => void>()
  private request: Promise<void> | null = null
  private timer: ReturnType<typeof setTimeout> | null = null
  private lastReadAt = -Infinity
  private refreshTick: number | null = null
  private wasHidden = false
  private range: RelayUsageRange
  private fetchSnapshot: () => Promise<ChannelStatisticsSnapshot>

  constructor(range: RelayUsageRange, fetchSnapshot?: () => Promise<ChannelStatisticsSnapshot>) {
    this.range = range
    this.fetchSnapshot = fetchSnapshot ?? (() => apiFetch<ChannelStatisticsSnapshot>(withTimeRange("/channels/statistics", range)))
  }

  getSnapshot = () => this.state

  private publish(state: StatisticsState) {
    this.state = state
    this.listeners.forEach((listener) => listener())
  }

  private visible() {
    return typeof document === "undefined" || !document.hidden
  }

  private stopTimer() {
    if (this.timer !== null) clearTimeout(this.timer)
    this.timer = null
  }

  private schedule() {
    this.stopTimer()
    if (!this.listeners.size || !this.visible() || this.request) return
    this.timer = setTimeout(() => {
      this.timer = null
      if (this.listeners.size && this.visible()) void this.read().catch(() => {})
    }, POLL_INTERVAL_MS)
  }

  private check = (restoredVisibility = false) => {
    this.stopTimer()
    if (!this.visible() || !this.listeners.size) return
    // Focus and StrictMode remounts commonly follow a just-completed read. A real
    // hidden -> visible transition must still check immediately, even within 800ms.
    if (!restoredVisibility && Date.now() - this.lastReadAt < REMOUNT_DEDUPE_MS) {
      this.schedule()
      return
    }
    void this.read().catch(() => {})
  }

  private onVisibilityChange = () => {
    const hidden = !this.visible()
    const restored = this.wasHidden && !hidden
    this.wasHidden = hidden
    this.check(restored)
  }

  private onFocus = () => this.check()

  subscribe = (listener: () => void) => {
    this.listeners.add(listener)
    if (this.listeners.size === 1) {
      this.wasHidden = !this.visible()
      if (typeof document !== "undefined") document.addEventListener("visibilitychange", this.onVisibilityChange)
      if (typeof window !== "undefined") window.addEventListener("focus", this.onFocus)
      this.check()
    }
    return () => {
      this.listeners.delete(listener)
      if (this.listeners.size) return
      this.stopTimer()
      // A returning range has one subscription check, not an extra GET merely
      // because the app-wide tick advanced while that range had no consumers.
      this.refreshTick = null
      if (typeof document !== "undefined") document.removeEventListener("visibilitychange", this.onVisibilityChange)
      if (typeof window !== "undefined") window.removeEventListener("focus", this.onFocus)
    }
  }

  refreshForTick(tick: number) {
    if (this.refreshTick === tick) return
    const initial = this.refreshTick === null
    this.refreshTick = tick
    // Initial subscription already reads; keep generic query invalidations
    // (e.g. saved channel settings) without depending on their polling timer.
    if (!initial && this.listeners.size && this.visible()) void this.read().catch(() => {})
  }

  read = (): Promise<void> => {
    if (this.request) return this.request
    this.stopTimer()
    // Install the promise before notifying subscribers. A re-entrant refetch or
    // several widgets reacting to the same invalidation must join this GET.
    let responseConfigurationKey: string | null = null
    const request = Promise.resolve()
      .then(() => this.fetchSnapshot())
      .then((next) => {
        if (!next || next.range !== this.range) throw new Error("统计响应区间不匹配")
        if (typeof next.configuration_key !== "string" || !next.configuration_key.trim()) throw new Error("统计响应配置标识缺失")
        responseConfigurationKey = channelStatisticsScopeIdentity(next)
        if (typeof next.complete !== "boolean" || !Array.isArray(next.metrics) || !next.summary) throw new Error("统计响应不完整")
        if (next.complete && (!next.updated_at || !Number.isFinite(Date.parse(next.updated_at)))) throw new Error("统计响应缺少完整采集时间")
        const data = selectChannelStatisticsSnapshot(this.state.data, next)
        this.publish({ data, loading: false, reading: false, error: null })
      })
      .catch((error: unknown) => {
        this.publish({
          ...this.state,
          // A malformed new configuration is still a known scope change. Never
          // keep another configuration's amounts just because decoding failed.
          data: responseConfigurationKey && this.state.data && responseConfigurationKey !== channelStatisticsScopeIdentity(this.state.data) ? null : this.state.data,
          loading: false,
          reading: false,
          error: error instanceof Error ? error.message : "统计读取失败",
        })
        throw error
      })
      .finally(() => {
        this.lastReadAt = Date.now()
        this.request = null
        this.schedule()
      })
    this.request = request
    this.publish({ ...this.state, loading: this.state.data === null, reading: true, error: null })
    return request
  }
}

// Subscriptions and pending reads are shared for each time range by
// KPI, business rows, channel cards and the page control, including StrictMode.
const queries = new Map<RelayUsageRange, ChannelStatisticsQuery>()

export function channelStatisticsQuery(range: RelayUsageRange) {
  let query = queries.get(range)
  if (!query) {
    query = new ChannelStatisticsQuery(range)
    queries.set(range, query)
  }
  return query
}
