"use client"

import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { AlertTriangle, ChevronDown, History, RefreshCw, ShieldAlert, Users } from "lucide-react"
import { Alert, AlertDescription } from "@/components/ui/alert"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { apiFetch } from "@/lib/api"
import type { RelayUserAutoDisableLog, RelayUserAutoDisableLogResponse, UserRiskConfig, UserRiskReason } from "@/lib/api-types"
import { groupUserAutoDisableLogs, type UserAutoDisableLogGroup } from "@/lib/user-auto-disable-log-groups"
import { cn } from "@/lib/utils"

interface UserAutoDisableLogDialogProps {
  open: boolean
  stationID: number
  onOpenChange: (open: boolean) => void
}

function dateTime(value: string) {
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? value : date.toLocaleString("zh-CN")
}

function RuleCard({ title, condition, observed, threshold, hitThreshold, base, increment, weight, unit }: {
  title: string
  condition: string
  observed: string
  threshold: string
  hitThreshold?: number
  base?: number
  increment?: number
  weight?: number
  unit?: string
}) {
  const formula = base == null
    ? `命中 +${weight ?? 0} 分；未命中 0 分`
    : base <= 0
      ? "基础分为 0，本项不计分"
      : `观察值 < ${hitThreshold} 时 0 分；达到后 min(100, ${base} + max(观察值 − ${hitThreshold}, 0) × ${increment ?? 0}) 分`
  return <article className="rounded-md border border-border bg-card p-3">
    <div className="flex flex-wrap items-center justify-between gap-2"><h4 className="text-xs font-semibold text-foreground">{title}</h4><Badge variant="outline" className="font-mono text-[10px]">{base == null ? `${weight ?? 0} 分` : `${base} 基础分 + ${increment ?? 0} 分/${unit}`}</Badge></div>
    <p className="mt-1.5 text-[11px] leading-5 text-muted-foreground"><span className="font-medium text-foreground">触发条件：</span>{condition}</p>
    <p className="text-[11px] leading-5 text-muted-foreground"><span className="font-medium text-foreground">观察与阈值：</span>{observed}；{threshold}</p>
    <p className="mt-1 rounded bg-muted/50 px-2 py-1.5 font-mono text-[10px] leading-4 text-foreground">{formula}</p>
  </article>
}

