"use client"

import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react"
import { apiFetch } from "@/lib/api"
import { useRefreshTick } from "@/lib/refresh-context"
import { QueryResponseCache } from "@/lib/query-response-cache"
import type {
  BalanceTrendPoint,
  CaptchaConfig,
  Channel,
  ChannelMetric,
  ChannelStatisticsSnapshot,
  ChannelLatencyTrend,
  DashboardSummary,
  UnlinkedAccountsResult,
  NotificationChannel,
  NotificationLog,
  RateChangeLog,
  RateSnapshot,
  RelayOverview,
  RelayUsageView,
  RelayRecentUsage,
  RelayUserManagementPage,
  RelayUserSortKey,
  RelayUserRiskLevel,
  RelayUserBalanceHistory,
  RelayStation,
  DashboardRange,
  RelayUsageRange,
  SyncSettings,
  LocalAccountListResponse,
  OperationRange,
  OperationLedgerEntry,
  OperationLinkStation,
  OperationSummary,
} from "@/lib/api-types"
import { channelStatisticsDisplayMetrics, channelStatisticsHasDisplay } from "@/lib/channel-statistics"
import { channelStatisticsQuery } from "@/lib/channel-statistics-query"
import { operationStatisticsQuery } from "@/lib/operation-statistics-query"
import { withTimeRange } from "@/lib/time-ranges"

export interface QueryState<T> {
  data: T | null
  loading: boolean
  refreshing: boolean
  error: string | null
  refetch: () => Promise<void>
}

/**
 * In-flight 请求去重：同一个 URL 在同一个 tick 内只发一次，所有 useApi 共享 Promise。
 *
 * 为什么需要：useDashboardSummary() 在 5 个组件里都被调用，没去重的话每次 mount /
 * refresh 都会发 5 个相同请求。开发环境叠加 StrictMode 翻倍后会更夸张。
 */
const inflight = new Map<string, Promise<unknown>>()

/** 同帧共享已完成响应；轮询 key 持续变化，必须清掉过期的大快照并限制容量。 */
const CACHE_TTL_MS = 800
const cache = new QueryResponseCache<unknown>(CACHE_TTL_MS, 128)

interface ApiState<T> {
  path: string | null
  data: T | null
  loading: boolean
  refreshing: boolean
  error: string | null
}

function cacheKey(path: string, tick: number, bump: number) {
  return `${path}#${tick}#${bump}`
}

function fetchShared<T>(path: string, key: string): Promise<T> {
  const cached = cache.get(key)
  if (cached !== undefined) {
    return Promise.resolve(cached as T)
  }

  const existing = inflight.get(key) as Promise<T> | undefined
  if (existing) return existing

  const p = apiFetch<T>(path)
    .then((d) => {
      cache.set(key, d)
      return d
    })
    .finally(() => {
      // 让下一帧（refresh tick++）拉到新的数据，不要永远 hold 住旧 promise
      inflight.delete(key)
    })
  inflight.set(key, p)
  return p
}

/**
 * useApi 通用数据获取 hook（stale-while-revalidate）。
 * - 首次加载：loading = true，组件显示加载占位
 * - 后续刷新（refresh tick / refetch）：保留旧 data，refreshing=true 供表格显示刷新反馈
 * - 请求路径变化：清空旧 data，避免把上一条查询的结果展示成新查询
 * - 同 URL + 同 tick 的并发调用共享一次请求
 */
interface MutableQueryState<T> extends QueryState<T> {
  updateData: (update: (current: T | null) => T | null) => void
}

