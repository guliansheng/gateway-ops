"use client"

import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { Activity, TriangleAlert } from "lucide-react"
import { useParams } from "react-router-dom"
import { Skeleton } from "@/components/ui/skeleton"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { GroupDegradationStatus } from "@/components/monitor/group-degradation-settings"
import { PlatformBadge } from "@/components/relay/platform-badge"
import { apiFetch } from "@/lib/api"
import type { PublicGroupMonitorBucket, PublicGroupMonitorGroup, PublicGroupMonitorStatus, PublicGroupMonitorView } from "@/lib/api-types"
import { cn } from "@/lib/utils"
import { PublicPageHeader, PublicPageTabs } from "@/components/public/public-page-header"
import { availabilityBand, availabilityBands, availabilityBar } from "@/lib/group-monitor"

const refreshSeconds = 10
const activeRetrySeconds = 2
const pendingRetrySeconds = 3
const failureRetrySeconds = 5
const monitorRanges = ["90m", "24h", "7d", "30d"] as const
type MonitorRange = (typeof monitorRanges)[number]

const rangeConfig: Record<MonitorRange, { label: string; description: string; bucketMS: number; bucketCount: number }> = {
  "90m": { label: "90m", description: "近 90 分钟 · 每格 5 分钟", bucketMS: 5 * 60 * 1000, bucketCount: 18 },
  "24h": { label: "24h", description: "近 24 小时 · 每格 1 小时", bucketMS: 60 * 60 * 1000, bucketCount: 24 },
  "7d": { label: "7d", description: "近 7 天 · 每格 6 小时", bucketMS: 6 * 60 * 60 * 1000, bucketCount: 28 },
  "30d": { label: "30d", description: "近 30 天 · 每格 1 天", bucketMS: 24 * 60 * 60 * 1000, bucketCount: 30 },
}

const statuses: Record<PublicGroupMonitorStatus, { label: string; tone: string }> = {
  available: { label: "正常", tone: "bg-success/10 text-success" },
  degraded: { label: "不稳定", tone: "bg-warning/10 text-warning" },
  unavailable: { label: "不可用", tone: "bg-danger/10 text-danger" },
  idle: { label: "暂无请求", tone: "bg-muted text-muted-foreground" },
  disabled: { label: "已停用", tone: "bg-muted text-muted-foreground" },
  unknown: { label: "数据不完整", tone: "bg-muted text-muted-foreground" },
}

function percent(value: number | null | undefined) {
  return value == null || !Number.isFinite(value) ? "—" : `${(value * 100).toFixed(1)}%`
}

function latency(value: number | null | undefined) {
  return value == null || !Number.isFinite(value) || value < 0 ? "—" : value < 1000 ? `${Math.round(value)}ms` : `${(value / 1000).toFixed(1)}s`
}

function cacheStatusLabel(status?: PublicGroupMonitorGroup["cache_sample_status"]) {
  if (status === "ready") return "样本充足"
  return status === "incomplete" ? "采集不完整" : "样本不足"
}

function collectionIssueLabel(issue?: PublicGroupMonitorGroup["collection_issue"]) {
  if (issue === "collecting") return "历史日志等待更新，页面会自动检查。"
  if (issue === "pagination_limit") return "日志量超出本次采集上限，可缩短时间范围后查看。"
  if (issue === "timeout") return "本次采集超时，稍后自动重试。"
  if (issue === "rate_limited") return "日志源请求频率受限，冷却后自动重试。"
  if (issue === "upstream_error") return "日志源暂时异常，稍后自动重试。"
  if (issue === "invalid_response") return "日志源响应异常，稍后自动重试。"
  return "本次日志采集不完整，稍后自动重试。"
}

function snapshotTime(raw?: string | null): string | undefined {
  if (!raw) return undefined
  const date = new Date(raw)
  return Number.isFinite(date.getTime()) && date.getUTCFullYear() > 1970 ? raw : undefined
}

function time(raw?: string | null, full = false) {
  const date = new Date(raw || "")
  return Number.isNaN(date.getTime()) ? "暂无" : date.toLocaleString("zh-CN", {
    ...(full ? { month: "2-digit", day: "2-digit" } as const : {}),
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  })
}

