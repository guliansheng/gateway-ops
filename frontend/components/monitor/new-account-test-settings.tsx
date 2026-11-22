"use client"

import { useEffect, useId, useRef, useState } from "react"
import { AlertTriangle, Loader2, RefreshCw, Save, Settings2 } from "lucide-react"
import { AlertDialog, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from "@/components/ui/alert-dialog"
import { Button } from "@/components/ui/button"
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Switch } from "@/components/ui/switch"
import { degradationControlClassName } from "@/components/monitor/degradation-model-select"
import { apiFetch } from "@/lib/api"
import { defaultNewAccountTestSettings, newAccountTestProtocols, newAccountTestSettingsPayload, newAccountTestTypeLabels, newAccountTestTypes, normalizeNewAccountTestSettings, validNewAccountTestSettings, type NewAccountTestProfile, type NewAccountTestProtocol, type NewAccountTestSettings, type NewAccountTestSettingsInput, type NewAccountTestType } from "@/lib/new-account-tests"

const qualityLabel = "新增账号自动执行一次降智检测"
const cacheLabel = "新增账号自动执行缓存测试"
const protocolLabels: Record<NewAccountTestProtocol, string> = { auto: "按账号类型自动选择", chat: "Chat Completions", responses: "Responses", anthropic: "Anthropic Messages" }

function ProfileProtocolSelect({ type, feature, value, onChange }: { type: NewAccountTestType; feature: "降智" | "缓存"; value: string; onChange: (protocol: NewAccountTestProtocol) => void }) {
  const label = `${newAccountTestTypeLabels[type].short} ${feature}请求协议`
  return <label className="flex min-w-0 flex-col gap-2 text-xs font-medium">{label}<select className={degradationControlClassName} aria-label={label} value={value} onChange={(event) => onChange(event.target.value as NewAccountTestProtocol)}>{newAccountTestProtocols(type).map((protocol) => <option key={protocol} value={protocol}>{protocolLabels[protocol]}</option>)}</select></label>
}

function QualityProfileFields({ type, value, update }: { type: NewAccountTestType; value: NewAccountTestProfile["degradation"]; update: (patch: Partial<NewAccountTestProfile["degradation"]>) => void }) {
  const id = useId()
  const name = newAccountTestTypeLabels[type].short
  return <div className="grid min-w-0 gap-4 sm:grid-cols-2" aria-label={`${name} 一次性降智参数`}>
    <label className="flex min-w-0 flex-col gap-2 text-xs font-medium">{name} 降智调用模型<Input className={degradationControlClassName} aria-label={`${name} 降智调用模型`} value={value.model} maxLength={256} placeholder="填写该类型账号应支持的完整模型名称" onChange={(event) => update({ model: event.target.value })} /></label>
    <label className="flex min-w-0 flex-col gap-2 text-xs font-medium">{name} 降智评审模型<Input className={degradationControlClassName} aria-label={`${name} 降智评审模型`} value={value.judge_model} maxLength={256} placeholder="留空使用上述调用模型" onChange={(event) => update({ judge_model: event.target.value })} /></label>
    <label className="flex min-w-0 flex-col gap-2 text-xs font-medium">{name} 降智测试方式<select className={degradationControlClassName} aria-label={`${name} 降智测试方式`} value={value.method} onChange={(event) => update({ method: event.target.value as typeof value.method })}><option value="pelican">鹈鹕测试</option><option value="candy">糖果测试</option><option value="both">鹈鹕和糖果测试</option></select></label>
    <label className="flex min-w-0 flex-col gap-2 text-xs font-medium">{name} 降智思考强度<select className={degradationControlClassName} aria-label={`${name} 降智思考强度`} value={value.effort} onChange={(event) => update({ effort: event.target.value as typeof value.effort })}><option value="none">模型默认值</option><option value="low">低</option><option value="medium">中</option><option value="high">高</option></select></label>
    <ProfileProtocolSelect type={type} feature="降智" value={value.protocol} onChange={(protocol) => update({ protocol })} />
    <label className="flex min-w-0 flex-col gap-2 text-xs font-medium">{name} 降智历史保留条数<Input className={degradationControlClassName} aria-label={`${name} 降智历史保留条数`} type="number" min={1} max={1000} step={1} value={value.history_limit} onChange={(event) => update({ history_limit: Number(event.target.value) })} /></label>
    <div className="flex min-w-0 items-center justify-between gap-3 rounded-md border border-border p-3 sm:col-span-2"><label htmlFor={`${id}-disable-degraded`} className="min-w-0 text-xs leading-5">明确判定降智后关闭该账号调度（默认关闭）<span className="block text-muted-foreground">已跳过、失败或待确认不关闭账号。</span></label><Switch id={`${id}-disable-degraded`} aria-label={`${name} 自动降智后关闭账号`} checked={value.disable_on_degraded} onCheckedChange={(disable_on_degraded) => update({ disable_on_degraded })} /></div>
  </div>
}