function useApi<T>(path: string | null): MutableQueryState<T> {
  const [state, setState] = useState<ApiState<T>>({
    path,
    data: null,
    loading: path !== null,
    refreshing: path !== null,
    error: null,
  })
  const [bump, setBump] = useState(0)
  const bumpRef = useRef(0)
  const globalTick = useRefreshTick()
  const refetchWaiters = useRef<Array<{ path: string; bump: number; resolve: () => void; reject: (error: unknown) => void }>>([])

  useEffect(() => () => {
    const waiters = refetchWaiters.current.splice(0)
    waiters.forEach(({ resolve }) => resolve())
  }, [])

  useEffect(() => {
    const obsoleteWaiters = refetchWaiters.current.filter((waiter) => waiter.path !== path)
    refetchWaiters.current = refetchWaiters.current.filter((waiter) => waiter.path === path)
    obsoleteWaiters.forEach(({ resolve }) => resolve())
    if (path === null) {
      setState({ path: null, data: null, loading: false, refreshing: false, error: null })
      return
    }
    const requestBump = bump
    let cancelled = false
    setState((previous) => {
      if (previous.path !== path) {
        return { path, data: null, loading: true, refreshing: true, error: null }
      }
      if (previous.data === null) {
        return { ...previous, loading: true, refreshing: true, error: null }
      }
      return { ...previous, loading: false, refreshing: true, error: null }
    })
    fetchShared<T>(path, cacheKey(path, globalTick, bump))
      .then((d) => {
        if (cancelled || requestBump !== bumpRef.current) return
        setState({ path, data: d, loading: false, refreshing: false, error: null })
        const waiters = refetchWaiters.current.filter((waiter) => waiter.path === path && waiter.bump <= requestBump)
        refetchWaiters.current = refetchWaiters.current.filter((waiter) => waiter.path !== path || waiter.bump > requestBump)
        waiters.forEach(({ resolve }) => resolve())
      })
      .catch((e: Error) => {
        if (cancelled || requestBump !== bumpRef.current) return
        setState((previous) => (
          previous.path === path
            ? { ...previous, loading: false, refreshing: false, error: e.message }
            : previous
        ))
        const waiters = refetchWaiters.current.filter((waiter) => waiter.path === path && waiter.bump <= requestBump)
        refetchWaiters.current = refetchWaiters.current.filter((waiter) => waiter.path !== path || waiter.bump > requestBump)
        waiters.forEach(({ reject }) => reject(e))
      })
    return () => {
      cancelled = true
    }
  }, [path, bump, globalTick])

  const current = state.path === path
    ? state
    : { path, data: null, loading: path !== null, refreshing: path !== null, error: null }

  return {
    data: current.data,
    loading: current.loading,
    refreshing: current.refreshing,
    error: current.error,
    updateData: useCallback((update: (data: T | null) => T | null) => {
      // An acknowledged write is newer than any GET already in flight. Invalidate
      // those results synchronously, before React runs the next effect cleanup.
      bumpRef.current += 1
      setState((previous) => previous.path === path
        ? { ...previous, data: update(previous.data) }
        : previous)
    }, [path]),
    refetch: useCallback(() => {
      if (path === null) return Promise.resolve()
      const nextBump = bumpRef.current + 1
      bumpRef.current = nextBump
      return new Promise<void>((resolve, reject) => {
        refetchWaiters.current.push({ path, bump: nextBump, resolve, reject })
        setBump(nextBump)
      })
    }, [path]),
  }
}

export function useDashboardSummary(range: RelayUsageRange = "today") {
  return useApi<DashboardSummary>(withTimeRange("/dashboard/summary", range))
}

/** 未关联渠道账号扣费明细；range 传 null 时不发请求（明细弹窗关闭时）。 */
export function useUnlinkedAccounts(range: RelayUsageRange | null) {
  return useApi<UnlinkedAccountsResult>(range == null ? null : withTimeRange("/dashboard/unlinked-accounts", range))
}

export type BalanceTrendRange = DashboardRange

export function useBalanceTrend(range: BalanceTrendRange = "7d") {
  return useApi<BalanceTrendPoint[]>(withTimeRange("/dashboard/balance-trend", range))
}

export function useChannels() {
  const query = useApi<Channel[]>("/channels")
  const acceptPinned = useCallback((id: number, pinned: boolean) => {
    query.updateData((current) => current?.map((item) => item.id === id ? { ...item, pinned } : item) ?? null)
  }, [query.updateData])
  return { ...query, acceptPinned }
}

export interface ChannelStatisticsQueryState extends QueryState<ChannelStatisticsSnapshot> {
  /** The local GET is in flight; backend collection may continue after it ends. */
  reading: boolean
  /** The compatibility metric projection, only present for a completed response. */
  metrics: ChannelMetric[]
}

export function useChannelStatistics(range: RelayUsageRange = "today"): ChannelStatisticsQueryState {
  const query = channelStatisticsQuery(range)
  const state = useSyncExternalStore(query.subscribe, query.getSnapshot, query.getSnapshot)
  const globalTick = useRefreshTick()
  useEffect(() => query.refreshForTick(globalTick), [query, globalTick])

  const snapshot = useMemo(() => state.data
    ? {
        ...state.data,
        stale: state.data.stale || state.error != null,
        refreshing: state.reading || state.data.refreshing,
      }
    : null, [state.data, state.error, state.reading])
  return {
    data: snapshot,
    loading: state.loading && snapshot == null,
    refreshing: state.reading || (snapshot?.refreshing ?? false),
    reading: state.reading,
    error: state.error,
    refetch: query.read,
    metrics: channelStatisticsDisplayMetrics(snapshot),
  }
}

/** Backwards-compatible projection; all financial consumers share the statistics URL. */
export function useChannelMetrics(range: RelayUsageRange = "today") {
  const statistics = useChannelStatistics(range)
  return {
    data: channelStatisticsHasDisplay(statistics.data) ? statistics.metrics : null,
    loading: statistics.loading,
    refreshing: statistics.refreshing,
    error: statistics.error,
    refetch: statistics.refetch,
    snapshot: statistics.data,
  }
}

export function useChannelLatencyTrends(limit = 60) {
  return useApi<ChannelLatencyTrend[]>(`/channels/latency-trends?limit=${limit}`)
}

