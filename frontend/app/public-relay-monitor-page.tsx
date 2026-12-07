"use client"

import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { Activity } from "lucide-react"
import { useParams } from "react-router-dom"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { GroupDegradationStatus } from "@/components/monitor/group-degradation-settings"
import { PlatformBadge } from "@/components/relay/platform-badge"
import { apiFetch } from "@/lib/api"
import type { PublicGroupMonitorBucket, PublicGroupMonitorGroup, PublicGroupMonitorLastCompleteSummary, PublicGroupMonitorStatus, PublicGroupMonitorView } from "@/lib/api-types"
import { cn } from "@/lib/utils"
import { PublicPageHeader, PublicPageTabs } from "@/components/public/public-page-header"
import { availabilityBand, availabilityBands, availabilityBar } from "@/lib/group-monitor"
import { PUBLIC_MONITOR_POLL_INTERVAL_MS, PublicMonitorPolling } from "@/lib/public-monitor-polling"

const refreshSeconds = PUBLIC_MONITOR_POLL_INTERVAL_MS / 1000
const monitorRanges = ["90m", "yesterday", "24h", "7d", "30d"] as const
type MonitorRange = (typeof monitorRanges)[number]

const rangeConfig: Record<MonitorRange, { label: string; description: string; bucketMS: number; bucketCount: number }> = {
  "90m": { label: "90m", description: "近 90 分钟 · 每格 5 分钟", bucketMS: 5 * 60 * 1000, bucketCount: 18 },
  yesterday: { label: "昨天", description: "昨天 · 每格 1 小时", bucketMS: 60 * 60 * 1000, bucketCount: 24 },
  "24h": { label: "24小时", description: "近 24 小时 · 每格 1 小时", bucketMS: 60 * 60 * 1000, bucketCount: 24 },
  "7d": { label: "7d", description: "近 7 天 · 每格 6 小时", bucketMS: 6 * 60 * 60 * 1000, bucketCount: 28 },
  "30d": { label: "30d", description: "近 30 天 · 每格 1 天", bucketMS: 24 * 60 * 60 * 1000, bucketCount: 30 },
}

const statuses: Record<PublicGroupMonitorStatus, { label: string; tone: string }> = {
  available: { label: "正常", tone: "bg-emerald-500/10 text-emerald-700 dark:text-emerald-400" },
  degraded: { label: "波动", tone: "bg-amber-500/10 text-amber-700 dark:text-amber-400" },
  unavailable: { label: "不可用", tone: "bg-rose-500/10 text-rose-700 dark:text-rose-400" },
  idle: { label: "无请求", tone: "bg-muted text-muted-foreground" },
  disabled: { label: "已停用", tone: "bg-muted text-muted-foreground" },
  unknown: { label: "未知", tone: "bg-muted text-muted-foreground" },
}

function percent(value: number | null | undefined) {
  return value == null || !Number.isFinite(value) ? "—" : `${(value * 100).toFixed(1)}%`
}

function latency(value: number | null | undefined) {
  return value == null || !Number.isFinite(value) || value < 0 ? "—" : value < 1000 ? `${Math.round(value)}ms` : `${(value / 1000).toFixed(1)}s`
}

function snapshotTime(raw?: string | null): string | undefined {
  if (!raw) return undefined
  const date = new Date(raw)
  return Number.isFinite(date.getTime()) && date.getUTCFullYear() > 1970 ? raw : undefined
}

function time(raw?: string | null, full = false) {
  const date = new Date(raw || "")
  return Number.isNaN(date.getTime()) ? "—" : date.toLocaleString("zh-CN", {
    ...(full ? { month: "2-digit", day: "2-digit" } as const : {}),
    hour: "2-digit", minute: "2-digit", hour12: false,
  })
}

function rangeTime(raw: string | null | undefined, range: MonitorRange) {
  const date = new Date(raw || "")
  if (Number.isNaN(date.getTime())) return "—"
  if (range === "30d" || range === "7d" || range === "yesterday") return date.toLocaleDateString("zh-CN", { month: "2-digit", day: "2-digit" })
  return date.toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit", hour12: false })
}

