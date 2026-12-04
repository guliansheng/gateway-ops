import assert from "node:assert/strict"
import { createRequire } from "node:module"
import { dirname, resolve } from "node:path"
import { test } from "node:test"
import { fileURLToPath, pathToFileURL } from "node:url"

// Compile the real store and selector in memory using the already installed
// Vite toolchain. apiFetch is an explicit offline guard, not a live backend.
const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireVite = createRequire(createRequire(`${root}/package.json`).resolve("vite"))
const { build } = await import(pathToFileURL(requireVite.resolve("esbuild")).href)
const compiled = await build({
  entryPoints: [resolve(root, "lib/channel-statistics-query.ts")],
  bundle: true, write: false, platform: "node", format: "esm", target: "node24",
  plugins: [{
    name: "offline-statistics-query",
    setup(build) {
      build.onResolve({ filter: /^@\/lib\/api$/ }, () => ({ path: "offline-api", namespace: "fixture" }))
      build.onLoad({ filter: /.*/, namespace: "fixture" }, () => ({
        contents: 'export function apiFetch() { throw new Error("MOCK-ONLY: live API is forbidden") }', loader: "js",
      }))
      build.onResolve({ filter: /^@\/lib\/channel-statistics$/ }, () => ({ path: resolve(root, "lib/channel-statistics.ts") }))
    },
  }],
})
const { ChannelStatisticsQuery, channelStatisticsQuery } = await import(`data:text/javascript;base64,${Buffer.from(compiled.outputFiles[0].text).toString("base64")}`)

const now = Date.parse("2026-12-03T00:00:00Z")
function snapshot(patch = {}) {
  return {
    range: "today", configuration_key: "mock-config-a", complete: true, stale: false, refreshing: false,
    range_start: "2026-12-03T00:00:00Z", range_end: "2026-12-03T12:00:00Z", updated_at: "2026-12-03T12:00:04Z",
    metrics: [{ channel_id: 1, user_charge_amount: 150, consumption_amount: 100, cumulative_recharge_amount: 200, matched_account_count: 1, user_charge_complete: true, current_balance: 100 }],
    summary: { consumption_amount: 100, cumulative_recharge_amount: 200, user_charge_amount: 175, excluded_user_charge_amount: 0, matched_account_count: 1, user_charge_complete: true, user_charge_breakdown: { channel_amount: 150, channel_complete: true, unlinked_amount: 25 } },
    ...patch,
  }
}
function deferred() {
  let resolve, reject
  const promise = new Promise((a, b) => { resolve = a; reject = b })
  return { promise, resolve, reject }
}
async function flush() {
  for (let i = 0; i < 20; i++) await Promise.resolve()
}
function environment(t) {
  const descriptors = Object.fromEntries(["document", "window"].map((name) => [name, Object.getOwnPropertyDescriptor(globalThis, name)]))
  const document = new EventTarget()
  const window = new EventTarget()
  let hidden = false
  Object.defineProperty(document, "hidden", { get: () => hidden })
  Object.defineProperty(globalThis, "document", { configurable: true, value: document })
  Object.defineProperty(globalThis, "window", { configurable: true, value: window })
  t.mock.timers.enable({ apis: ["Date", "setTimeout"], now })
  const subscriptions = []
  t.after(() => {
    for (const unsubscribe of subscriptions) unsubscribe()
    for (const name of ["document", "window"]) {
      if (descriptors[name]) Object.defineProperty(globalThis, name, descriptors[name])
      else Reflect.deleteProperty(globalThis, name)
    }
  })
  return {
    subscribe(query, listener = () => {}) { const unsubscribe = query.subscribe(listener); subscriptions.push(unsubscribe); return unsubscribe },
    visibility(value) { hidden = value; document.dispatchEvent(new Event("visibilitychange")) },
    focus() { window.dispatchEvent(new Event("focus")) },
    async advance(ms) { t.mock.timers.tick(ms); await flush() },
  }
}

test("all six range keys share one store per range, never another range", () => {
  const ranges = ["today", "yesterday", "24h", "7d", "30d", "all"]
  for (const range of ranges) assert.equal(channelStatisticsQuery(range), channelStatisticsQuery(range))
  assert.equal(new Set(ranges.map(channelStatisticsQuery)).size, ranges.length)
})

