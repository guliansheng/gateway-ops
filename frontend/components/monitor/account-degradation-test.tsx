"use client"

import { useEffect, useId, useRef, useState } from "react"
import { BrainCircuit, Loader2, Play, RefreshCw, Share2, Trash2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { AlertDialog, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from "@/components/ui/alert-dialog"
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { DegradationRunningBadge, ResultDialog, ResultFrame } from "@/components/monitor/group-degradation-settings"
import { degradationControlClassName, DegradationModelSelect, DegradationProtocolSelect } from "@/components/monitor/degradation-model-select"
import { AccountCacheTest, accountCacheRunKey } from "@/components/monitor/account-cache-test"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { apiFetch } from "@/lib/api"
import { accountModelsQuery, accountModelsEndpoint } from "@/lib/account-models-query"
import { defaultDegradationConfig, degradationStatusMeta, type GroupDegradationResult, type GroupDegradationView } from "@/lib/group-degradation"
import type { RelayGroupView, RelayOverview } from "@/lib/api-types"
import { degradationRunKey, startDegradationRun, useDegradationRun } from "@/lib/degradation-runs"
import { cn } from "@/lib/utils"
import { automaticTestActive, automaticTestFingerprint, automaticTestStatusLabels, useAccountAutomaticTests, useRefreshOnAutomaticChange, type AccountAutomaticTests, type AutomaticTestStatus } from "@/lib/account-auto-tests"
import { useLiveQuery } from "@/lib/live-query"

type AccountTestFormProps = { stationID: number; accountID: number; accountName?: string; onResult?: (result: GroupDegradationResult) => void; onClear?: () => void; onDelete?: (results: GroupDegradationResult[]) => void; historyLimit?: number; disabled?: boolean }
type AutomaticAccountQualityTask = {
  account_id: number
  account_type?: "openai" | "anthropic"
  model: string
  protocol: string
  status: AutomaticTestStatus
  reason?: string
  created_at: string
  started_at?: string
  finished_at?: string
  result: GroupDegradationResult | null
}
function AutomaticAccountQualityStatus({ task, status, loading, error, onRefresh }: { task: AutomaticAccountQualityTask | null; status?: AutomaticTestStatus; loading: boolean; error: string; onRefresh: () => void }) {
  const currentStatus = status ?? task?.status
  return <section aria-label="新增账号一次性降智检测状态" className="min-w-0 space-y-2 rounded-md border border-border p-3 text-xs leading-5">
    <div className="flex flex-wrap items-center justify-between gap-2"><h3 className="font-medium">新增账号一次性降智检测</h3><Button type="button" variant="ghost" size="sm" className="h-8 gap-1" disabled={loading} onClick={onRefresh}><RefreshCw className={cn("size-3", loading && "animate-spin")} />刷新自动降智状态</Button></div>
    {error ? <p role="alert" className="break-words text-danger">状态同步失败，保留上次状态并自动重试：{error}</p> : null}
    {currentStatus ? <div className="min-w-0 space-y-1 break-words"><p role="status" className={currentStatus === "failed" ? "text-danger" : "text-muted-foreground"}>{automaticTestActive(currentStatus) ? <Loader2 className="mr-1 inline size-3 animate-spin" /> : null}自动一次性降智检测：{automaticTestStatusLabels[currentStatus]}</p>{task ? <><p>{task.account_type === "openai" ? "GPT / OpenAI · " : task.account_type === "anthropic" ? "Claude / Anthropic · " : ""}模型：{task.model || "未记录模型"}</p>{task.reason ? <p className="whitespace-pre-wrap text-muted-foreground">{task.reason}</p> : null}{currentStatus === "skipped" ? <p className="text-muted-foreground">已持久记录为跳过，不等同于检测失败或降智；未配置指定模型时不替换模型、不发送付费检测请求。</p> : null}<time className="block text-muted-foreground">{new Date(task.finished_at || task.started_at || task.created_at).toLocaleString("zh-CN")}</time></> : null}<p className="text-muted-foreground">状态和下方测试记录会自动更新，无需手动刷新。</p></div> : <p role={loading ? "status" : undefined} className="text-muted-foreground">{loading ? "正在读取一次性检测状态" : "暂无新增账号一次性检测任务"}</p>}
  </section>
}

function AccountQualityTestForm({ stationID, accountID, onResult, onClear, onDelete, historyLimit = 20, disabled = false }: AccountTestFormProps) {
  const id = useId()
  const [config, setConfig] = useState(defaultDegradationConfig)
  const [models, setModels] = useState<string[]>([])
  const historyQuery = useLiveQuery<{ results: GroupDegradationResult[] }>(`/relay-stations/${stationID}/accounts/${accountID}/degradation`, 10_000)
  const results = historyQuery.data?.results ?? []
  const setResults = (value: GroupDegradationResult[] | ((current: GroupDegradationResult[]) => GroupDegradationResult[])) => historyQuery.mutate({ results: typeof value === "function" ? value(results) : value })
  const [modelsLoading, setModelsLoading] = useState(true)
  const [modelsError, setModelsError] = useState("")
  const [fallbackModel, setFallbackModel] = useState("")
  const [protocol, setProtocol] = useState("")
  const loading = !historyQuery.loaded && !historyQuery.error
  const loaded = historyQuery.loaded
  const [version, setVersion] = useState(0)
  const automatic = useAccountAutomaticTests(stationID, accountID)
  const qualityLatest = useLiveQuery<AutomaticAccountQualityTask | null>(`/relay-stations/${stationID}/accounts/${accountID}/degradation-test/latest`, 10_000)
  const automaticTask = qualityLatest.data
  const automaticRunning = automaticTestActive(automatic.degradation?.status ?? automaticTask?.status)
  const automaticFingerprint = automaticTestFingerprint(automatic.degradation)
  useRefreshOnAutomaticChange(`${stationID}:${accountID}:${automaticFingerprint}`, qualityLatest.refetch)
  useRefreshOnAutomaticChange(`${stationID}:${accountID}:${automaticFingerprint}`, historyQuery.refetch)
  const latestPublished = useRef("")
  const historyInitialized = useRef(false)
  const historyScope = `${stationID}:${accountID}`
  const historyScopeRef = useRef(historyScope)
  useEffect(() => {
    if (historyScopeRef.current === historyScope) return
    historyScopeRef.current = historyScope
    latestPublished.current = ""
    historyInitialized.current = false
  }, [historyScope])
  useEffect(() => {
    if (!historyQuery.loaded) return
    const result = historyQuery.data?.results?.[0]
    const stamp = result ? `${stationID}:${accountID}:${result.id}:${result.status}` : `${stationID}:${accountID}:empty`
    // The first read only hydrates the dialog. The page's latest-result map is
    // already authoritative; publishing the initial history row would let a
    // stale/shared read replace it (especially while opening the cache tab).
    if (!historyInitialized.current) {
      historyInitialized.current = true
      latestPublished.current = stamp
      return
    }
    if (latestPublished.current === stamp) return
    latestPublished.current = stamp
    if (result) onResult?.(result)
  }, [historyQuery.data, historyQuery.loaded, stationID, accountID, onResult])
  const runKey = degradationRunKey("account", stationID, accountID)
  const backgroundRun = useDegradationRun(runKey)
  const running = backgroundRun.running || automaticRunning
  const handledRun = useRef(backgroundRun.finishedAt)
  const [clearing, setClearing] = useState(false)
  const [clearConfirm, setClearConfirm] = useState(false)
  const [error, setError] = useState("")
  const [message, setMessage] = useState("")
  const [selected, setSelected] = useState<GroupDegradationResult | null>(null)
  const [deleteTarget, setDeleteTarget] = useState<GroupDegradationResult | null>(null)
  const [deleting, setDeleting] = useState(false)
  const [shareTarget, setShareTarget] = useState<GroupDegradationResult | null>(null)
  const [groups, setGroups] = useState<RelayGroupView[]>([])
  const [groupsLoading, setGroupsLoading] = useState(false)
  const [shareGroup, setShareGroup] = useState("")
  const [sharing, setSharing] = useState(false)
  const [shareError, setShareError] = useState("")
  const endpoint = `/relay-stations/${stationID}/accounts/${accountID}/degradation`

  useEffect(() => {
    const abort = new AbortController()
    setError(""); setMessage(""); setSelected(null); setModels([]); setDeleting(false); setDeleteTarget(null)
    setShareTarget(null); setSharing(false); setShareError(""); setShareGroup("")
    setModelsLoading(true); setModelsError("")
    void accountModelsQuery.load(stationID, accountID, () => apiFetch<string[]>(accountModelsEndpoint(stationID, accountID)), abort.signal, version > 0).then((data) => {
      if (!abort.signal.aborted) { setModels(data); setConfig((current) => ({ ...current, model: current.model || data[0] || "" })) }
    }).catch((requestError: unknown) => { if (!abort.signal.aborted) setModelsError(requestError instanceof Error ? requestError.message : "模型读取失败") }).finally(() => { if (!abort.signal.aborted) setModelsLoading(false) })
    return () => abort.abort()
  }, [endpoint, stationID, accountID, version])
  useEffect(() => {
    // The run outlives this dialog; adopt its result once when it finishes.
    if (backgroundRun.running || !backgroundRun.finishedAt || backgroundRun.finishedAt === handledRun.current) return
    handledRun.current = backgroundRun.finishedAt
    const result = backgroundRun.result
    if (!result) { if (backgroundRun.error) setError(backgroundRun.error); return }
    setResults((current) => [result, ...current.filter((entry) => entry.id !== result.id)].slice(0, historyLimit))
    onResult?.(result)
    setMessage("测试完成，记录已保存")
    if (result.status === "error") setError(result.reason)
  }, [backgroundRun, historyLimit, onResult])

  function run() {
    if (!loaded || running || !config.model.trim()) return
    setError(""); setMessage("测试已开始，关闭弹窗会在后台继续运行，完成后自动写入记录")
    // No request signal: closing the dialog must not cancel a paid test.
    startDegradationRun(runKey, () => apiFetch<GroupDegradationResult>(`${endpoint}/run`, { method: "POST", body: JSON.stringify({ ...config, fallback_model: fallbackModel, protocol }) }))
  }

  async function clearHistory() {
    if (clearing) return
    setClearing(true); setError(""); setMessage("")
    try {
      await apiFetch<{ results: GroupDegradationResult[] }>(`${endpoint}/history`, { method: "DELETE" })
      setResults([]); setSelected(null); setClearConfirm(false); setMessage("测试记录已清空"); onClear?.()
    } catch (requestError) {
      setError(requestError instanceof Error ? requestError.message : "清空记录失败")
    } finally { setClearing(false) }
  }

  async function deleteResult() {
    const target = deleteTarget
    if (!target || deleting) return
    setDeleting(true); setError(""); setMessage("")
    try {
      const data = await apiFetch<{ results: GroupDegradationResult[] }>(`${endpoint}/history/${target.id}`, { method: "DELETE" })
      const remaining = data.results ?? []
      setResults(remaining); setSelected((current) => (current?.id === target.id ? null : current)); setDeleteTarget(null); setMessage("测试记录已删除"); onDelete?.(remaining)
    } catch (requestError) {
      setError(requestError instanceof Error ? requestError.message : "删除记录失败")
    } finally { setDeleting(false) }
  }
  /**
   * Publishing one account test into a group history: the copy keeps the verdict
   * and the original test time, so the group monitor page shows the same evidence.
   * Only groups of this station can be chosen, and the server rejects an account
   * result that does not belong to the account.
   */
  async function openShare(result: GroupDegradationResult) {
    setError(""); setShareError(""); setShareGroup(""); setShareTarget(result); setGroupsLoading(true)
    try {
      const data = await apiFetch<RelayOverview>(`/relay-stations/${stationID}`)
      setGroups(data.groups ?? [])
    } catch (requestError) {
      setShareError(requestError instanceof Error ? requestError.message : "分组读取失败")
    } finally { setGroupsLoading(false) }
  }

  async function shareResult() {
    const target = shareTarget
    const group = groups.find((entry) => String(entry.external_id) === shareGroup)
    if (!target || !group || sharing) return
    setSharing(true); setShareError("")
    try {
      const data = await apiFetch<{ imported: boolean; view: GroupDegradationView }>(`/relay-stations/${stationID}/groups/${group.external_id}/degradation/import`, { method: "POST", body: JSON.stringify({ account_external_id: accountID, account_result_id: target.id }) })
      const listed = (data.view?.results ?? []).some((row) => row.source_account_id === accountID && row.created_at === target.created_at)
      const notes = [data.imported ? `已加入“${group.name}”的分组历史` : `该测试已在“${group.name}”的分组历史中`]
      if (data.imported && !listed) notes.push("记录早于分组保留的最新条数，暂时不在列表中")
      if (!group.monitor_enabled) notes.push("该分组未开启监控，暂不显示在渠道状态页")
      if (!data.view?.config?.enabled) notes.push("该分组未开启降智检测，暂不显示在渠道状态页")
      setShareTarget(null); setMessage(notes.join("；"))
    } catch (requestError) {
      setShareError(requestError instanceof Error ? requestError.message : "加入分组历史失败")
    } finally { setSharing(false) }
  }

  if (loading) return <p role="status" className="flex items-center gap-2 py-6 text-sm text-muted-foreground"><Loader2 className="size-4 animate-spin" />读取测试记录</p>
  if (!loaded) return <div className="space-y-3"><p role="alert" className="text-sm text-danger">{historyQuery.error || error}</p><Button variant="outline" onClick={() => void historyQuery.refetch()}>重新读取记录</Button></div>
  return <div className="space-y-5">
    <AutomaticAccountQualityStatus task={automaticTask} status={automatic.degradation?.status} loading={qualityLatest.loading} error={qualityLatest.error || automatic.error} onRefresh={() => { void qualityLatest.refetch(); void automatic.refetch(); void historyQuery.refetch() }} />
    {historyQuery.error ? <p role="alert" className="text-xs text-danger">测试记录同步失败，保留上次记录并自动重试：{historyQuery.error}</p> : null}
    <fieldset disabled={running} className="grid gap-4 sm:grid-cols-2">
      <label htmlFor={`${id}-method`} className="flex min-w-0 flex-col gap-2 text-xs font-medium"><span>测试题目</span><select id={`${id}-method`} aria-label="测试题目" className={degradationControlClassName} value={config.method} onChange={(event) => setConfig({ ...config, method: event.target.value as typeof config.method })}><option value="pelican">鹈鹕测试</option><option value="candy">糖果测试</option></select></label>
      <DegradationModelSelect label="调用模型" models={models} value={config.model} loading={modelsLoading} disabled={running} onChange={(model) => setConfig({ ...config, model })} />
      <DegradationModelSelect label="备选模型" models={models} value={fallbackModel} loading={modelsLoading} disabled={running} emptyLabel="不使用备选模型" onChange={setFallbackModel} />
      <DegradationModelSelect label="评审模型" models={models} value={config.judge_model} loading={modelsLoading} disabled={running} emptyLabel="沿用实际调用模型" onChange={(judge_model) => setConfig({ ...config, judge_model })} />
      <label htmlFor={`${id}-effort`} className="flex min-w-0 flex-col gap-2 text-xs font-medium"><span>思考强度</span><select id={`${id}-effort`} aria-label="思考强度" className={degradationControlClassName} value={config.effort} onChange={(event) => setConfig({ ...config, effort: event.target.value as typeof config.effort })}><option value="none">模型默认值</option><option value="low">低</option><option value="medium">中</option><option value="high">高</option></select></label>
      <DegradationProtocolSelect value={protocol} onChange={setProtocol} disabled={running} />
    </fieldset>
    {modelsError ? <div role="alert" className="flex flex-wrap items-center gap-2 text-xs text-danger">模型读取失败：{modelsError}<Button type="button" variant="ghost" size="sm" disabled={running} onClick={() => setVersion((value) => value + 1)}>重试读取</Button></div> : null}
	<div className="flex flex-wrap items-center justify-between gap-3 border-y border-border py-3"><p className="max-w-lg text-xs leading-5 text-muted-foreground">仅手动执行，产生真实上游费用；保留最近 {historyLimit} 条账号记录。</p><Button disabled={running || disabled || !config.model.trim()} className="gap-1.5" onClick={() => void run()}>{running ? <Loader2 className="size-4 animate-spin" /> : <Play className="size-4" />}{automaticRunning ? automatic.degradation?.status === "pending" || automaticTask?.status === "pending" ? "等待自动降智检测（测试中）" : "自动降智检测中" : backgroundRun.running ? "测试中" : "立即测试"}</Button></div>
    {error ? <p role="alert" className="whitespace-pre-wrap break-words text-sm text-danger">{error}</p> : null}
    {message ? <p role="status" className="text-sm text-success">{message}</p> : null}
    <section aria-label="账号降智测试历史" className="space-y-2"><div className="flex items-center justify-between gap-2"><h3 className="text-sm font-medium">测试记录</h3><div className="flex items-center gap-1"><Button variant="ghost" size="sm" className="gap-1.5 text-danger" disabled={running || clearing || !results.length} onClick={() => { setError(""); setClearConfirm(true) }}><Trash2 className="size-3.5" />清空记录</Button><Button variant="ghost" size="sm" onClick={() => void historyQuery.refetch()}>刷新记录</Button></div></div><div className="space-y-3">{results.length ? results.map((result) => {
      const meta = degradationStatusMeta[result.status] ?? degradationStatusMeta.inconclusive
      return <article key={result.id} className="grid min-w-0 gap-3 border-b border-border py-3 sm:grid-cols-[minmax(0,1fr)_160px]"><div className="min-w-0 space-y-2 text-xs"><button type="button" onClick={() => setSelected(result)} className="min-w-0 space-y-2 break-words text-left"><span className="block truncate font-medium">{result.method === "pelican" ? "鹈鹕测试" : "糖果测试"} · {result.model || "未记录模型"}</span><time className="block text-muted-foreground">{new Date(result.created_at).toLocaleString("zh-CN")}</time><span className={cn("block", meta.tone)}>{meta.label}</span><span className="block text-brand">查看详情</span></button><div className="flex flex-wrap items-center gap-1"><Button type="button" variant="ghost" size="sm" className="h-7 gap-1 px-2 text-[11px]" disabled={running || deleting || sharing} aria-label={`把 ${new Date(result.created_at).toLocaleString("zh-CN")} 的测试加入分组历史`} onClick={() => void openShare(result)}><Share2 className="size-3" />加入分组历史</Button><Button type="button" variant="ghost" size="sm" className="h-7 gap-1 px-2 text-[11px] text-danger" disabled={running || deleting} aria-label={`删除 ${new Date(result.created_at).toLocaleString("zh-CN")} 的测试记录`} onClick={() => { setError(""); setDeleteTarget(result) }}><Trash2 className="size-3" />删除记录</Button></div></div><div className="w-[160px] max-w-full"><ResultFrame result={result} compact /></div></article>
    }) : <p className="py-4 text-xs text-muted-foreground">暂无测试记录</p>}</div></section>
    <AlertDialog open={clearConfirm} onOpenChange={(open) => { if (!clearing) setClearConfirm(open) }}><AlertDialogContent><AlertDialogHeader><AlertDialogTitle>清空测试记录？</AlertDialogTitle><AlertDialogDescription>仅清空该账号的降智测试历史，无法恢复。不影响其他账号、测试标准或分组检测。</AlertDialogDescription></AlertDialogHeader>{error ? <p role="alert" className="text-sm text-danger">{error}</p> : null}<AlertDialogFooter><AlertDialogCancel disabled={clearing}>取消</AlertDialogCancel><Button type="button" variant="destructive" disabled={clearing} onClick={() => void clearHistory()}>{clearing ? <Loader2 className="mr-1.5 size-4 animate-spin" /> : null}确认清空</Button></AlertDialogFooter></AlertDialogContent></AlertDialog>
    <AlertDialog open={Boolean(deleteTarget)} onOpenChange={(open) => { if (!open && !deleting) setDeleteTarget(null) }}><AlertDialogContent><AlertDialogHeader><AlertDialogTitle>删除这条测试记录？</AlertDialogTitle><AlertDialogDescription>{deleteTarget ? `${new Date(deleteTarget.created_at).toLocaleString("zh-CN")} · ${deleteTarget.method === "pelican" ? "鹈鹕测试" : "糖果测试"}，删除后无法恢复。不影响其他记录、测试标准或分组检测。` : ""}</AlertDialogDescription></AlertDialogHeader>{error ? <p role="alert" className="text-sm text-danger">{error}</p> : null}<AlertDialogFooter><AlertDialogCancel disabled={deleting}>取消</AlertDialogCancel><Button type="button" variant="destructive" disabled={deleting} onClick={() => void deleteResult()}>{deleting ? <Loader2 className="mr-1.5 size-4 animate-spin" /> : null}确认删除</Button></AlertDialogFooter></AlertDialogContent></AlertDialog>
    <Dialog open={Boolean(shareTarget)} onOpenChange={(open) => { if (!open && !sharing) setShareTarget(null) }}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader><DialogTitle>加入分组降智历史</DialogTitle><DialogDescription>{shareTarget ? `${shareTarget.method === "pelican" ? "鹈鹕测试" : "糖果测试"} · ${shareTarget.model || "未记录模型"} · ${new Date(shareTarget.created_at).toLocaleString("zh-CN")}` : ""}</DialogDescription></DialogHeader>
        <DialogBody className="space-y-3">
          <p className="text-xs leading-5 text-muted-foreground">把这条账号测试复制到所选分组的降智历史，判定和生成内容保持原样，时间沿用原测试时间；重复导入同一条记录不会产生副本。</p>
          <label htmlFor={`${id}-share-group`} className="block space-y-2 text-xs font-medium"><span>目标分组</span><select id={`${id}-share-group`} aria-label="目标分组" className={degradationControlClassName} disabled={groupsLoading || sharing} value={shareGroup} onChange={(event) => setShareGroup(event.target.value)}><option value="">{groupsLoading ? "读取分组…" : groups.length ? "请选择分组" : "暂无分组"}</option>{groups.map((group) => <option key={group.external_id} value={String(group.external_id)}>{group.name}{group.monitor_enabled ? "" : "（未开启监控）"}</option>)}</select></label>
          {shareError ? <p role="alert" className="text-sm text-danger">{shareError}</p> : null}
        </DialogBody>
        <DialogFooter className="gap-2 px-4 pb-4 sm:px-6"><Button type="button" variant="outline" disabled={sharing} onClick={() => setShareTarget(null)}>取消</Button><Button type="button" className="gap-2" disabled={sharing || !shareGroup} onClick={() => void shareResult()}>{sharing ? <Loader2 className="size-4 animate-spin" /> : <Share2 className="size-4" />}加入分组历史</Button></DialogFooter>
      </DialogContent>
    </Dialog>
    <ResultDialog result={selected} onClose={() => setSelected(null)} />
  </div>
}

export function AccountDegradationTestButton({ stationID, accountID, accountName, disabled = false, latest, automatic, onResult, onClear, onDelete, showLatest = false }: { stationID: number; accountID: number; accountName: string; disabled?: boolean; latest?: GroupDegradationResult; automatic?: AccountAutomaticTests; onResult?: (result: GroupDegradationResult) => void; onClear?: () => void; onDelete?: (results: GroupDegradationResult[]) => void; showLatest?: boolean }) {
  const [open, setOpen] = useState(false)
  const run = useDegradationRun(degradationRunKey("account", stationID, accountID))
  const automaticQuery = useAccountAutomaticTests(stationID, accountID)
  const currentAutomatic = automatic ?? automaticQuery
  const automaticStatus = currentAutomatic.degradation?.status
  const automaticCacheStatus = currentAutomatic.cache?.status
  const automaticRunning = automaticTestActive(automaticStatus)
  const automaticCacheRunning = automaticTestActive(automaticCacheStatus)
  const displayedLatest = latest
  const published = useRef(run.finishedAt)
  useEffect(() => {
    // 弹窗关闭后仍由这一层把结果回写到「最近降智检测」列：关闭弹窗、切去测别的
    // 账号都不会中断运行，完成后这一列直接换成新结果，不用重开弹窗。
    if (run.running || !run.finishedAt || run.finishedAt === published.current) return
    published.current = run.finishedAt
    if (!open && run.result) onResult?.(run.result)
  }, [run, open, onResult])
  return <Dialog open={open} onOpenChange={setOpen}>
    {showLatest ? <div className="min-w-0 space-y-1">
      <button type="button" disabled={disabled} onClick={() => setOpen(true)} className="w-full space-y-1 text-left text-xs hover:underline" aria-label={`查看${accountName}降智测试历史`}>
        {run.running ? <DegradationRunningBadge /> : null}{automaticRunning ? <span role="status" className="flex items-center gap-1 text-[10px] text-brand"><Loader2 className="size-3 animate-spin" />{automaticStatus === "pending" ? "等待自动降智检测" : "自动降智检测中"}</span> : null}{automaticCacheRunning ? <span role="status" className="flex items-center gap-1 text-[10px] text-brand"><Loader2 className="size-3 animate-spin" />{automaticCacheStatus === "pending" ? "等待自动缓存测试" : "自动缓存测试中"}</span> : null}
        {displayedLatest || !(run.running || automaticRunning) ? <span className={cn("block truncate font-medium", displayedLatest ? degradationStatusMeta[displayedLatest.status]?.tone : "text-muted-foreground")}>{displayedLatest ? `${displayedLatest.method === "candy" ? "糖果" : "鹈鹕"} · ${displayedLatest.model || "未记录模型"}` : "暂无测试"}</span> : null}
        {displayedLatest ? <><span className={cn("block text-[10px]", degradationStatusMeta[displayedLatest.status]?.tone)}>{degradationStatusMeta[displayedLatest.status]?.label ?? "待确认"}</span><time className="block text-[10px] text-muted-foreground">{new Date(displayedLatest.created_at).toLocaleString("zh-CN")}</time></> : null}
      </button>
      {displayedLatest ? <div className="relative w-[160px] max-w-full"><ResultFrame result={displayedLatest} compact /><button type="button" disabled={disabled} onClick={() => setOpen(true)} aria-label={`查看${accountName}${displayedLatest.method === "candy" ? "糖果" : "鹈鹕"}测试历史`} className="absolute inset-0 rounded border border-transparent hover:border-brand focus-visible:outline-2 focus-visible:outline-ring" /></div> : null}
    </div> : <Tooltip delayDuration={200}><TooltipTrigger asChild><Button type="button" variant="outline" size="icon" className="size-8 shrink-0" aria-label={`测试${accountName}降智能力`} disabled={disabled} onClick={() => setOpen(true)}><BrainCircuit className="size-3.5" /></Button></TooltipTrigger><TooltipContent>降智与缓存测试</TooltipContent></Tooltip>}
    {open ? <DialogContent className="flex max-h-[calc(100dvh-2rem)] flex-col gap-0 overflow-hidden p-0 sm:max-w-4xl"><DialogHeader className="shrink-0 border-b border-border px-4 py-4 text-left sm:px-6"><DialogTitle>账号降智与缓存测试</DialogTitle><DialogDescription className="break-all">{accountName}</DialogDescription></DialogHeader><DialogBody className="px-4 py-4 sm:px-6"><AccountTestForm key={`${stationID}-${accountID}`} stationID={stationID} accountID={accountID} accountName={accountName} onResult={onResult} onClear={onClear} onDelete={onDelete} /></DialogBody></DialogContent> : null}
  </Dialog>
}

function AccountTestForm(props: AccountTestFormProps) {
  const cacheRun = useDegradationRun(accountCacheRunKey(props.stationID, props.accountID))
  const automatic = useAccountAutomaticTests(props.stationID, props.accountID)
  const qualityRunning = automaticTestActive(automatic.degradation?.status)
  const cacheRunning = cacheRun.running || automaticTestActive(automatic.cache?.status)
  return <Tabs defaultValue="degradation" className="min-w-0 gap-4">
    <TabsList className="h-10 w-full sm:w-fit" aria-label="账号测试类型">
      <TabsTrigger value="degradation">降智测试{qualityRunning ? <Loader2 className="size-3 animate-spin" aria-label="自动降智检测运行中" /> : null}</TabsTrigger>
      <TabsTrigger value="cache">缓存测试{cacheRunning ? <Loader2 className="size-3 animate-spin" aria-label="缓存测试运行中" /> : null}</TabsTrigger>
    </TabsList>
    <TabsContent value="degradation" forceMount className="min-w-0 data-[state=inactive]:hidden"><AccountQualityTestForm {...props} /></TabsContent>
    <TabsContent value="cache" forceMount className="min-w-0 data-[state=inactive]:hidden"><AccountCacheTest stationID={props.stationID} accountID={props.accountID} accountName={props.accountName || `账号 ${props.accountID}`} disabled={props.disabled} /></TabsContent>
  </Tabs>
}

export function AccountDegradationTestForm(props: AccountTestFormProps) {
  return <AccountTestForm {...props} />
}