function CacheProfileFields({ type, value, update }: { type: NewAccountTestType; value: NewAccountTestProfile["cache"]; update: (patch: Partial<NewAccountTestProfile["cache"]>) => void }) {
  const name = newAccountTestTypeLabels[type].short
  return <div className="grid min-w-0 gap-4 sm:grid-cols-2" aria-label={`${name} 一次性缓存参数`}>
    <label className="flex min-w-0 flex-col gap-2 text-xs font-medium">{name} 缓存测试模型<Input className={degradationControlClassName} aria-label={`${name} 缓存测试模型`} value={value.model} maxLength={256} placeholder="独立填写该类型的缓存测试模型" onChange={(event) => update({ model: event.target.value })} /></label>
    <ProfileProtocolSelect type={type} feature="缓存" value={value.protocol} onChange={(protocol) => update({ protocol })} />
    <label className="flex min-w-0 flex-col gap-2 text-xs font-medium">{name} 缓存连续对话轮数<select className={degradationControlClassName} aria-label={`${name} 缓存连续对话轮数`} value={String(value.rounds)} onChange={(event) => update({ rounds: Number(event.target.value) })}>{[3, 4, 5].map((rounds) => <option key={rounds} value={String(rounds)}>{rounds} 轮</option>)}</select></label>
  </div>
}

