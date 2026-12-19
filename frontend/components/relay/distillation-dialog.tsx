import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { AlertTriangle, CircleHelp, Eye, Plus, RefreshCw, Save, Trash2 } from "lucide-react"
import { Alert, AlertDescription } from "@/components/ui/alert"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Switch } from "@/components/ui/switch"
import { Textarea } from "@/components/ui/textarea"
import { apiFetch } from "@/lib/api"
import {
  MAX_DISTILLATION_GROUPS,
  MAX_DISTILLATION_MIN_OUTPUT_TOKENS,
  MAX_DISTILLATION_MIN_REQUESTS,
  MIN_DISTILLATION_MIN_OUTPUT_TOKENS,
  MIN_DISTILLATION_MIN_REQUESTS,
  distillationReviewStatusLabel,
  distillationReviewStatusTone,
  formatDistillationWhitelist,
  parseDistillationWhitelist,
  type DistillationConfig,
  type DistillationConfigGroup,
  type DistillationConfigResponse,
  type DistillationObservation,
  type DistillationObservationsResponse,
  type DistillationReviewResponse,
  type DistillationScanResponse,
} from "@/lib/distillation"

export interface DistillationDialogProps {
  open: boolean
  stationID: number
  onOpenChange: (open: boolean) => void
}

type GroupDraft = {
  group_id: string
  enabled: boolean
  min_requests: string
  min_output_tokens: string
  whitelist_user_ids: string
}

type ReviewStatus = DistillationObservation["review_status"]

const DEFAULT_MIN_REQUESTS = 120
const DEFAULT_MIN_OUTPUT_TOKENS = 240_000
const MAX_GROUPS = 16
const MAX_MIN_REQUESTS = 100_000
const MAX_MIN_OUTPUT_TOKENS = 1_000_000_000

function toGroupDraft(group: DistillationConfigGroup): GroupDraft {
  return {
    group_id: String(group.group_id),
    enabled: group.enabled,
    min_requests: String(group.min_requests),
    min_output_tokens: String(group.min_output_tokens),
    whitelist_user_ids: formatDistillationWhitelist(group.whitelist_user_ids),
  }
}

function toConfigDraft(config: DistillationConfig): GroupDraft[] {
  return config.groups.map(toGroupDraft)
}

function toConfig(groups: GroupDraft[]): DistillationConfig {
  if (groups.length > MAX_GROUPS) throw new Error(`最多配置 ${MAX_GROUPS} 个分组`)
  const seen = new Set<number>()
  const parsed = groups.map((group, index) => {
    const groupID = Number(group.group_id)
    if (!Number.isSafeInteger(groupID) || groupID <= 0) throw new Error(`第 ${index + 1} 行请选择有效分组`)
    if (seen.has(groupID)) throw new Error("每个分组只能配置一次")
    seen.add(groupID)

    const minRequests = Number(group.min_requests)
    if (!Number.isSafeInteger(minRequests) || minRequests < DEFAULT_MIN_REQUESTS || minRequests > MAX_MIN_REQUESTS) {
      throw new Error(`第 ${index + 1} 行请求数阈值必须是 ${DEFAULT_MIN_REQUESTS} 到 ${MAX_MIN_REQUESTS} 的整数`)
    }
    const minOutputTokens = Number(group.min_output_tokens)
    if (!Number.isSafeInteger(minOutputTokens) || minOutputTokens < DEFAULT_MIN_OUTPUT_TOKENS || minOutputTokens > MAX_MIN_OUTPUT_TOKENS) {
      throw new Error(`第 ${index + 1} 行输出 Token 阈值必须是 ${DEFAULT_MIN_OUTPUT_TOKENS} 到 ${MAX_MIN_OUTPUT_TOKENS} 的整数`)
    }
    return {
      group_id: groupID,
      enabled: group.enabled,
      min_requests: minRequests,
      min_output_tokens: minOutputTokens,
      whitelist_user_ids: parseDistillationWhitelist(group.whitelist_user_ids),
    }
  })
  return { groups: parsed }
}

function dateTime(value: string | undefined) {
  if (!value) return "—"
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? value : date.toLocaleString("zh-CN")
}

function tokenCount(value: number) {
  return Number.isFinite(value) ? value.toLocaleString("zh-CN") : "—"
}