function RiskRules({ config }: { config: UserRiskConfig }) {
  const whitelistCount = Array.isArray(config.auto_disable_whitelist_user_ids) ? config.auto_disable_whitelist_user_ids.length : 0
  return <section className="space-y-2 rounded-lg border border-border p-3">
    <div className="flex items-center gap-2"><ShieldAlert className="size-4 text-brand" /><h3 className="text-sm font-semibold">当前触发条件与分数标准</h3></div>
    <p className="text-[11px] leading-5 text-muted-foreground">单项分数相加后总分封顶 100。观察窗口为最近 {config.lookback_minutes} 分钟，并发窗口为 {config.concurrency_window_seconds} 秒。</p>
    <div className="grid gap-2 sm:grid-cols-2">
      <RuleCard title="同注册 IP 多账号" condition={`同一注册 IP 的账号数 ≥ ${config.registration_ip_min_accounts}`} observed="统计可读取到的成功注册审计记录中，同一注册 IP 关联的账号数（不受并发窗口限制）" threshold={`${config.registration_ip_min_accounts} 个账号起计分`} hitThreshold={config.registration_ip_min_accounts} base={config.registration_ip_weight} increment={config.registration_ip_increment_weight} unit="账号" />
      <RuleCard title="同 IP 不同账号并发" condition={`同一 IP 在并发窗口内同时调用的不同账号数 ≥ ${config.same_ip_concurrent_min_users}`} observed="统计发生并发重叠的不同账号数" threshold={`${config.same_ip_concurrent_min_users} 个账号起计分`} hitThreshold={config.same_ip_concurrent_min_users} base={config.same_ip_concurrent_weight} increment={config.same_ip_concurrent_increment_weight} unit="账号" />
      <RuleCard title="同账号多 IP 并发" condition={`同一账号在并发窗口内通过不同 IP 同时调用，IP 数 ≥ ${config.same_user_multi_ip_min_ips}`} observed="统计发生并发调用的不同 IP 数" threshold={`${config.same_user_multi_ip_min_ips} 个 IP 起计分`} hitThreshold={config.same_user_multi_ip_min_ips} base={config.same_user_multi_ip_weight} increment={config.same_user_multi_ip_increment_weight} unit="IP" />
      <RuleCard title="疑似机器注册邮箱" condition="Gmail 邮箱本地部分按 . 或 _ 分为两段；每段至少 2 个字符，第二段至少 5 个字符且包含数字" observed="按邮箱格式条件判断命中/未命中" threshold="命中时一次性加分" weight={config.suspicious_email_weight} />
      <RuleCard title="新账号暂无 API 请求" condition="账号创建不超过 24 小时、无最后使用时间记录，且最近观察窗口 Token 总数为 0" observed="核对账号创建时间、最后使用时间及窗口 Token 数" threshold="三项同时满足时命中" weight={config.new_account_no_usage_weight} />
    </div>
    <div className="rounded-md border border-warning/25 bg-warning/5 px-3 py-2 text-[11px] leading-5 text-muted-foreground">
      <p className="font-medium text-warning">执行门槛</p>
      <p>自动禁用只依据已核验规则的动作分。当前仅支持同站当前用户 ID 的邮箱格式规则；处置前按 ID 重新读取账号。注册身份、并发 IP 与时间语义、零使用证据未核验，相关分数仅供观察，不补足自动禁用阈值。成功历史保存实际动作分与原因；邮箱格式命中不证明机器注册或账号关联。</p>
      <p>自动禁用白名单：当前 {whitelistCount} 个用户 ID；白名单仅免自动封禁，不停评分、不自动解封，也不影响手动禁用。</p>
      <p>自动禁用配置阈值：<span className="font-mono font-semibold text-foreground">{config.auto_disable_threshold} 分</span>；配置开关：<span className="font-medium text-foreground">{config.auto_disable_enabled ? "已开启" : "未开启"}</span>；满足动作分、目标状态及白名单门槛才执行。</p>
    </div>
  </section>
}

function ReasonDetails({ reasons }: { reasons: UserRiskReason[] }) {
  if (reasons.length === 0) return <p className="text-xs text-muted-foreground">没有保存到具体风险信号明细。</p>
  return <div className="space-y-2">{reasons.map((reason, index) => {
    const quantitySignal = reason.key === "registration_ip" || reason.key === "same_ip_concurrent" || reason.key === "same_user_multi_ip"
    const unit = reason.key === "same_user_multi_ip" ? "个 IP" : "个账号"
    const observed = reason.observed_value ?? `${reason.observed ?? "-"}${unit}`
    return <div key={`${reason.key}-${index}`} className="min-w-0 rounded-md border border-border bg-muted/15 p-2.5 [overflow-wrap:anywhere]">
      <div className="flex flex-wrap items-center justify-between gap-2"><p className="text-xs font-semibold text-foreground">{reason.label}</p><Badge variant="outline" className="font-mono text-[10px]">+{reason.score} 分</Badge></div>
      <p className="mt-1 text-[11px] leading-5 text-muted-foreground"><span className="font-medium text-foreground">命中条件：</span>{reason.condition}</p>
      <p className="text-[11px] leading-5 text-muted-foreground"><span className="font-medium text-foreground">观察值：</span>{observed}{quantitySignal && reason.threshold != null ? `；命中阈值：${reason.threshold} ${unit}` : ""}</p>
      {reason.base_score != null ? <p className="text-[11px] leading-5 text-muted-foreground"><span className="font-medium text-foreground">分数标准：</span>{quantitySignal ? `基础 ${reason.base_score} 分，递增 ${reason.increment_score ?? 0} 分/${unit}` : `命中固定加 ${reason.base_score} 分`}</p> : null}
      <p className="mt-1 rounded bg-muted px-2 py-1.5 font-mono text-[10px] leading-4 text-foreground">{reason.calculation}</p>
    </div>
  })}</div>
}