export function NewAccountTestSettingsButton({ stationID, disabled = false }: { stationID: number; disabled?: boolean }) {
  const id = useId()
  const [open, setOpen] = useState(false)
  const [config, setConfig] = useState(defaultNewAccountTestSettings)
  const [loading, setLoading] = useState(false)
  const [loadedEndpoint, setLoadedEndpoint] = useState("")
  const [saving, setSaving] = useState(false)
  const [dirty, setDirty] = useState(false)
  const [error, setError] = useState("")
  const [message, setMessage] = useState("")
  const [version, setVersion] = useState(0)
  const [confirmOpen, setConfirmOpen] = useState(false)
  const controller = useRef<AbortController | null>(null)
  const mutation = useRef(false)
  const endpoint = `/relay-stations/${stationID}/new-account-tests`
  const loaded = loadedEndpoint === endpoint

  useEffect(() => {
    if (!open) return
    const abort = new AbortController()
    controller.current = abort
    mutation.current = false
    setLoading(true); setLoadedEndpoint(""); setSaving(false); setDirty(false); setError(""); setMessage(""); setConfirmOpen(false)
    void apiFetch<NewAccountTestSettingsInput>(endpoint, { signal: abort.signal }).then((value) => {
      if (abort.signal.aborted) return
      setConfig(normalizeNewAccountTestSettings(value)); setLoadedEndpoint(endpoint)
    }).catch((requestError: unknown) => {
      if (!abort.signal.aborted) setError(requestError instanceof Error ? requestError.message : "自动测试设置读取失败")
    }).finally(() => { if (!abort.signal.aborted) setLoading(false) })
    return () => abort.abort()
  }, [open, endpoint, version])

  function update(patch: Partial<NewAccountTestSettings>) {
    setConfig((current) => ({ ...current, ...patch })); setDirty(true); setMessage(""); setError("")
  }
  function updateProfile(type: NewAccountTestType, patch: Partial<NewAccountTestProfile>) {
    setConfig((current) => ({ ...current, profiles: { ...current.profiles, [type]: { ...current.profiles[type], ...patch } } })); setDirty(true); setMessage(""); setError("")
  }
  const valid = validNewAccountTestSettings(config)
  const canSave = loaded && !loading && !saving && dirty && valid
  const selectedQualityTypes = newAccountTestTypes.filter((type) => config.profiles[type].degradation_enabled)
  const selectedCacheTypes = newAccountTestTypes.filter((type) => config.profiles[type].cache_enabled)

  async function save() {
    const signal = controller.current?.signal
    if (!canSave || !signal || signal.aborted || mutation.current) return
    mutation.current = true
    setConfirmOpen(false); setSaving(true); setError(""); setMessage("")
    try {
      const body = newAccountTestSettingsPayload(config)
      const saved = await apiFetch<NewAccountTestSettingsInput>(endpoint, { method: "PUT", body: JSON.stringify(body), signal })
      if (!signal.aborted) { setConfig(normalizeNewAccountTestSettings(saved)); setDirty(false); setMessage("自动测试设置已保存，仅作用于后续新增账号") }
    } catch (requestError) {
      if (!signal.aborted) setError(requestError instanceof Error ? requestError.message : "自动测试设置保存失败")
    } finally { if (!signal.aborted) { mutation.current = false; setSaving(false) } }
  }

  return <>
    <Button type="button" variant="outline" size="sm" className="h-9 gap-1.5" disabled={disabled} onClick={() => setOpen(true)}><Settings2 className="size-3.5" />新增账号自动测试</Button>
    <Dialog open={open} onOpenChange={(next) => { if (!saving) { setOpen(next); if (!next) setConfirmOpen(false) } }}>
      {open ? <DialogContent className="flex max-h-[calc(100dvh-2rem)] flex-col gap-0 overflow-hidden p-0 sm:max-w-3xl">
        <DialogHeader className="shrink-0 border-b border-border px-4 py-4 text-left sm:px-6"><DialogTitle>新增账号自动测试</DialogTitle><DialogDescription>当前中转站独立设置。仅授权后续首次识别的新账号各执行一次，不追溯已有账号、不修改手动降智检测配置。</DialogDescription></DialogHeader>
        <DialogBody className="min-w-0 space-y-4 px-4 py-4 sm:px-6">
          {loading ? <p role="status" className="flex items-center gap-2 py-6 text-sm text-muted-foreground"><Loader2 className="size-4 animate-spin" />正在读取自动测试设置</p> : null}
          {error ? <div role="alert" className="flex flex-wrap items-center gap-2 text-sm text-danger">{error}{!loaded ? <Button type="button" variant="ghost" size="sm" onClick={() => setVersion((current) => current + 1)}><RefreshCw className="mr-1 size-3" />重试读取设置</Button> : null}</div> : null}
          {loaded ? <>
            <div className="rounded-md border border-warning/30 bg-warning/5 p-3 text-xs leading-5 text-muted-foreground"><p className="flex items-center gap-2 font-medium text-warning"><AlertTriangle className="size-4 shrink-0" />开启即授权后续新账号自动产生真实模型调用和费用</p><p className="mt-1">降智与缓存两个开关及其账号类型互不依赖。保存不会立即测试已有账号；首次完整同步只建立基线。关闭后不再启动尚未执行的对应自动任务，已经开始的调用不会因此取消。</p></div>
            <fieldset disabled={saving} className="min-w-0 space-y-4">
              <section className="min-w-0 space-y-4 rounded-md border border-border p-3 sm:p-4" aria-label="新增账号降智设置">
                <div className="flex items-center justify-between gap-4"><label htmlFor={`${id}-quality-enabled`} className="min-w-0 text-sm font-semibold">{qualityLabel}</label><Switch id={`${id}-quality-enabled`} aria-label={qualityLabel} checked={config.degradation_enabled} onCheckedChange={(degradation_enabled) => update({ degradation_enabled })} /></div>
                <p className="text-xs leading-5 text-muted-foreground">每个符合所选类型的新账号仅执行一次所选降智项目，不会持续执行。账号未配置指定调用模型或评审模型时，持久记录为已跳过，不判定失败或降智；不替换模型、不发送付费检测请求。仅支持现有原生 API Key 账号，OAuth 暂不支持。</p>
                {config.degradation_enabled ? <div className="min-w-0 space-y-3">{newAccountTestTypes.map((type) => {
                  const profile = config.profiles[type]
                  const label = newAccountTestTypeLabels[type]
                  return <div key={type} className="min-w-0 space-y-4 rounded-md border border-border p-3"><div className="flex items-center justify-between gap-3"><label htmlFor={`${id}-${type}-quality`} className="text-sm font-medium">{label.full}</label><Switch id={`${id}-${type}-quality`} aria-label={`${label.full} 降智检测`} checked={profile.degradation_enabled} onCheckedChange={(degradation_enabled) => updateProfile(type, { degradation_enabled })} /></div>{profile.degradation_enabled ? <QualityProfileFields type={type} value={profile.degradation} update={(patch) => updateProfile(type, { degradation: { ...profile.degradation, ...patch } })} /> : null}</div>
                })}</div> : null}
              </section>
              <section className="min-w-0 space-y-4 rounded-md border border-border p-3 sm:p-4" aria-label="新增账号缓存设置">
                <div className="flex items-center justify-between gap-4"><label htmlFor={`${id}-cache-enabled`} className="min-w-0 text-sm font-semibold">{cacheLabel}</label><Switch id={`${id}-cache-enabled`} aria-label={cacheLabel} checked={config.cache_enabled} onCheckedChange={(cache_enabled) => update({ cache_enabled })} /></div>
                <p className="text-xs leading-5 text-muted-foreground">每个符合所选类型的新账号仅执行一次 3–5 轮连续对话（一个任务），逐轮等待完整回复并携带真实回复历史，最多按所选轮数计费，不自动重试付费请求。账号未配置指定模型时持久记录为已跳过，不替换模型、不发送付费检测请求。支持 OpenAI API Key 与原生 Anthropic API Key，OAuth 暂不支持。按账号代理直连上游，绕过 Sub2API 路由与记账；结果不用于关闭账号。</p>
                {config.cache_enabled ? <div className="min-w-0 space-y-3">{newAccountTestTypes.map((type) => {
                  const profile = config.profiles[type]
                  const label = newAccountTestTypeLabels[type]
                  return <div key={type} className="min-w-0 space-y-4 rounded-md border border-border p-3"><div className="flex items-center justify-between gap-3"><label htmlFor={`${id}-${type}-cache`} className="text-sm font-medium">{label.full}</label><Switch id={`${id}-${type}-cache`} aria-label={`${label.full} 缓存测试`} checked={profile.cache_enabled} onCheckedChange={(cache_enabled) => updateProfile(type, { cache_enabled })} /></div>{profile.cache_enabled ? <CacheProfileFields type={type} value={profile.cache} update={(patch) => updateProfile(type, { cache: { ...profile.cache, ...patch } })} /> : null}</div>
                })}</div> : null}
              </section>
            </fieldset>
            {config.degradation_enabled && !selectedQualityTypes.length ? <p className="text-xs text-warning">请为一次性降智检测至少选择一种账号类型。</p> : null}
            {config.cache_enabled && !selectedCacheTypes.length ? <p className="text-xs text-warning">请为缓存测试至少选择一种账号类型。</p> : null}
            {(config.degradation_enabled && selectedQualityTypes.some((type) => !config.profiles[type].degradation.model.trim())) || (config.cache_enabled && selectedCacheTypes.some((type) => !config.profiles[type].cache.model.trim())) ? <p className="text-xs text-warning">请为已选类型分别填写独立测试模型；留空不会使用其他模型。</p> : null}
            {!valid && dirty ? <p className="text-xs text-muted-foreground">请检查已启用类型的模型、协议和参数后再保存。</p> : null}
            {message ? <p role="status" className="text-sm text-success">{message}</p> : null}
            <div className="sticky bottom-0 border-t border-border bg-background/95 pt-3 pb-1 backdrop-blur"><Button type="button" className="gap-2" disabled={!canSave} onClick={() => { if (config.degradation_enabled || config.cache_enabled) setConfirmOpen(true); else void save() }}>{saving ? <Loader2 className="size-4 animate-spin" /> : <Save className="size-4" />}保存自动测试设置</Button></div>
          </> : null}
        </DialogBody>
      </DialogContent> : null}
    </Dialog>
    <AlertDialog open={confirmOpen && loaded} onOpenChange={setConfirmOpen}><AlertDialogContent className="max-h-[calc(100dvh-2rem)] overflow-y-auto"><AlertDialogHeader><AlertDialogTitle>确认自动调用授权？</AlertDialogTitle><AlertDialogDescription>仅授权本中转站后续首次识别的新账号执行一次所选项目，不会立即测试已有账号，会产生真实上游费用。未配置指定模型的账号会记录为已跳过，不切换其他模型、不发送付费检测请求。缓存测试使用账号凭据及代理直连上游，绕过 Sub2API 路由与记账。仅支持原生 API Key 账号，OAuth 暂不支持；关闭页面不会取消已经开始的任务。</AlertDialogDescription></AlertDialogHeader><div aria-label="自动调用授权摘要" className="min-w-0 space-y-2 break-words text-xs leading-5 text-muted-foreground">{config.degradation_enabled ? selectedQualityTypes.map((type) => <p key={`quality-${type}`}>{newAccountTestTypeLabels[type].full} 降智：模型 {config.profiles[type].degradation.model.trim()}；评审 {config.profiles[type].degradation.judge_model.trim() || config.profiles[type].degradation.model.trim()}；一次性{config.profiles[type].degradation.method === "both" ? "鹈鹕和糖果" : config.profiles[type].degradation.method === "candy" ? "糖果" : "鹈鹕"}检测。</p>) : null}{config.cache_enabled ? selectedCacheTypes.map((type) => <p key={`cache-${type}`}>{newAccountTestTypeLabels[type].full} 缓存：模型 {config.profiles[type].cache.model.trim()}；每个该类型账号最多 {config.profiles[type].cache.rounds} 轮连续对话，一个一次性任务；每轮等待完整回复并携带真实回复历史。</p>) : null}</div><AlertDialogFooter><AlertDialogCancel>取消</AlertDialogCancel><Button type="button" disabled={!canSave} onClick={() => void save()}>确认并保存</Button></AlertDialogFooter></AlertDialogContent></AlertDialog>
  </>
}
