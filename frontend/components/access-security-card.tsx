import { useCallback, useEffect, useState, type ReactNode } from "react"
import { Ban, ChevronDown, ChevronLeft, ChevronRight, History, RefreshCw, Save, Search, ShieldCheck, SlidersHorizontal, TriangleAlert } from "lucide-react"
import { apiFetch } from "@/lib/api"
import type { AccessLog, AccessLogsResponse, AccessSettings, AccessSettingsView, AccessWarningsResponse } from "@/lib/access-types"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Textarea } from "@/components/ui/textarea"
import { Switch } from "@/components/ui/switch"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from "@/components/ui/alert-dialog"
import { SecuritySettingsCard } from "@/components/security-settings-card"

const kindLabels: Record<string, string> = { page: "管理页面", login_page: "登录页", api: "接口请求", login_attempt: "登录请求", asset: "静态资源" }
const outcomeLabels: Record<string, string> = { allowed: "正常访问", blocked: "策略拦截", unauthorized: "未授权", login_failed: "登录失败", login_success: "登录成功", rate_limited: "频率限制", error: "请求异常" }
const reasonLabels: Record<string, string> = { ip_blocklist: "命中 IP 黑名单", domain_blocklist: "命中域名黑名单", ip_not_allowed: "IP 不在白名单", domain_not_allowed: "域名不在白名单", invalid_host: "Host 无效", policy_unavailable: "策略不可用" }
const selectClass = "h-9 w-full min-w-0 max-w-44 rounded-md border border-input bg-background px-2 text-sm"
const filterSelectClass = "h-9 min-w-0 rounded-md border border-input bg-background px-2 text-xs"
const errorText = (error: unknown) => error instanceof Error ? error.message : "请求失败，请稍后重试"
const formatTime = (value: string) => new Date(value).toLocaleString("zh-CN", { hour12: false })
const rules = (value: string) => [...new Set(value.split(/\r?\n/).map((line) => line.trim()).filter(Boolean))]

function settingsOnly(value: AccessSettings): AccessSettings {
  return { logging_enabled: value.logging_enabled, record_public: value.record_public,
    retention_days: value.retention_days, max_records: value.max_records, blocking_enabled: value.blocking_enabled,
    whitelist_scope: value.whitelist_scope, ip_allowlist: [...value.ip_allowlist], ip_blocklist: [...value.ip_blocklist],
    domain_allowlist: [...value.domain_allowlist], domain_blocklist: [...value.domain_blocklist] }
}

interface ControlDraft { blocking: boolean; scope: "admin" | "all"; ipAllow: string; ipBlock: string; domainAllow: string; domainBlock: string }
const controlsFrom = (value: AccessSettings): ControlDraft => ({ blocking: value.blocking_enabled, scope: value.whitelist_scope,
  ipAllow: value.ip_allowlist.join("\n"), ipBlock: value.ip_blocklist.join("\n"), domainAllow: value.domain_allowlist.join("\n"), domainBlock: value.domain_blocklist.join("\n") })
const recordingFrom = (value: AccessSettings) => ({ enabled: value.logging_enabled, public: value.record_public, days: String(value.retention_days), max: String(value.max_records) })
const initialFilters = { scope: "admin", kind: "all", outcome: "all", source: "all", ip: "", fingerprint: "", q: "", range: "24", page: 1 }

function Field({ label, children, hint }: { label: string; children: ReactNode; hint?: string }) {
  return <label className="flex min-w-0 flex-col gap-1.5 text-sm"><span className="font-medium">{label}</span>{children}{hint && <span className="text-xs font-normal text-muted-foreground">{hint}</span>}</label>
}