function rangeTime(raw: string | null | undefined, range: MonitorRange) {
  const date = new Date(raw || "")
  if (Number.isNaN(date.getTime())) return "暂无"
  if (range === "30d" || range === "7d") return date.toLocaleDateString("zh-CN", { month: "2-digit", day: "2-digit" })
  return date.toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit", hour12: false })
}

function bucketsFor(group: PublicGroupMonitorGroup, range: MonitorRange): PublicGroupMonitorBucket[] {
  if (group.buckets?.length) return group.buckets
  const config = rangeConfig[range]
  const at = new Date(snapshotTime(group.updated_at) || "").getTime()
  const current = Math.floor((Number.isFinite(at) ? at : Date.now()) / config.bucketMS) * config.bucketMS
  return Array.from({ length: config.bucketCount }, (_, index) => ({
    start_at: new Date(current - (config.bucketCount - 1 - index) * config.bucketMS).toISOString(),
    end_at: new Date(current - (config.bucketCount - 2 - index) * config.bucketMS).toISOString(),
    total: 0,
    success_count: 0,
    failure_count: 0,
    data_complete: false,
  }))
}


function Timeline({ group, range, stale }: { group: PublicGroupMonitorGroup; range: MonitorRange; stale: boolean }) {
  const buckets = bucketsFor(group, range)
  return <section className="mt-4" aria-label={`${group.name}${rangeConfig[range].description}`}>
    <div className="mb-2 flex items-center justify-between gap-2 text-[11px] font-medium text-muted-foreground">
      <span>{rangeConfig[range].description}</span>
      <span>被动监控</span>
    </div>
    <div className="flex h-6 items-end gap-1" role="list" aria-label={`${group.name}时间趋势，可用率越高柱形越高`}>
      {buckets.map((bucket) => {
        const complete = bucket.data_complete === true
        const { shape, label } = availabilityBar(complete ? bucket : { ...bucket, data_complete: false })
        const status = stale ? `上次${label}` : label
        const sample = stale ? `上次采集 ${bucket.total} 次，指标为部分数据` : `已采集 ${bucket.total} 次，指标为部分数据`
        return <Tooltip key={bucket.start_at} delayDuration={120}>
          <TooltipTrigger asChild>
            <button type="button" role="listitem" className={cn("min-w-0 flex-1 rounded-[3px] transition-[filter] hover:brightness-110 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring", shape)} aria-label={`${rangeTime(bucket.start_at, range)} 至 ${rangeTime(bucket.end_at, range)}，${status}，${complete ? `${bucket.total} 次请求` : sample}`} />
          </TooltipTrigger>
          <TooltipContent side="top" className="max-w-[min(23rem,calc(100vw-2rem))] border-0 bg-zinc-900 px-3 py-2 text-xs text-white shadow-lg">
            <p className="font-semibold">{time(bucket.start_at, true)}–{time(bucket.end_at)} · {status}</p>
            {complete && bucket.total > 0 ? <p className="mt-1 leading-5">{stale ? "上次" : ""}可用率 {percent(bucket.availability)} · 首 Token {latency(bucket.first_token_ms)}</p> : null}
            {!complete ? <p className="mt-1 leading-5 text-zinc-300">{sample}。</p> : null}
          </TooltipContent>
        </Tooltip>
      })}
    </div>
    <div className="mt-1 flex justify-between text-[10px] tabular-nums text-muted-foreground">
      <time>{rangeTime(buckets[0]?.start_at, range)}</time>
      <time>{rangeTime(buckets[buckets.length - 1]?.end_at || group.updated_at, range)}</time>
    </div>
  </section>
}

