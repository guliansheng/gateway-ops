import assert from "node:assert/strict"
import { readFileSync } from "node:fs"
import { createRequire } from "node:module"
import test from "node:test"

const require = createRequire(import.meta.url)
const ts = require("typescript")
const source = readFileSync(new URL("../app/public-relay-monitor-page.tsx", import.meta.url), "utf8")
const ast = ts.createSourceFile("public-relay-monitor-page.tsx", source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX)
// Exercise the page's actual pure functions without loading React, DOM or Vite.
const names = new Set(["rangeConfig", "snapshotTime", "bucketsFor", "monitorSummary", "monitorViewHasCompleteData", "sameMonitorConfiguration", "selectMonitorView"])
const declarations = ast.statements.filter((statement) => ts.isFunctionDeclaration(statement)
  ? names.has(statement.name?.text)
  : ts.isVariableStatement(statement) && statement.declarationList.declarations.some((declaration) => names.has(declaration.name.getText(ast))))
assert.equal(declarations.length, names.size)
const compiled = ts.transpileModule(declarations.map((statement) => statement.getText(ast)).join("\n"), {
  compilerOptions: { target: ts.ScriptTarget.ES2020, module: ts.ModuleKind.None },
}).outputText
const { snapshotTime, bucketsFor, monitorSummary, monitorViewHasCompleteData, sameMonitorConfiguration, selectMonitorView } = new Function(`${compiled}\nreturn { snapshotTime, bucketsFor, monitorSummary, monitorViewHasCompleteData, sameMonitorConfiguration, selectMonitorView };`)()

function freshView(offset = 0) {
  const now = new Date(Date.UTC(2026, 11, 2, 8, 0) + offset * 1000).toISOString()
  const group = { external_id: 101, name: "纯函数模拟分组", description: "模拟描述", platform: "openai", group_status: "active", enabled: true, rate_multiplier: 0.5, status: "available", data_complete: true, updated_at: now, success_count: 90, failure_count: 10, cache_sample_status: "ready", cache_rate: 0.75, cache_rate_prompt_tokens: 400, cache_rate_read_tokens: 300, first_token_ms: 120, buckets: [{ start_at: now, end_at: now, total: 100, success_count: 90, failure_count: 10, availability: 0.9, data_complete: true }] }
  return { station_id: 1, station_name: "模拟站", range: "90m", configuration_key: "scope-a", summary_complete: true, updated_at: now, groups: [group], summary: { total: 1, available: 1, degraded: 0, unavailable: 0, idle: 0, disabled: 0, unknown: 0 } }
}

function partialView(offset = 1) {
  const view = freshView(offset)
  return { ...view, summary_complete: false, refreshing: true, groups: view.groups.map((group) => ({ ...group, data_complete: false, success_count: 1, cache_sample_status: "incomplete", collection_issue: "collecting", buckets: [{ start_at: group.updated_at, end_at: group.updated_at, total: 1, success_count: 1, data_complete: false }] })) }
}

function twoGroupView(offset = 0) {
  const view = freshView(offset)
  const other = { ...structuredClone(view.groups[0]), external_id: 102, name: "第二模拟分组", success_count: 50, failure_count: 50, cache_rate: 0.25, cache_rate_read_tokens: 100, buckets: view.groups[0].buckets.map((bucket) => ({ ...bucket, success_count: 50, failure_count: 50, availability: 0.5 })) }
  view.groups.push(other)
  return view
}

const historicalSummary = { coherent: true, availability: 0.9, completeGroupCount: 1, cacheRate: 0.75, cacheGroupCount: 1 }
const unknownSummary = { coherent: false, availability: null, completeGroupCount: null, cacheRate: null, cacheGroupCount: null }
const metricKeys = ["updated_at", "data_complete", "success_count", "failure_count", "cache_rate", "cache_sample_status", "cache_rate_prompt_tokens", "cache_rate_read_tokens", "first_token_ms", "buckets"]
function measuredGroup(group) {
  return Object.fromEntries(metricKeys.map((key) => [key, group[key]]))
}

test("coherent historical snapshots retain measured totals independently from freshness", () => {
  const view = freshView()
  assert.deepEqual(monitorSummary({ ...view, stale: true }, "90m"), historicalSummary)
  assert.deepEqual(monitorSummary({ ...view, refreshing: true }, "90m"), historicalSummary)
  assert.deepEqual(monitorSummary(view, "90m"), historicalSummary)
  assert.equal(monitorViewHasCompleteData(view), true)
  assert.deepEqual(monitorSummary({ ...view, summary_complete: false }, "90m"), unknownSummary)
  assert.deepEqual(monitorSummary(null, "90m"), unknownSummary)
})

test("coherent summary weights only ready cache samples while preserving request arithmetic", () => {
  const view = freshView()
  const second = { ...structuredClone(view.groups[0]), external_id: 102, cache_rate: 0.25, cache_rate_prompt_tokens: 600, cache_rate_read_tokens: 150, buckets: [{ total: 200, success_count: 100, data_complete: true }] }
  const noCache = { ...structuredClone(view.groups[0]), external_id: 103, cache_sample_status: "insufficient", cache_rate_prompt_tokens: 1000000000, cache_rate_read_tokens: 1000000000, buckets: [{ total: 0, success_count: 0, data_complete: true }] }
  view.groups.push(second, noCache)
  assert.deepEqual(monitorSummary(view, "90m"), { coherent: true, availability: 190 / 300, completeGroupCount: 3, cacheRate: 450 / 1000, cacheGroupCount: 2 })
})

