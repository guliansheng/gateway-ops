"use client"

import { useEffect, useMemo, useState } from "react"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { ScrollArea } from "@/components/ui/scroll-area"
import { Button } from "@/components/ui/button"
import { useChannels, useChannelMetrics } from "@/lib/queries"
import { apiFetch } from "@/lib/api"
import { cny } from "@/lib/format"
import { channelBusinessReport, formatChannelProfit, type ChannelBusinessSort } from "@/lib/channel-business"
import type { ChannelProfitCheckResult, RelayUsageRange } from "@/lib/api-types"
import { cn } from "@/lib/utils"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"

const rangeLabels: Record<RelayUsageRange, string> = {
  today: "今日", "24h": "24 小时", "7d": "7 天", "30d": "30 天", all: "全部时间",
}
const sortOptions: { value: ChannelBusinessSort; label: string }[] = [
  { value: "revenue_desc", label: "营收从高到低" },
  { value: "revenue_asc", label: "营收从低到高" },
  { value: "profit_desc", label: "收益从高到低" },
  { value: "profit_asc", label: "收益从低到高" },
  { value: "consumption_desc", label: "消耗从高到低" },
  { value: "consumption_asc", label: "消耗从低到高" },
]

// 切换区间时重置通知检查状态，但保留用户选择的排序方式。
export function ChannelBusinessPanel({ range }: { range: RelayUsageRange }) {
  const [sort, setSort] = useState<ChannelBusinessSort>("profit_desc")
  return <ChannelBusinessContent key={range} range={range} sort={sort} onSortChange={setSort} />
}

