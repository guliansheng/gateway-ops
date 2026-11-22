export type CacheUsageCall = {
  input_tokens: number | null
  cached_tokens: number | null
  uncached_input_tokens?: number | null
  cache_creation_tokens?: number | null
  output_tokens: number | null
  usage_available: boolean
}

export type CacheCallMetrics = {
  ordinaryInput: number | null
  cacheCreation: number | null
  cacheRead: number | null
  totalInput: number | null
  output: number | null
  rateBase: number | null
  cacheRate: number | null
  accounting: "sub2api" | "legacy" | "unknown"
}

export type CacheUsageTotals = Omit<CacheCallMetrics, "accounting"> & { usageComplete: boolean }

const tokenCount = (value: number | null | undefined): number | null => typeof value === "number" && Number.isSafeInteger(value) && value >= 0 ? value : null
const sumSafe = (values: number[]): number | null => {
  const total = values.reduce((sum, value) => sum + value, 0)
  return Number.isSafeInteger(total) ? total : null
}
const ratio = (read: number | null, base: number | null) => read == null || base == null || base <= 0 || read > base ? null : read / base

export function cacheCallMetrics(call: CacheUsageCall): CacheCallMetrics {
  const input = tokenCount(call.input_tokens)
  const read = tokenCount(call.cached_tokens)
  const output = tokenCount(call.output_tokens)
  const hasSplit = call.uncached_input_tokens !== undefined || call.cache_creation_tokens !== undefined
  const ordinaryProvided = call.uncached_input_tokens != null
  const writeProvided = call.cache_creation_tokens != null
  const ordinaryInvalid = ordinaryProvided && tokenCount(call.uncached_input_tokens) == null
  const writeInvalid = writeProvided && tokenCount(call.cache_creation_tokens) == null
  let ordinaryInput = tokenCount(call.uncached_input_tokens)
  const cacheCreation = tokenCount(call.cache_creation_tokens)
  let totalInput = input
  let rateBase: number | null = null
  let inconsistent = ordinaryInvalid || writeInvalid || (call.input_tokens != null && input == null) || (call.cached_tokens != null && read == null)

  if (hasSplit) {
    if (ordinaryInput == null && !ordinaryInvalid && input != null && read != null && cacheCreation != null && input >= read + cacheCreation) {
      ordinaryInput = input - read - cacheCreation
    }
    const splitComplete = ordinaryInput != null && cacheCreation != null && read != null
    const splitTotal = ordinaryInput != null && cacheCreation != null && read != null ? sumSafe([ordinaryInput, cacheCreation, read]) : null
    if (splitComplete && splitTotal == null) inconsistent = true
    if (splitTotal != null) {
      if (input != null && input !== splitTotal) inconsistent = true
      else { rateBase = splitTotal; totalInput = input ?? splitTotal }
    } else if (input != null && read != null) {
      // The normalized total already includes cache reads; an unknown write bucket
      // must not invalidate its read/total ratio. It does keep U/W separate.
      rateBase = input
    }
  } else {
    // Legacy OpenAI-shaped usage reports total input including cached tokens.
    rateBase = input
  }

  if (hasSplit && input != null) {
    const knownBuckets = [ordinaryInput, cacheCreation, read].filter((value): value is number => value != null)
    const knownTotal = sumSafe(knownBuckets)
    if (knownTotal == null || knownTotal > input) inconsistent = true
  }
  const cacheRate = call.usage_available && !inconsistent ? ratio(read, rateBase) : null
  const accounting = inconsistent ? "unknown" : hasSplit ? "sub2api" : input != null && read != null ? "legacy" : "unknown"
  return { ordinaryInput, cacheCreation, cacheRead: read, totalInput, output, rateBase, cacheRate, accounting }
}

const unknownTotals = (): CacheUsageTotals => ({ ordinaryInput: null, cacheCreation: null, cacheRead: null, totalInput: null, output: null, rateBase: null, cacheRate: null, usageComplete: false })

export function aggregateCacheUsage(calls: CacheUsageCall[]): CacheUsageTotals {
  if (!calls.length || calls.some((call) => !call.usage_available)) return unknownTotals()
  const metrics = calls.map(cacheCallMetrics)
  const sumMetric = (values: Array<number | null>) => values.every((value): value is number => value != null) ? sumSafe(values) : null
  const cacheRead = sumMetric(metrics.map((metric) => metric.cacheRead))
  const rateBase = sumMetric(metrics.map((metric) => metric.rateBase))
  return {
    ordinaryInput: sumMetric(metrics.map((metric) => metric.ordinaryInput)),
    cacheCreation: sumMetric(metrics.map((metric) => metric.cacheCreation)),
    cacheRead,
    totalInput: sumMetric(metrics.map((metric) => metric.totalInput)),
    output: sumMetric(metrics.map((metric) => metric.output)),
    rateBase,
    cacheRate: metrics.every((metric) => metric.cacheRate != null) ? ratio(cacheRead, rateBase) : null,
    usageComplete: true,
  }
}

export function formatCacheRate(read: number | null, base: number | null): string {
  if (read == null || base == null || !Number.isSafeInteger(read) || !Number.isSafeInteger(base) || base <= 0 || read < 0 || read > base) return "未知"
  if (read === base) return "100%"
  const percent = read / base * 100
  if (percent >= 100) return "<100%"
  const oneDecimal = percent.toFixed(1)
  if (Number(oneDecimal) < 100) return `${oneDecimal}%`
  const fourDecimals = percent.toFixed(4)
  return Number(fourDecimals) >= 100 ? "<100%" : `${fourDecimals}%`
}