function bucketsFor(group: PublicGroupMonitorGroup, range: MonitorRange): PublicGroupMonitorBucket[] {
  if (group.buckets?.length) return group.buckets
  const config = rangeConfig[range]
  const at = new Date(snapshotTime(group.updated_at) || "").getTime()
  const current = Math.floor((Number.isFinite(at) ? at : Date.now()) / config.bucketMS) * config.bucketMS
  const calendarEnd = new Date(current)
  calendarEnd.setHours(0, 0, 0, 0)
  const calendarStart = new Date(calendarEnd)
  calendarStart.setDate(calendarStart.getDate() - 1)
  const boundary = range === "yesterday" ? calendarEnd.getTime() : current + config.bucketMS
  const count = range === "yesterday" ? Math.ceil((calendarEnd.getTime() - calendarStart.getTime()) / config.bucketMS) : config.bucketCount
  const firstBucket = range === "yesterday" ? calendarStart.getTime() : boundary - count * config.bucketMS
  return Array.from({ length: count }, (_, index) => ({
    start_at: new Date(firstBucket + index * config.bucketMS).toISOString(),
    end_at: new Date(Math.min(firstBucket + (index + 1) * config.bucketMS, boundary)).toISOString(),
    total: 0, success_count: 0, failure_count: 0, data_complete: false,
  }))
}

function Timeline({ group, range, stale }: { group: PublicGroupMonitorGroup; range: MonitorRange; stale: boolean }) {
  const buckets = bucketsFor(group, range)
  return <section className="mt-4" aria-label={`${group.name}${rangeConfig[range].description}`}>
    <div className="mb-2 flex items-center justify-between gap-2 text-[11px] font-medium text-muted-foreground"><span>{rangeConfig[range].description}</span><span>被动监控</span></div>
    <div className="flex h-6 items-end gap-1" role="list" aria-label={`${group.name}时间趋势，可用率越高柱形越高`}>
      {buckets.map((bucket) => {
        const complete = group.data_complete === true && bucket.data_complete === true
        const { shape, label } = availabilityBar(complete ? bucket : { ...bucket, data_complete: false })
        const status = complete ? `${stale ? "上次" : ""}${label}` : "未知"
        return <Tooltip key={bucket.start_at} delayDuration={120}>
          <TooltipTrigger asChild><button type="button" role="listitem" className={cn("min-w-0 flex-1 rounded-[3px] transition-[filter] hover:brightness-110 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring", shape)} aria-label={`${rangeTime(bucket.start_at, range)} 至 ${rangeTime(bucket.end_at, range)}，${status}，${complete ? `${bucket.total} 次请求` : "—"}`} /></TooltipTrigger>
          <TooltipContent side="top" className="max-w-[min(23rem,calc(100vw-2rem))] border-0 bg-zinc-900 px-3 py-2 text-xs text-white shadow-lg">
            <p className="font-semibold">{time(bucket.start_at, true)}–{time(bucket.end_at)} · {status}</p>
            {complete && bucket.total > 0 ? <p className="mt-1 leading-5">{stale ? "上次" : ""}可用率 {percent(bucket.availability)} · 首 Token {latency(bucket.first_token_ms)}</p> : null}
          </TooltipContent>
        </Tooltip>
      })}
    </div>
    <div className="mt-1 flex justify-between text-[10px] tabular-nums text-muted-foreground"><time>{rangeTime(buckets[0]?.start_at, range)}</time><time>{rangeTime(buckets[buckets.length - 1]?.end_at || group.updated_at, range)}</time></div>
  </section>
}