test("StrictMode, four consumers, manual refresh and invalidations share one serial request", async (t) => {
  const env = environment(t)
  const held = deferred()
  let calls = 0, active = 0, maxActive = 0
  const query = new ChannelStatisticsQuery("today", async () => {
    calls++; active++; maxActive = Math.max(maxActive, active)
    try { return await held.promise } finally { active-- }
  })
  const cleanup = env.subscribe(query)
  cleanup() // StrictMode's trial subscription.
  for (let i = 0; i < 4; i++) env.subscribe(query)
  query.refreshForTick(0)
  const first = query.read()
  assert.equal(query.read(), first)
  query.refreshForTick(1)
  query.refreshForTick(1)
  env.focus()
  await flush()
  assert.equal(calls, 1)
  assert.equal(query.getSnapshot().reading, true)
  await env.advance(60_000)
  assert.equal(calls, 1, "no polling overlaps a slow GET")
  held.resolve(snapshot())
  await first
  assert.equal(query.getSnapshot().reading, false)
  assert.equal(maxActive, 1)
  await env.advance(14_999)
  assert.equal(calls, 1, "15 seconds are counted after completion, not request start")
  await env.advance(1)
  assert.equal(calls, 2)
  assert.equal(maxActive, 1)
})

test("a subscriber's re-entrant refetch joins the promise installed before publication", async (t) => {
  const env = environment(t)
  let calls = 0
  const query = new ChannelStatisticsQuery("today", async () => { calls++; return snapshot() })
  let joined
  env.subscribe(query, () => { if (query.getSnapshot().reading) joined = query.read() })
  const request = query.read()
  assert.equal(joined, request)
  await request
  assert.equal(calls, 1)
})

test("unmount stops polling; settled StrictMode remount and old refresh ticks do not duplicate reads", async (t) => {
  const env = environment(t)
  let calls = 0
  const query = new ChannelStatisticsQuery("today", async () => { calls++; return snapshot() })
  let cleanup = env.subscribe(query)
  query.refreshForTick(0)
  await query.read()
  cleanup()
  cleanup = env.subscribe(query)
  query.refreshForTick(1)
  await flush()
  assert.equal(calls, 1, "fast response remount is deduped even when the context tick changed")
  cleanup()
  await env.advance(60_000)
  assert.equal(calls, 1, "no consumers means no timer")
  env.subscribe(query)
  query.refreshForTick(5)
  await query.read()
  assert.equal(calls, 2, "returning range gets exactly one subscription check")
  query.refreshForTick(6)
  query.refreshForTick(6)
  await flush()
  assert.equal(calls, 3, "all consumers join one subsequent invalidation")
})

test("hidden pages pause and even a sub-800ms visibility return checks immediately once", async (t) => {
  const env = environment(t)
  let calls = 0
  const query = new ChannelStatisticsQuery("today", async () => { calls++; return snapshot() })
  env.subscribe(query)
  query.refreshForTick(0)
  await query.read()
  env.visibility(true)
  await env.advance(100)
  env.visibility(false)
  env.focus()
  await flush()
  env.focus() // Also dedupe a focus delivered after the quick GET completes.
  await flush()
  assert.equal(calls, 2, "visibility recovery is not swallowed by remount's 800ms window")
  env.visibility(true)
  query.refreshForTick(1)
  env.focus()
  await env.advance(60_000)
  assert.equal(calls, 2)
  env.visibility(false)
  env.focus()
  await flush()
  assert.equal(calls, 3)
  await env.advance(15_000)
  assert.equal(calls, 4, "visible pages resume the normal cadence")
})

test("initially hidden subscription waits; an in-flight hidden read finishes without rescheduling", async (t) => {
  const env = environment(t)
  const held = deferred()
  let calls = 0
  const query = new ChannelStatisticsQuery("today", async () => { calls++; return calls === 1 ? held.promise : snapshot() })
  env.visibility(true)
  env.subscribe(query)
  query.refreshForTick(0)
  await env.advance(45_000)
  assert.equal(calls, 0)
  env.visibility(false)
  await flush()
  assert.equal(calls, 1)
  env.visibility(true)
  held.resolve(snapshot())
  await flush()
  await env.advance(45_000)
  assert.equal(calls, 1)
  env.visibility(false)
  await flush()
  assert.equal(calls, 2)
})