function ChannelBusinessContent({ range, sort, onSortChange }: { range: RelayUsageRange; sort: ChannelBusinessSort; onSortChange: (sort: ChannelBusinessSort) => void }) {
  const channels = useChannels()
  const metrics = useChannelMetrics(range)
  const report = useMemo(() => channelBusinessReport(channels.data ?? [], metrics.data ?? [], sort), [channels.data, metrics.data, sort])
  const [checkError, setCheckError] = useState<string | null>(null)
  const [retry, setRetry] = useState(0)
  const alertKey = JSON.stringify(report.rows.filter((row) => row.alertEligible).map((row) => [row.channel.id, row.metric?.user_charge_amount, row.metric?.consumption_amount]).sort(([a], [b]) => Number(a) - Number(b)))
  const loading = channels.loading || metrics.loading
  const refreshing = channels.refreshing || metrics.refreshing
  const error = channels.error || metrics.error
  const ready = channels.data != null && metrics.data != null && !loading && !refreshing && !error

  useEffect(() => {
    if (!ready || alertKey === "[]") {
      setCheckError(null)
      return
    }
    let cancelled = false
    // 延迟到 effect 稳定后启动，StrictMode 的试运行不会重复提交。
    const timer = setTimeout(() => {
      setCheckError(null)
      void apiFetch<ChannelProfitCheckResult>("/channels/profit-alerts/check", {
        method: "POST", body: JSON.stringify({ range }),
      }).then((result) => {
        if (!cancelled && result.dispatch_error_count > 0) {
          setCheckError(`${result.dispatch_error_count} 个渠道通知处理失败，请重试。`)
        }
      }).catch((error: unknown) => {
        if (!cancelled) setCheckError(`通知检查失败：${error instanceof Error ? error.message : "未知错误"}`)
      })
    }, 0)
    return () => { cancelled = true; clearTimeout(timer) }
  }, [ready, alertKey, range, retry])

  const hasSnapshot = channels.data != null && metrics.data != null

  return (
    <Card role="region" aria-label="区间营业统计" className="h-[clamp(18rem,60dvh,25rem)] min-h-0 min-w-0 overflow-hidden border border-border shadow-none">
      <CardHeader className="flex shrink-0 flex-row items-start justify-between gap-3 pb-2">
        <div className="min-w-0">
          <CardTitle className="text-base font-semibold">区间营业统计</CardTitle>
          <div className="mt-1 flex flex-wrap items-center gap-x-1.5 gap-y-1 text-xs text-muted-foreground">
            <span>{rangeLabels[range]}</span>
            <span aria-hidden="true">·</span>
            <Select value={sort} onValueChange={(value) => onSortChange(value as ChannelBusinessSort)}>
              <SelectTrigger aria-label="营业统计排序" size="sm" className="gap-1 border-0 px-0 py-0 text-xs text-muted-foreground shadow-none data-[size=sm]:h-auto [&_svg]:size-3"><SelectValue /></SelectTrigger>
              <SelectContent align="start">
                {sortOptions.map((option) => <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>)}
              </SelectContent>
            </Select>
          </div>
        </div>
        <span className={cn("shrink-0 text-xs", report.negativeCount > 0 && !loading && !error ? "text-danger" : "text-muted-foreground")}>
          {loading || error ? "—" : report.negativeCount > 0 ? `${report.negativeCount} 个亏损` : `${report.rows.length} 个渠道`}
        </span>
      </CardHeader>
      <CardContent className="flex min-h-0 flex-1 flex-col overflow-hidden px-0">
        {error ? <p role="alert" className="shrink-0 px-6 py-2 text-xs text-danger">区间统计读取失败：{error}{hasSnapshot ? "（下方保留上次数据，未触发通知）" : ""}</p> : null}
        {refreshing && !loading ? <p className="shrink-0 px-6 py-1 text-xs text-muted-foreground" role="status">正在刷新，暂显示上次统计…</p> : null}
        <div className="min-h-0 flex-1 overflow-hidden">
          {loading ? <p className="px-6 py-6 text-xs text-muted-foreground">加载中…</p> : !hasSnapshot ? (!error ? <p className="px-6 py-6 text-xs text-muted-foreground">统计暂不可用</p> : null) : report.rows.length === 0 ? <p className="px-6 py-6 text-xs text-muted-foreground">暂无启用监控的渠道</p> : (
            <ScrollArea type="hover" className="h-full min-h-0">
              <ul className="divide-y divide-border">
                {report.rows.map((row) => (
                  <li key={row.channel.id} data-channel-id={row.channel.id} data-negative={row.negative} className="grid grid-cols-[auto_minmax(0,1fr)_auto] items-start gap-x-3 gap-y-2 px-4 py-3.5 sm:px-6">
                    <span aria-hidden="true" className={cn("mt-1.5 size-2 rounded-full", row.negative ? "bg-danger" : row.profit == null ? "bg-warning" : "bg-brand")} />
                    <div className="min-w-0">
                      <span className={cn("min-w-0 break-all text-sm font-semibold", row.negative ? "text-danger" : "text-foreground")} title={row.channel.name}>{row.channel.name}</span>
                      <p className="mt-1.5 break-words text-xs text-muted-foreground">扣费 <span className="tabular-nums">{cny(row.metric?.user_charge_amount)}</span> <span className="px-0.5">−</span> 消耗 <span className="tabular-nums">{cny(row.metric?.consumption_amount)}</span></p>
                      {row.unavailableReason ? <p className="mt-1 break-words text-xs text-warning">{row.unavailableReason}</p> : null}
                    </div>
                    <span data-testid={`channel-profit-${row.channel.id}`} className={cn("inline-flex max-w-32 min-w-0 items-center justify-self-end break-all rounded-md px-2 py-1 text-xs font-semibold tabular-nums", row.negative ? "bg-danger/10 text-danger" : row.profit == null ? "bg-warning/10 text-warning" : row.profit > 0 ? "bg-success/10 text-success" : "bg-foreground/5 text-foreground")}>{row.profit == null ? "暂不可核算" : formatChannelProfit(row.profit)}</span>
                  </li>
                ))}
              </ul>
            </ScrollArea>
          )}
        </div>
        {checkError ? <div role="alert" className="flex shrink-0 items-center justify-between gap-3 px-4 py-2 text-xs text-danger sm:px-6"><span>{checkError}</span><Button type="button" variant="outline" size="sm" className="h-8 shrink-0 px-2 text-xs" onClick={() => setRetry((value) => value + 1)}>重试</Button></div> : null}
      </CardContent>
    </Card>
  )
}