function AutoDisableLogCard({ log }: { log: RelayUserAutoDisableLog }) {
  return <article aria-label={`用户 #${log.user_id} 的封禁记录 ${log.id}`} className="min-w-0 overflow-hidden rounded-md border border-border bg-card">
    <header className="flex flex-wrap items-start justify-between gap-2 px-3 py-3 sm:px-4">
      <div className="min-w-0 flex-1 basis-48 [overflow-wrap:anywhere]">
        <p className="text-sm font-semibold text-foreground">{log.email || `用户 #${log.user_id}`} <span className="font-mono text-[11px] font-normal text-muted-foreground">#{log.user_id}</span></p>
        {log.username ? <p className="mt-0.5 text-xs text-muted-foreground">用户名：{log.username}</p> : null}
        <p className="mt-1 text-[11px] text-muted-foreground">触发时间：{dateTime(log.triggered_at)}</p>
      </div>
      <div className="flex flex-wrap items-center gap-2"><Badge variant="outline" className="border-danger/30 bg-danger/10 font-mono text-danger">风险 {log.risk_score} 分</Badge><span className="text-xs text-muted-foreground">/ 阈值 {log.threshold} 分</span></div>
    </header>
    <details className="group border-t border-border">
      <summary className="flex cursor-pointer list-none items-center justify-between gap-2 px-3 py-2.5 text-xs font-medium text-muted-foreground hover:bg-muted/30 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring sm:px-4 [&::-webkit-details-marker]:hidden">
        自动禁用原因与逐项计分<ChevronDown aria-hidden="true" className="size-3.5 shrink-0 transition-transform group-open:rotate-180" />
      </summary>
      <div className="px-3 pb-3 sm:px-4">{log.reasons_unavailable
        ? <p className="text-xs text-muted-foreground">此条记录的原始计分明细无法读取，保留已保存的风险分数和阈值。</p>
        : <ReasonDetails reasons={log.reasons} />}</div>
    </details>
  </article>
}

function AutoDisableLogGroup({ group }: { group: UserAutoDisableLogGroup }) {
  const related = group.userIDs.length > 1
  const label = related ? `关联账号组 ${group.userIDs.map((id) => `#${id}`).join("、")}` : `用户 #${group.logs[0].user_id} 的记录组`
  return <section aria-label={label} className={cn("min-w-0 overflow-hidden rounded-lg border", related ? "border-brand/30" : "border-border")}>
    <header className={cn("space-y-2 border-b border-border px-3 py-3 sm:px-4", related ? "bg-brand/5" : "bg-muted/30")}>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="flex items-center gap-1.5 text-sm font-semibold"><Users aria-hidden="true" className={cn("size-4", related ? "text-brand" : "text-muted-foreground")} />{related ? "关联账号组" : group.logs.length > 1 ? "同一账号记录" : "独立记录"}</h3>
        <span className="text-xs text-muted-foreground">{group.userIDs.length} 个账号 · {group.logs.length} 条记录</span>
      </div>
      {group.registrationIPs.length > 0 || group.hasConcurrentRelation ? <div className="flex flex-wrap gap-1.5">
        {group.registrationIPs.map((ip) => <Badge key={ip} variant="outline" className="min-w-0 max-w-full whitespace-normal break-all font-mono text-[10px]">注册 IP：{ip}</Badge>)}
        {group.hasConcurrentRelation ? <Badge variant="outline" className="text-[10px]">已确认同 IP 并发关联</Badge> : null}
      </div> : <p className="text-[11px] text-muted-foreground">暂无可确认的跨账号关联信息</p>}
    </header>
    <div className="space-y-2 p-2 sm:p-3">{group.logs.map((log) => <AutoDisableLogCard key={log.id} log={log} />)}</div>
  </section>
}

type HistoryCursorPosition = { second: number; fraction: string; id: bigint }