function ratio(numerator: number, denominator: number) {
  if (!Number.isFinite(numerator) || !Number.isFinite(denominator) || denominator <= 0) return "不可计算"
  return `${(numerator / denominator).toFixed(2)}×`
}

function percentage(numerator: number, denominator: number) {
  if (!Number.isFinite(numerator) || !Number.isFinite(denominator) || denominator <= 0) return "不可计算"
  return `${((numerator / denominator) * 100).toFixed(1)}%`
}

function statusBadge(status: ReviewStatus) {
  const tone = distillationReviewStatusTone(status)
  const style = tone === "warning"
    ? "border-warning/30 bg-warning/10 text-warning"
    : tone === "brand"
      ? "border-brand/30 bg-brand/10 text-brand"
      : "border-border bg-muted text-muted-foreground"
  return <Badge variant="outline" className={style}>{distillationReviewStatusLabel(status)}</Badge>
}

function issueMessage(issue: string) {
  switch (issue) {
    case "disabled": return "当前没有启用的观察分组。"
    case "incomplete": return "本次观察数据不完整，未能确认完整观察结果。"
    case "upstream_unavailable": return "上游日志暂不可用，本次没有形成完整观察结果。"
    case "configuration_changed": return "观察期间配置发生变化，本次结果未采用。"
    case "busy": return "已有观察任务正在进行，请稍后再试。"
    case "none": return "本次观察任务已完成。"
    case "": return "观察任务已返回。"
    default: return `观察未完成：${issue}`
  }
}

function getErrorMessage(error: unknown, fallback: string) {
  return error instanceof Error ? error.message : fallback
}

function ObservationCard({
  item,
  groupName,
  busy,
  onReview,
}: {
  item: DistillationObservation
  groupName: string
  busy: boolean
  onReview: (id: number, status: Exclude<ReviewStatus, "pending">) => void
}) {
  const windows = Array.isArray(item.evidence?.windows) ? item.evidence.windows : []
  return <article className="min-w-0 overflow-hidden rounded-lg border border-border bg-card" aria-label={`用户 ${item.user_id} 的观察记录 ${item.id}`}>
    <header className="flex min-w-0 flex-wrap items-start justify-between gap-2 border-b border-border bg-muted/20 px-3 py-3 sm:px-4">
      <div className="min-w-0 [overflow-wrap:anywhere]">
        <p className="text-sm font-semibold text-foreground">用户 <span className="font-mono">#{item.user_id}</span></p>
        <p className="mt-1 text-[11px] leading-4 text-muted-foreground">分组：<span className="break-words">{groupName}</span> · 记录时间：{dateTime(item.created_at)}</p>
        <p className="mt-1 text-[11px] leading-4 text-muted-foreground">观察区间：{dateTime(item.window_start)} 至 {dateTime(item.window_end)}</p>
      </div>
      <div className="flex max-w-full flex-wrap items-center gap-2">{statusBadge(item.review_status)}</div>
    </header>
    <div className="space-y-2 p-3 sm:p-4">
      <p className="text-[11px] leading-5 text-muted-foreground">候选阈值：总请求 ≥ {tokenCount(item.evidence?.min_requests ?? 0)}，总输出 Token ≥ {tokenCount(item.evidence?.min_output_tokens ?? 0)}。此记录是观察信号，不是用途认定。</p>
      {windows.length ? <div className="grid min-w-0 gap-2 @[640px]:grid-cols-2">
        {windows.map((window, index) => <section key={`${window.start}-${index}`} className="min-w-0 rounded-md border border-border bg-muted/15 p-2.5 [overflow-wrap:anywhere]">
          <h4 className="text-xs font-semibold">第 {index + 1} 个 15 分钟窗口</h4>
          <p className="mt-1 text-[10px] leading-4 text-muted-foreground">{dateTime(window.start)} 至 {dateTime(window.end)}</p>
          <dl className="mt-2 grid grid-cols-2 gap-x-2 gap-y-1 text-[10px] leading-4">
            <dt className="text-muted-foreground">请求数</dt><dd className="text-right font-mono tabular-nums">{tokenCount(window.requests)}</dd>
            <dt className="text-muted-foreground">活跃分钟</dt><dd className="text-right font-mono tabular-nums">{tokenCount(window.active_minutes)}</dd>
            <dt className="text-muted-foreground">输入 Token（含缓存）</dt><dd className="text-right font-mono tabular-nums">{tokenCount(window.input_tokens + window.cache_read_tokens)}</dd>
            <dt className="text-muted-foreground">输出 Token</dt><dd className="text-right font-mono tabular-nums">{tokenCount(window.output_tokens)}</dd>
            <dt className="text-muted-foreground">缓存读取 Token</dt><dd className="text-right font-mono tabular-nums">{tokenCount(window.cache_read_tokens)}</dd>
            <dt className="text-muted-foreground">输出 / 输入（含缓存）</dt><dd className="text-right font-mono tabular-nums">{ratio(window.output_tokens, window.input_tokens + window.cache_read_tokens)}</dd>
            <dt className="text-muted-foreground">缓存读取 / 输入（含缓存）</dt><dd className="text-right font-mono tabular-nums">{percentage(window.cache_read_tokens, window.input_tokens + window.cache_read_tokens)}</dd>
          </dl>
        </section>)}
      </div> : <p className="text-xs text-warning">证据窗口数据缺失，不能据此判断用途。</p>}
      {item.review_status === "pending" ? <div className="flex flex-col gap-2 border-t border-border pt-3 sm:flex-row sm:justify-end">
        <Button type="button" variant="outline" size="sm" disabled={busy} onClick={() => onReview(item.id, "dismissed")}>标记正常业务</Button>
        <Button type="button" size="sm" disabled={busy} onClick={() => onReview(item.id, "reviewed")}>已人工复核</Button>
      </div> : null}
    </div>
  </article>
}

