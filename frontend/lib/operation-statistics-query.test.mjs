import assert from "node:assert/strict"
import { createRequire } from "node:module"
import { dirname, resolve } from "node:path"
import { test } from "node:test"
import { fileURLToPath, pathToFileURL } from "node:url"

// Bundle the real reader with an offline guard; no live API can be called.
const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireVite = createRequire(createRequire(`${root}/package.json`).resolve("vite"))
const { build } = await import(pathToFileURL(requireVite.resolve("esbuild")).href)
const compiled = await build({
  entryPoints: [resolve(root, "lib/operation-statistics-query.ts")],
  bundle: true, write: false, platform: "node", format: "esm", target: "node24",
  plugins: [{ name: "offline-cost-statistics", setup(build) {
    build.onResolve({ filter: /^@\/lib\/api$/ }, () => ({ path: "offline-api", namespace: "fixture" }))
    build.onLoad({ filter: /.*/, namespace: "fixture" }, () => ({ contents: 'export function apiFetch() { throw new Error("MOCK-ONLY: live API forbidden") }', loader: "js" }))
  } }],
})
const { OperationStatisticsQuery, operationStatisticsQuery } = await import(`data:text/javascript;base64,${Buffer.from(compiled.outputFiles[0].text).toString("base64")}`)
const now = Date.parse("2026-12-03T12:00:00Z")
function snapshot(patch = {}) {
  return {
    range: "today", configuration_key: "a".repeat(64), display_configuration_key: "b".repeat(64),
    updated_at: "2026-12-03T12:00:04Z", source_updated_at: "2026-12-03T12:00:02Z",
    range_start: "2026-12-03T00:00:00Z", range_end: "2026-12-03T12:00:00Z", interval_kind: "calendar",
    complete: true, display_complete: true, stale: false, refreshing: false,
    ledger: { income_amount: 150, expense_amount: 100, net_amount: 50, account_purchase_amount: 40, upstream_recharge_amount: 60, relay_revenue_amount: 125, entry_count: 2 },
    breakdown: [], local_pool: { total_count: 0, ready_count: 0, deployed_count: 0, disabled_count: 0, unlinked_count: 0, purchase_cost: 0, active_purchase_cost: 0, expected_quota: 0 },
    ...patch,
  }
}
function deferred() {
  let resolve, reject
  const promise = new Promise((a, b) => { resolve = a; reject = b })
  return { promise, resolve, reject }
}
async function flush() { for (let i = 0; i < 20; i++) await Promise.resolve() }
function environment(t) {
  const descriptors = Object.fromEntries(["document", "window"].map((name) => [name, Object.getOwnPropertyDescriptor(globalThis, name)]))
  const document = new EventTarget(), window = new EventTarget()
  let hidden = false
  Object.defineProperty(document, "hidden", { get: () => hidden })
  Object.defineProperty(globalThis, "document", { configurable: true, value: document })
  Object.defineProperty(globalThis, "window", { configurable: true, value: window })
  t.mock.timers.enable({ apis: ["Date", "setTimeout"], now })
  const subscriptions = []
  t.after(() => {
    subscriptions.forEach((unsubscribe) => unsubscribe())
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
function assertCapture(actual, expected) {
  for (const key of ["range", "configuration_key", "display_configuration_key", "range_start", "range_end", "updated_at", "source_updated_at", "ledger", "breakdown", "local_pool"]) assert.deepEqual(actual[key], expected[key], key)
}

test("six ranges have separate singleton stores", () => {
  const ranges = ["today", "yesterday", "24h", "7d", "30d", "all"]
  for (const range of ranges) assert.equal(operationStatisticsQuery(range), operationStatisticsQuery(range))
  assert.equal(new Set(ranges.map(operationStatisticsQuery)).size, 6)
})

test("StrictMode, many consumers, re-entrant and manual reads join one request; next poll is 15 seconds after completion", async (t) => {
  const env = environment(t), held = deferred()
  let calls = 0, active = 0, maximum = 0
  const query = new OperationStatisticsQuery("today", async () => {
    calls++; active++; maximum = Math.max(maximum, active)
    try { return await held.promise } finally { active-- }
  })
  const trial = env.subscribe(query)
  trial()
  env.subscribe(query)
  for (let i = 0; i < 3; i++) env.subscribe(query)
  query.refreshForTick(0)
  const first = query.read()
  query.refreshForTick(1); query.refreshForTick(1); env.focus()
  assert.equal(query.read(), first)
  await env.advance(60_000)
  assert.equal(calls, 1)
  held.resolve(snapshot())
  await first
  await env.advance(14_999)
  assert.equal(calls, 1)
  await env.advance(1)
  assert.equal(calls, 2)
  assert.equal(maximum, 1)
})

test("a re-entrant read joins the installed promise before publication", async (t) => {
  const env = environment(t)
  let calls = 0, joined
  const query = new OperationStatisticsQuery("today", async () => { calls++; return snapshot() })
  env.subscribe(query, () => { if (query.getSnapshot().reading) joined = query.read() })
  const request = query.read()
  assert.equal(joined, request)
  await request
  assert.equal(calls, 1)
})

test("no consumers stop polling; immediate remount and changed old tick do not duplicate", async (t) => {
  const env = environment(t)
  let calls = 0
  const query = new OperationStatisticsQuery("today", async () => { calls++; return snapshot() })
  let leave = env.subscribe(query)
  query.refreshForTick(0)
  await query.read()
  leave(); leave = env.subscribe(query); query.refreshForTick(1)
  await flush()
  assert.equal(calls, 1)
  leave()
  await env.advance(60_000)
  assert.equal(calls, 1)
  env.subscribe(query); query.refreshForTick(6)
  await query.read()
  assert.equal(calls, 2)
  query.refreshForTick(7); query.refreshForTick(7)
  await flush()
  assert.equal(calls, 3)
})

test("hidden subscription and in-flight completion pause; restored visibility checks immediately even inside 800ms", async (t) => {
  const env = environment(t), held = deferred()
  let calls = 0
  const query = new OperationStatisticsQuery("today", async () => { calls++; return calls === 1 ? held.promise : snapshot() })
  env.visibility(true); env.subscribe(query); query.refreshForTick(0)
  await env.advance(45_000)
  assert.equal(calls, 0)
  env.visibility(false)
  await flush()
  assert.equal(calls, 1)
  env.visibility(true); held.resolve(snapshot())
  await flush()
  await env.advance(45_000)
  query.refreshForTick(1); env.focus()
  assert.equal(calls, 1)
  env.visibility(false); env.focus()
  await flush()
  assert.equal(calls, 2)
  env.visibility(true)
  await env.advance(100)
  env.visibility(false); env.focus()
  await flush(); env.focus(); await flush()
  assert.equal(calls, 3)
  await env.advance(15_000)
  assert.equal(calls, 4)
})

test("partial, scope rotation, older and failed responses preserve original capture; failures stay historical during retry", async (t) => {
  const env = environment(t)
  let next = snapshot(), failure
  const query = new OperationStatisticsQuery("today", async () => { if (failure) throw failure; return next })
  env.subscribe(query)
  await query.read()
  const original = query.getSnapshot().data
  for (const candidate of [
    snapshot({ configuration_key: "c".repeat(64), complete: false, display_complete: false, updated_at: undefined, source_updated_at: undefined, range_end: "2026-12-04T00:00:00Z" }),
    snapshot({ updated_at: "2026-12-03T11:00:00Z", ledger: { ...original.ledger, income_amount: 0 } }),
    snapshot({ complete: false, display_complete: true, updated_at: "2026-12-04T12:00:00Z" }),
  ]) {
    next = candidate
    await query.read()
    assertCapture(query.getSnapshot().data, original)
    assert.equal(query.getSnapshot().data.stale, true)
  }
  failure = new Error("MOCK-ONLY: snapshot read failed")
  await assert.rejects(query.read(), /snapshot read failed/)
  assertCapture(query.getSnapshot().data, original)
  const retained = query.getSnapshot().data
  const retry = query.read()
  assert.equal(query.getSnapshot().error, "MOCK-ONLY: snapshot read failed", "retry cannot momentarily relabel history as fresh")
  await assert.rejects(retry)
  assert.equal(query.getSnapshot().data, retained)
  failure = null
  next = snapshot({ configuration_key: "c".repeat(64), updated_at: "2026-12-04T12:00:00Z" })
  await env.advance(15_000)
  assert.equal(query.getSnapshot().error, null)
  assert.equal(query.getSnapshot().data, next)
})

test("late replies settle only their own range while the selected range keeps its own timer", async (t) => {
  const env = environment(t), held = deferred()
  let todayCalls = 0, yesterdayCalls = 0
  const today = new OperationStatisticsQuery("today", async () => { todayCalls++; return held.promise })
  const yesterday = new OperationStatisticsQuery("yesterday", async () => { yesterdayCalls++; return snapshot({ range: "yesterday", ledger: { ...snapshot().ledger, income_amount: 7 } }) })
  const leave = env.subscribe(today)
  const pending = today.read()
  await flush()
  leave()
  env.subscribe(yesterday)
  await yesterday.read()
  assert.equal(yesterday.getSnapshot().data.ledger.income_amount, 7)
  assert.equal(today.getSnapshot().data, null)
  held.resolve(snapshot())
  await pending
  assert.equal(today.getSnapshot().data.ledger.income_amount, 150)
  assert.equal(yesterday.getSnapshot().data.ledger.income_amount, 7, "late today cannot contaminate selected yesterday")
  await env.advance(15_000)
  assert.equal(todayCalls, 1, "inactive range does not reschedule after its late completion")
  assert.equal(yesterdayCalls, 2)
})

test("legacy and malformed replies cannot replace validated history; correct display-only restore survives remount", async (t) => {
  const env = environment(t)
  let next = snapshot({ complete: false, display_complete: true, stale: true }), failure
  const query = new OperationStatisticsQuery("today", async () => { if (failure) throw failure; return next })
  const leave = env.subscribe(query)
  await query.read()
  const original = query.getSnapshot().data
  for (const patch of [{ range: "7d" }, { configuration_key: undefined }, { display_configuration_key: undefined }, { complete: undefined }, { display_complete: undefined }, { updated_at: undefined }, { ledger: null }]) {
    next = snapshot(patch)
    await assert.rejects(query.read(), /成本统计响应/)
    assertCapture(query.getSnapshot().data, original)
  }
  leave(); await env.advance(1_000)
  failure = new Error("MOCK-ONLY: returning range failed")
  env.subscribe(query)
  await assert.rejects(query.read(), /returning range failed/)
  assertCapture(query.getSnapshot().data, original)
})