export function AccessSecurityCard() {
  const [tab, setTab] = useState("records")
  const [settings, setSettings] = useState<AccessSettingsView | null>(null)
  const [control, setControl] = useState<ControlDraft | null>(null)
  const [recording, setRecording] = useState<ReturnType<typeof recordingFrom> | null>(null)
  const [settingsLoading, setSettingsLoading] = useState(true)
  const [settingsError, setSettingsError] = useState("")
  const [saveError, setSaveError] = useState("")
  const [notice, setNotice] = useState("")
  const [saving, setSaving] = useState(false)
  const [confirmation, setConfirmation] = useState<{ payload: AccessSettings; description: string; area: "controls" | "recording" | "block" } | null>(null)
  const [filters, setFilters] = useState(initialFilters)
  const [filterDraft, setFilterDraft] = useState(initialFilters)
  const [moreFiltersOpen, setMoreFiltersOpen] = useState(false)
  const [data, setData] = useState<AccessLogsResponse | null>(null)
  const [loading, setLoading] = useState(false)
  const [logsError, setLogsError] = useState("")
  const [warnings, setWarnings] = useState<AccessWarningsResponse | null>(null)
  const [warningsLoading, setWarningsLoading] = useState(false)
  const [warningsError, setWarningsError] = useState("")
  const [refresh, setRefresh] = useState(0)
  const [detail, setDetail] = useState<AccessLog | null>(null)

  const loadSettings = useCallback(async () => {
    setSettingsLoading(true)
    setSettingsError("")
    try {
      const value = await apiFetch<AccessSettingsView>("/access-settings")
      setSettings(value)
      setControl(controlsFrom(value))
      setRecording(recordingFrom(value))
    } catch (error) { setSettingsError(errorText(error)) }
    finally { setSettingsLoading(false) }
  }, [])
  useEffect(() => { void loadSettings() }, [loadSettings])

  useEffect(() => {
    if (tab !== "records") return
    const controller = new AbortController()
    setLoading(true)
    setLogsError("")
    const params = new URLSearchParams({ scope: filters.scope, kind: filters.kind, outcome: filters.outcome,
      source: filters.source, page: String(filters.page), page_size: "20" })
    for (const key of ["ip", "fingerprint", "q"] as const) if (filters[key]) params.set(key, filters[key])
    if (filters.range !== "all") params.set("from", new Date(Date.now() - Number(filters.range) * 3600000).toISOString())
    void apiFetch<AccessLogsResponse>(`/access-logs?${params}`, { signal: controller.signal }).then((result) => {
      if (!controller.signal.aborted) setData(result)
    }).catch((error: unknown) => {
      if (!controller.signal.aborted) { setLogsError(errorText(error)); setData(null) }
    }).finally(() => { if (!controller.signal.aborted) setLoading(false) })
    return () => controller.abort()
  }, [filters, refresh, tab])

  useEffect(() => {
    if (tab !== "records") return
    const controller = new AbortController()
    setWarningsLoading(true)
    setWarningsError("")
    void apiFetch<AccessWarningsResponse>("/access-warnings", { signal: controller.signal }).then((result) => {
      if (!controller.signal.aborted) setWarnings(result)
    }).catch((error: unknown) => {
      if (!controller.signal.aborted) setWarningsError(errorText(error))
    }).finally(() => { if (!controller.signal.aborted) setWarningsLoading(false) })
    return () => controller.abort()
  }, [refresh, tab])

  useEffect(() => {
    if (tab !== "records") return
    const timer = window.setInterval(() => setRefresh((value) => value + 1), 60_000)
    return () => window.clearInterval(timer)
  }, [tab])

  function applyFilters(next: typeof initialFilters) {
    const applied = { ...next, ip: next.ip.trim(), fingerprint: next.fingerprint.trim(), q: next.q.trim(), page: 1 }
    setFilters(applied)
    setFilterDraft(applied)
  }
  const changeDraft = (key: Exclude<keyof typeof initialFilters, "page">, value: string) => setFilterDraft((previous) => ({ ...previous, [key]: value }))
  const filtersDirty = JSON.stringify(filterDraft) !== JSON.stringify({ ...filters, page: 1 })
  const moreFilterCount = Number(filterDraft.kind !== "all") + Number(filterDraft.source !== "all") + Number(!!filterDraft.ip.trim()) + Number(!!filterDraft.fingerprint.trim())
  const controlDirty = settings && control && JSON.stringify(control) !== JSON.stringify(controlsFrom(settings))
  const recordingDirty = settings && recording && JSON.stringify(recording) !== JSON.stringify(recordingFrom(settings))

  async function saveConfirmed() {
    if (!confirmation) return
    const pending = confirmation
    setSaving(true)
    setSaveError("")
    setNotice("")
    try {
      const result = await apiFetch<AccessSettingsView>("/access-settings", { method: "PUT", body: JSON.stringify(pending.payload) })
      setSettings(result)
      if (pending.area === "controls" || pending.area === "block") setControl(controlsFrom(result))
      if (pending.area === "recording") setRecording(recordingFrom(result))
      setNotice("设置已保存并生效。现有请求不追溯，后续页面和接口请求使用新策略。")
      setRefresh((value) => value + 1)
    } catch (error) { setSaveError(errorText(error)) }
    finally { setSaving(false); setConfirmation(null) }
  }

  function prepareControlSave() {
    if (!settings || !control) return
    setSaveError(""); setNotice("")
    const payload = { ...settingsOnly(settings), blocking_enabled: control.blocking, whitelist_scope: control.scope,
      ip_allowlist: rules(control.ipAllow), ip_blocklist: rules(control.ipBlock), domain_allowlist: rules(control.domainAllow), domain_blocklist: rules(control.domainBlock) }
    setConfirmation({ payload, area: "controls", description: "黑名单优先且全站生效（含公开页、登录页和接口）。非空 IP 与域名白名单必须同时满足。保存前会检查当前来源，拒绝将您自己封锁；请确认其他管理员仍有可用入口。" })
  }

  function prepareRecordingSave() {
    if (!settings || !recording) return
    const days = Number(recording.days), max = Number(recording.max)
    setNotice(""); setSaveError("")
    if (!Number.isInteger(days) || days < 1 || days > 365 || !Number.isInteger(max) || max < 1000 || max > 1000000) {
      setSaveError("保留天数需为 1–365 的整数，条数上限需为 1000–1000000 的整数。"); return
    }
    setConfirmation({ payload: { ...settingsOnly(settings), logging_enabled: recording.enabled, record_public: recording.public, retention_days: days, max_records: max }, area: "recording",
      description: "记录策略保存后生效。缩短保留天数或降低条数上限会由后台分批清理旧记录，清理不可恢复。关闭普通记录不影响黑名单拦截，被拦截事件仍会在防刷预算内记录。" })
  }

  function prepareBlock(item: AccessLog) {
    if (!settings || item.client_ip === "unknown" || settings.ip_blocklist.includes(item.client_ip)) return
    if (controlDirty) { setSaveError("访问控制有未保存修改，请先保存或重置后再快捷拉黑。"); setTab("controls"); return }
    if (!settings.blocking_enabled) { setSaveError("当前访问拦截已关闭，请先开启并保存后再拉黑。"); setTab("controls"); return }
    setDetail(null)
    setSaveError(""); setNotice("")
    setConfirmation({ payload: { ...settingsOnly(settings), ip_blocklist: [...settings.ip_blocklist, item.client_ip] }, area: "block",
      description: `确认将 ${item.client_ip} 加入 IP 黑名单？该 IP 后续所有页面和接口请求都会被拒绝；同一出口后的其他用户也受影响。不会修改公开记录开关或白名单范围。` })
  }

  return <Card className="min-w-0 border border-border shadow-none" data-testid="access-security">
    <CardHeader className="gap-2 pb-3">
      <CardTitle className="flex items-center gap-2 text-base font-semibold"><ShieldCheck className="size-4" />访问记录与访问控制</CardTitle>
      <p className="text-xs text-muted-foreground">默认查看管理端（包含登录页）及非公开接口。IP、指纹和浏览器信息是排查线索，不能据此确认真实身份。</p>
    </CardHeader>
    <CardContent className="min-w-0 space-y-3">
      {settingsError && <div role="alert" className="rounded-md border border-destructive/30 p-3 text-sm text-destructive">读取访问设置失败：{settingsError}<Button className="ml-2" size="sm" variant="outline" onClick={() => void loadSettings()}>重试</Button></div>}
      {settings?.policy_error && <p role="alert" className="rounded-md border border-destructive/30 p-3 text-sm text-destructive">{settings.policy_error}</p>}
      {settings && (settings.writer.dropped > 0 || settings.writer.write_errors > 0) && <p role="alert" className="rounded-md border border-amber-500/40 p-3 text-sm">记录写入告警：已丢弃 {settings.writer.dropped} 条，写入错误 {settings.writer.write_errors} 次，待写入 {settings.writer.pending} 条。流量过载或数据库故障时记录可能不完整。</p>}
      {settings && settings.writer.suppressed > 0 && <p role="status" className="rounded-md border p-3 text-xs text-muted-foreground">防刷保护已省略 {settings.writer.suppressed} 条重复或超额的匿名、页面上报及拒绝事件；不影响实际拦截。计数自本进程启动以来累计，原始请求数请结合反向代理日志。</p>}
      {saveError && <p role="alert" className="text-sm text-destructive">{saveError}</p>}
      {notice && <p role="status" className="text-sm text-emerald-700 dark:text-emerald-400">{notice}</p>}
      <Tabs value={tab} onValueChange={setTab}>
        <TabsList className="max-w-full"><TabsTrigger value="records"><History />访问记录</TabsTrigger><TabsTrigger value="controls">访问控制{controlDirty ? " *" : ""}</TabsTrigger><TabsTrigger value="recording">记录设置{recordingDirty ? " *" : ""}</TabsTrigger></TabsList>
        <TabsContent value="records" className="min-w-0 space-y-3 pt-2">
          <section data-testid="access-warnings" aria-label="频繁访问预警" className="space-y-3 rounded-md border border-amber-500/40 bg-amber-500/[0.04] p-3 sm:p-4">
            <div className="flex flex-wrap items-start justify-between gap-3">
              <div className="flex min-w-0 items-start gap-2.5">
                <TriangleAlert className="mt-0.5 size-4 shrink-0 text-amber-600 dark:text-amber-400" />
                <div className="min-w-0">
                  <h3 className="text-sm font-semibold">频繁访问预警</h3>
                  <p className="mt-1 text-xs leading-5 text-muted-foreground">
                    最近 {Math.round((warnings?.window_seconds ?? 300) / 60)} 分钟内，同一来源 IP 请求管理页面及非公开接口达到 {warnings?.threshold ?? 120} 次时提示；每分钟自动检查，不会自动封禁。
                  </p>
                </div>
              </div>
              <Button type="button" variant="outline" size="sm" disabled={warningsLoading} onClick={() => setRefresh((value) => value + 1)}>
                <RefreshCw className={`size-3.5 ${warningsLoading ? "animate-spin" : ""}`} />立即检查
              </Button>
            </div>
            {warningsError ? <p role="alert" className="text-xs text-destructive">预警数据读取失败：{warningsError}</p> : null}
            {warnings?.warnings.length ? <div className="space-y-2">
              {warnings.warnings.map((warning) => <div key={warning.client_ip} className="rounded-md border border-amber-500/30 bg-background/70 p-3">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs">
                    <span className="font-mono font-semibold">{warning.client_ip}</span>
                    <span className="font-semibold text-amber-700 dark:text-amber-300">{warning.total_requests.toLocaleString()} 次请求</span>
                    <span className="text-muted-foreground">页面 {warning.page_requests} · 接口 {warning.api_requests} · 路径 {warning.unique_paths}</span>
                    <span className="text-muted-foreground">最近 {formatTime(warning.first_seen)} – {formatTime(warning.last_seen)}</span>
                  </div>
                  <Button type="button" variant="ghost" size="sm" onClick={() => {
                    applyFilters({ ...initialFilters, ip: warning.client_ip })
                  }}>按 IP 查看记录</Button>
                </div>
                {warning.top_paths.length ? <ul className="mt-2 space-y-1 border-t border-border/70 pt-2 text-xs">
                  {warning.top_paths.map((item) => <li key={item.path} className="flex min-w-0 items-center justify-between gap-3"><code className="min-w-0 break-all text-muted-foreground">{item.path}</code><span className="shrink-0 tabular-nums">{item.requests} 次</span></li>)}
                </ul> : null}
              </div>)}
            </div> : warningsLoading && !warnings ? <p role="status" className="text-xs text-muted-foreground">正在检查最近请求…</p>
              : warningsError ? null
                : <p role="status" className="text-xs text-muted-foreground">最近 {Math.round((warnings?.window_seconds ?? 300) / 60)} 分钟未发现达到阈值的来源。</p>}
            <p className="text-[11px] leading-5 text-muted-foreground">预警按可信来源 IP 聚合，NAT / 代理出口可能对应多人；这是频率线索而非身份判断。这里只统计已进入应用访问日志的管理页和非公开接口请求。</p>
          </section>
          <form data-testid="access-log-filters" aria-label="访问记录筛选" className="space-y-2" onSubmit={(event) => { event.preventDefault(); applyFilters(filterDraft) }}>
            <div data-testid="access-log-filter-bar" className="flex flex-wrap items-center gap-2">
              <select aria-label="访问范围" className={`${filterSelectClass} w-36`} value={filterDraft.scope} onChange={(event) => changeDraft("scope", event.target.value)}><option value="admin">管理端（默认）</option><option value="public">公开页面及接口</option><option value="all">全部访问</option></select>
              <select aria-label="访问结果" className={`${filterSelectClass} w-28`} value={filterDraft.outcome} onChange={(event) => changeDraft("outcome", event.target.value)}><option value="all">全部结果</option>{Object.entries(outcomeLabels).map(([value, label]) => <option key={value} value={value}>{label}</option>)}</select>
              <select aria-label="时间范围" className={`${filterSelectClass} w-32`} value={filterDraft.range} onChange={(event) => changeDraft("range", event.target.value)}><option value="24">最近 24 小时</option><option value="168">最近 7 天</option><option value="720">最近 30 天</option><option value="all">全部时间</option></select>
              <Input aria-label="搜索访问记录" className="min-w-40 flex-1 basis-48 sm:max-w-xs" placeholder="路径、域名、账号或浏览器" value={filterDraft.q} maxLength={128} onChange={(event) => changeDraft("q", event.target.value)} />
              <Button type="submit" size="sm" disabled={loading}><Search className="size-4" />{loading ? "查询中…" : "查询"}</Button>
              <Button type="button" variant="ghost" size="sm" onClick={() => { applyFilters(initialFilters); setMoreFiltersOpen(false) }}>重置</Button>
              <Button type="button" variant="outline" size="sm" aria-expanded={moreFiltersOpen} aria-controls="access-log-more-filters" onClick={() => setMoreFiltersOpen((value) => !value)}><SlidersHorizontal className="size-3.5" />更多筛选{moreFilterCount > 0 ? `（${moreFilterCount}）` : ""}<ChevronDown className={`size-3.5 transition-transform ${moreFiltersOpen ? "rotate-180" : ""}`} /></Button>
            </div>
            {moreFiltersOpen && <div id="access-log-more-filters" className="flex flex-wrap items-end gap-3 rounded-md border bg-muted/20 p-3">
              <Field label="请求类型"><select aria-label="请求类型" className={`${filterSelectClass} w-36`} value={filterDraft.kind} onChange={(event) => changeDraft("kind", event.target.value)}><option value="all">全部类型</option>{Object.entries(kindLabels).map(([value, label]) => <option key={value} value={value}>{label}</option>)}</select></Field>
              <Field label="记录来源"><select aria-label="记录来源" className={`${filterSelectClass} w-40`} value={filterDraft.source} onChange={(event) => changeDraft("source", event.target.value)}><option value="all">全部来源</option><option value="http">HTTP 请求</option><option value="browser">浏览器页面上报</option></select></Field>
              <Field label="精确 IP"><Input aria-label="精确 IP 筛选" className="w-44 max-w-full" placeholder="IPv4 / IPv6" value={filterDraft.ip} onChange={(event) => changeDraft("ip", event.target.value)} /></Field>
              <Field label="设备指纹"><Input aria-label="指纹筛选" className="w-64 max-w-full" placeholder="完整设备指纹（64 位摘要）" value={filterDraft.fingerprint} onChange={(event) => changeDraft("fingerprint", event.target.value)} /></Field>
            </div>}
            {filtersDirty && <p role="status" className="text-[11px] text-muted-foreground">筛选条件已修改，点击「查询」或按 Enter 统一应用。</p>}
          </form>
          <div className="grid grid-cols-2 gap-2 lg:grid-cols-4" aria-label="当前筛选统计">
            {[["访问记录", data?.stats.total], ["策略拦截", data?.stats.blocked], ["未授权 / 登录失败", data?.stats.unauthorized], ["来源 IP", data?.stats.unique_ips]].map(([label, value]) => <div key={label} className="rounded-md border bg-muted/20 px-3 py-2"><p className="text-xs text-muted-foreground">{label}</p><p className="text-xl font-semibold tabular-nums">{loading ? "…" : typeof value === "number" ? value.toLocaleString() : "—"}</p></div>)}
          </div>
          {logsError && <p role="alert" className="text-sm text-destructive">读取访问记录失败：{logsError}</p>}
          <div className="max-w-full overflow-x-auto rounded-md border" aria-busy={loading}>
            <table className="w-full min-w-[900px] text-left text-xs"><thead className="bg-muted/40 text-muted-foreground"><tr>{["时间 / 来源", "客户端 IP", "页面 / 接口", "结果", "设备线索", "操作"].map((label) => <th key={label} className="px-3 py-2 font-medium">{label}</th>)}</tr></thead>
              <tbody>{!data?.items.length ? <tr><td colSpan={6} className="p-8 text-center text-muted-foreground">{loading ? "正在读取访问记录…" : logsError ? "无法加载记录" : "当前筛选下暂无访问记录"}</td></tr> : data.items.map((item) => <tr key={item.id} className="border-t align-top">
                <td className="whitespace-nowrap px-3 py-2">{formatTime(item.occurred_at)}<p className="mt-1 text-muted-foreground">{item.source === "browser" ? "浏览器上报" : "HTTP 请求"} · {item.scope === "admin" ? "管理端" : "公开"}</p></td>
                <td className="px-3 py-2"><button className="font-mono underline decoration-dotted underline-offset-4" title="按此 IP 筛选" onClick={() => applyFilters({ ...filters, ip: item.client_ip })}>{item.client_ip}</button><p className="mt-1 text-muted-foreground">{item.auth_subject || item.attempt_username || (item.auth_status === "disabled" ? "鉴权未启用" : "匿名")}</p></td>
                <td className="max-w-72 px-3 py-2"><p className="break-all font-mono">{item.method} {item.path}</p><p className="mt-1 text-muted-foreground">{item.kind === "page" && item.scope === "public" ? "公开页面" : kindLabels[item.kind]} · {item.domain}</p></td>
                <td className="px-3 py-2"><span className={item.outcome === "blocked" || item.outcome === "login_failed" ? "text-destructive" : ""}>{outcomeLabels[item.outcome] || item.outcome}</span><p className="mt-1 text-muted-foreground">HTTP {item.status_code}</p></td>
                <td className="px-3 py-2"><p>{item.browser} / {item.os}</p><p className="mt-1 font-mono text-muted-foreground" title={item.fingerprint}>{item.fingerprint.slice(0, 12)}…</p></td>
                <td className="px-3 py-2"><div className="flex gap-1"><Button variant="ghost" size="sm" onClick={() => setDetail(item)}>详情</Button><Button variant="ghost" size="sm" title={`拉黑 ${item.client_ip}`} aria-label={`拉黑 ${item.client_ip}`} disabled={saving || !settings || item.client_ip === "unknown" || settings.ip_blocklist.includes(item.client_ip)} onClick={() => prepareBlock(item)}><Ban className="size-3.5" /></Button></div></td>
              </tr>)}</tbody>
            </table>
          </div>
          <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-muted-foreground"><span>共 {data?.total ?? 0} 条 · 第 {filters.page} 页 · 每页 20 条</span><div className="flex gap-2"><Button variant="outline" size="sm" disabled={loading || filters.page <= 1} onClick={() => setFilters((previous) => ({ ...previous, page: previous.page - 1 }))}><ChevronLeft className="size-4" />上一页</Button><Button variant="outline" size="sm" disabled={loading || !data || filters.page * 20 >= data.total} onClick={() => setFilters((previous) => ({ ...previous, page: previous.page + 1 }))}>下一页<ChevronRight className="size-4" /></Button></div></div>
          <p className="text-[11px] text-muted-foreground">HTTP 文档请求与浏览器页面上报是两类事件，不是去重访客数；指纹可伪造，公共普通记录默认关闭。拦截发生在 CDN / 反向代理层时，应用无法看到该请求。</p>
        </TabsContent>
        <TabsContent value="controls" className="space-y-4 pt-2">
          {settingsLoading ? <p className="text-sm text-muted-foreground">读取访问控制…</p> : settings && control && <>
            <div className="rounded-md border bg-muted/20 p-3 text-xs leading-relaxed"><p>当前客户端 IP：<strong className="font-mono">{settings.current_ip}</strong> · 当前访问域名：<strong>{settings.current_domain}</strong></p><p>黑名单优先于白名单，始终对全站生效。IP 使用可信代理还原后的客户端地址；域名匹配被访问站点的 Host，不是访问者所属域名。Origin / Referer 只作线索，不用于放行。</p></div>
            <label className="flex items-center justify-between gap-4 text-sm"><span><strong>启用访问拦截</strong><span className="mt-1 block text-xs text-muted-foreground">关闭后黑白名单均不拦截，访问记录仍独立工作。</span></span><Switch aria-label="启用访问拦截" checked={control.blocking} onCheckedChange={(value) => setControl({ ...control, blocking: value })} /></label>
            <Field label="白名单生效范围" hint="默认只保护管理端、登录页和非公开接口，不影响公开内容或共用静态资源。黑名单始终全站生效。"><select aria-label="白名单生效范围" className={`${selectClass} max-w-sm`} value={control.scope} onChange={(event) => setControl({ ...control, scope: event.target.value as "admin" | "all" })}><option value="admin">仅管理端（推荐）</option><option value="all">全站（含公开内容和静态资源）</option></select></Field>
            <div className="grid gap-4 lg:grid-cols-2">
              {([{ key: "ipAllow", label: "IP 白名单", hint: "留空表示不限制 IP；每行一个 IPv4、IPv6 或 CIDR。", placeholder: "203.0.113.8\n2001:db8::/48" }, { key: "ipBlock", label: "IP 黑名单", hint: "每行一条，支持单 IP 与 CIDR。共享出口可能影响其他用户。", placeholder: "198.51.100.20\n198.51.100.0/24" }, { key: "domainAllow", label: "域名白名单", hint: "纯域名或 *.example.com（不含根域），不带协议、端口、路径。", placeholder: "admin.example.com" }, { key: "domainBlock", label: "域名黑名单", hint: "拦截通过这些 Host 发起的请求。不能替代 IP 白名单或登录认证。", placeholder: "blocked.example.com\n*.unwanted.example.com" }] as const).map((field) => <Field key={field.key} label={field.label} hint={field.hint}><Textarea aria-label={field.label} className="min-h-28 font-mono text-xs" placeholder={field.placeholder} value={control[field.key]} onChange={(event) => setControl({ ...control, [field.key]: event.target.value })} /></Field>)}
            </div>
            <p className="text-xs text-muted-foreground">每份名单最多 200 条。IP 与域名白名单均非空时需同时满足；只允许直连回环地址的 /healthz 健康探针豁免。保存会拒绝封锁当前来源，但动态 IP 变化仍可能导致无法进入，请保留主机恢复入口。</p>
            <div className="flex gap-2"><Button size="sm" disabled={saving || !controlDirty} onClick={prepareControlSave}><Save className="size-4" />保存访问控制</Button><Button variant="outline" size="sm" disabled={saving || !controlDirty} onClick={() => setControl(controlsFrom(settings))}>重置修改</Button></div>
          </>}
          {tab === "controls" ? <div className="border-t border-border pt-4"><SecuritySettingsCard /></div> : null}
        </TabsContent>
        <TabsContent value="recording" className="space-y-4 pt-2">
          {settingsLoading ? <p className="text-sm text-muted-foreground">读取记录设置…</p> : settings && recording && <>
            <label className="flex items-center justify-between gap-4 text-sm"><span><strong>记录普通访问</strong><span className="mt-1 block text-xs text-muted-foreground">默认记录管理页面、登录页及私有接口；策略拦截事件在防刷预算内仍会记录。</span></span><Switch aria-label="记录普通访问" checked={recording.enabled} onCheckedChange={(value) => setRecording({ ...recording, enabled: value })} /></label>
            <label className="flex items-center justify-between gap-4 text-sm"><span><strong>同时记录公开页面与接口</strong><span className="mt-1 block text-xs text-muted-foreground">默认关闭。不记录正常静态资源和健康探针，减少噪声。</span></span><Switch aria-label="同时记录公开页面与接口" checked={recording.public} disabled={!recording.enabled} onCheckedChange={(value) => setRecording({ ...recording, public: value })} /></label>
            <div className="grid gap-4 sm:grid-cols-2"><Field label="保留天数（1–365）"><Input aria-label="保留天数" type="number" min="1" max="365" step="1" value={recording.days} onChange={(event) => setRecording({ ...recording, days: event.target.value })} /></Field><Field label="记录条数上限（1000–1000000）"><Input aria-label="记录条数上限" type="number" min="1000" max="1000000" step="1" value={recording.max} onChange={(event) => setRecording({ ...recording, max: event.target.value })} /></Field></div>
            <p className="text-xs text-muted-foreground">默认保留 30 天、最多 100000 条。后台分批清理，不保证流量高峰时精确卡在上限。记录不包含密码、Token、Cookie、请求体或 URL 查询参数；来源只保存域名。停机前排空写入队列，故障和流量过载可能丢记录。</p>
            <div className="flex gap-2"><Button size="sm" disabled={saving || !recordingDirty} onClick={prepareRecordingSave}><Save className="size-4" />保存记录设置</Button><Button variant="outline" size="sm" disabled={saving || !recordingDirty} onClick={() => setRecording(recordingFrom(settings))}>重置修改</Button></div>
          </>}
        </TabsContent>
      </Tabs>
    </CardContent>
    <Dialog open={!!detail} onOpenChange={(open) => { if (!open) setDetail(null) }}><DialogContent className="sm:max-w-2xl"><DialogHeader><DialogTitle>访问详情</DialogTitle><DialogDescription>浏览器上报及 User-Agent 均可伪造，仅用于关联排查，不作为授权凭据。</DialogDescription></DialogHeader>{detail && <dl className="grid grid-cols-[6.5rem_minmax(0,1fr)] gap-x-3 gap-y-2 text-xs">
      {[["访问时间", formatTime(detail.occurred_at)], ["请求", `${detail.method} ${detail.path}`], ["来源 / 范围", `${detail.source === "http" ? "HTTP 请求" : "浏览器页面上报"} / ${detail.scope === "admin" ? "管理端" : "公开"}`], ["客户端 IP", detail.client_ip], ["连接对端 IP", detail.peer_ip], ["被访问域名", detail.domain], ["结果", `${outcomeLabels[detail.outcome]} / HTTP ${detail.status_code}`], ["拦截原因", reasonLabels[detail.block_reason ?? ""] ?? detail.block_reason ?? "—"], ["命中规则", detail.matched_rule || "—"], ["认证状态", detail.auth_status === "authenticated" ? "已认证" : detail.auth_status === "disabled" ? "鉴权未启用" : "匿名"], ["认证账号", detail.auth_subject || "—"], ["尝试登录账号", detail.attempt_username || "—"], ["设备指纹", detail.fingerprint], ["指纹来源", detail.fingerprint_source === "browser" ? "浏览器摘要（非身份凭据）" : "请求头摘要（可能被多人共享）"], ["设备", `${detail.browser} / ${detail.os} / ${detail.device}`], ["User-Agent", detail.user_agent], ["语言", detail.accept_language || "—"], ["时区 / 屏幕", `${detail.timezone || "—"} / ${detail.screen || "—"}`], ["Origin 域名", detail.origin_domain || "—"], ["Referer 域名", detail.referer_domain || "—"], ["耗时", `${detail.duration_ms} ms`]].map(([key, value]) => <div key={key} className="contents"><dt className="text-muted-foreground">{key}</dt><dd className="min-w-0 break-all">{value}</dd></div>)}
    </dl>}</DialogContent></Dialog>
    <AlertDialog open={!!confirmation} onOpenChange={(open) => { if (!open && !saving) setConfirmation(null) }}><AlertDialogContent><AlertDialogHeader><AlertDialogTitle>确认保存安全设置</AlertDialogTitle><AlertDialogDescription>{confirmation?.description}</AlertDialogDescription></AlertDialogHeader><AlertDialogFooter><AlertDialogCancel disabled={saving}>取消</AlertDialogCancel><AlertDialogAction disabled={saving} onClick={(event) => { event.preventDefault(); void saveConfirmed() }}>{saving ? "保存中…" : "确认保存"}</AlertDialogAction></AlertDialogFooter></AlertDialogContent></AlertDialog>
  </Card>
}