test("partial or mixed-time views never add per-group data into a misleading top-level summary", () => {
  const partial = twoGroupView()
  partial.groups[1] = { ...partial.groups[1], data_complete: false, success_count: 1000000, cache_rate_prompt_tokens: 1000000000, cache_rate_read_tokens: 1000000000 }
  assert.deepEqual(monitorSummary(partial, "90m"), unknownSummary)
  const mixed = twoGroupView()
  mixed.summary_complete = false
  mixed.groups[0].stale = true
  mixed.groups[1].updated_at = freshView(30).updated_at
  assert.ok(mixed.groups.every((group) => group.data_complete))
  assert.deepEqual(monitorSummary(mixed, "90m"), unknownSummary)
})

test("cold metadata remains available with unknown summary and no invented sample time", () => {
  for (const value of [undefined, null, "", "invalid", "0001-01-01T00:00:00Z", "1970-01-01T00:00:00Z"]) assert.equal(snapshotTime(value), undefined)
  const now = new Date().toISOString()
  assert.equal(snapshotTime(now), now)
  const cold = { ...partialView(), updated_at: "0001-01-01T00:00:00Z" }
  cold.groups = cold.groups.map((group) => ({ ...group, updated_at: cold.updated_at, buckets: [] }))
  assert.strictEqual(selectMonitorView(null, cold), cold, "first-entry metadata produces unknown cards instead of discarding the groups")
  assert.deepEqual(monitorSummary(cold, "90m"), unknownSummary)
  const buckets = bucketsFor(cold.groups[0], "90m")
  assert.equal(buckets.length, 18)
  assert.ok(buckets.every((bucket) => bucket.data_complete === false && bucket.total === 0))
  assert.ok(new Date(buckets[0].start_at).getUTCFullYear() > 1970)
})

test("repeated partial replies preserve each measured group and its original sample time", () => {
  const original = freshView()
  let selected = original
  for (let offset = 1; offset <= 5; offset++) {
    selected = selectMonitorView(selected, partialView(offset))
    assert.equal(selected.updated_at, original.updated_at)
    assert.deepEqual(measuredGroup(selected.groups[0]), measuredGroup(original.groups[0]))
    assert.equal(selected.groups[0].stale, true)
    assert.equal(selected.stale, true)
    assert.equal(selected.summary_complete, false)
    assert.equal(selected.refreshing, true)
    assert.deepEqual(monitorSummary(selected, "90m"), unknownSummary)
  }
  assert.equal(original.groups[0].stale, undefined, "selection does not mutate its input")
})

test("same private scope retains each completed group while accepting display metadata and order changes", () => {
  const original = twoGroupView()
  const next = twoGroupView(10)
  next.station_name = "改名站"
  next.summary_complete = false
  next.groups.reverse()
  next.groups = next.groups.map((group, index) => ({ ...group, name: `更新名称${index}`, description: `更新描述${index}`, platform: "anthropic", group_status: "disabled", enabled: false, rate_multiplier: 0.8 + index, data_complete: false, cache_sample_status: "incomplete", success_count: 999999 }))
  assert.equal(sameMonitorConfiguration(original, next), true)
  const selected = selectMonitorView(original, next)
  assert.deepEqual(selected.groups.map((group) => group.external_id), [102, 101])
  for (const group of selected.groups) {
    const old = original.groups.find((item) => item.external_id === group.external_id)
    const metadata = next.groups.find((item) => item.external_id === group.external_id)
    assert.deepEqual(measuredGroup(group), measuredGroup(old))
    for (const field of ["name", "description", "platform", "group_status", "enabled", "rate_multiplier"]) assert.equal(group[field], metadata[field])
    assert.equal(group.stale, true)
  }
  assert.equal(selected.station_name, "改名站")
  assert.deepEqual(monitorSummary(selected, "90m"), unknownSummary)
})

test("mixed group replacement advances only the completed group and suppresses cross-time summary", () => {
  const original = twoGroupView()
  const next = twoGroupView(30)
  next.summary_complete = false
  next.groups[0] = { ...next.groups[0], data_complete: false, success_count: 999999, cache_sample_status: "incomplete" }
  next.groups[1].success_count = 80
  next.groups[1].buckets[0].success_count = 80
  const selected = selectMonitorView(original, next)
  assert.deepEqual(measuredGroup(selected.groups[0]), measuredGroup(original.groups[0]))
  assert.equal(selected.groups[0].stale, true)
  assert.strictEqual(selected.groups[1], next.groups[1], "a new complete group is not held back by another group's collection")
  assert.equal(selected.groups[1].updated_at, next.updated_at)
  assert.notEqual(selected.groups[0].updated_at, selected.groups[1].updated_at)
  assert.equal(selected.summary_complete, false)
  assert.deepEqual(monitorSummary(selected, "90m"), unknownSummary)
})