test("partial, failed and older reads preserve the same complete amounts and original times", async (t) => {
  const env = environment(t)
  let next = snapshot(), failure
  const query = new ChannelStatisticsQuery("today", async () => { if (failure) throw failure; return next })
  env.subscribe(query)
  await query.read()
  const original = query.getSnapshot().data
  next = snapshot({ complete: false, metrics: [], updated_at: undefined, range_end: "2026-12-03T12:15:00Z", refreshing: true, collection_issue: "collecting" })
  await query.read()
  assert.deepEqual(query.getSnapshot().data.metrics, original.metrics)
  assert.deepEqual(query.getSnapshot().data.summary, original.summary)
  assert.equal(query.getSnapshot().data.range_end, original.range_end)
  assert.equal(query.getSnapshot().data.updated_at, original.updated_at)
  assert.equal(query.getSnapshot().data.stale, true)
  failure = new Error("模拟统计GET失败")
  await assert.rejects(query.read(), /模拟统计GET失败/)
  assert.equal(query.getSnapshot().error, "模拟统计GET失败")
  assert.deepEqual(query.getSnapshot().data.metrics, original.metrics)
  assert.equal(query.getSnapshot().data.updated_at, original.updated_at)
  failure = null
  next = snapshot({ updated_at: "2026-12-03T11:00:00Z", metrics: [] })
  await query.read()
  assert.deepEqual(query.getSnapshot().data.metrics, original.metrics)
  assert.equal(query.getSnapshot().data.updated_at, original.updated_at)
  next = snapshot({ updated_at: "2026-12-03T12:20:00Z", metrics: [] })
  await env.advance(15_000)
  assert.equal(query.getSnapshot().error, null)
  assert.equal(query.getSnapshot().data.updated_at, next.updated_at)
  assert.deepEqual(query.getSnapshot().data.metrics, [])
})

test("same-range scope changes and malformed responses retain historical money with its original identity", async (t) => {
  const env = environment(t)
  let next = snapshot()
  const query = new ChannelStatisticsQuery("today", async () => next)
  env.subscribe(query)
  await query.read()
  next = snapshot({ configuration_key: "mock-config-b", complete: false, metrics: [], updated_at: undefined })
  await query.read()
  assert.deepEqual(query.getSnapshot().data.metrics, snapshot().metrics)
  assert.equal(query.getSnapshot().data.configuration_key, "mock-config-a", "the previous real money remains associated with its true configuration")
  assert.equal(query.getSnapshot().data.updated_at, "2026-12-03T12:00:04Z")
  assert.equal(query.getSnapshot().data.stale, true)
  next = snapshot({ configuration_key: "mock-config-b" })
  await query.read()
  for (const patch of [
    { range: "7d" }, { configuration_key: "" }, { complete: "true" },
    { updated_at: undefined }, { updated_at: "not-a-time" }, { summary: null }, { metrics: null },
  ]) {
    next = snapshot({ configuration_key: "mock-config-b", ...patch })
    await assert.rejects(query.read(), /统计响应/)
    assert.equal(query.getSnapshot().data.configuration_key, "mock-config-b")
    assert.equal(query.getSnapshot().data.updated_at, "2026-12-03T12:00:04Z")
  }
  next = snapshot({ configuration_key: "mock-config-c", metrics: null })
  await assert.rejects(query.read(), /统计响应不完整/)
  assert.equal(query.getSnapshot().data.configuration_key, "mock-config-b", "a malformed response cannot erase validated same-range historical money")
  assert.deepEqual(query.getSnapshot().data.metrics, snapshot().metrics)
  assert.equal(query.getSnapshot().data.updated_at, "2026-12-03T12:00:04Z")
  assert.ok(query.getSnapshot().data.stale || query.getSnapshot().error != null, "retained data must be marked historical by the store or its read error")
})

test("stable display configuration preserves completed bounds and exact tokens across window changes, failures and partial reads", async (t) => {
  const env = environment(t)
  let next = snapshot({ display_configuration_key: "stable-source-config", configuration_key: "old-day" }), failure
  const query = new ChannelStatisticsQuery("today", async () => { if (failure) throw failure; return next })
  env.subscribe(query)
  await query.read()
  const original = query.getSnapshot().data
  next = snapshot({ display_configuration_key: "stable-source-config", configuration_key: "new-day", complete: false, metrics: [], updated_at: undefined, range_start: "2026-12-04T00:00:00Z", range_end: "2026-12-04T12:00:00Z", refreshing: true })
  await query.read()
  let retained = query.getSnapshot().data
  for (const key of ["configuration_key", "range_start", "range_end", "updated_at"]) assert.equal(retained[key], original[key], key)
  assert.deepEqual(retained.metrics, original.metrics)
  assert.equal(retained.stale, true)
  failure = new Error("MOCK-ONLY: new-window read failed")
  await assert.rejects(query.read(), /new-window read failed/)
  assert.equal(query.getSnapshot().data, retained)
  failure = null
  next = snapshot({ display_configuration_key: "stable-source-config", configuration_key: "new-day", range_start: "2026-12-04T00:00:00Z", range_end: "2026-12-04T12:00:00Z", updated_at: "2026-12-04T12:00:04Z" })
  await query.read()
  assert.equal(query.getSnapshot().data, next, "only a completed current snapshot replaces historical provenance")
  next = snapshot({ display_configuration_key: "other-source-config", configuration_key: "other-day", complete: false, metrics: [], updated_at: undefined })
  await query.read()
  assert.deepEqual(query.getSnapshot().data.metrics, next.metrics.length ? next.metrics : original.metrics)
  assert.equal(query.getSnapshot().data.configuration_key, "new-day", "scope changes preserve the old projection rather than borrowing its amounts under a new token")
  assert.equal(query.getSnapshot().data.updated_at, "2026-12-04T12:00:04Z")
  assert.equal(query.getSnapshot().data.stale, true)
})

