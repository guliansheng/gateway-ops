/**
 * 极简后端 API 客户端：自动附带 Authorization 头，401 触发全局登出。
 *
 * 设计目标：
 *   - 不引入 axios，沿用浏览器自带 fetch
 *   - token 存 sessionStorage，刷新页面后保持登录、关闭标签页即失效，
 *     比 localStorage 少一份长期驻留的泄露面
 *   - 401 时触发 onUnauthorized，让上层清空 state、回到登录页
 */

import { getAccessHeaders, isSameOriginRequest } from "@/lib/access-tracking"
import type { ChannelPin, RelayAccountUsageArchive } from "@/lib/api-types"

const TOKEN_KEY = "uh_token"

let unauthorizedHandler: (() => void) | null = null
let accessDeniedHandler: (() => void) | null = null

export function setAccessDeniedHandler(fn: (() => void) | null) {
  accessDeniedHandler = fn
}

export function notifyAccessDenied() {
  setToken(null)
  accessDeniedHandler?.()
}

export function isAccessDenied(error: unknown): boolean {
  const value = error as { status?: number; body?: { code?: string } } | null
  return value?.status === 403 && value?.body?.code === "access_denied"
}

export function setUnauthorizedHandler(fn: (() => void) | null) {
  unauthorizedHandler = fn
}

export function getToken(): string | null {
  if (typeof window === "undefined") return null
  // 兼容旧版本留在 localStorage 里的 token：读到时迁移到 sessionStorage 并清掉原值。
  const legacy = window.localStorage.getItem(TOKEN_KEY)
  if (legacy) {
    window.sessionStorage.setItem(TOKEN_KEY, legacy)
    window.localStorage.removeItem(TOKEN_KEY)
    return legacy
  }
  return window.sessionStorage.getItem(TOKEN_KEY)
}

export function setToken(token: string | null) {
  if (typeof window === "undefined") return
  if (token) {
    window.sessionStorage.setItem(TOKEN_KEY, token)
    window.localStorage.removeItem(TOKEN_KEY)
  } else {
    window.sessionStorage.removeItem(TOKEN_KEY)
    window.localStorage.removeItem(TOKEN_KEY)
  }
}

/** 通知全局已注册的 unauthorizedHandler：清 token 并触发回到登录页。 */
export function notifyUnauthorized() {
  setToken(null)
  unauthorizedHandler?.()
}

export interface ApiError extends Error {
  status: number
  body?: unknown
}

interface FetchOptions extends RequestInit {
  // 标记是登录请求本身，不要在 401 时触发登出回调（让 LoginPage 自己显示错误）。
  skipAuthErrorHandler?: boolean
}

/**
 * apiFetch 自动拼 /api 前缀、加 Authorization 头、统一解包 { data } 或抛错。
 */
export async function apiFetch<T = unknown>(
  path: string,
  options: FetchOptions = {},
): Promise<T> {
  const url = path.startsWith("/api") || path.startsWith("http")
    ? path
    : `/api${path.startsWith("/") ? path : `/${path}`}`

  const headers = new Headers(options.headers)
  headers.set("Accept", "application/json")
  if (options.body && !headers.has("Content-Type")) {
    headers.set("Content-Type", "application/json")
  }
  const token = getToken()
  if (token && isSameOriginRequest(url) && !headers.has("Authorization")) {
    headers.set("Authorization", `Bearer ${token}`)
  }
  for (const [key, value] of Object.entries(await getAccessHeaders(url))) headers.set(key, value)

  const requestOptions = { ...options, headers }
  let res: Response
  try {
    res = await fetch(url, requestOptions)
  } catch (error) {
    const method = (options.method ?? "GET").toUpperCase()
    if (method !== "GET" || !(error instanceof TypeError)) throw error
    await new Promise((resolve) => setTimeout(resolve, 450))
    res = await fetch(url, requestOptions)
  }

  if (res.status === 401 && !options.skipAuthErrorHandler) {
    setToken(null)
    unauthorizedHandler?.()
  }

  let body: unknown = undefined
  const text = await res.text()
  if (text) {
    try {
      body = JSON.parse(text)
    } catch {
      body = text
    }
  }

  if (res.status === 403 && (body as { code?: string } | undefined)?.code === "access_denied") {
    notifyAccessDenied()
  }

  if (!res.ok) {
    const err: ApiError = Object.assign(
      new Error(
        (body as { error?: string })?.error ??
          (typeof body === "string" ? body : `HTTP ${res.status}`),
      ),
      { status: res.status, body },
    )
    throw err
  }

  // 习惯上后端返回 { data }，但部分端点直接返回扁平 JSON。两种都兼容。
  if (body && typeof body === "object" && "data" in (body as Record<string, unknown>)) {
    return (body as { data: T }).data
  }
  return body as T
}

/** Pin writes are absolute assignments, not toggles; never retry a write implicitly. */
export async function saveChannelPin(id: number, pinned: boolean, onlyIfUnset = false): Promise<ChannelPin> {
  if (!Number.isSafeInteger(id) || id <= 0 || typeof pinned !== "boolean") {
    throw new RangeError("渠道置顶参数无效")
  }
  const result = await apiFetch<ChannelPin>(`/channels/${id}/pin`, {
    method: "PUT",
    cache: "no-store",
    body: JSON.stringify(onlyIfUnset ? { pinned, only_if_unset: true } : { pinned }),
  })
  if (result?.id !== id || typeof result.pinned !== "boolean") {
    throw new Error("渠道置顶保存响应无效，请重新读取确认")
  }
  return result
}

/** Reads local archived captures only, including for removed upstream accounts. */
export function fetchRelayAccountUsageArchives(
  stationID: number,
  accountID: number,
  limit = 50,
  signal?: AbortSignal,
): Promise<RelayAccountUsageArchive[]> {
  if (!Number.isSafeInteger(stationID) || stationID <= 0 || !Number.isSafeInteger(accountID) || accountID <= 0) {
    throw new RangeError("中转站或账号 ID 无效")
  }
  if (!Number.isInteger(limit) || limit < 1 || limit > 200) {
    throw new RangeError("limit 必须是 1 到 200 的正整数")
  }
  return apiFetch<RelayAccountUsageArchive[]>(
    `/relay-stations/${stationID}/accounts/${accountID}/usage-archives?limit=${limit}`,
    { method: "GET", cache: "no-store", signal },
  )
}

export const TOKEN_STORAGE_KEY = TOKEN_KEY