test("failed-request history survives cold replies without changing original group metrics or time", () => {
  const original = { ...freshView(), stale: true, refreshing: false }
  original.groups = original.groups.map((group) => ({ ...group, stale: true }))
  const cold = { ...partialView(), updated_at: "0001-01-01T00:00:00Z", refreshing: false }
  cold.groups = cold.groups.map((group) => ({ ...group, updated_at: cold.updated_at }))
  const selected = selectMonitorView(selectMonitorView(original, partialView()), cold)
  assert.equal(selected.updated_at, original.updated_at)
  assert.deepEqual(selected.groups, original.groups)
  assert.equal(selected.refreshing, false)
  assert.equal(selected.summary_complete, false)
  assert.deepEqual(monitorSummary(selected, "90m"), unknownSummary)
})

test("saved stale data renders on initial entry and incomplete work preserves its per-group sample", () => {
  const saved = { ...freshView(), stale: true, refreshing: true }
  assert.strictEqual(selectMonitorView(null, saved), saved)
  const selected = selectMonitorView(saved, partialView())
  assert.equal(selected.updated_at, saved.updated_at)
  assert.deepEqual(measuredGroup(selected.groups[0]), measuredGroup(saved.groups[0]))
  assert.equal(selected.groups[0].stale, true)
  assert.equal(selected.summary_complete, false)
})

test("a newer complete response replaces historical groups and restores a coherent summary", () => {
  const original = selectMonitorView(freshView(), partialView())
  const next = { ...freshView(5), refreshing: true }
  next.groups[0].success_count = 80
  next.groups[0].buckets[0].success_count = 80
  assert.strictEqual(selectMonitorView(original, next), next)
  assert.deepEqual(monitorSummary(next, "90m"), { ...historicalSummary, availability: 0.8 })
})

test("older complete and partial replies cannot roll back each group's completion timestamp", () => {
  const original = freshView(5)
  for (const next of [freshView(1), { ...freshView(2), stale: true }, partialView(3)]) {
    const selected = selectMonitorView(original, next)
    assert.equal(selected.updated_at, original.updated_at)
    assert.deepEqual(measuredGroup(selected.groups[0]), measuredGroup(original.groups[0]))
  }
})

test("station, range, private source or credential scope and monitored group-set changes never borrow history", () => {
  const original = freshView()
  const variants = [
    { ...partialView(), station_id: 2 },
    { ...partialView(), range: "24h" },
    { ...partialView(), configuration_key: "changed-source-scope" },
    { ...partialView(), configuration_key: "changed-credential-scope" },
    { ...partialView(), configuration_key: undefined },
  ]
  const changedGroup = partialView()
  changedGroup.groups[0].external_id = 999
  variants.push(changedGroup)
  const addedGroup = partialView()
  addedGroup.groups.push({ ...addedGroup.groups[0], external_id: 102 })
  variants.push(addedGroup)
  for (const next of variants) {
    assert.equal(sameMonitorConfiguration(original, next), false)
    assert.strictEqual(selectMonitorView(original, next), next)
    assert.deepEqual(monitorSummary(next, next.range), unknownSummary)
  }
  const coldNewSource = { ...partialView(), configuration_key: "changed-source-scope", updated_at: "0001-01-01T00:00:00Z" }
  assert.strictEqual(selectMonitorView(original, coldNewSource), coldNewSource)
  assert.equal(coldNewSource.groups[0].data_complete, false)
})

test("authoritative empty monitored sets clear prior cards and produce an empty coherent summary", () => {
  const empty = { ...freshView(1), groups: [], configuration_key: "empty-scope" }
  assert.strictEqual(selectMonitorView(freshView(), empty), empty)
  assert.deepEqual(monitorSummary(empty, "90m"), { coherent: true, availability: null, completeGroupCount: 0, cacheRate: null, cacheGroupCount: 0 })
  const newerEmpty = { ...empty, updated_at: freshView(2).updated_at }
  assert.strictEqual(selectMonitorView(empty, newerEmpty), newerEmpty)
})

test("legacy replies without scope tokens require display metadata to match before retaining metrics", () => {
  const original = { ...freshView(), configuration_key: undefined }
  const partial = { ...partialView(), configuration_key: undefined }
  const selected = selectMonitorView(original, partial)
  assert.equal(selected.updated_at, original.updated_at)
  assert.deepEqual(measuredGroup(selected.groups[0]), measuredGroup(original.groups[0]))
  assert.equal(selected.groups[0].stale, true)
  for (const field of ["name", "description", "platform", "group_status", "rate_multiplier", "enabled"]) {
    const changed = structuredClone(partial)
    changed.groups[0][field] = field === "rate_multiplier" ? 0.8 : field === "enabled" ? false : "changed"
    assert.strictEqual(selectMonitorView(original, changed), changed)
  }
  const renamedStation = { ...partial, station_name: "旧协议改名站" }
  assert.strictEqual(selectMonitorView(original, renamedStation), renamedStation)
})