function MonitorCard({ group, range, stationID, stale }: { group: PublicGroupMonitorGroup; range: MonitorRange; stationID: number; stale: boolean }) {
  const buckets = bucketsFor(group, range)
  const complete = group.data_complete === true
  const total = complete ? buckets.reduce((sum, bucket) => sum + bucket.total, 0) : 0
  const success = complete ? buckets.reduce((sum, bucket) => sum + bucket.success_count, 0) : 0
  const currentStatus = statuses[group.status] ?? statuses.unknown
  const meta = complete ? { ...currentStatus, label: `${stale ? "上次" : ""}${currentStatus.label}` } : statuses.unknown
  const availability = complete && total ? success / total : null
  const band = availabilityBand(availability)
  const collectedAt = snapshotTime(group.updated_at)
  const cacheRate = complete && group.cache_sample_status === "ready" ? percent(group.cache_rate) : complete && group.cache_sample_status === "insufficient" ? "样本不足" : "—"
  return <article data-monitor-group-id={group.external_id} data-monitor-group-stale={stale ? "true" : "false"} className="flex h-full min-w-0 flex-col rounded-2xl border border-border/70 bg-card p-5 shadow-md shadow-slate-900/5 transition-shadow hover:shadow-lg motion-reduce:transition-none">
    <header className="flex items-start justify-between gap-3">
      <div className="min-w-0"><h3 className="break-words text-base font-semibold">{group.name}</h3><div className="mt-1.5 flex flex-wrap items-center gap-2"><PlatformBadge platform={group.platform} compact /><span className="text-[11px] font-medium text-muted-foreground">倍率 {group.rate_multiplier.toFixed(3)}x</span></div></div>
      <span className={cn("shrink-0 rounded-full px-2.5 py-1 text-xs font-medium", meta.tone)} title={collectedAt ? `快照时间 ${time(collectedAt, true)}` : undefined}>{meta.label}</span>
    </header>
    {group.description ? <p className="mt-2 line-clamp-2 text-xs leading-5 text-muted-foreground">{group.description}</p> : null}
    <div className="pt-4">
      <div data-public-monitor-metrics className="grid grid-cols-3 gap-2"><Metric label={stale ? "上次可用率" : "可用率"} value={percent(availability)} tone={band?.textTone} /><Metric label={stale ? "上次缓存率" : "缓存率"} value={cacheRate} /><Metric label={stale ? "上次首 Token" : "首 Token"} value={latency(complete ? group.first_token_ms : null)} /></div>
      <Timeline group={group} range={range} stale={stale} />
    </div>
    <GroupDegradationStatus stationID={stationID} groupID={group.external_id} />
  </article>
}

function Metric({ label, value, tone }: { label: string; value: string; tone?: string }) {
  return <div className="min-w-0 rounded-md border border-border/70 bg-muted/15 px-3 py-3"><p className="text-[11px] font-medium text-muted-foreground">{label}</p><p className={cn("mt-1.5 break-words font-mono text-base font-semibold tabular-nums", tone)}>{value}</p></div>
}

function monitorViewHasCompleteData(view: PublicGroupMonitorView | null | undefined) {
  return !!view && view.summary_complete !== false && (view.groups.length === 0 || view.groups.every((group) => group.data_complete === true))
}

function sameMonitorConfiguration(left: PublicGroupMonitorView, right: PublicGroupMonitorView) {
  if (left.station_id !== right.station_id || left.range !== right.range || left.groups.length !== right.groups.length) return false
  if (left.configuration_key !== right.configuration_key) return false
  const groups = new Map(left.groups.map((group) => [group.external_id, group]))
  return right.groups.every((next) => {
    const previous = groups.get(next.external_id)
    if (!previous) return false
    // Current servers expose the exact private metric scope. Older responses
    // without it must also match display fields before history can be retained.
    return !!left.configuration_key || (left.station_name === right.station_name && previous.name === next.name && previous.description === next.description && previous.platform === next.platform && previous.group_status === next.group_status && previous.enabled === next.enabled && previous.rate_multiplier === next.rate_multiplier)
  })
}

