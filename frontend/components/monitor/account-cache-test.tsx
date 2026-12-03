"use client"

import { useEffect, useId, useState } from "react"
import { AlertTriangle, Database, Loader2, Play, RefreshCw } from "lucide-react"
import { AlertDialog, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from "@/components/ui/alert-dialog"
import { Button } from "@/components/ui/button"
import { degradationControlClassName, DegradationModelSelect } from "@/components/monitor/degradation-model-select"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { apiFetch } from "@/lib/api"
import { accountModelsQuery, accountModelsEndpoint } from "@/lib/account-models-query"
import { cacheCallMetrics, aggregateCacheUsage, formatCacheRate } from "@/lib/cache-test-metrics"
import { startDegradationRun, useDegradationRun } from "@/lib/degradation-runs"
import { cn } from "@/lib/utils"
import { automaticTestActive, automaticTestFingerprint, automaticTestStatusLabels, useAccountAutomaticTests, useRefreshOnAutomaticChange, type AutomaticTestStatus } from "@/lib/account-auto-tests"
import { useLiveQuery } from "@/lib/live-query"

export type AccountCacheProbeCall = {
  index: number
  status_code: number
  duration_ms: number
  request_id?: string
  actual_model?: string
  input_tokens: number | null
  cached_tokens: number | null
  uncached_input_tokens?: number | null
  cache_creation_tokens?: number | null
  output_tokens: number | null
  usage_available: boolean
  error?: string
}

export type AccountCacheProbeResult = {
  verdict: "hit" | "miss" | "inconclusive" | "error"
  requested_model: string
  actual_model?: string
  protocol: string
  account_id: number
  direct_upstream: boolean
  estimated_tokens: number
  started_at: string
  finished_at: string
  reason?: string
  rounds?: number
  conversation?: boolean
  usage_accounting?: "sub2api"
  calls: AccountCacheProbeCall[]
}

export type AutomaticAccountCacheTest = {
  account_id: number
  model: string
  protocol: string
  status: AutomaticTestStatus
  reason?: string
  created_at: string
  started_at?: string
  finished_at?: string
  result: AccountCacheProbeResult | null
}

export function accountCacheRunKey(stationID: number, accountID: number) {
  return `account:${stationID}:${accountID}:cache`
}

const verdicts = {
  hit: { label: "观测到缓存命中", tone: "text-success" },
  miss: { label: "本次未观察到缓存命中", tone: "text-warning" },
  inconclusive: { label: "证据不足，无法判定", tone: "text-muted-foreground" },
  error: { label: "请求失败", tone: "text-danger" },
} as const

function tokenText(value: number | null) {
  return value == null ? "未知" : value.toLocaleString("zh-CN")
}

export function AccountCacheTest({ stationID, accountID, accountName, initialModel = "", disabled = false }: { stationID: number; accountID: number; accountName: string; initialModel?: string; disabled?: boolean }) {
  const id = useId()
  const [model, setModel] = useState(initialModel)
  const [models, setModels] = useState<string[]>([])
  const [modelsLoading, setModelsLoading] = useState(true)
  const [modelsError, setModelsError] = useState("")
  const [version, setVersion] = useState(0)
  const [protocol, setProtocol] = useState<"auto" | "chat" | "responses" | "anthropic">("auto")
  const [rounds, setRounds] = useState(3)
  const [confirmOpen, setConfirmOpen] = useState(false)
  const runKey = accountCacheRunKey(stationID, accountID)
  const backgroundRun = useDegradationRun<AccountCacheProbeResult>(runKey)
  const { running: manualRunning, error, result: manualResult } = backgroundRun
  const automatic = useAccountAutomaticTests(stationID, accountID)
  const automaticQuery = useLiveQuery<AutomaticAccountCacheTest>(`/relay-stations/${stationID}/accounts/${accountID}/cache-test/latest`, 10_000)
  const automaticRecord = automaticQuery.data
  const automaticStatus = automatic.cache?.status ?? automaticRecord?.status
  const automaticRunning = automaticTestActive(automaticStatus)
  const running = manualRunning || automaticRunning
  const [showAutomatic, setShowAutomatic] = useState(false)
  const automaticError = automaticQuery.error || automatic.error
  const automaticLoading = automaticQuery.loading
  const usingAutomatic = showAutomatic || !manualResult
  const result = usingAutomatic ? automaticRecord?.result : manualResult
  const ready = !disabled && !running && !modelsLoading && models.includes(model)
  const totals = result ? aggregateCacheUsage(result.calls) : null
  useRefreshOnAutomaticChange(`${stationID}:${accountID}:${automaticTestFingerprint(automatic.cache)}`, automaticQuery.refetch)

  useEffect(() => {
    const abort = new AbortController()
    setModelsLoading(true); setModelsError("")
    void accountModelsQuery.load(stationID, accountID, () => apiFetch<string[]>(accountModelsEndpoint(stationID, accountID)), abort.signal, version > 0).then((data) => {
      if (abort.signal.aborted) return
      setModels(data)
      setModel((current) => data.includes(current) ? current : data.includes(initialModel) ? initialModel : data[0] ?? "")
    }).catch((requestError: unknown) => {
      if (!abort.signal.aborted) { setModels([]); setModelsError(requestError instanceof Error ? requestError.message : "模型读取失败") }
    }).finally(() => { if (!abort.signal.aborted) setModelsLoading(false) })
    return () => abort.abort()
  }, [stationID, accountID, initialModel, version])

  function run() {
    if (!ready) return
    setConfirmOpen(false)
    setShowAutomatic(false)
    // Paid work is independent of the active tab/dialog; a separate key prevents
    // it from overwriting quality-test results or being submitted twice.
    startDegradationRun(runKey, () => apiFetch<AccountCacheProbeResult>(`/relay-stations/${stationID}/accounts/${accountID}/cache-test`, {
      method: "POST",
      body: JSON.stringify({ model, protocol, mode: "direct_upstream", confirm: true, rounds }),
    }))
  }

  return <section className="min-w-0 space-y-4" aria-label="账号缓存测试">
    <div className="grid gap-4 sm:grid-cols-3">
      <DegradationModelSelect label="测试模型" models={models} value={model} onChange={setModel} loading={modelsLoading} disabled={running || disabled} allowManual={false} />
      <div className="flex min-w-0 flex-col gap-2"><label htmlFor={`${id}-protocol`} className="text-xs font-medium">请求协议</label><Select value={protocol} onValueChange={(value) => setProtocol(value as typeof protocol)} disabled={running || disabled}><SelectTrigger id={`${id}-protocol`} className={degradationControlClassName} aria-label="请求协议"><SelectValue /></SelectTrigger><SelectContent><SelectItem value="auto">按账号平台自动选择</SelectItem><SelectItem value="chat">Chat Completions</SelectItem><SelectItem value="responses">Responses</SelectItem><SelectItem value="anthropic">Anthropic Messages</SelectItem></SelectContent></Select></div>
      <div className="flex min-w-0 flex-col gap-2"><label htmlFor={`${id}-rounds`} className="text-xs font-medium">连续对话轮数</label><Select value={String(rounds)} onValueChange={(value) => setRounds(Number(value))} disabled={running || disabled}><SelectTrigger id={`${id}-rounds`} className={degradationControlClassName} aria-label="连续对话轮数"><SelectValue /></SelectTrigger><SelectContent>{[3, 4, 5].map((count) => <SelectItem key={count} value={String(count)}>{count} 轮</SelectItem>)}</SelectContent></Select></div>
    </div>
    {modelsError || (!modelsLoading && !models.length) ? <div role="alert" className="flex flex-wrap items-center gap-2 text-xs text-danger">{modelsError || "该账号没有可用模型，未发送测试请求"}<Button type="button" variant="ghost" size="sm" disabled={running} onClick={() => setVersion((value) => value + 1)}><RefreshCw className="mr-1 size-3" />重试读取模型</Button></div> : null}
    <div className="rounded-md border border-warning/30 bg-warning/5 p-3 text-xs leading-5 text-muted-foreground">
      <p className="flex items-center gap-2 font-medium text-warning"><AlertTriangle className="size-4 shrink-0" />3–5 轮连续对话，最多按所选轮数产生上游费用</p>
      <p className="mt-1">每轮等待完整回复后再发送下一轮，并携带真实回复历史；提示词 token 估算仅供参考，实际用量以各轮返回的 usage 为准。请求失败或证据缺失时提前停止，不自动重试或切换模型。</p>
      <p className="mt-1">长输入用于超过提示词缓存门槛；每轮仅要求简短确认以控制生成费用，输出几枚 token 属于正常设计，不是长文生成能力测试。缓存比例只计算输入侧，不以输出 token 为分母。</p>
      <p className="mt-1">支持 OpenAI API Key 与原生 Anthropic API Key（Claude）；自动协议按账号平台选择，Claude 使用 Anthropic Messages；Claude OAuth 暂不支持。后端使用该账号凭据及代理直连上游，绕过 Sub2API 路由和用量记账；不支持的账号会被拒绝或跳过。结果只验证该账号上游的提示词缓存，不代表 Sub2API 路由缓存，也不会用于降智判定或自动停用账号。</p>
    </div>
    <div className="flex flex-wrap items-center gap-3 border-y border-border py-3">
      <Button type="button" className="gap-2" disabled={!ready} onClick={() => setConfirmOpen(true)}>{running ? <Loader2 className="size-4 animate-spin" /> : <Play className="size-4" />}{automaticRunning ? automaticStatus === "pending" ? "等待自动缓存测试（测试中）" : "自动缓存测试中" : manualRunning ? "缓存测试中" : "开始缓存测试"}</Button>
      <p role={running ? "status" : undefined} className="text-xs leading-5 text-muted-foreground">{automaticRunning ? automaticStatus === "pending" ? "自动缓存测试已排队，等待调度；状态与完成结果会自动更新，无需重复启动。" : "自动缓存测试正在逐轮等待完整回复；状态与完成结果会自动更新，无需手动刷新。" : manualRunning ? "逐轮等待完整回复并延续对话；关闭弹窗或切换页签后任务仍继续，重新打开可查看结果。" : "缓存结果独立于降智历史；手动结果仅保留在当前页面会话，自动结果在服务端独立保存。"}</p>
    </div>
    {automaticError ? <p role="alert" className="break-words text-xs text-danger">自动缓存结果读取失败：{automaticError}</p> : null}
    <div className="flex flex-wrap items-center gap-2 text-[11px] text-muted-foreground"><span>{!usingAutomatic ? "当前显示本次页面会话的手动结果。" : automaticRecord ? "当前显示已保存的自动缓存测试结果。" : automaticLoading ? "正在读取自动缓存状态。" : "暂无自动缓存任务。"} 自动状态及结果会定期同步。</span><Button type="button" size="sm" variant="ghost" className="h-7 gap-1 text-[11px]" disabled={automaticLoading} onClick={() => { setShowAutomatic(true); void automaticQuery.refetch(); void automatic.refetch() }}><RefreshCw className={cn("size-3", automaticLoading && "animate-spin")} />刷新自动缓存结果</Button>{usingAutomatic && manualResult ? <Button type="button" size="sm" variant="ghost" className="h-7 text-[11px]" onClick={() => setShowAutomatic(false)}>查看本次手动结果</Button> : null}</div>
    {automaticRecord ? <p role="status" className="break-words rounded-md border border-border bg-muted/20 p-3 text-xs leading-5">自动缓存测试：{automaticTestStatusLabels[automaticStatus ?? automaticRecord.status]}{automaticRecord.reason ? ` · ${automaticRecord.reason}` : ""}。模型：{automaticRecord.model} · 协议：{automaticRecord.protocol}{automaticRecord.finished_at ? ` · ${new Date(automaticRecord.finished_at).toLocaleString("zh-CN")}` : ""}</p> : null}
    {error ? <p role="alert" className="break-words rounded-md border border-danger/30 bg-danger/5 px-3 py-2 text-sm text-danger">{error}</p> : null}
    {result ? <section aria-label="缓存测试结果" className="min-w-0 space-y-3 rounded-md border border-border bg-muted/20 p-3">
      <div className="flex flex-wrap items-center justify-between gap-2"><h3 className={cn("flex items-center gap-2 text-sm font-semibold", verdicts[result.verdict].tone)}><Database className="size-4" />{verdicts[result.verdict].label}</h3><span className="text-[11px] text-muted-foreground">{new Date(result.finished_at).toLocaleString("zh-CN")}</span></div>
      <p className="break-words text-xs leading-5 text-muted-foreground">{result.reason || "本次测试未能得出可靠结论。"}</p>
      <div className="grid gap-2 break-words text-xs sm:grid-cols-2"><p>请求模型：<span className="font-mono">{result.requested_model}</span></p><p>实际模型：<span className="font-mono">{result.actual_model || "未确认"}</span></p><p>协议：<span className="font-mono">{result.protocol}</span></p><p>轮次：已发送 {result.calls.length} / 计划 {result.rounds == null ? "未标注" : result.rounds} 轮{result.conversation === true ? "（连续对话模式）" : result.conversation === false ? "（独立请求）" : ""}</p><p>提示词估算：约 {result.estimated_tokens.toLocaleString("zh-CN")} tokens（粗略估算）</p></div>
      <div role="group" aria-label="总体缓存用量" className="grid grid-cols-2 gap-2 rounded border border-border p-2 text-[11px] sm:grid-cols-3 lg:grid-cols-6">{[{ label: "普通输入", value: totals?.ordinaryInput }, { label: "缓存写入", value: totals?.cacheCreation }, { label: "缓存读取", value: totals?.cacheRead }, { label: "总输入", value: totals?.totalInput }, { label: "总输出", value: totals?.output }].map((item) => <div key={item.label}><p className="text-muted-foreground">总体{item.label}</p><p className="font-mono font-medium">{tokenText(item.value ?? null)}</p></div>)}<div><p className="text-muted-foreground">总体缓存比例</p><p className="font-mono font-medium">{totals?.cacheRate == null ? "未知" : formatCacheRate(totals.cacheRead, totals.rateBase)}</p></div></div>
<div className="relative max-w-full overflow-x-auto rounded border border-border"><table className="w-full min-w-[1000px] text-left text-[11px]"><caption className="sr-only">逐轮缓存请求的普通输入、缓存写入和读取、总用量与缓存比例</caption><thead className="bg-muted/60 text-muted-foreground"><tr><th scope="col" className="px-2 py-2 font-medium">轮次</th><th scope="col" className="px-2 py-2 font-medium">HTTP / 耗时</th><th scope="col" className="px-2 py-2 font-medium">实际模型</th><th scope="col" className="px-2 py-2 font-medium">普通输入</th><th scope="col" className="px-2 py-2 font-medium">缓存写入</th><th scope="col" className="px-2 py-2 font-medium">缓存读取 / 比例</th><th scope="col" className="px-2 py-2 font-medium">总输入</th><th scope="col" className="px-2 py-2 font-medium">总输出</th><th scope="col" className="px-2 py-2 font-medium">请求 ID</th></tr></thead><tbody>{result.calls.map((call) => { const metrics = cacheCallMetrics(call); return <tr key={call.index} className="border-t border-border"><th scope="row" className="whitespace-nowrap px-2 py-2 font-normal">第 {call.index} 轮</th><td className="px-2 py-2 font-mono">{call.status_code ? `HTTP ${call.status_code}` : "失败"} · {call.duration_ms} ms{call.error ? <span className="block font-sans text-danger">{call.error}</span> : null}</td><td className="max-w-40 truncate px-2 py-2 font-mono" title={call.actual_model}>{call.actual_model || "未确认"}</td><td className="px-2 py-2 font-mono">{tokenText(metrics.ordinaryInput)}</td><td className="px-2 py-2 font-mono">{tokenText(metrics.cacheCreation)}</td><td className="px-2 py-2 font-mono">{tokenText(metrics.cacheRead)} / {metrics.cacheRate == null ? "未知" : formatCacheRate(metrics.cacheRead, metrics.rateBase)}{metrics.cacheRate != null && metrics.totalInput != null && metrics.cacheRead != null && metrics.cacheRead < metrics.totalInput ? <span className="block text-[10px] text-muted-foreground">仍 {tokenText(metrics.totalInput - metrics.cacheRead)} tokens 未读取缓存</span> : null}</td><td className="px-2 py-2 font-mono">{tokenText(metrics.totalInput)}</td><td className="px-2 py-2 font-mono">{tokenText(metrics.output)}</td><td className="max-w-40 truncate px-2 py-2 font-mono" title={call.request_id}>{call.request_id || "未返回"}</td></tr> })}</tbody></table></div>
      <p className="text-[11px] leading-5 text-muted-foreground">总体汇总包含首轮及所有已发送轮次；缓存比例 = 缓存读取 ÷ 总输入；完整分项时分母为普通输入 + 缓存写入 + 缓存读取。旧结果按已有总输入/缓存读取显示，不重复加缓存读取；缺失分项或 usage 显示“未知”，不补零。总体比例按总缓存读取/总分母计算，不对各轮百分比取平均。首次请求不保证冷缓存；未命中不证明永久不支持缓存。</p>
    </section> : null}
    <AlertDialog open={confirmOpen} onOpenChange={setConfirmOpen}><AlertDialogContent><AlertDialogHeader><AlertDialogTitle>确认发送真实缓存测试？</AlertDialogTitle><AlertDialogDescription>将向“{accountName}”的上游执行最多 {rounds} 轮连续对话，测试模型为“{model}”。每轮等待完整回复，再携带真实回复历史发送下一轮，并读取每轮真实 usage；最多按所选 {rounds} 轮产生费用。后端会读取该账号上游凭据（必要时通过管理员导出），按照账号代理直连，绕过 Sub2API 路由与用量记账。Claude 仅支持原生 Anthropic API Key，OAuth 暂不支持。凭据不会发送到浏览器。确认后关闭弹窗也会继续执行。</AlertDialogDescription></AlertDialogHeader><AlertDialogFooter><AlertDialogCancel>取消</AlertDialogCancel><Button type="button" disabled={!ready} onClick={run}>确认并发送</Button></AlertDialogFooter></AlertDialogContent></AlertDialog>
  </section>
}
