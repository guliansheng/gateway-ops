/**
 * Short-lived completed responses for same-frame query sharing, not a history.
 * Polling adds a tick to each key, so expired payloads must actually be removed.
 */
export class QueryResponseCache<T> {
  private entries = new Map<string, { data: T; expiresAt: number }>()

  private ttlMs: number
  private maxEntries: number
  private now: () => number

  constructor(ttlMs: number, maxEntries: number, now: () => number = Date.now) {
    this.ttlMs = ttlMs
    this.maxEntries = maxEntries
    this.now = now
  }

  get size() { return this.entries.size }

  prune(now = this.now()) {
    for (const [key, entry] of this.entries) {
      if (entry.expiresAt <= now) this.entries.delete(key)
    }
  }

  get(key: string): T | undefined {
    const now = this.now()
    this.prune(now)
    return this.entries.get(key)?.data
  }

  set(key: string, data: T) {
    const now = this.now()
    this.prune(now)
    // Replacing a response gives it a new expiry/insertion position.
    this.entries.delete(key)
    this.entries.set(key, { data, expiresAt: now + this.ttlMs })
    while (this.entries.size > this.maxEntries) {
      const oldest = this.entries.keys().next()
      if (oldest.done) break
      this.entries.delete(oldest.value)
    }
  }
}
