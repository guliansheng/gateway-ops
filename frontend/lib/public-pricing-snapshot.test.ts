import assert from "node:assert/strict"
import { test } from "node:test"
import type { PublicModelPricingView } from "./api-types"
// @ts-expect-error -- Node's native TS runner needs a source extension.
import { publicPricingCacheKey, publicPricingSnapshotTime, readPublicPricingCache, selectPublicPricingView, validPublicPricingView, writePublicPricingCache } from "./public-pricing-snapshot.ts"

const sample = (overrides: Partial<PublicModelPricingView> = {}): PublicModelPricingView => ({
  station_id: 1, station_name: "模拟站", updated_at: "2024-01-01T00:00:00Z", items: [],
  public_groups: [{ id: 10, name: "公开分组", rate_multiplier: 1 }], public_groups_authoritative: true,
  summary: { models: 0, companies: 0, channels: 0, companies_list: [], platforms: [], billing_modes: [] },
  ...overrides,
})

const memoryStorage = () => {
  const entries = new Map<string, string>()
  return { getItem: (key: string) => entries.get(key) ?? null, setItem: (key: string, value: string) => { entries.set(key, value) } }
}

test("real collection timestamps survive old v8 cache age, while cold or malformed caches are rejected", () => {
  const storage = memoryStorage()
  storage.setItem(publicPricingCacheKey(1), JSON.stringify({ at: 0, data: sample() }))
  const cached = readPublicPricingCache(1, storage)
  assert.equal(cached?.updated_at, "2024-01-01T00:00:00Z")
  assert.equal(cached?.stale, true)
  assert.equal(cached?.public_groups?.[0].stale, true)
  assert.equal(readPublicPricingCache(2, storage), null)
  storage.setItem(publicPricingCacheKey(1), JSON.stringify({ data: sample({ updated_at: "0001-01-01T00:00:00Z" }) }))
  assert.equal(readPublicPricingCache(1, storage), null)
  storage.setItem(publicPricingCacheKey(1), JSON.stringify({ data: sample({ public_groups: [null as never] }) }))
  assert.equal(readPublicPricingCache(1, storage), null)
  assert.equal(publicPricingSnapshotTime("invalid"), undefined)
})

test("cold and older replies preserve a same-station sample and its original time", () => {
  const previous = sample()
  const cold = sample({ updated_at: "0001-01-01T00:00:00Z", refreshing: true, data_complete: false })
  const selected = selectPublicPricingView(previous, cold)
  assert.equal(selected.updated_at, previous.updated_at)
  assert.equal(selected.stale, true)
  assert.equal(selected.refreshing, true)
  assert.equal(selectPublicPricingView(previous, sample({ updated_at: "2023-01-01T00:00:00Z" })).updated_at, previous.updated_at)
  assert.equal(selectPublicPricingView(previous, { ...cold, station_id: 2 }).station_id, 2)
})

test("newer server snapshots including partial history or a legitimate empty catalog replace the view", () => {
  const previous = sample()
  const next = sample({ updated_at: "2026-12-04T01:02:03Z", stale: true, data_complete: false })
  assert.equal(selectPublicPricingView(previous, next), next)
  const empty = sample({ updated_at: "2026-12-04T01:02:04Z", public_groups: [], data_complete: true })
  assert.equal(selectPublicPricingView(next, empty), empty)
})

test("cold writes never erase a persistent sample and valid writes retain the exact collection time", () => {
  const storage = memoryStorage()
  const previous = sample()
  writePublicPricingCache(previous, storage)
  const original = storage.getItem(publicPricingCacheKey(1))
  writePublicPricingCache(sample({ updated_at: "0001-01-01T00:00:00Z" }), storage)
  assert.equal(storage.getItem(publicPricingCacheKey(1)), original)
  assert.equal(readPublicPricingCache(1, storage)?.updated_at, previous.updated_at)
})

const pricedSample = () => sample({ items: [{
  model: "mock-model", company: "模拟厂商", billing_model: "mock-billing-model", provider: "模拟提供方",
  channel_id: 1, channel_name: "模拟渠道", station_id: 1, station_name: "模拟站", price_source: "channel_override",
  groups: ["公开分组"], input_price: 0, output_price: null, official_pricing: { input_price: 0, output_price: null },
}] })

