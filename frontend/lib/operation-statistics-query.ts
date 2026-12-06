import { apiFetch } from "@/lib/api"
import type { OperationRange, OperationSummary } from "@/lib/api-types"
import { selectOperationStatisticsSnapshot, validateOperationStatisticsSnapshot } from "./operation-statistics"
import { withTimeRange } from "@/lib/time-ranges"

const POLL_INTERVAL_MS = 15_000
const REMOUNT_DEDUPE_MS = 800

interface OperationStatisticsState {
  data: OperationSummary | null
  loading: boolean
  reading: boolean
  error: string | null
}

/** One serial, visibility-aware local snapshot reader for each selected range. */
export class OperationStatisticsQuery {
  private state: OperationStatisticsState = { data: null, loading: true, reading: false, error: null }
  private listeners = new Set<() => void>()
  private request: Promise<void> | null = null
  private timer: ReturnType<typeof setTimeout> | null = null
  private lastReadAt = -Infinity
  private refreshTick: number | null = null
  private wasHidden = false
  private range: OperationRange
  private fetchSnapshot: () => Promise<OperationSummary>

  constructor(range: OperationRange, fetchSnapshot?: () => Promise<OperationSummary>) {
    this.range = range
    this.fetchSnapshot = fetchSnapshot ?? (() => apiFetch<OperationSummary>(withTimeRange("/operations/summary", range)))
  }

  getSnapshot = () => this.state

  private publish(state: OperationStatisticsState) {
    this.state = state
    this.listeners.forEach((listener) => listener())
  }

  private visible() {
    return typeof document === "undefined" || !document.hidden
  }

  private stopTimer() {
    if (this.timer !== null) clearTimeout(this.timer)
    this.timer = null
  }

  private schedule() {
    this.stopTimer()
    if (!this.listeners.size || !this.visible() || this.request) return
    this.timer = setTimeout(() => {
      this.timer = null
      if (this.listeners.size && this.visible()) void this.read().catch(() => {})
    }, POLL_INTERVAL_MS)
  }

  private check = (restoredVisibility = false) => {
    this.stopTimer()
    if (!this.visible() || !this.listeners.size) return
    if (!restoredVisibility && Date.now() - this.lastReadAt < REMOUNT_DEDUPE_MS) {
      this.schedule()
      return
    }
    void this.read().catch(() => {})
  }

  private onVisibilityChange = () => {
    const hidden = !this.visible()
    const restored = this.wasHidden && !hidden
    this.wasHidden = hidden
    this.check(restored)
  }

  private onFocus = () => this.check()

  subscribe = (listener: () => void) => {
    this.listeners.add(listener)
    if (this.listeners.size === 1) {
      this.wasHidden = !this.visible()
      if (typeof document !== "undefined") document.addEventListener("visibilitychange", this.onVisibilityChange)
      if (typeof window !== "undefined") window.addEventListener("focus", this.onFocus)
      this.check()
    }
    return () => {
      this.listeners.delete(listener)
      if (this.listeners.size) return
      this.stopTimer()
      this.refreshTick = null
      if (typeof document !== "undefined") document.removeEventListener("visibilitychange", this.onVisibilityChange)
      if (typeof window !== "undefined") window.removeEventListener("focus", this.onFocus)
    }
  }

  refreshForTick(tick: number) {
    if (this.refreshTick === tick) return
    const initial = this.refreshTick === null
    this.refreshTick = tick
    if (!initial && this.listeners.size && this.visible()) void this.read().catch(() => {})
  }

  read = (): Promise<void> => {
    if (this.request) return this.request
    this.stopTimer()
    // Publish only after installing the promise, including re-entrant consumers.
    const request = Promise.resolve()
      .then(() => this.fetchSnapshot())
      .then((next) => {
        validateOperationStatisticsSnapshot(next, this.range)
        const data = selectOperationStatisticsSnapshot(this.state.data, next)
        this.publish({ data, loading: false, reading: false, error: null })
      })
      .catch((error: unknown) => {
        this.publish({ ...this.state, loading: false, reading: false, error: error instanceof Error ? error.message : "成本统计读取失败" })
        throw error
      })
      .finally(() => {
        this.lastReadAt = Date.now()
        this.request = null
        this.schedule()
      })
    this.request = request
    this.publish({ ...this.state, loading: this.state.data === null, reading: true })
    return request
  }
}

// The range, rather than a changing private configuration key, owns cached history.
const queries = new Map<OperationRange, OperationStatisticsQuery>()

export function operationStatisticsQuery(range: OperationRange) {
  let query = queries.get(range)
  if (!query) {
    query = new OperationStatisticsQuery(range)
    queries.set(range, query)
  }
  return query
}