// The server cursor is base64url(RFC3339Nano|id), ordered descending. Do not
// silently accept malformed, repeated, or backwards cursors as complete.
function historyCursorPosition(cursor: string): HistoryCursorPosition | null {
  try {
    const decoded = atob(cursor.replace(/-/g, "+").replace(/_/g, "/"))
    const match = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?Z\|([1-9]\d*)$/.exec(decoded)
    if (!match) return null
    const second = Date.parse(`${match[1]}Z`)
    if (!Number.isFinite(second) || new Date(second).toISOString().slice(0, 19) !== match[1]) return null
    return { second, fraction: (match[2] || "").padEnd(9, "0"), id: BigInt(match[3]) }
  } catch {
    return null
  }
}

function historyCursorAdvances(next: HistoryCursorPosition, previous: HistoryCursorPosition): boolean {
  if (next.second !== previous.second) return next.second < previous.second
  if (next.fraction !== previous.fraction) return next.fraction < previous.fraction
  return next.id < previous.id
}

function historyLogPosition(log: RelayUserAutoDisableLog): HistoryCursorPosition | null {
  if (!Number.isSafeInteger(log.id) || log.id <= 0 || typeof log.triggered_at !== "string") return null
  const match = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:\d{2})$/.exec(log.triggered_at)
  if (!match) return null
  const second = Date.parse(`${match[1]}${match[3]}`)
  if (!Number.isFinite(second)) return null
  const zone = match[3]
  const offsetMinutes = zone === "Z" ? 0 : (zone[0] === "+" ? 1 : -1) * (Number(zone.slice(1, 3)) * 60 + Number(zone.slice(4, 6)))
  if (zone !== "Z" && (Number(zone.slice(1, 3)) > 23 || Number(zone.slice(4, 6)) > 59)) return null
  // Date.parse normalizes impossible dates such as February 30; reject them.
  if (new Date(second + offsetMinutes * 60_000).toISOString().slice(0, 19) !== match[1]) return null
  return { second, fraction: (match[2] || "").padEnd(9, "0"), id: BigInt(log.id) }
}

function sameHistoryPosition(left: HistoryCursorPosition, right: HistoryCursorPosition) {
  return left.second === right.second && left.fraction === right.fraction && left.id === right.id
}

type HistoryReadIssue = "pagination" | "limit" | "request"