function monitorCompleteSummary(view: PublicGroupMonitorView, range: MonitorRange): PublicGroupMonitorLastCompleteSummary | null {
  const updatedAt = snapshotTime(view.updated_at)
  if (!updatedAt || !monitorViewHasCompleteData(view)) return null
  let total = 0, success = 0, cachePromptTokens = 0, cacheReadTokens = 0, cacheGroupCount = 0
  for (const group of view.groups) {
    for (const bucket of bucketsFor(group, range)) {
      if (!bucket.data_complete || !Number.isFinite(bucket.total) || !Number.isFinite(bucket.success_count) || bucket.total < 0 || bucket.success_count < 0 || bucket.success_count > bucket.total) return null
      total += bucket.total
      success += bucket.success_count
    }
    if (group.cache_sample_status === "ready") {
      if (!Number.isFinite(group.cache_rate_prompt_tokens) || !Number.isFinite(group.cache_rate_read_tokens) || group.cache_rate_prompt_tokens < 0 || group.cache_rate_read_tokens < 0 || group.cache_rate_read_tokens > group.cache_rate_prompt_tokens) return null
      cacheGroupCount++
      cachePromptTokens += group.cache_rate_prompt_tokens
      cacheReadTokens += group.cache_rate_read_tokens
    }
  }
  const counts = { total: view.groups.length, available: 0, degraded: 0, unavailable: 0, idle: 0, disabled: 0, unknown: 0 }
  for (const group of view.groups) {
    switch (group.status) {
      case "available": counts.available++; break
      case "degraded": counts.degraded++; break
      case "unavailable": counts.unavailable++; break
      case "idle": counts.idle++; break
      case "disabled": counts.disabled++; break
      default: counts.unknown++
    }
  }
  return { station_id: view.station_id, range: view.range, configuration_key: view.configuration_key, group_ids: view.groups.map((group) => group.external_id), updated_at: updatedAt, group_count: view.groups.length, summary: counts, availability: total > 0 ? success / total : null, cache_rate: cachePromptTokens > 0 ? cacheReadTokens / cachePromptTokens : null, cache_group_count: cacheGroupCount }
}

function validMonitorSummary(view: PublicGroupMonitorView, summary: PublicGroupMonitorLastCompleteSummary | null | undefined): summary is PublicGroupMonitorLastCompleteSummary {
  const at = snapshotTime(summary?.updated_at)
  // A complete summary is an independent frame. Retaining an older group's
  // metrics can keep view.updated_at behind the summary's original completion time.
  if (!summary || !at || Date.parse(at) > Date.now() || summary.station_id !== view.station_id || summary.range !== view.range || summary.configuration_key !== view.configuration_key || summary.group_count !== view.groups.length || !Array.isArray(summary.group_ids) || summary.group_ids.length !== view.groups.length || !Number.isInteger(summary.cache_group_count) || summary.cache_group_count < 0 || summary.cache_group_count > summary.group_count) return false
  const ids = new Set(summary.group_ids)
  if (ids.size !== summary.group_ids.length || view.groups.some((group) => !ids.delete(group.external_id)) || ids.size !== 0) return false
  const counts = summary.summary
  if (!counts || counts.total !== summary.group_count || ![counts.available, counts.degraded, counts.unavailable, counts.idle, counts.disabled, counts.unknown].every((value) => Number.isInteger(value) && value >= 0) || counts.available + counts.degraded + counts.unavailable + counts.idle + counts.disabled + counts.unknown !== counts.total) return false
  return [summary.availability, summary.cache_rate].every((value) => value === null || (Number.isFinite(value) && value >= 0 && value <= 1))
}

function retainMonitorSummary(view: PublicGroupMonitorView, previous: PublicGroupMonitorView, range: MonitorRange = view.range): PublicGroupMonitorView {
  if (monitorViewHasCompleteData(view)) {
    if (!view.last_complete_summary) return view
    const { last_complete_summary: _history, ...complete } = view
    return complete
  }
  if (!sameMonitorConfiguration(view, previous)) return view
  const current = validMonitorSummary(view, view.last_complete_summary) ? view.last_complete_summary : undefined
  const candidate = monitorCompleteSummary(previous, range) ?? (validMonitorSummary(previous, previous.last_complete_summary) ? previous.last_complete_summary : undefined)
  const selected = candidate && validMonitorSummary(view, candidate) && (!current || Date.parse(candidate.updated_at) > Date.parse(current.updated_at)) ? candidate : current
  if (!selected) return view
  return { ...view, last_complete_summary: { ...selected, group_ids: [...selected.group_ids], summary: { ...selected.summary } } }
}

