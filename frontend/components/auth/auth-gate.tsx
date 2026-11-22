"use client"

import { useAuth } from "@/lib/auth-context"
import { LoginPage } from "@/components/auth/login-page"
import { AccessPageReporter } from "@/components/access-page-reporter"
import type { ReactNode } from "react"

/**
 * AuthGate 区分加载、未登录、已登录和策略拦截：
 *   loading       正在确认认证状态 — 显示占位
 *   anonymous     未登录 — 显示登录页
 *   authenticated 已登录 — 显示业务内容
 *   blocked       被服务端访问策略拒绝 — 不显示登录页
 */
export function AuthGate({ children }: { children: ReactNode }) {
  const { status } = useAuth()

  if (status === "loading") {
    return (
      <div className="flex min-h-screen items-center justify-center text-sm text-muted-foreground">
        加载中…
      </div>
    )
  }
  if (status === "blocked") {
    return <div role="alert" className="flex min-h-screen flex-col items-center justify-center gap-3 p-6 text-center">
      <h1 className="text-lg font-semibold">访问已被安全策略拒绝</h1>
      <p className="max-w-md text-sm text-muted-foreground">当前 IP 或访问域名不被允许。请联系管理员核对黑白名单；更换账号不会解除访问限制。</p>
      <button type="button" className="rounded-md border px-4 py-2 text-sm" onClick={() => window.location.reload()}>重新检查</button>
    </div>
  }
  if (status === "anonymous") {
    return <><AccessPageReporter pageType="login" /><LoginPage /></>
  }
  return <><AccessPageReporter pageType="admin" />{children}</>
}