export function UserAutoDisableLogDialog({ open, stationID, onOpenChange }: UserAutoDisableLogDialogProps) {
  const [data, setData] = useState<(RelayUserAutoDisableLogResponse & { historyReadIssue?: HistoryReadIssue }) | null>(null)
  const [loading, setLoading] = useState(false)
  const [refreshing, setRefreshing] = useState(false)
  const [error, setError] = useState("")
  const requestID = useRef(0)
  const groups = useMemo(() => groupUserAutoDisableLogs(data?.logs ?? []), [data])
  const relatedGroups = groups.filter((group) => group.userIDs.length > 1).length

  const load = useCallback(async (refresh = false) => {
    const request = ++requestID.current
    if (refresh) setRefreshing(true)
    else setLoading(true)
    setError("")
    let complete = true
    try {
      const first = await apiFetch<RelayUserAutoDisableLogResponse>(`/relay-stations/${stationID}/user-risk-auto-disable-logs?limit=100`)
      const firstLogs = Array.isArray(first.logs) ? first.logs : []
      const seenIDs = new Set<number>()
      const logs = firstLogs.slice(0, 2000).filter((log) => {
        if (seenIDs.has(log.id)) return false
        seenIDs.add(log.id)
        return true
      })
      let result = first
      let cursor = first.next_cursor
      let page = 1
      complete = first.association_data_complete !== false
      let historyIssue: HistoryReadIssue | undefined = !Array.isArray(first.logs) || firstLogs.length !== logs.length ? "pagination" : undefined
      const seenCursors = new Set<string>()
      let lastPosition: HistoryCursorPosition | null = null
      const expectedTotal = first.total
      // Every response must carry consistent pagination metadata and records
      // must form a strictly descending chain across page boundaries.
      const verifyPage = (response: RelayUserAutoDisableLogResponse, pageLogs: RelayUserAutoDisableLog[]) => {
        if (!Number.isSafeInteger(response.total) || (response.total as number) < 0 || response.total !== expectedTotal || typeof response.has_more !== "boolean") historyIssue = "pagination"
        for (const log of pageLogs) {
          const position = historyLogPosition(log)
          if (!position || (lastPosition && !historyCursorAdvances(position, lastPosition))) historyIssue = "pagination"
          if (position) lastPosition = position
        }
        if (response.has_more) {
          const position = typeof response.next_cursor === "string" ? historyCursorPosition(response.next_cursor) : null
          if (!position || !lastPosition || !sameHistoryPosition(position, lastPosition) || pageLogs.length === 0 || (typeof expectedTotal === "number" && logs.length >= expectedTotal)) historyIssue = "pagination"
        } else {
          if (response.history_incomplete || response.next_cursor || logs.length !== expectedTotal) historyIssue = "pagination"
        }
      }
      verifyPage(first, firstLogs.slice(0, 2000))
      const publish = () => {
        if (request !== requestID.current) return
        setData({
          ...result,
          logs: [...logs],
          association_data_complete: complete,
          has_more: Boolean(result.has_more),
          next_cursor: cursor,
          history_incomplete: Boolean(historyIssue || result.has_more),
          historyReadIssue: historyIssue,
          // This view combines COUNT and pages from separate requests, so even
          // a stable-looking walk cannot prove one consistent snapshot.
          history_consistency_verified: false,
        })
      }
      publish()
      while (result.has_more && !historyIssue) {
        if (request !== requestID.current) return
        if (typeof cursor !== "string" || seenCursors.has(cursor)) {
          historyIssue = "pagination"
          break
        }
        if (page >= 20 || logs.length >= 2000) {
          historyIssue = "limit"
          break
        }
        seenCursors.add(cursor)
        const next = await apiFetch<RelayUserAutoDisableLogResponse>(`/relay-stations/${stationID}/user-risk-auto-disable-logs?limit=100&cursor=${encodeURIComponent(cursor)}`)
        const nextLogs = Array.isArray(next.logs) ? next.logs : []
        const unique = nextLogs.filter((log) => {
          if (seenIDs.has(log.id)) return false
          seenIDs.add(log.id)
          return true
        })
        if (!Array.isArray(next.logs) || unique.length !== nextLogs.length || unique.length === 0 || logs.length + unique.length > 2000) historyIssue = "pagination"
        const accepted = unique.slice(0, Math.max(0, 2000 - logs.length))
        logs.push(...accepted)
        complete = complete && next.association_data_complete !== false
        verifyPage(next, accepted)
        result = { ...next, config: first.config, examples: first.examples }
        cursor = next.next_cursor
        page += 1
        publish()
      }
      publish()
    } catch (cause) {
      if (request === requestID.current) {
        setData((previous) => previous ? { ...previous, association_data_complete: complete && previous.association_data_complete !== false, history_incomplete: true, historyReadIssue: "request", history_consistency_verified: false } : previous)
        setError(cause instanceof Error ? cause.message : "读取自动禁用记录失败")
      }
    } finally {
      if (request === requestID.current) {
        setLoading(false)
        setRefreshing(false)
      }
    }
  }, [stationID])

  useEffect(() => {
    setData(null)
    setError("")
    setRefreshing(false)
    setLoading(false)
    if (open) void load()
    return () => { requestID.current += 1 }
  }, [open, load])

  return <Dialog open={open} onOpenChange={onOpenChange}>
    <DialogContent className="flex max-h-[calc(100dvh-2rem)] w-[calc(100vw-2rem)] flex-col overflow-hidden p-0 sm:max-w-[960px]">
      <DialogHeader className="shrink-0 border-b border-border px-4 py-4 sm:px-6">
        <div className="flex flex-wrap items-center justify-between gap-3 pr-7"><div><DialogTitle className="flex items-center gap-2"><History className="size-4 text-brand" />成功自动禁用历史记录</DialogTitle><DialogDescription className="mt-1">相关联账号归组展示，只包含远端禁用成功后保存的真实记录。原因与分数为触发当时的快照。</DialogDescription></div><Button type="button" variant="outline" size="sm" className="h-8 gap-1.5" disabled={loading || refreshing} onClick={() => void load(true)}><RefreshCw className={cn("size-3.5", (loading || refreshing) && "animate-spin")} />刷新</Button></div>
      </DialogHeader>
      <div className="min-h-0 flex-1 space-y-4 overflow-y-auto px-4 py-4 sm:px-6">
        {error ? <Alert variant="destructive"><AlertTriangle /><AlertDescription>{error}</AlertDescription></Alert> : null}
        {loading && !data ? <div className="flex min-h-40 items-center justify-center gap-2 text-sm text-muted-foreground"><RefreshCw className="size-4 animate-spin" />正在读取自动禁用记录…</div> : null}
        {data ? <>
          <div className="space-y-1.5 rounded-md border border-brand/20 bg-brand/5 px-3 py-2.5 text-xs">
            <div className="flex flex-wrap items-center justify-between gap-2"><span className="text-muted-foreground">最多读取 20 页或 2000 条成功禁用记录</span><span className="font-medium text-foreground">当前记录 {data.logs.length} 条 · 关联账号 {relatedGroups} 组</span></div>
            <p className="text-[11px] leading-5 text-muted-foreground">按独立关联证据中的同注册 IP、已确认并发关系归组；兼容旧记录的显式证据。无关联证据的记录独立展示。</p>
          </div>
          {data.history_consistency_verified !== true ? <Alert className="border-warning/30 bg-warning/5 text-warning"><AlertTriangle /><AlertDescription>历史读取的一致性尚未验证；计数和跨页记录可能来自不同时点，无法保证当前列表是同一时刻的完整快照。</AlertDescription></Alert> : null}
          {data.historyReadIssue ? <Alert className="border-warning/30 bg-warning/5 text-warning"><AlertTriangle /><AlertDescription>{data.historyReadIssue === "limit" ? "历史记录未能完整读取：达到读取上限，后续记录未加载。" : data.historyReadIssue === "request" ? "历史记录未能完整读取：请求失败，保留已读取的记录。" : "历史记录未能完整读取：分页元数据、游标或记录异常，已停止继续读取。"}</AlertDescription></Alert> : null}
          {data.association_data_complete === false ? <Alert className="border-warning/30 bg-warning/5 text-warning"><AlertTriangle /><AlertDescription>部分历史记录的关联信息暂不可用；已读取的封禁记录仍按原样展示，缺少证据的账号不会强行合并。</AlertDescription></Alert> : null}
          {data.logs.length === 0 ? <div className="rounded-lg border border-dashed border-border px-4 py-10 text-center"><History className="mx-auto size-6 text-muted-foreground" /><p className="mt-2 text-sm font-medium text-foreground">暂无自动禁用记录</p><p className="mt-1 text-xs text-muted-foreground">自动禁用成功后，用户、风险分数和触发原因会记录在此处。</p></div> : <div className="space-y-3">{groups.map((group) => <AutoDisableLogGroup key={group.key} group={group} />)}</div>}
          <RiskRules config={data.config} />
          {data.examples.length ? <section className="space-y-2 rounded-lg border border-border p-3"><h3 className="text-sm font-semibold">当前配置的计算示例</h3><div className="overflow-x-auto"><Table className="min-w-[600px] text-xs"><TableHeader><TableRow><TableHead>风险场景</TableHead><TableHead>触发场景</TableHead><TableHead className="text-right">得分</TableHead><TableHead>建议</TableHead></TableRow></TableHeader><TableBody>{data.examples.map((example, index) => <TableRow key={`${example.name}-${index}`}><TableCell className="font-medium">{example.name}</TableCell><TableCell className="whitespace-normal text-muted-foreground">{example.scenario}</TableCell><TableCell className="text-right font-mono font-semibold">{example.score}</TableCell><TableCell className="whitespace-normal text-muted-foreground">{example.recommendation}</TableCell></TableRow>)}</TableBody></Table></div></section> : null}
        </> : null}
      </div>
      <DialogFooter className="shrink-0 border-t border-border px-4 py-3 sm:px-6"><Button type="button" variant="outline" onClick={() => onOpenChange(false)}>关闭</Button></DialogFooter>
    </DialogContent>
  </Dialog>
}