test("runtime snapshot validation accepts zero and unknown prices but rejects fields that break display or conceal prices", () => {
  const view = pricedSample()
  const item = view.items[0]
  assert.equal(validPublicPricingView(view, 1), true)
  assert.equal(validPublicPricingView({ ...view, public_groups_authoritative: false }, 1), true)
  assert.equal(validPublicPricingView({ ...view, public_groups_authoritative: undefined }, 1), true)
  assert.equal(validPublicPricingView({ ...view, public_groups: [{ name: "免费分组", rate_multiplier: 0 }] }, 1), true)
  assert.equal(validPublicPricingView({ ...view, items: [{ ...item, groups: null, official_pricing: null }] }, 1), true, "legacy optional null values remain safe")
  const malformed: unknown[] = [
    { ...view, currency: "invalid" },
    { ...view, public_groups_authoritative: "true" },
    { ...view, public_groups: [{ name: "公开分组", rate_multiplier: -1 }] },
    { ...view, public_groups: [{ name: "公开分组", rate_multiplier: "1" }] },
    ...[
      { provider: 123 }, { billing_model: {} }, { channel_name: {} }, { groups: 0 }, { groups: [1] },
      { input_price: "0" }, { output_price: -1 }, { input_price: Number.NaN }, { input_price: Infinity },
      { official_pricing: [] }, { official_pricing: { cache_read_price: "0" } }, { fast_multiplier: "1" },
    ].map((patch) => ({ ...view, items: [{ ...item, ...patch }] })),
  ]
  for (const value of malformed) assert.equal(validPublicPricingView(value, 1), false, JSON.stringify(value))
  assert.equal(validPublicPricingView(view, 2), false)
})

const groupedSample = (): PublicModelPricingView => sample({
  public_groups: [
    { id: 11, name: "公开组A", rate_multiplier: 2, updated_at: "2024-01-01T00:00:00Z" },
    { id: 12, name: "公开组B", rate_multiplier: 3, updated_at: "2024-01-01T00:00:00Z" },
  ],
  items: [
    { ...pricedSample().items[0], model: "only-a", company: "A厂商", channel_id: 1, platform: "only-a-platform", billing_mode: "per_request", per_request_price: 0.1, groups: ["公开组A"] },
    { ...pricedSample().items[0], model: "only-b", company: "B厂商", channel_id: 2, platform: "only-b-platform", billing_mode: "token", input_price: 3e-6, groups: ["公开组B"] },
    { ...pricedSample().items[0], model: "shared", company: "B厂商", channel_id: 2, platform: "only-b-platform", billing_mode: "token", input_price: 1.5e-6, groups: ["公开组A", "公开组B"] },
  ],
  summary: { models: 3, companies: 2, channels: 2, companies_list: ["A厂商", "B厂商"], platforms: ["only-a-platform", "only-b-platform"], billing_modes: ["per_request", "token"] },
})

test("cold and older snapshots remove newly hidden public groups while preserving surviving prices and provenance", () => {
  const previous = groupedSample()
  const original = JSON.stringify(previous)
  for (const updated_at of ["", "0001-01-01T00:00:00Z", "2023-01-01T00:00:00Z"]) {
    const next = sample({ updated_at, public_groups: [{ id: 12, name: "公开组B", rate_multiplier: 99 }], refreshing: true, data_complete: false })
    const selected = selectPublicPricingView(previous, next)
    assert.equal(selected.updated_at, previous.updated_at)
    assert.equal(selected.stale, true)
    assert.equal(selected.refreshing, true)
    assert.deepEqual(selected.public_groups, [{ ...previous.public_groups![1], stale: true }], "cold multipliers and timestamps cannot reprice retained rows")
    assert.deepEqual(selected.items, [previous.items[1], { ...previous.items[2], groups: ["公开组B"] }])
    assert.deepEqual(selected.summary, { models: 2, companies: 1, channels: 1, companies_list: ["B厂商"], platforms: ["only-b-platform"], billing_modes: ["token"] })
    const storage = memoryStorage()
    writePublicPricingCache(selected, storage)
    assert.deepEqual(readPublicPricingCache(1, storage)?.items, selected.items, "reload cannot resurrect newly hidden rows")
    assert.equal(readPublicPricingCache(1, storage)?.updated_at, previous.updated_at)
  }
  assert.equal(JSON.stringify(previous), original, "filtering never mutates the previous sample")
})