function selectMonitorView(previous: PublicGroupMonitorView | null, next: PublicGroupMonitorView): PublicGroupMonitorView | null {
  if (!previous || !sameMonitorConfiguration(previous, next)) return next
  const previousTime = snapshotTime(previous.updated_at)
  const nextTime = snapshotTime(next.updated_at)
  if (monitorViewHasCompleteData(previous) && monitorViewHasCompleteData(next) && previousTime && nextTime && Date.parse(nextTime) < Date.parse(previousTime)) {
    return { ...previous, refreshing: next.refreshing === true }
  }
  const known = new Map(previous.groups.map((group) => [group.external_id, group]))
  let retained = false
  const groups = next.groups.map((group) => {
    const old = known.get(group.external_id)
    const oldTime = snapshotTime(old?.updated_at)
    const groupTime = snapshotTime(group.updated_at)
    if (!old?.data_complete || !oldTime || (group.data_complete && groupTime && Date.parse(groupTime) >= Date.parse(oldTime))) return group
    retained = true
    return { ...old, name: group.name, description: group.description, platform: group.platform, group_status: group.group_status, rate_multiplier: group.rate_multiplier, enabled: group.enabled, stale: true }
  })
  const view = retained ? { ...next, groups, stale: true, summary_complete: false, updated_at: previousTime ?? next.updated_at } : next
  return retainMonitorSummary(view, previous)
}

function monitorSummary(data: PublicGroupMonitorView | null, range: MonitorRange) {
  const coherent = !!data && monitorViewHasCompleteData(data)
  const frame = data ? (monitorCompleteSummary(data, range) ?? (validMonitorSummary(data, data.last_complete_summary) ? data.last_complete_summary : null)) : null
  if (!frame) return { coherent: false, hasDisplay: false, historical: false, updatedAt: undefined, availability: null, completeGroupCount: null, cacheRate: null, cacheGroupCount: null }
  return { coherent, hasDisplay: true, historical: !coherent || data?.stale === true, updatedAt: frame.updated_at, availability: frame.availability, completeGroupCount: frame.group_count, cacheRate: frame.cache_rate, cacheGroupCount: frame.cache_group_count }
}

