import { ModelVendorIcon } from "@/components/model-vendor-icon"
import { resolveModelVendor } from "@/lib/model-vendors"
import { cn } from "@/lib/utils"

export function PlatformBadge({ platform, compact = false, theme = "auto" }: { platform?: string; compact?: boolean; theme?: "auto" | "light" }) {
  const meta = resolveModelVendor(platform)
  const label = meta?.label ?? (platform?.trim() || "未知")
  const tone = meta
    ? cn(meta.tone.light, theme === "auto" && meta.tone.dark)
    : theme === "light" ? "border-zinc-300 bg-zinc-100 text-zinc-600" : "border-border bg-muted text-muted-foreground"
  return <span className={cn("inline-flex max-w-full items-center border font-medium", compact ? "gap-1 rounded px-1.5 py-0.5 text-[10px]" : "gap-1.5 rounded-full px-2.5 py-1 text-[11px]", tone)} title={platform || "未知平台"}><ModelVendorIcon vendor={platform} theme={theme} className={compact ? "size-3" : "size-3.5"} /><span className="truncate">{label}</span></span>
}