function MonitorCard({ group, range, stationID, stale }: { group: PublicGroupMonitorGroup; range: MonitorRange; stationID: number; stale: boolean }) {
  const buckets = bucketsFor(group, range)
  const total = buckets.reduce((sum, bucket) => sum + bucket.total, 0)
  const success = buckets.reduce((sum, bucket) => sum + bucket.success_count, 0)
  const complete = group.data_complete === true
  const currentStatus = statuses[group.status] ?? statuses.unknown
  const meta = stale ? { ...currentStatus, label: `上次${currentStatus.label}` } : complete ? currentStatus : statuses.unknown
  const availability = complete && total ? success / total : null
  const band = availabilityBand(availability)
  return <article className="flex h-full min-w-0 flex-col rounded-2xl border border-border/70 bg-card p-5 shadow-md shadow-slate-900/5 transition-shadow hover:shadow-lg motion-reduce:transition-none">
    <header className="flex items-start justify-between gap-3">
      <div className="min-w-0">
        <h3 className="break-words text-base font-semibold">{group.name}</h3>
        <div className="mt-1.5 flex flex-wrap items-center gap-2"><PlatformBadge platform={group.platform} compact /><span className="text-[11px] font-medium text-muted-foreground">倍率 {group.rate_multiplier.toFixed(3)}x</span></div>
      </div>
      <span className={cn("shrink-0 rounded-full px-2.5 py-1 text-xs font-medium", meta.tone)}>{meta.label}</span>
    </header>
    {group.description ? <p className="mt-2 line-clamp-2 text-xs leading-5 text-muted-foreground">{group.description}</p> : null}
    <div className="pt-4">
      <div data-public-monitor-metrics className="grid grid-cols-3 gap-2"><Metric label={stale ? "上次可用率" : "可用率"} value={percent(availability)} tone={band?.textTone} /><Metric label={stale ? "上次缓存率" : "缓存率"} value={group.cache_sample_status === "ready" ? percent(group.cache_rate) : cacheStatusLabel(group.cache_sample_status)} /><Metric label={stale ? "上次首 Token" : "首 Token"} value={latency(complete ? group.first_token_ms : null)} /></div>
      {stale ? <p className="mt-2 text-xs leading-5 text-muted-foreground">上次{complete ? "完整" : "部分"}采集 {total} 次；以上指标保留为历史快照，不代表当前状态。</p> : !complete ? <p className="mt-2 text-xs leading-5 text-muted-foreground">{collectionIssueLabel(group.collection_issue)}</p> : null}
      <Timeline group={group} range={range} stale={stale} />
    </div>
    <GroupDegradationStatus stationID={stationID} groupID={group.external_id} />
  </article>
}

function Metric({ label, value, tone }: { label: string; value: string; tone?: string }) {
  return <div className="min-w-0 rounded-md border border-border/70 bg-muted/15 px-3 py-3"><p className="text-[11px] font-medium text-muted-foreground">{label}</p><p className={cn("mt-1.5 break-words font-mono text-base font-semibold tabular-nums", tone)}>{value}</p></div>
}

function LoadingCards({ message = "正在读取最新监控数据…" }: { message?: string }) {
  return <div className="@container"><p role="status" className="mb-3 text-center text-sm text-muted-foreground">{message}</p><div className="public-monitor-grid grid grid-cols-1 gap-4 @[384px]:grid-cols-2 @[1100px]:grid-cols-3">{Array.from({ length: 6 }, (_, index) => <div key={index} className="rounded-2xl border border-border/70 bg-card p-5 shadow-md shadow-slate-900/5"><Skeleton className="h-5 w-32" /><Skeleton className="mt-6 h-16 w-full" /><Skeleton className="mt-5 h-5 w-full" /></div>)}</div></div>
}

function monitorViewHasCompleteData(view: PublicGroupMonitorView | null | undefined) {
  return !!view && (view.groups.length === 0 || view.groups.every((group) => group.data_complete === true))
}

function sameMonitorConfiguration(left: PublicGroupMonitorView, right: PublicGroupMonitorView) {
  return left.station_id === right.station_id && left.station_name === right.station_name && left.range === right.range && left.configuration_key === right.configuration_key && left.groups.length === right.groups.length && left.groups.every((group, index) => {
    const next = right.groups[index]
    return group.external_id === next.external_id && group.name === next.name && group.description === next.description && group.platform === next.platform && group.group_status === next.group_status && group.enabled === next.enabled && group.rate_multiplier === next.rate_multiplier
  })
}

// Completeness belongs to the captured result; freshness is separate. A stale
// complete result must survive any number of incomplete replies for this scope.
function selectMonitorView(previous: PublicGroupMonitorView | null, next: PublicGroupMonitorView): PublicGroupMonitorView | null {
  const nextTime = snapshotTime(next.updated_at)
  const comparable = previous !== null && sameMonitorConfiguration(previous, next)
  const previousTime = comparable ? snapshotTime(previous.updated_at) : undefined
  const previousComplete = comparable && previousTime !== undefined && monitorViewHasCompleteData(previous)
  const nextComplete = nextTime !== undefined && monitorViewHasCompleteData(next)
  if (previousComplete && (!nextComplete || Date.parse(nextTime!) < Date.parse(previousTime!))) {
    return { ...previous, stale: previous.stale === true || next.stale === true || !nextComplete, refreshing: next.refreshing === true }
  }
  if (nextTime === undefined) return null
  if (comparable && previousTime && !nextComplete && Date.parse(nextTime) < Date.parse(previousTime)) {
    return { ...previous, stale: true, refreshing: next.refreshing === true }
  }
  // This includes a newer complete result while the following refresh is active,
  // and an authoritative empty monitored set after a configuration change.
  return next
}

