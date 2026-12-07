"use client"

import { useEffect, useRef, useState } from "react"
import { Check, Copy, RefreshCw } from "lucide-react"
import { toast } from "sonner"
import { PlatformBadge } from "@/components/relay/platform-badge"
import { Alert, AlertDescription } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { apiFetch } from "@/lib/api"
import type { RelayAccountCopyResult, RelayAccountView, RelayStation } from "@/lib/api-types"

const maxCopyAccounts = 100
const maxCopyTargets = 10
const maxCopyOperations = 300

export function AccountCopyDialog({ open, source, accounts, stations, onClose }: {
  open: boolean
  source: RelayStation
  accounts: RelayAccountView[]
  stations: RelayStation[]
  onClose: () => void
}) {
  const [targetIDs, setTargetIDs] = useState<number[]>([])
  const [busy, setBusy] = useState(false)
  const [result, setResult] = useState<RelayAccountCopyResult | null>(null)
  const [error, setError] = useState("")
  const submitting = useRef(false)
  const mounted = useRef(true)
  useEffect(() => { mounted.current = true; return () => { mounted.current = false } }, [])
  const targets = stations.filter((station) => station.id !== source.id)
  const selectedTargets = targets.filter((station) => targetIDs.includes(station.id))
  const count = accounts.length * selectedTargets.length
  const overLimit = accounts.length > maxCopyAccounts || selectedTargets.length > maxCopyTargets || count > maxCopyOperations

  async function submit() {
    if (submitting.current || result || accounts.length === 0 || selectedTargets.length === 0 || overLimit) return
    submitting.current = true
    setBusy(true)
    setError("")
    try {
      const copied = await apiFetch<RelayAccountCopyResult>(`/relay-stations/${source.id}/accounts/copy`, {
        method: "POST",
        body: JSON.stringify({ account_ids: accounts.map((account) => account.external_id), target_station_ids: selectedTargets.map((station) => station.id) }),
      })
      if (!mounted.current) return
      setResult(copied)
      if (copied.failed || copied.sync_errors?.length) toast.warning(`账号复制完成：成功 ${copied.succeeded} 个，失败 ${copied.failed} 个`)
      else toast.success(`已复制 ${copied.succeeded} 个账号`)
    } catch (cause) {
      if (!mounted.current) return
      // An interrupted response may follow a successful upstream write. Never
      // offer an automatic retry that could create duplicate accounts.
      setError(`${cause instanceof Error ? cause.message : "复制请求失败"}。若请求已发送，请先检查目标站点账号列表，避免重复复制。`)
    } finally {
      submitting.current = false
      if (mounted.current) setBusy(false)
    }
  }

  return <Dialog open={open} onOpenChange={(nextOpen) => { if (!nextOpen && !busy) onClose() }}>
    <DialogContent className="max-h-[90dvh] overflow-y-auto sm:max-w-2xl" onInteractOutside={(event) => { if (busy) event.preventDefault() }} onEscapeKeyDown={(event) => { if (busy) event.preventDefault() }}>
      <DialogHeader>
        <DialogTitle>复制账号到其他中转站</DialogTitle>
        <DialogDescription>将“{source.name}”的 {accounts.length} 个渠道账号复制到所选已管理中转站，源账号保持不变。</DialogDescription>
      </DialogHeader>
      <Alert><AlertDescription>仅复制账号凭据和可迁移配置，不迁移分组绑定、站点专属代理或本地成本绑定。复制后请在目标站点检查配置并手动绑定分组。</AlertDescription></Alert>
      <section className="min-w-0 space-y-2" aria-label="待复制账号">
        <p className="text-sm font-medium">待复制账号</p>
        <div className="max-h-32 space-y-1 overflow-y-auto rounded-md border border-border p-3">{accounts.map((account) => <div key={account.external_id} className="flex min-w-0 flex-wrap items-center gap-1.5 text-xs text-muted-foreground"><span className="break-all font-medium text-foreground">{account.name}</span><span>· #{account.external_id} ·</span><PlatformBadge platform={account.platform} compact /></div>)}</div>
      </section>
      <section className="min-w-0 space-y-2" aria-label="目标中转站">
        <p className="text-sm font-medium">目标中转站（可多选）</p>
        {targets.length === 0 ? <p className="rounded-md border border-dashed p-4 text-sm text-muted-foreground">暂无其他已管理的中转站，请先添加目标中转站。</p> : <div className="max-h-52 space-y-2 overflow-y-auto">{targets.map((station) => <label key={station.id} className="flex min-w-0 items-start gap-3 rounded-md border border-border p-3">
          <Checkbox aria-label={`复制到 ${station.name}`} className="mt-0.5" checked={targetIDs.includes(station.id)} disabled={busy || Boolean(result) || !station.api_key_configured} onCheckedChange={(value) => setTargetIDs((current) => value === true ? [...current, station.id] : current.filter((id) => id !== station.id))} />
          <span className="min-w-0 text-xs"><span className="block break-all font-medium text-foreground">{station.name}</span><span className="mt-1 block break-all text-muted-foreground">{station.base_url}</span>{!station.api_key_configured ? <span className="mt-1 block text-warning">未配置管理员密钥，无法复制</span> : null}</span>
        </label>)}</div>}
      </section>
      {overLimit ? <p role="alert" className="text-xs text-danger">一次最多选择 {maxCopyAccounts} 个账号、{maxCopyTargets} 个目标站点，且账号数 × 目标数不能超过 {maxCopyOperations}。</p> : null}
      {error ? <p role="alert" className="break-words text-xs text-danger">{error}</p> : null}
      {result ? <section aria-label="账号复制结果" className="min-w-0 space-y-2">
        <p role="status" className="text-sm font-medium">复制完成：成功 {result.succeeded} 个，失败 {result.failed} 个</p>
        <div className="max-h-56 space-y-2 overflow-y-auto">{result.results.map((item, index) => <div key={`${item.target_station_id}-${item.source_account_external_id}-${index}`} className="rounded-md border border-border p-3 text-xs">
          <p className="break-all font-medium">{item.source_account_name || `#${item.source_account_external_id}`} → {item.target_station_name || `#${item.target_station_id}`}</p>
          <p className={`mt-1 break-words ${item.success ? "text-success" : "text-danger"}`}>{item.success ? `复制成功${item.external_id ? `，目标账号 #${item.external_id}` : ""}，未绑定分组` : item.error || "复制失败"}</p>
        </div>)}</div>
        {result.sync_errors?.map((message, index) => <p key={index} role="alert" className="break-words text-xs text-warning">{message}</p>)}
      </section> : null}
      <DialogFooter>
        <Button type="button" variant="outline" disabled={busy} onClick={onClose}>{result ? "完成" : "取消"}</Button>
        {!result ? <Button type="button" disabled={busy || Boolean(error) || accounts.length === 0 || selectedTargets.length === 0 || overLimit} onClick={() => void submit()}>{busy ? <RefreshCw className="size-4 animate-spin" /> : <Copy className="size-4" />}{busy ? "正在复制…" : `确认复制${count ? ` ${count} 个账号` : ""}`}</Button> : <span className="inline-flex items-center gap-1 text-xs text-muted-foreground"><Check className="size-3.5" />重新打开目标站点可查看账号</span>}
      </DialogFooter>
    </DialogContent>
  </Dialog>
}