/** Session-local observer only: it never changes upstream account/request state. */
export function DistillationDialog({ open, stationID, onOpenChange }: DistillationDialogProps) {
  const [configResponse, setConfigResponse] = useState<DistillationConfigResponse | null>(null)
  const [draft, setDraft] = useState<GroupDraft[] | null>(null)
  const [configLoading, setConfigLoading] = useState(false)
  const [configLoadFailed, setConfigLoadFailed] = useState(false)
  const [configBusy, setConfigBusy] = useState(false)
  const [configError, setConfigError] = useState("")
  const [observations, setObservations] = useState<DistillationObservation[] | null>(null)
  const [observationsFilter, setObservationsFilter] = useState("all")
  const [hasMore, setHasMore] = useState(false)
  const [observationsLoading, setObservationsLoading] = useState(false)
  const [observationsError, setObservationsError] = useState("")
  const [groupFilter, setGroupFilter] = useState("all")
  const [scanBusy, setScanBusy] = useState(false)
  const [scanResult, setScanResult] = useState<DistillationScanResponse | null>(null)
  const [scanError, setScanError] = useState("")
  const [reviewBusyID, setReviewBusyID] = useState<number | null>(null)
  const mountedRef = useRef(false)
  const observationsRequestRef = useRef(0)
  const configRequestRef = useRef(0)
  const scanRequestRef = useRef(0)
  const reviewRequestRef = useRef(0)
  const stationGenerationRef = useRef(0)
  const configBusyRef = useRef(false)
  const scanBusyRef = useRef(false)
  const reviewBusyRef = useRef(false)
  const groupFilterRef = useRef("all")

  const isMounted = useCallback(() => mountedRef.current, [])

  const loadConfig = useCallback(async () => {
    if (!open || !mountedRef.current) return
    const requestID = ++configRequestRef.current
    const generation = stationGenerationRef.current
    setConfigLoading(true)
    setConfigLoadFailed(false)
    setConfigError("")
    try {
      const response = await apiFetch<DistillationConfigResponse>(`/relay-stations/${stationID}/distillation-config`)
      if (!isMounted() || requestID !== configRequestRef.current || generation !== stationGenerationRef.current) return
      if (!response?.config || !Array.isArray(response.config.groups) || !Array.isArray(response.groups) || response.enforcement_available !== false) {
        throw new Error("观察配置响应格式无效")
      }
      setConfigResponse(response)
      setDraft(toConfigDraft(response.config))
    } catch (error) {
      if (isMounted() && requestID === configRequestRef.current && generation === stationGenerationRef.current) {
        setConfigLoadFailed(true)
        setConfigError(getErrorMessage(error, "读取观察配置失败"))
      }
    } finally {
      if (isMounted() && requestID === configRequestRef.current && generation === stationGenerationRef.current) setConfigLoading(false)
    }
  }, [isMounted, open, stationID])

  const loadObservations = useCallback(async (groupID: string, preserveError = false) => {
    if (!open || !mountedRef.current || reviewBusyRef.current) return
    const requestID = ++observationsRequestRef.current
    const generation = stationGenerationRef.current
    setObservationsLoading(true)
    if (!preserveError) setObservationsError("")
    const query = new URLSearchParams({ limit: "100" })
    if (groupID !== "all") query.set("group_id", groupID)
    try {
      const response = await apiFetch<DistillationObservationsResponse>(`/relay-stations/${stationID}/distillation-observations?${query.toString()}`)
      if (!isMounted() || requestID !== observationsRequestRef.current || generation !== stationGenerationRef.current) return
      if (!Array.isArray(response?.items) || typeof response.has_more !== "boolean" || response.enforcement_available !== false) throw new Error("观察记录响应格式无效")
      setObservations(response.items)
      setObservationsFilter(groupID)
      setHasMore(response.has_more === true)
      setObservationsError("")
    } catch (error) {
      if (isMounted() && requestID === observationsRequestRef.current && generation === stationGenerationRef.current) {
        setObservationsError(getErrorMessage(error, "读取观察记录失败"))
      }
    } finally {
      if (isMounted() && requestID === observationsRequestRef.current && generation === stationGenerationRef.current) setObservationsLoading(false)
    }
  }, [isMounted, open, stationID])

  useEffect(() => {
    if (!open) return
    mountedRef.current = true
    configBusyRef.current = false
    scanBusyRef.current = false
    reviewBusyRef.current = false
    groupFilterRef.current = "all"
    setConfigResponse(null)
    setDraft(null)
    setConfigBusy(false)
    setConfigError("")
    setConfigLoading(false)
    setObservationsLoading(false)
    setScanBusy(false)
    setReviewBusyID(null)
    setGroupFilter("all")
    setHasMore(false)
    stationGenerationRef.current += 1
    setConfigLoadFailed(false)
    setObservations(null)
    setObservationsFilter("all")
    setObservationsError("")
    setScanResult(null)
    setScanError("")
    void loadConfig()
    void loadObservations("all")
    return () => {
      mountedRef.current = false
      configRequestRef.current += 1
      observationsRequestRef.current += 1
      scanRequestRef.current += 1
      reviewRequestRef.current += 1
    }
  }, [loadConfig, loadObservations, open, stationID])

  const groupsByID = useMemo(() => new Map((configResponse?.groups ?? []).map((group) => [group.id, group.name])), [configResponse?.groups])
  const availableGroupOptions = useMemo(() => {
    const known = new Set((configResponse?.groups ?? []).map((group) => group.id))
    const configured = (draft ?? []).map((group) => Number(group.group_id)).filter((id) => Number.isSafeInteger(id) && id > 0 && !known.has(id))
    return [...(configResponse?.groups ?? []), ...Array.from(new Set(configured), (id) => ({ id, name: `分组 #${id}（当前配置）` }))]
  }, [configResponse?.groups, draft])

  function updateGroup(index: number, patch: Partial<GroupDraft>) {
    setDraft((current) => current?.map((group, row) => row === index ? { ...group, ...patch } : group) ?? null)
    setConfigError("")
  }

  function addGroup() {
    if (!draft || draft.length >= MAX_GROUPS) return
    const used = new Set(draft.map((group) => Number(group.group_id)))
    const next = availableGroupOptions.find((group) => !used.has(group.id))
    setDraft([...draft, {
      group_id: next ? String(next.id) : "",
      enabled: true,
      min_requests: String(DEFAULT_MIN_REQUESTS),
      min_output_tokens: String(DEFAULT_MIN_OUTPUT_TOKENS),
      whitelist_user_ids: "",
    }])
    setConfigError("")
  }

  async function saveConfig() {
    if (!draft || configBusyRef.current || !open || !mountedRef.current) return
    let config: DistillationConfig
    try {
      config = toConfig(draft)
    } catch (error) {
      setConfigError(getErrorMessage(error, "观察配置无效"))
      return
    }
    const requestID = ++configRequestRef.current
    const generation = stationGenerationRef.current
    configBusyRef.current = true
    setConfigBusy(true)
    setConfigError("")
    try {
      const response = await apiFetch<DistillationConfigResponse>(`/relay-stations/${stationID}/distillation-config`, {
        method: "PUT",
        body: JSON.stringify(config),
      })
      if (!isMounted() || requestID !== configRequestRef.current || generation !== stationGenerationRef.current) return
      if (!response?.config || !Array.isArray(response.config.groups) || !Array.isArray(response.groups) || response.enforcement_available !== false) {
        throw new Error("保存响应格式无效")
      }
      setConfigResponse(response)
      setDraft(toConfigDraft(response.config))
    } catch (error) {
      if (isMounted() && requestID === configRequestRef.current && generation === stationGenerationRef.current) setConfigError(getErrorMessage(error, "保存观察配置失败；草稿已保留"))
    } finally {
      if (isMounted() && requestID === configRequestRef.current && generation === stationGenerationRef.current) {
        configBusyRef.current = false
        setConfigBusy(false)
      }
    }
  }

  async function refreshObservations() {
    await loadObservations(groupFilterRef.current)
  }

  async function runScan() {
    if (scanBusyRef.current || reviewBusyRef.current || !open || !mountedRef.current) return
    const generation = stationGenerationRef.current
    scanBusyRef.current = true
    setScanBusy(true)
    setScanError("")
    setScanResult(null)
    const requestID = ++scanRequestRef.current
    try {
      const response = await apiFetch<DistillationScanResponse>(`/relay-stations/${stationID}/distillation-scan`, {
        method: "POST",
        body: JSON.stringify({}),
      })
      if (!isMounted() || requestID !== scanRequestRef.current || generation !== stationGenerationRef.current) return
      if (typeof response?.complete !== "boolean" || typeof response.issue !== "string" || !Number.isSafeInteger(response.recorded) || response.recorded < 0 || typeof response.window_start !== "string" || typeof response.window_end !== "string") {
        throw new Error("立即观察响应格式无效")
      }
      setScanResult(response)
      await loadObservations(groupFilterRef.current)
    } catch (error) {
      if (isMounted() && requestID === scanRequestRef.current && generation === stationGenerationRef.current) setScanError(getErrorMessage(error, "立即观察失败"))
    } finally {
      if (isMounted() && requestID === scanRequestRef.current && generation === stationGenerationRef.current) {
        scanBusyRef.current = false
        setScanBusy(false)
      }
    }
  }

  async function reviewObservation(id: number, status: Exclude<ReviewStatus, "pending">) {
    if (reviewBusyRef.current || scanBusyRef.current || !open || !mountedRef.current || !observations?.some((item) => item.id === id && item.review_status === "pending")) return
    const generation = stationGenerationRef.current
    reviewBusyRef.current = true
    observationsRequestRef.current += 1
    setObservationsLoading(true)
    setReviewBusyID(id)
    const requestID = ++reviewRequestRef.current
    try {
      const response = await apiFetch<DistillationReviewResponse>(`/relay-stations/${stationID}/distillation-observations/${id}/review`, {
        method: "PUT",
        body: JSON.stringify({ status, expected_status: "pending" }),
      })
      if (!isMounted() || requestID !== reviewRequestRef.current || generation !== stationGenerationRef.current) return
      if (!response?.item || response.item.id !== id || response.item.review_status !== status || !["pending", "dismissed", "reviewed"].includes(response.item.review_status)) throw new Error("复核响应格式无效")
      setObservations((current) => current?.map((item) => item.id === id ? response.item : item) ?? null)
      setObservationsError("")
    } catch (error) {
      if (isMounted() && requestID === reviewRequestRef.current && generation === stationGenerationRef.current) setObservationsError(getErrorMessage(error, "更新复核状态失败"))
    } finally {
      if (isMounted() && requestID === reviewRequestRef.current && generation === stationGenerationRef.current) {
        reviewBusyRef.current = false
        setReviewBusyID(null)
        setObservationsLoading(false)
      }
    }
  }

  const groupLabel = (id: number) => groupsByID.get(id) ?? `分组 #${id}`
  const visibleItems = observations ?? []
  const showingPreviousFilter = observationsFilter !== groupFilter && observationsError !== "" && observations !== null
  const showObservationList = observationsFilter === groupFilter || showingPreviousFilter
  const configDisabled = configLoading || configBusy || draft === null

  return <Dialog open={open} onOpenChange={onOpenChange}>
    <DialogContent className="flex max-h-[calc(100dvh-1rem)] w-[calc(100vw-1rem)] min-w-0 flex-col gap-0 overflow-hidden p-0 sm:max-w-[960px]">
      <DialogHeader className="shrink-0 border-b border-border px-4 py-4 pr-12 text-left sm:px-6">
        <DialogTitle className="flex items-center gap-2 text-base"><Eye className="size-4 text-brand" />蒸馏观察</DialogTitle>
        <DialogDescription className="text-xs leading-5">按分组保存本地观察阈值，并查看候选记录进行人工复核；此界面不拦截请求、不自动处置。</DialogDescription>
      </DialogHeader>
      <DialogBody className="@container min-w-0 space-y-4 px-3 py-3 sm:px-5 sm:py-4">
        <Alert className="border-warning/30 bg-warning/5 text-foreground">
          <CircleHelp className="text-warning" />
          <AlertDescription className="min-w-0 space-y-1 text-[11px] leading-5">
            <p className="font-semibold text-warning">观察阈值不是识别训练用途的证明</p>
            <p>候选规则：两个相邻 15 分钟窗口的每一窗均活跃至少 12 分钟、输出/总输入（含缓存输入）≥ 4、缓存读取/总输入 ≤ 10%，并同时满足所配置的分组请求数和输出 Token 阈值。扫描窗口截止于当前时间减 5 分钟后向下取 15 分钟整点，以等待日志落定。</p>
            <p>正常的批量翻译、自动化编程、高并发等业务也可能命中。配置仅保存在本地，不改变上游；复核只更新记录状态，不会影响请求。</p>
          </AlertDescription>
        </Alert>

        <section className="min-w-0 space-y-3 rounded-lg border border-border p-3 sm:p-4">
          <div className="flex flex-wrap items-start justify-between gap-2">
            <div className="min-w-0"><h3 className="text-sm font-semibold">分组观察配置</h3><p className="mt-1 text-[11px] leading-4 text-muted-foreground">最多 16 组；白名单仅针对所属分组，用户 ID 用逗号或空格分隔。</p></div>
            <Button type="button" variant="outline" size="sm" className="h-8 shrink-0 gap-1" disabled={!draft || draft.length >= MAX_GROUPS || configLoading || configBusy} onClick={addGroup}><Plus className="size-3.5" />新增分组</Button>
          </div>
          {configLoading && !configResponse ? <div className="flex min-h-16 items-center gap-2 text-xs text-muted-foreground"><RefreshCw className="size-3.5 animate-spin" />正在读取观察配置…</div> : null}
          {configError ? <Alert variant="destructive"><AlertTriangle /><AlertDescription className="flex min-w-0 flex-wrap items-center justify-between gap-2"><span className="min-w-0 [overflow-wrap:anywhere]">{configError}</span>{configLoadFailed ? <Button type="button" size="sm" variant="outline" disabled={configLoading || configBusy} onClick={() => void loadConfig()}>{configLoading ? "读取中…" : "重试读取配置"}</Button> : null}</AlertDescription></Alert> : null}
          {!configLoading && !configError && draft?.length === 0 ? <p className="rounded-md border border-dashed border-border px-3 py-5 text-center text-xs text-muted-foreground">尚未配置观察分组。空配置不会扫描分组。</p> : null}
          <div className="space-y-3">
            {draft?.map((group, index) => <article key={`group-${index}`} className="min-w-0 space-y-3 rounded-md border border-border bg-muted/10 p-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-3 gap-y-2">
                  <div className="min-w-0 flex-1 basis-44 space-y-1"><Label htmlFor={`distillation-group-${index}`} className="text-[11px]">观察分组（上游分组 ID）</Label><Select value={group.group_id || "unselected"} onValueChange={(value) => updateGroup(index, { group_id: value === "unselected" ? "" : value })} disabled={configDisabled}><SelectTrigger id={`distillation-group-${index}`} className="h-9 w-full min-w-0 max-w-full whitespace-normal text-xs"><SelectValue className="min-w-0 whitespace-normal break-words text-left" placeholder="选择分组" /></SelectTrigger><SelectContent><SelectItem value="unselected">请选择分组</SelectItem>{availableGroupOptions.map((option) => <SelectItem key={option.id} value={String(option.id)} className="whitespace-normal break-words">{option.name}（ID {option.id}）</SelectItem>)}</SelectContent></Select></div>
                  <label className="flex items-center gap-2 pt-4 text-xs"><Switch checked={group.enabled} onCheckedChange={(enabled) => updateGroup(index, { enabled })} disabled={configDisabled} /><span>启用观察</span></label>
                </div>
                <Button type="button" variant="ghost" size="icon" className="size-9 shrink-0 text-muted-foreground hover:text-destructive" aria-label={`移除第 ${index + 1} 个观察分组`} disabled={configBusy || configLoading} onClick={() => { setDraft((current) => current?.filter((_, row) => row !== index) ?? null); setConfigError("") }}><Trash2 className="size-4" /></Button>
              </div>
              <div className="grid min-w-0 gap-2 @[560px]:grid-cols-2">
                <div className="min-w-0 space-y-1"><Label htmlFor={`distillation-requests-${index}`} className="text-[11px]">请求数阈值</Label><Input id={`distillation-requests-${index}`} inputMode="numeric" value={group.min_requests} onChange={(event) => updateGroup(index, { min_requests: event.target.value })} disabled={configDisabled} className="h-9 min-w-0 font-mono text-xs" aria-label="最少请求数" /><p className="text-[10px] leading-4 text-muted-foreground">120–100,000；新增默认 120</p></div>
                <div className="min-w-0 space-y-1"><Label htmlFor={`distillation-output-${index}`} className="text-[11px]">输出 Token 阈值</Label><Input id={`distillation-output-${index}`} inputMode="numeric" value={group.min_output_tokens} onChange={(event) => updateGroup(index, { min_output_tokens: event.target.value })} disabled={configDisabled} className="h-9 min-w-0 font-mono text-xs" aria-label="最少输出 Token" /><p className="text-[10px] leading-4 text-muted-foreground">240,000–1,000,000,000；新增默认 240,000</p></div>
              </div>
              <div className="min-w-0 space-y-1"><Label htmlFor={`distillation-whitelist-${index}`} className="text-[11px]">本组白名单用户 ID</Label><Textarea id={`distillation-whitelist-${index}`} value={group.whitelist_user_ids} onChange={(event) => updateGroup(index, { whitelist_user_ids: event.target.value })} disabled={configDisabled} placeholder="例如：12, 34 56" className="min-h-16 min-w-0 resize-y text-xs [overflow-wrap:anywhere]" aria-label="白名单用户 ID" /><p className="text-[10px] leading-4 text-muted-foreground">最多 1000 个安全正整数；重复项保存时去重。</p></div>
            </article>)}
          </div>
          <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border pt-3">
            <p className="text-[10px] leading-4 text-muted-foreground">保存的是本站本地观察配置，不会修改上游设置。</p>
            <Button type="button" size="sm" className="h-9 gap-1.5" disabled={configDisabled} onClick={() => void saveConfig()}><Save className="size-3.5" />{configBusy ? "保存中…" : "保存本地配置"}</Button>
          </div>
        </section>

        <section className="min-w-0 space-y-3 rounded-lg border border-border p-3 sm:p-4">
          <div className="flex min-w-0 flex-col items-stretch gap-3 @[720px]:flex-row @[720px]:items-start @[720px]:justify-between">
            <div className="min-w-0"><h3 className="text-sm font-semibold">观察记录与人工复核</h3><p className="mt-1 text-[11px] leading-4 text-muted-foreground">读取记录不会触发扫描；手动观察和刷新记录是两个独立操作。</p></div>
            <div className="flex max-w-full flex-wrap items-center gap-2 @[720px]:justify-end">
              <Select value={groupFilter} onValueChange={(value) => { groupFilterRef.current = value; setGroupFilter(value); void loadObservations(value) }} disabled={scanBusy || reviewBusyID !== null}><SelectTrigger className="h-9 w-[min(14rem,calc(100vw-2rem))] max-w-full whitespace-normal text-xs" aria-label="按分组筛选观察记录"><SelectValue className="min-w-0 whitespace-normal break-words text-left" /></SelectTrigger><SelectContent><SelectItem value="all">全部分组</SelectItem>{availableGroupOptions.map((group) => <SelectItem key={group.id} value={String(group.id)} className="whitespace-normal break-words">{group.name}</SelectItem>)}</SelectContent></Select>
              <Button type="button" variant="outline" size="sm" className="h-9 gap-1" disabled={observationsLoading || scanBusy || reviewBusyID !== null} onClick={() => void refreshObservations()}><RefreshCw className={`size-3.5 ${observationsLoading ? "animate-spin" : ""}`} />刷新记录</Button>
              <Button type="button" size="sm" className="h-9 gap-1" disabled={scanBusy || reviewBusyID !== null || configLoading || !configResponse} onClick={() => void runScan()}><Eye className={`size-3.5 ${scanBusy ? "animate-pulse" : ""}`} />{scanBusy ? "观察中…" : "立即观察"}</Button>
            </div>
          </div>
          {observationsError ? <Alert variant="destructive"><AlertTriangle /><AlertDescription>{observationsError}；保留此前已读记录（如有）。{showingPreviousFilter ? ` 下方仍显示上一筛选「${observationsFilter === "all" ? "全部分组" : groupLabel(Number(observationsFilter))}」的旧记录，不代表当前筛选结果。` : ""}</AlertDescription></Alert> : null}
          {scanError ? <Alert variant="destructive"><AlertTriangle /><AlertDescription>{scanError}</AlertDescription></Alert> : null}
          {scanResult ? <Alert className={scanResult.complete ? "border-brand/30 bg-brand/5" : "border-warning/30 bg-warning/5"}><Eye /><AlertDescription className="text-xs leading-5">{issueMessage(scanResult.issue)}{scanResult.complete ? ` 新增或确认 ${scanResult.recorded} 条记录，窗口 ${dateTime(scanResult.window_start)} 至 ${dateTime(scanResult.window_end)}。` : " 不完整结果不会证明没有风险。"}{scanResult.reused ? "（复用已有完整观察结果）" : ""}</AlertDescription></Alert> : null}
          {observationsLoading && (observations === null || observationsFilter !== groupFilter) ? <div className="flex min-h-24 items-center justify-center gap-2 text-xs text-muted-foreground"><RefreshCw className="size-3.5 animate-spin" />正在读取观察记录…</div> : null}
          {!observationsLoading && observations === null && !observationsError ? <p className="rounded-md border border-dashed border-border px-3 py-5 text-center text-xs text-muted-foreground">尚无可显示的观察记录；空白不代表没有风险。</p> : null}
          {showObservationList && observations !== null && visibleItems.length === 0 ? <p className="rounded-md border border-dashed border-border px-3 py-5 text-center text-xs text-muted-foreground">{showingPreviousFilter ? "上一筛选没有可显示记录。" : "当前筛选下没有可显示的观察记录；"}这不代表没有风险。</p> : null}
          {showObservationList && visibleItems.length > 0 ? <div className="space-y-2">{visibleItems.map((item) => <ObservationCard key={item.id} item={item} groupName={groupLabel(item.group_id)} busy={reviewBusyID !== null} onReview={(id, status) => void reviewObservation(id, status)} />)}</div> : null}
          {showObservationList && hasMore ? <p className="text-[10px] leading-4 text-muted-foreground">{showingPreviousFilter ? "上一筛选结果" : "当前筛选结果"}目前显示最近 100 条；还有更多记录，请先按分组筛选缩小范围。</p> : null}
        </section>
      </DialogBody>
      <DialogFooter className="shrink-0 border-t border-border px-4 py-3 sm:px-6"><Button type="button" variant="outline" onClick={() => onOpenChange(false)}>关闭</Button></DialogFooter>
    </DialogContent>
  </Dialog>
}