function monitorSummary(data: PublicGroupMonitorView | null, range: MonitorRange) {
  let total = 0
  let success = 0
  let cachePromptTokens = 0
  let cacheReadTokens = 0
  let cacheGroupCount = 0
  let completeGroupCount = 0
  for (const group of data?.groups ?? []) {
    if (group.data_complete === true) {
      completeGroupCount++
      const buckets = bucketsFor(group, range)
      total += buckets.reduce((sum, bucket) => sum + bucket.total, 0)
      success += buckets.reduce((sum, bucket) => sum + bucket.success_count, 0)
    }
    // Cache completeness is independent of request availability in a fresh response.
    if (group.cache_sample_status === "ready") {
      cacheGroupCount++
      cachePromptTokens += group.cache_rate_prompt_tokens
      cacheReadTokens += group.cache_rate_read_tokens
    }
  }
  return { availability: total ? success / total : null, completeGroupCount, cacheRate: cachePromptTokens > 0 ? cacheReadTokens / cachePromptTokens : null, cacheGroupCount }
}

function StationMonitor({ stationID }: { stationID: number }) {
  const [range, setRange] = useState<MonitorRange>("90m")
  const [data, setData] = useState<PublicGroupMonitorView | null>(null)
  const dataRef = useRef<PublicGroupMonitorView | null>(null)
  const [loading, setLoading] = useState(true)
  const [refreshing, setRefreshing] = useState(false)
  const [pending, setPending] = useState(false)
  const [backgroundWork, setBackgroundWork] = useState(false)
  const [countdown, setCountdown] = useState(refreshSeconds)
  const [error, setError] = useState("")
  const controller = useRef<AbortController | null>(null)
  const requestTimeoutTimer = useRef<number | null>(null)
  const pollTimer = useRef<number | null>(null)
  const refreshNow = useRef<() => void>(() => {})
  const setMonitorData = useCallback((next: PublicGroupMonitorView | null) => {
    dataRef.current = next
    setData(next)
  }, [])

  const schedulePoll = useCallback((seconds: number) => {
    if (pollTimer.current !== null) window.clearTimeout(pollTimer.current)
    setCountdown(seconds)
    pollTimer.current = window.setTimeout(() => {
      pollTimer.current = null
      if (!document.hidden) refreshNow.current()
    }, seconds * 1000)
  }, [])

  const markCurrentMonitorStale = useCallback((refreshingNow: boolean) => {
    const current = dataRef.current
    if (current && current.station_id === stationID && current.range === range && monitorViewHasCompleteData(current)) {
      setMonitorData({ ...current, stale: true, refreshing: refreshingNow })
    }
  }, [range, setMonitorData, stationID])

  const load = useCallback(async (manual = false) => {
    if (controller.current && !controller.current.signal.aborted) {
      if (!manual) {
        schedulePoll(activeRetrySeconds)
        return
      }
      controller.current.abort()
    }
    if (pollTimer.current !== null) window.clearTimeout(pollTimer.current)
    pollTimer.current = null
    if (manual) {
      markCurrentMonitorStale(false)
      setPending(true)
      setBackgroundWork(false)
      setError("")
    }
    setRefreshing(true)
    const abort = new AbortController()
    controller.current = abort
    let timedOut = false
    const requestTimeout = window.setTimeout(() => {
      timedOut = true
      abort.abort()
    }, 15000)
    requestTimeoutTimer.current = requestTimeout
    try {
      const next = await apiFetch<PublicGroupMonitorView>(`/public/relay-stations/${stationID}/group-monitor?range=${encodeURIComponent(range)}`, { skipAuthErrorHandler: true, signal: abort.signal })
      if (abort.signal.aborted || controller.current !== abort) return
      if (next.station_id !== stationID) throw new Error("监控中转站响应不一致")
      if (next.range !== range) throw new Error("监控时间范围响应不一致")
      const selected = selectMonitorView(dataRef.current, next)
      const collectionPending = next.groups.some((group) => group.collection_issue === "collecting")
      const waiting = next.stale === true || next.refreshing === true || selected === null || selected.stale === true
      setBackgroundWork(next.refreshing === true)
      setPending(waiting)
      setMonitorData(selected)
      setError("")
      schedulePoll(next.refreshing ? activeRetrySeconds : waiting || collectionPending ? pendingRetrySeconds : refreshSeconds)
    } catch (e) {
      if (timedOut && controller.current === abort) {
        markCurrentMonitorStale(false)
        setPending(false)
        setBackgroundWork(false)
        setError("监控数据读取超时")
        schedulePoll(failureRetrySeconds)
      } else if (!abort.signal.aborted && controller.current === abort) {
        markCurrentMonitorStale(false)
        setPending(false)
        setBackgroundWork(false)
        setError(e instanceof Error ? e.message : "监控数据读取失败")
        schedulePoll(failureRetrySeconds)
      }
    } finally {
      window.clearTimeout(requestTimeout)
      if (requestTimeoutTimer.current === requestTimeout) requestTimeoutTimer.current = null
      if (controller.current === abort) {
        controller.current = null
        if (!abort.signal.aborted || timedOut) {
          setLoading(false)
          setRefreshing(false)
        }
      }
    }
  }, [markCurrentMonitorStale, range, schedulePoll, setMonitorData, stationID])

  refreshNow.current = () => { void load() }

  useEffect(() => {
    setMonitorData(null)
    setPending(false)
    setBackgroundWork(false)
    setLoading(true)
    setError("")
    void load()
    const onVisibilityChange = () => {
      if (!document.hidden) {
        if (pollTimer.current !== null) window.clearTimeout(pollTimer.current)
        pollTimer.current = null
        void load()
      }
    }
    document.addEventListener("visibilitychange", onVisibilityChange)
    const clock = window.setInterval(() => setCountdown((current) => Math.max(current - 1, 0)), 1000)
    return () => {
      controller.current?.abort()
      if (requestTimeoutTimer.current !== null) window.clearTimeout(requestTimeoutTimer.current)
      requestTimeoutTimer.current = null
      if (pollTimer.current !== null) window.clearTimeout(pollTimer.current)
      pollTimer.current = null
      document.removeEventListener("visibilitychange", onVisibilityChange)
      window.clearInterval(clock)
    }
  }, [load, range, setMonitorData, stationID])

  useEffect(() => { document.title = "渠道状态 · 分组监控" }, [])

  // A range change renders before its effect runs; never flash the previous window.
  const view = data?.station_id === stationID && data.range === range ? data : null
  const stale = view?.stale === true
  const backgroundRefreshing = backgroundWork || view?.refreshing === true
  const updatedAt = snapshotTime(view?.updated_at)
  const historical = stale || view?.refreshing === true || error !== ""
  const retainedComplete = !!view && !!updatedAt && monitorViewHasCompleteData(view)
  const platforms = useMemo(() => {
    const groups = new Map<string, PublicGroupMonitorGroup[]>()
    for (const group of view?.groups ?? []) {
      const platform = group.platform || "其他"
      groups.set(platform, [...(groups.get(platform) ?? []), group])
    }
    return [...groups.entries()]
  }, [view?.groups])

  const summary = useMemo(() => monitorSummary(view, range), [view, range])

  return <main data-public-page className="min-h-screen min-w-0 bg-transparent text-foreground"><div className="w-full min-w-0">
    <PublicPageHeader
      icon={Activity}
      title="渠道状态"
      description="分组可用率、缓存率与首 Token 响应趋势"
      updatedAt={updatedAt}
      refreshing={refreshing}
      refreshIn={countdown}
      refreshLabel="刷新监控"
      onRefresh={() => void load(true)}
      controls={<PublicPageTabs items={monitorRanges.map((value) => ({ value, label: rangeConfig[value].label }))} value={range} label="监控时间范围" onValueChange={(value) => { if (value !== range) { setRange(value as MonitorRange); setCountdown(refreshSeconds) } }} />}
      metadata={<><span>{view?.groups.length ?? 0} 组 · {historical ? "上次完整分组" : "完整分组"} {summary.completeGroupCount}/{view?.groups.length ?? 0}</span><span>{historical ? "上次可用率" : summary.completeGroupCount < (view?.groups.length ?? 0) ? "已完整分组可用率" : "可用率"} {percent(summary.availability)}</span><span>{historical ? "上次缓存率" : "缓存率"} {summary.cacheRate == null ? "样本不足" : percent(summary.cacheRate)} · {historical ? "上次有效组" : "有效组"} {summary.cacheGroupCount}/{view?.groups.length ?? 0}（按有效样本 Token 加权）</span></>}
    />
    {pending || backgroundRefreshing || error ? <p data-public-monitor-snapshot role="status" className="mb-3 rounded-md border border-border/70 bg-muted/20 px-3 py-2 text-xs leading-5 text-muted-foreground [overflow-wrap:anywhere]">
      {error ? <>{retainedComplete ? "更新失败，保留上次完整数据" : "监控读取失败"}，将在 {failureRetrySeconds} 秒后自动重试。</> : backgroundRefreshing ? <>{retainedComplete ? "后台正在静默采集，页面仍显示上次完整结果；完成后自动替换。" : "后台正在采集，完成后自动更新。"}{updatedAt ? <> 上次{retainedComplete ? "完成" : "采集"}时间 <time dateTime={updatedAt}>{time(updatedAt, true)}</time>。</> : null}</> : pending ? <>数据待更新，正在自动检查；最多每 {pendingRetrySeconds} 秒重试一次。{updatedAt ? <> 当前仍显示上次{retainedComplete ? "完整结果，完成" : "采集结果，采集"}时间 <time dateTime={updatedAt}>{time(updatedAt, true)}</time>。</> : null}</> : null}
    </p> : null}
    <div className="mb-3 flex flex-wrap items-center justify-between gap-3 text-[11px] text-muted-foreground"><p>{rangeConfig[range].description}，数据来自已有调用日志，不主动探测。柱形越高代表可用率越高；无请求或采集不完整时不参与颜色分级。</p><div className="flex flex-wrap gap-3" aria-label="可用率分级图例">{availabilityBands.map((band) => <span key={band.minimum} className="flex items-end gap-1"><i aria-hidden="true" className={cn("w-2 rounded-sm", band.shape)} />{band.label}</span>)}<span className="flex items-end gap-1"><i aria-hidden="true" className="mb-0.5 h-[3px] w-2 rounded-sm bg-zinc-300" />无请求或未知</span></div></div>
    {error ? <p role="alert" className="mb-4 flex items-center gap-2 rounded-md border border-danger/30 bg-danger/5 p-3 text-sm text-danger"><TriangleAlert className="size-4 shrink-0" />{error}，{retainedComplete ? "保留上次完整数据并自动重试。" : "将自动重试。"}</p> : null}
    {((loading || pending) && !view) ? <LoadingCards message={error ? "监控读取失败，等待自动重试…" : pending ? backgroundRefreshing ? "后台正在采集，等待更新完成…" : "数据待更新，正在自动检查…" : undefined} /> : !view ? error ? null : <LoadingCards /> : !view.groups.length ? <p className="rounded-lg border border-dashed border-border px-5 py-16 text-center text-sm text-muted-foreground">当前没有开启监控的分组</p> : <div className="space-y-7">{platforms.map(([platform, groups]) => <section key={platform} aria-label={`${platform}分组`} className="@container"><div className="mb-3 flex items-center gap-2"><PlatformBadge platform={platform} /><span className="text-xs text-muted-foreground">{groups.length}</span></div><div data-public-monitor-grid className="public-monitor-grid grid grid-cols-1 items-stretch gap-4 @[384px]:grid-cols-2 @[1100px]:grid-cols-3">{groups.map((group) => <MonitorCard key={group.external_id} group={group} range={range} stationID={stationID} stale={stale} />)}</div></section>)}</div>}
  </div></main>
}

export default function PublicRelayMonitorPage() {
  const { stationID } = useParams()
  const id = Number(stationID)
  return Number.isInteger(id) && id > 0 ? <StationMonitor key={id} stationID={id} /> : <main data-public-page className="min-w-0 bg-transparent px-0 py-8 text-center text-sm text-danger">监控页面地址无效</main>
}