test("a cold store restores display-only history and retains its original money and times across scope rotation, failures and remount", async (t) => {
  const env = environment(t)
  let next = snapshot({ complete: false, display_complete: true, stale: true, refreshing: true, collection_issue: "collecting", configuration_key: "original-captured-private-config", display_configuration_key: "this-instance-today-and-zone" })
  const original = structuredClone(next)
  let failure
  const query = new ChannelStatisticsQuery("today", async () => { if (failure) throw failure; return next })
  let leave = env.subscribe(query)
  await query.read()
  assert.deepEqual(query.getSnapshot().data, original, "first load can show a locally validated historical projection even when no current collection is complete")
  assert.equal(query.getSnapshot().data.complete, false)
  for (const collection_issue of ["collecting", "upstream_error"]) {
    next = snapshot({ complete: false, display_complete: false, stale: false, refreshing: collection_issue === "collecting", collection_issue, configuration_key: "rotated-account-multiplier-config", display_configuration_key: "this-instance-today-and-zone", metrics: [], updated_at: undefined, range_end: "2026-12-04T12:00:00Z" })
    await query.read()
    const retained = query.getSnapshot().data
    for (const key of ["range", "configuration_key", "display_configuration_key", "range_start", "range_end", "updated_at", "collection_started_at"]) assert.equal(retained[key], original[key], key)
    assert.deepEqual(retained.metrics, original.metrics)
    assert.deepEqual(retained.summary, original.summary)
    assert.equal(retained.stale, true)
  }
  next = snapshot({ complete: false, display_complete: false, configuration_key: "unexpected-global-scope", display_configuration_key: "changed-global-display-token", metrics: null })
  await assert.rejects(query.read(), /统计响应不完整/)
  assert.deepEqual(query.getSnapshot().data.metrics, original.metrics, "a malformed new scope is not permission to blank historical display")
  assert.equal(query.getSnapshot().data.configuration_key, original.configuration_key)
  failure = new Error("MOCK-ONLY: restored history refresh failed")
  leave()
  await env.advance(1_000)
  leave = env.subscribe(query)
  await assert.rejects(query.read(), /restored history refresh failed/)
  assert.deepEqual(query.getSnapshot().data.metrics, original.metrics, "a remount reuses retained same-range history during a failed read")
  assert.equal(query.getSnapshot().data.updated_at, original.updated_at)
  leave()
})

test("a newly mounted range store has no invented historical zero while another range's history remains separate", async (t) => {
  const env = environment(t)
  const todayHistory = snapshot({ complete: false, display_complete: true, stale: true })
  const today = new ChannelStatisticsQuery("today", async () => todayHistory)
  const cold = new ChannelStatisticsQuery("7d", async () => snapshot({ range: "7d", complete: false, display_complete: false, updated_at: undefined, metrics: [] }))
  env.subscribe(today)
  env.subscribe(cold)
  await Promise.all([today.read(), cold.read()])
  assert.deepEqual(today.getSnapshot().data.metrics, todayHistory.metrics)
  assert.equal(cold.getSnapshot().data.complete, false)
  assert.equal(cold.getSnapshot().data.display_complete, false)
  assert.equal(cold.getSnapshot().data.updated_at, undefined)
  assert.deepEqual(cold.getSnapshot().data.metrics, [], "a new selected range cannot use another range's money")
})

test("late responses settle only their own range; the selected range's timer stays independent", async (t) => {
  const env = environment(t)
  const held = deferred()
  let todayCalls = 0, sevenCalls = 0
  const today = new ChannelStatisticsQuery("today", async () => { todayCalls++; return held.promise })
  const seven = new ChannelStatisticsQuery("7d", async () => { sevenCalls++; return snapshot({ range: "7d", configuration_key: "seven-config", metrics: [] }) })
  const leaveToday = env.subscribe(today)
  await flush()
  leaveToday()
  env.subscribe(seven)
  await seven.read()
  held.resolve(snapshot())
  await flush()
  assert.equal(seven.getSnapshot().data.range, "7d")
  assert.equal(seven.getSnapshot().data.configuration_key, "seven-config")
  assert.deepEqual(seven.getSnapshot().data.metrics, [])
  await env.advance(15_000)
  assert.equal(todayCalls, 1, "an obsolete range does not resume polling on completion")
  assert.equal(sevenCalls, 2)
})