test("explicitly authoritative cold empty public sets drop historical rows even without a collection time", () => {
  const previous = groupedSample()
  for (const updated_at of ["", "0001-01-01T00:00:00Z", "2023-01-01T00:00:00Z"]) {
    for (const public_groups of [[], undefined, [{ id: 99, name: "公开组A", rate_multiplier: 1 }]]) {
      const selected = selectPublicPricingView(previous, sample({ updated_at, public_groups, public_groups_authoritative: true }))
      assert.deepEqual(selected.public_groups, [])
      assert.deepEqual(selected.items, [])
      assert.deepEqual(selected.summary, { models: 0, companies: 0, channels: 0, companies_list: [], platforms: [], billing_modes: [] })
      assert.equal(selected.updated_at, previous.updated_at)
      assert.equal(selected.public_groups_authoritative, true)
      const storage = memoryStorage()
      writePublicPricingCache(selected, storage)
      assert.deepEqual(readPublicPricingCache(1, storage)?.items, [], "an authoritative empty public set stays empty after reload")
    }
  }
})

test("unknown public groups on cold and older replies preserve cached prices, groups, summary and sample time", () => {
  const previous = groupedSample()
  const original = JSON.stringify(previous)
  for (const updated_at of ["", "0001-01-01T00:00:00Z", "2023-01-01T00:00:00Z"]) {
    for (const public_groups of [undefined, [], [{ id: 12, name: "公开组B", rate_multiplier: 99 }]]) {
      for (const public_groups_authoritative of [false, undefined]) {
        const selected = selectPublicPricingView(previous, sample({ updated_at, public_groups, public_groups_authoritative, refreshing: true, data_complete: false }))
        assert.deepEqual(selected, { ...previous, stale: true, refreshing: true, public_groups: previous.public_groups?.map((group) => ({ ...group, stale: true })) })
        assert.equal(selected.items, previous.items)
        assert.equal(selected.summary, previous.summary)
        const storage = memoryStorage()
        writePublicPricingCache(selected, storage)
        const restored = readPublicPricingCache(1, storage)
        assert.deepEqual(restored?.items, previous.items, "unknown visibility cannot erase saved prices")
        assert.deepEqual(restored?.summary, previous.summary)
        assert.equal(restored?.updated_at, previous.updated_at)
      }
    }
  }
  assert.equal(JSON.stringify(previous), original, "unknown replies never mutate the previous sample")
  const legacy = { ...previous, public_groups_authoritative: undefined, public_groups: undefined }
  const selected = selectPublicPricingView(legacy, sample({ updated_at: "", public_groups: [], public_groups_authoritative: false }))
  assert.equal(selected.items, legacy.items, "legacy cached rows survive when neither view has authoritative group metadata")
  assert.equal(selected.summary, legacy.summary)
  assert.equal(selected.updated_at, legacy.updated_at)
})

test("unchanged cold visibility preserves complete historical rows and summary without fabricating a new sample", () => {
  const previous = groupedSample()
  const next = sample({ updated_at: "", public_groups: previous.public_groups, refreshing: true })
  const selected = selectPublicPricingView(previous, next)
  assert.deepEqual(selected, { ...previous, stale: true, refreshing: true, public_groups: previous.public_groups?.map((group) => ({ ...group, stale: true })) })
  assert.equal(selected.items[0], previous.items[0])
  assert.equal(selected.summary, previous.summary)
  const legacy = { ...previous, public_groups: undefined }
  assert.deepEqual(selectPublicPricingView(legacy, next).items, previous.items, "legacy items without group metadata still intersect the current explicit public names")
})

test("malformed cache reads are rejected and writes cannot replace already persisted valid prices", () => {
  const storage = memoryStorage()
  const previous = pricedSample()
  writePublicPricingCache(previous, storage)
  const original = storage.getItem(publicPricingCacheKey(1))
  const malformed = { ...pricedSample(), updated_at: "2026-12-04T01:02:03Z", items: [{ ...previous.items[0], billing_model: 123 }] } as unknown as PublicModelPricingView
  writePublicPricingCache(malformed, storage)
  assert.equal(storage.getItem(publicPricingCacheKey(1)), original)
  storage.setItem(publicPricingCacheKey(1), JSON.stringify({ data: malformed }))
  assert.equal(readPublicPricingCache(1, storage), null)
})
