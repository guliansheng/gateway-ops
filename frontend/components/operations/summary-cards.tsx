import { BookOpenCheck, CircleDollarSign, ReceiptText, WalletCards } from "lucide-react"
import { Card } from "@/components/ui/card"
import type { OperationSummary } from "@/lib/api-types"
import { operationStatisticsHasDisplay } from "@/lib/operation-statistics"
import { cn } from "@/lib/utils"

export function cny(value: number | null | undefined) {
  if (value == null || !Number.isFinite(value)) return "—"
  return `¥${value.toLocaleString("zh-CN", { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`
}

function snapshotTime(value: string) {
  return new Intl.DateTimeFormat("zh-CN", { year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false }).format(new Date(value))
}

export function OperationSummaryCards({ data }: { data: OperationSummary | null; loading: boolean }) {
  const snapshot = operationStatisticsHasDisplay(data) ? data : null
  const ledger = snapshot?.ledger
  const items = [
    { label: "总收入", value: cny(ledger?.income_amount), footer: "所选范围内经营收入", tone: "text-success", background: "bg-success/10", icon: ReceiptText },
    { label: "支出", value: cny(ledger?.expense_amount), footer: "所选范围内经营支出", tone: "text-danger", background: "bg-danger/10", icon: CircleDollarSign },
    { label: "账号采购", value: cny(ledger?.account_purchase_amount), footer: "已计入支出的账号成本", tone: "text-warning", background: "bg-warning/10", icon: BookOpenCheck },
    { label: "现金净额", value: cny(ledger?.net_amount), footer: "收入减支出，不代表利润", tone: "text-success", background: "bg-success/10", icon: WalletCards },
  ]
  const provenance = snapshot ? [
    snapshot.range_start && snapshot.range_end ? `实际区间：${snapshotTime(snapshot.range_start)} — ${snapshotTime(snapshot.range_end)}` : null,
    snapshot.interval_kind === "closed_24h" ? "截至 UTC 最近整点的已结束 24 小时" : null,
    snapshot.source_updated_at ? `来源快照：${snapshotTime(snapshot.source_updated_at)}` : null,
  ].filter(Boolean).join("；") : undefined

  return (
    <div className="space-y-2" aria-label="成本统计快照">
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-4">
        {items.map(({ label, value, footer, tone, background, icon: Icon }) => (
          <Card key={label} className="flex flex-row items-start justify-between gap-0 border border-border p-4 shadow-none">
            <div className="flex min-w-0 flex-col">
              <p className="text-xs text-muted-foreground">{label}</p>
              <p className={cn("mt-1 text-2xl font-bold tracking-tight tabular-nums", tone)}>{value}</p>
              <p className="mt-1 text-xs text-muted-foreground">{footer}</p>
            </div>
            <span className={cn("flex size-10 shrink-0 items-center justify-center rounded-xl", background)}>
              <Icon className={cn("size-5", tone)} />
            </span>
          </Card>
        ))}
      </div>
      {snapshot ? <p className="text-right text-[11px] tabular-nums text-muted-foreground" title={provenance}>{snapshot.stale || !snapshot.complete ? "上次" : "快照更新"} <time dateTime={snapshot.updated_at}>{snapshotTime(snapshot.updated_at)}</time></p> : null}
    </div>
  )
}
