import assert from "node:assert/strict"
import { test } from "node:test"
// @ts-expect-error -- Node's native TS runner needs a source extension.
import { aggregateCacheUsage, cacheCallMetrics, formatCacheRate, type CacheUsageCall } from "./cache-test-metrics.ts"

const sample = (patch: Partial<CacheUsageCall> = {}): CacheUsageCall => ({ input_tokens: 1000, cached_tokens: 800, output_tokens: 8, usage_available: true, ...patch })

test("Anthropic split usage is ordinary + creation + read, never raw input + read twice", () => {
  const metrics = cacheCallMetrics(sample({ uncached_input_tokens: 100, cache_creation_tokens: 100 }))
  assert.equal(metrics.ordinaryInput, 100)
  assert.equal(metrics.cacheCreation, 100)
  assert.equal(metrics.cacheRead, 800)
  assert.equal(metrics.totalInput, 1000)
  assert.equal(metrics.cacheRate, 0.8)
  assert.equal(formatCacheRate(metrics.cacheRead, metrics.rateBase), "80.0%")
})

test("legacy OpenAI total already includes cache reads and unknown writes do not block a T/R ratio", () => {
  const legacy = cacheCallMetrics(sample())
  assert.equal(legacy.ordinaryInput, null)
  assert.equal(legacy.cacheCreation, null)
  assert.equal(legacy.rateBase, 1000)
  assert.equal(legacy.cacheRate, 0.8)
  const unknownWrite = cacheCallMetrics(sample({ uncached_input_tokens: null, cache_creation_tokens: null }))
  assert.equal(unknownWrite.ordinaryInput, null)
  assert.equal(unknownWrite.cacheCreation, null)
  assert.equal(unknownWrite.cacheRate, 0.8)
  const knownWrite = cacheCallMetrics(sample({ cache_creation_tokens: 100 }))
  assert.equal(knownWrite.ordinaryInput, 100)
  assert.equal(knownWrite.cacheRate, 0.8)
})

test("partial Claude usage retains known buckets but never invents a denominator or rate", () => {
  const partial = cacheCallMetrics(sample({ input_tokens: null, uncached_input_tokens: 100, cache_creation_tokens: null, usage_available: false }))
  assert.equal(partial.ordinaryInput, 100)
  assert.equal(partial.cacheCreation, null)
  assert.equal(partial.cacheRead, 800)
  assert.equal(partial.output, 8)
  assert.equal(partial.totalInput, null)
  assert.equal(partial.cacheRate, null)
  assert.equal(cacheCallMetrics(sample({ cached_tokens: null })).cacheRate, null)
  assert.equal(cacheCallMetrics(sample({ cached_tokens: 0 })).cacheRate, 0)
})

test("unsafe, negative and contradictory usage is unknown, output is not a cache denominator", () => {
  for (const invalid of [-1, NaN, Infinity, 0.5, Number.MAX_SAFE_INTEGER + 1]) {
    assert.equal(cacheCallMetrics(sample({ input_tokens: invalid })).cacheRate, null)
    assert.equal(cacheCallMetrics(sample({ cached_tokens: invalid })).cacheRate, null)
  }
  assert.equal(cacheCallMetrics(sample({ input_tokens: 999, uncached_input_tokens: 100, cache_creation_tokens: 100 })).cacheRate, null)
  assert.equal(cacheCallMetrics(sample({ input_tokens: 100, cached_tokens: 90, uncached_input_tokens: null, cache_creation_tokens: 20 })).cacheRate, null)
  assert.equal(cacheCallMetrics(sample({ input_tokens: 100, cached_tokens: 90, uncached_input_tokens: 20, cache_creation_tokens: null })).cacheRate, null)
  assert.equal(cacheCallMetrics(sample({ uncached_input_tokens: -1, cache_creation_tokens: 100 })).cacheRate, null)
  assert.equal(cacheCallMetrics(sample({ cached_tokens: 1001 })).cacheRate, null)
  const invalidOutput = cacheCallMetrics(sample({ output_tokens: NaN }))
  assert.equal(invalidOutput.output, null)
  assert.equal(invalidOutput.cacheRate, 0.8)
})

test("near-100 is precise and only exact read == total renders 100%", () => {
  assert.equal(formatCacheRate(22115, 22118), "99.9864%")
  assert.equal(formatCacheRate(99999999, 100000000), "<100%")
  assert.equal(formatCacheRate(Number.MAX_SAFE_INTEGER - 1, Number.MAX_SAFE_INTEGER), "<100%")
  assert.equal(formatCacheRate(22118, 22118), "100%")
  assert.equal(formatCacheRate(0, 1000), "0.0%")
  for (const [read, total] of [[null, 1000], [800, null], [1, 0], [1001, 1000], [-1, 1000]]) assert.equal(formatCacheRate(read, total), "未知")
})

test("totals use weighted read/total, never average percentages or sum only known rounds", () => {
  const total = aggregateCacheUsage([sample({ input_tokens: 100, cached_tokens: 100 }), sample({ input_tokens: 1000, cached_tokens: 500 })])
  assert.equal(total.totalInput, 1100)
  assert.equal(total.cacheRead, 600)
  assert.equal(total.output, 16)
  assert.equal(total.cacheRate, 600 / 1100)
  assert.equal(formatCacheRate(total.cacheRead, total.rateBase), "54.5%")
  const incomplete = aggregateCacheUsage([sample(), sample({ input_tokens: null, cached_tokens: null, usage_available: false })])
  assert.equal(incomplete.cacheRead, null)
  assert.equal(incomplete.totalInput, null)
  assert.equal(incomplete.output, null)
  assert.equal(incomplete.cacheRate, null)
  assert.equal(aggregateCacheUsage([]).cacheRate, null)
  const overflow = aggregateCacheUsage([sample({ input_tokens: Number.MAX_SAFE_INTEGER, cached_tokens: 1 }), sample({ input_tokens: 1, cached_tokens: 1 })])
  assert.equal(overflow.totalInput, null)
  assert.equal(overflow.cacheRate, null)
})
