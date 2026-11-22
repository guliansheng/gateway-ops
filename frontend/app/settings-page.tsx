import { Settings2 } from "lucide-react"
import { AccessSecurityCard } from "@/components/access-security-card"

export default function SettingsPage() {
  return (
    <section className="space-y-4">
      <header className="flex flex-wrap items-end justify-between gap-3 border-l-2 border-brand pl-3">
        <div>
          <h1 className="flex items-center gap-2 text-xl font-bold text-foreground">
            <Settings2 className="size-5 text-brand" />安全与运行设置
          </h1>
          <p className="mt-1 text-xs text-muted-foreground">
            管理端访问记录、频繁请求预警、IP / 域名访问控制与公开页面嵌入策略。
          </p>
        </div>
      </header>
      <AccessSecurityCard />
    </section>
  )
}