export function useChannelRates(channelID: number | null) {
  return useApi<RateSnapshot[]>(channelID == null ? null : `/channels/${channelID}/rates`)
}

export function useRateChanges(limit = 20, channelID?: number, ratioOnly = false) {
  const q = new URLSearchParams()
  q.set("limit", String(limit))
  if (channelID != null) q.set("channel_id", String(channelID))
  if (ratioOnly) q.set("ratio_only", "true")
  return useApi<RateChangeLog[]>(`/rate-changes?${q.toString()}`)
}

export function useLatestRatioChanges(channelID: number | null) {
  const path = channelID == null
    ? null
    : `/rate-changes?channel_id=${channelID}&latest_per_group=true`
  return useApi<RateChangeLog[]>(path)
}

export function useNotificationChannels() {
  return useApi<NotificationChannel[]>("/notifications/channels")
}

export function useNotificationLogs(limit = 20) {
  return useApi<NotificationLog[]>(`/notifications/logs?limit=${limit}`)
}

export function useCaptchaConfigs() {
  return useApi<CaptchaConfig[]>("/captcha-configs")
}

export function useRelayStations() {
  return useApi<RelayStation[]>("/relay-stations")
}

export function useRelayOverview(stationID: number | null, range?: RelayUsageRange) {
  const path = stationID == null ? null : `/relay-stations/${stationID}`
  return useApi<RelayOverview>(path && range ? withTimeRange(path, range) : path)
}

export function useRelayUsage(stationID: number | null, range: RelayUsageRange = "today") {
  return useApi<RelayUsageView>(stationID == null ? null : withTimeRange(`/relay-stations/${stationID}/usage`, range))
}

export function useRelayRecentUsage(stationID: number | null) {
  return useApi<RelayRecentUsage[]>(stationID == null ? null : `/relay-stations/${stationID}/usage/recent?limit=100`)
}

export function useRelayUsers(stationID: number | null, options: {
  page: number
  pageSize: number
  search: string
  range: RelayUsageRange
  sortBy: RelayUserSortKey
  sortOrder: "asc" | "desc"
  riskLevel: RelayUserRiskLevel
  registrationIP: string
}) {
  if (stationID == null) return useApi<RelayUserManagementPage>(null)
  const query = new URLSearchParams({
    page: String(options.page),
    page_size: String(options.pageSize),
    range: options.range,
    sort_by: options.sortBy,
    sort_order: options.sortOrder,
    risk_level: options.riskLevel,
    registration_ip: options.registrationIP,
  })
  if (options.search.trim()) query.set("search", options.search.trim())
  return useApi<RelayUserManagementPage>(`/relay-stations/${stationID}/users?${query.toString()}`)
}

export function useRelayUserBalanceHistory(stationID: number | null, userID: number | null, page = 1, type = "") {
  const query = type ? `&type=${encodeURIComponent(type)}` : ""
  return useApi<RelayUserBalanceHistory>(stationID == null || userID == null ? null : `/relay-stations/${stationID}/users/${userID}/balance-history?page=${page}&page_size=15${query}`)
}

export function useSyncSettings() {
  return useApi<SyncSettings>("/sync-settings")
}

export function useOperationSummary(range: OperationRange = "today"): QueryState<OperationSummary> & { reading: boolean } {
  const query = operationStatisticsQuery(range)
  const state = useSyncExternalStore(query.subscribe, query.getSnapshot, query.getSnapshot)
  const globalTick = useRefreshTick()
  useEffect(() => query.refreshForTick(globalTick), [query, globalTick])
  const snapshot = useMemo(() => state.data
    ? { ...state.data, stale: state.data.stale || state.error != null, refreshing: state.reading || state.data.refreshing }
    : null, [state.data, state.error, state.reading])
  return {
    data: snapshot,
    loading: state.loading && snapshot == null,
    refreshing: state.reading || (snapshot?.refreshing ?? false),
    reading: state.reading,
    error: state.error,
    refetch: query.read,
  }
}

export function useOperationLedger(range: OperationRange = "30d", filters: { direction?: string; category?: string } = {}) {
  const query = new URLSearchParams({ range })
  if (filters.direction && filters.direction !== "all") query.set("direction", filters.direction)
  if (filters.category && filters.category !== "all") query.set("category", filters.category)
  return useApi<OperationLedgerEntry[]>(`/operations/ledger?${query.toString()}`)
}

export function useLocalAccounts(filters: { status?: string; platform?: string; q?: string } = {}) {
  const query = new URLSearchParams()
  if (filters.status) query.set("status", filters.status)
  if (filters.platform) query.set("platform", filters.platform)
  if (filters.q) query.set("q", filters.q)
  const suffix = query.toString() ? `?${query.toString()}` : ""
  return useApi<LocalAccountListResponse>(`/operations/local-accounts${suffix}`)
}

export function useOperationLinkOptions() {
  return useApi<OperationLinkStation[]>("/operations/link-options")
}
