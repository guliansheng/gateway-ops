// Snapshot freshness describes the displayed sample, not the browser read rate.
// Always leave a full quiet interval after a read, including failed/partial reads.
export const PUBLIC_MONITOR_POLL_INTERVAL_MS = 30_000

export class PublicMonitorPolling {
  private timer: ReturnType<typeof setTimeout> | null = null
  private request: Promise<void> | null = null
  private running = false
  private read: (manual: boolean) => Promise<void>
  private onScheduled: (seconds: number) => void

  constructor(read: (manual: boolean) => Promise<void>, onScheduled: (seconds: number) => void = () => {}) {
    this.read = read
    this.onScheduled = onScheduled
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
    if (!this.running || !this.visible() || this.request) return
    this.onScheduled(PUBLIC_MONITOR_POLL_INTERVAL_MS / 1000)
    this.timer = setTimeout(() => {
      this.timer = null
      if (this.running && this.visible()) void this.refresh().catch(() => {})
    }, PUBLIC_MONITOR_POLL_INTERVAL_MS)
  }

  private onVisibilityChange = () => {
    this.stopTimer()
    if (this.running && this.visible()) void this.refresh().catch(() => {})
  }

  start() {
    if (this.running) return
    this.running = true
    if (typeof document !== "undefined") document.addEventListener("visibilitychange", this.onVisibilityChange)
    if (this.visible()) void this.refresh().catch(() => {})
  }

  stop() {
    this.running = false
    this.stopTimer()
    if (typeof document !== "undefined") document.removeEventListener("visibilitychange", this.onVisibilityChange)
  }

  refresh = (manual = false): Promise<void> => {
    // Manual reads and foreground checks join the same in-flight request.
    if (this.request) return this.request
    if (!this.running) return Promise.resolve()
    this.stopTimer()
    const request = Promise.resolve()
      .then(() => this.running ? this.read(manual) : undefined)
      .finally(() => {
        this.request = null
        this.schedule()
      })
    this.request = request
    return request
  }
}
