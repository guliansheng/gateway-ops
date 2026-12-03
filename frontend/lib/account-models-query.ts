export type FetchAccountModels = (stationID: number, accountID: number) => Promise<string[]>

export function accountModelsEndpoint(stationID: number, accountID: number) {
  return `/relay-stations/${stationID}/accounts/${accountID}/models`
}

function abortError() {
  const error = new Error("等待账号模型读取已取消")
  error.name = "AbortError"
  return error
}

function waitForRequest<T>(request: Promise<T>, signal?: AbortSignal): Promise<T> {
  if (!signal) return request
  if (signal.aborted) return Promise.reject(abortError())

  return new Promise<T>((resolve, reject) => {
    let settled = false
    const cleanup = () => signal.removeEventListener("abort", onAbort)
    const onAbort = () => {
      if (settled) return
      settled = true
      cleanup()
      reject(abortError())
    }
    signal.addEventListener("abort", onAbort, { once: true })
    request.then(
      (value) => {
        if (settled) return
        settled = true
        cleanup()
        resolve(value)
      },
      (error: unknown) => {
        if (settled) return
        settled = true
        cleanup()
        reject(error)
      },
    )
  })
}

/** Shares active model reads and briefly deduplicates successful StrictMode remounts; failures are never cached. */
export class AccountModelsQuery {
  private readonly requests = new Map<string, Promise<string[]>>()
  private readonly completed = new Map<string, { value: string[]; expiresAt: number }>()
  private readonly maxEntries: number
  private readonly ttlMs: number
  private readonly now: () => number

  constructor(maxEntries = 128, ttlMs = 800, now: () => number = Date.now) {
    this.maxEntries = maxEntries
    this.ttlMs = ttlMs
    this.now = now
  }

  get inFlightCount() {
    return this.requests.size
  }

  get completedCount() {
    this.pruneCompleted()
    return this.completed.size
  }

  load(stationID: number, accountID: number, fetchModels: FetchAccountModels, signal?: AbortSignal, force = false): Promise<string[]> {
    if (signal?.aborted) return Promise.reject(abortError())

    const key = JSON.stringify([stationID, accountID])
    this.pruneCompleted()
    let request = this.requests.get(key)
    if (!request) {
      if (!force) {
        const cached = this.completed.get(key)
        if (cached) return Promise.resolve(cached.value)
      }
      if (this.requests.size >= this.maxEntries) {
        return Promise.reject(new Error("账号模型请求过多，请稍后重试"))
      }
      request = Promise.resolve().then(() => fetchModels(stationID, accountID))
      this.requests.set(key, request)
      void request.then(
        (value) => this.clearIfCurrent(key, request!, value),
        () => this.clearIfCurrent(key, request!),
      )
    }
    return waitForRequest(request, signal)
  }

  private pruneCompleted(now = this.now()) {
    for (const [key, entry] of this.completed) {
      if (entry.expiresAt <= now) this.completed.delete(key)
    }
  }

  private clearIfCurrent(key: string, request: Promise<string[]>, value?: string[]) {
    if (this.requests.get(key) !== request) return
    this.requests.delete(key)
    if (!value || this.ttlMs <= 0) return
    this.pruneCompleted()
    this.completed.delete(key)
    this.completed.set(key, { value, expiresAt: this.now() + this.ttlMs })
    while (this.completed.size > this.maxEntries) {
      const oldest = this.completed.keys().next()
      if (oldest.done) break
      this.completed.delete(oldest.value)
    }
  }
}

/** Shared by model-loading UI; requests are keyed by station and account. */
export const accountModelsQuery = new AccountModelsQuery()