function StationMonitor({ stationID }: { stationID: number }) {
  const [range, setRange] = useState<MonitorRange>("90m")
  const [data, setData] = useState<PublicGroupMonitorView | null>(null)
  const dataRef = useRef<PublicGroupMonitorView | null>(null)
  const [refreshing, setRefreshing] = useState(false)
  const controller = useRef<AbortController | null>(null)
  const requestTimeoutTimer = useRef<number | null>(null)
  const polling = useRef<PublicMonitorPolling | null>(null)
  const setMonitorData = useCallback((next: PublicGroupMonitorView | null) => { dataRef.current = next; setData(next) }, [])

  const markCurrentMonitorStale = useCallback(() => {
    const current = dataRef.current
    if (current && current.station_id === stationID && current.range === range) {
      setMonitorData({ ...current, stale: true, refreshing: false, groups: current.groups.map((group) => group.data_complete ? { ...group, stale: true } : group) })
    }
  }, [range, setMonitorData, stationID])

  const load = useCallback(async (_manual = false) => {
    if (controller.current && !controller.current.signal.aborted) return
    setRefreshing(true)
    const abort = new AbortController()
    controller.current = abort
    let timedOut = false
    const requestTimeout = window.setTimeout(() => { timedOut = true; abort.abort() }, 15000)
    requestTimeoutTimer.current = requestTimeout
    try {
      const next = await apiFetch<PublicGroupMonitorView>(`/public/relay-stations/${stationID}/group-monitor?range=${encodeURIComponent(range)}`, { skipAuthErrorHandler: true, signal: abort.signal })
      if (abort.signal.aborted || controller.current !== abort) return
      if (next.station_id !== stationID || next.range !== range || !Array.isArray(next.groups)) throw new Error("监控响应范围不一致")
      setMonitorData(selectMonitorView(dataRef.current, next))
    } catch {
      if (controller.current === abort && (timedOut || !abort.signal.aborted)) markCurrentMonitorStale()
    } finally {
      window.clearTimeout(requestTimeout)
      if (requestTimeoutTimer.current === requestTimeout) requestTimeoutTimer.current = null
      if (controller.current === abort) { controller.current = null; setRefreshing(false) }
    }
  }, [markCurrentMonitorStale, range, setMonitorData, stationID])

  useEffect(() => {
    setMonitorData(null)
    const currentPolling = new PublicMonitorPolling(load, () => {})
    polling.current = currentPolling
    currentPolling.start()
    return () => {
      currentPolling.stop()
      if (polling.current === currentPolling) polling.current = null
      controller.current?.abort()
      controller.current = null
      if (requestTimeoutTimer.current !== null) window.clearTimeout(requestTimeoutTimer.current)
      requestTimeoutTimer.current = null
    }
  }, [load, range, setMonitorData, stationID])
  useEffect(() => { document.title = "渠道状态 · 分组监控" }, [])

  const view = data?.station_id === stationID && data.range === range ? data : null
  const platforms = useMemo(() => {
    const groups = new Map<string, PublicGroupMonitorGroup[]>()
    for (const group of view?.groups ?? []) {
      const platform = group.platform || "其他"
      groups.set(platform, [...(groups.get(platform) ?? []), group])
    }
    return [...groups.entries()]
  }, [view?.groups])
  const summary = useMemo(() => monitorSummary(view, range), [view, range])
  const updatedAt = summary.hasDisplay ? summary.updatedAt : snapshotTime(view?.updated_at)
  const historical = summary.historical

  return <main data-public-page className="min-h-screen min-w-0 bg-transparent text-foreground"><div className="w-full min-w-0">
    <PublicPageHeader icon={Activity} title="渠道状态" description="分组可用率、缓存率与首 Token 响应趋势" updatedAt={updatedAt} unknownUpdatedAt="—" silentRefresh refreshing={refreshing} refreshIn={refreshSeconds} refreshLabel="刷新监控" onRefresh={() => void polling.current?.refresh(true)}
      controls={<PublicPageTabs items={monitorRanges.map((value) => ({ value, label: rangeConfig[value].label }))} value={range} label="监控时间范围" onValueChange={(value) => { if (value !== range) setRange(value as MonitorRange) }} />}
      metadata={<><span>{view ? `${view.groups.length} 组` : "— 组"} · {summary.hasDisplay ? `${historical ? "上次完整分组" : "完整分组"} ${summary.completeGroupCount}/${view?.groups.length}` : "汇总 —"}</span><span>{historical ? "上次可用率" : "可用率"} {percent(summary.availability)}</span><span>{historical ? "上次缓存率" : "缓存率"} {percent(summary.cacheRate)} · {historical ? "上次有效组" : "有效组"} {summary.cacheGroupCount ?? "—"}/{view?.groups.length ?? "—"}（按有效样本 Token 加权）</span></>}
    />
    <div className="mb-3 flex flex-wrap items-center justify-between gap-3 text-[11px] text-muted-foreground"><p>{rangeConfig[range].description}，数据来自已有调用日志，不主动探测。柱形越高代表可用率越高；无有效样本时不参与颜色分级。</p><div className="flex flex-wrap gap-3" aria-label="可用率分级图例">{availabilityBands.map((band) => <span key={band.minimum} className="flex items-end gap-1"><i aria-hidden="true" className={cn("w-2 rounded-sm", band.shape)} />{band.label}</span>)}<span className="flex items-end gap-1"><i aria-hidden="true" className="mb-0.5 h-[3px] w-2 rounded-sm bg-zinc-300" />无请求或未知</span></div></div>
    {view?.groups.length === 0 ? <p className="rounded-lg border border-dashed border-border px-5 py-16 text-center text-sm text-muted-foreground">当前没有开启监控的分组</p> : <div className="space-y-7">{platforms.map(([platform, groups]) => <section key={platform} aria-label={`${platform}分组`} className="@container"><div className="mb-3 flex items-center gap-2"><PlatformBadge platform={platform} /><span className="text-xs text-muted-foreground">{groups.length}</span></div><div data-public-monitor-grid className="public-monitor-grid grid grid-cols-1 items-stretch gap-4 @[384px]:grid-cols-2 @[1100px]:grid-cols-3">{groups.map((group) => <MonitorCard key={group.external_id} group={group} range={range} stationID={stationID} stale={group.stale === true || (view?.stale === true && view.summary_complete !== false)} />)}</div></section>)}</div>}
  </div></main>
}

export default function PublicRelayMonitorPage() {
  const { stationID } = useParams()
  const id = Number(stationID)
  return Number.isInteger(id) && id > 0 ? <StationMonitor key={id} stationID={id} /> : <main data-public-page className="min-w-0 bg-transparent px-0 py-8 text-center text-sm text-danger">监控页面地址无效</main>
}
