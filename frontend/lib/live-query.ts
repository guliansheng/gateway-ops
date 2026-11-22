"use client"

import { useCallback, useMemo, useSyncExternalStore } from "react"
import { apiFetch } from "@/lib/api"

type LiveState<T> = { data: T | null; loaded: boolean; loading: boolean; error: string }
type Listener = () => void
const emptyState: LiveState<never> = { data: null, loaded: false, loading: false, error: "" }

/** Read-only polling shared by URL, not by account row or mounted dialog. */
class LiveQuery {
  state: LiveState<unknown> = emptyState
  listeners = new Set<Listener>()
  timer: ReturnType<typeof setTimeout> | undefined
  controller: AbortController | null = null
  request: Promise<void> | null = null
  refreshAgain = false

  constructor(readonly path: string, readonly interval: number) {}

  publish(state: LiveState<unknown>) {
    this.state = state
    this.listeners.forEach((listener) => listener())
  }

  visible = () => typeof document === "undefined" || !document.hidden

  schedule() {
    clearTimeout(this.timer)
    if (this.listeners.size && this.visible()) this.timer = setTimeout(() => { void this.load() }, this.interval)
  }

  load = (): Promise<void> => {
    if (this.request) return this.request
    if (!this.listeners.size || !this.visible()) return Promise.resolve()
    clearTimeout(this.timer)
    const controller = new AbortController()
    this.controller = controller
    const timeout = setTimeout(() => controller.abort(), 20_000)
    if (!this.state.loaded) this.publish({ ...this.state, loading: true })
    const request = apiFetch<unknown>(this.path, { signal: controller.signal }).then((data) => {
      if (this.controller === controller && !controller.signal.aborted) this.publish({ data, loaded: true, loading: false, error: "" })
    }).catch((error: unknown) => {
      if (this.controller !== controller) return
      this.publish({ ...this.state, loading: false, error: controller.signal.aborted ? "状态读取超时，将自动重试" : error instanceof Error ? error.message : "状态读取失败，将自动重试" })
    }).finally(() => {
      clearTimeout(timeout)
      if (this.controller !== controller) return
      this.controller = null
      this.request = null
      if (this.refreshAgain) { this.refreshAgain = false; void this.load() }
      else this.schedule()
    })
    this.request = request
    return request
  }

  refresh = (): Promise<void> => {
    // An invalidation during an older read must not be swallowed by that read.
    if (this.request) { this.refreshAgain = true; return this.request }
    return this.load()
  }

  replace = (data: unknown) => {
    const controller = this.controller
    this.controller = null
    this.request = null
    this.refreshAgain = false
    controller?.abort()
    this.publish({ data, loaded: true, loading: false, error: "" })
    this.schedule()
  }

  onVisibility = () => {
    if (this.visible()) void this.load()
    else clearTimeout(this.timer)
  }

  subscribe = (listener: Listener) => {
    this.listeners.add(listener)
    if (this.listeners.size === 1) {
      document.addEventListener("visibilitychange", this.onVisibility)
      void this.load()
    }
    return () => {
      this.listeners.delete(listener)
      if (this.listeners.size) return
      clearTimeout(this.timer)
      document.removeEventListener("visibilitychange", this.onVisibility)
      const controller = this.controller
      this.controller = null
      this.request = null
      this.refreshAgain = false
      controller?.abort()
      // Do not retain HTML histories, stale active states or account results after
      // the last reader leaves the station/dialog.
      this.state = emptyState
    }
  }
}

const queries = new Map<string, LiveQuery>()

export function useLiveQuery<T>(path: string | null, interval = 5_000) {
  const query = useMemo(() => {
    if (!path) return null
    let value = queries.get(path)
    if (!value) { value = new LiveQuery(path, interval); queries.set(path, value) }
    return value
  }, [path, interval])
  const state = useSyncExternalStore(
    useCallback((listener: Listener) => query?.subscribe(listener) ?? (() => undefined), [query]),
    useCallback(() => (query?.state ?? emptyState) as LiveState<T>, [query]),
    () => emptyState as LiveState<T>,
  )
  const refetch = useCallback(() => query?.refresh() ?? Promise.resolve(), [query])
  const mutate = useCallback((data: T) => query?.replace(data), [query])
  return { ...state, refetch, mutate }
}
