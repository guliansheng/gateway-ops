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
const { snapshotTime, bucketsFor, monitorSummary, selectMonitorView } = new Function(`${compiled}\nreturn { snapshotTime, bucketsFor, monitorSummary, selectMonitorView };`)()

function freshView(offset = 0) {
  const now = new Date(Date.UTC(2026, 11, 2, 8, 0) + offset * 1000).toISOString()
  const group = { external_id: 101, name: "纯函数模拟分组", description: "模拟描述", platform: "openai", group_status: "active", enabled: true, rate_multiplier: 0.5, status: "available", data_complete: true, updated_at: now, success_count: 90, failure_count: 10, cache_sample_status: "ready", cache_rate: 0.75, cache_rate_prompt_tokens: 400, cache_rate_read_tokens: 300, buckets: [{ start_at: now, end_at: now, total: 100, success_count: 90, failure_count: 10, availability: 0.9, data_complete: true }] }
  return { station_id: 1, station_name: "模拟站", range: "90m", configuration_key: "scope-a", updated_at: now, groups: [group], summary: { total: 1, available: 1, degraded: 0, unavailable: 0, idle: 0, disabled: 0, unknown: 0 } }
}

function partialView(offset = 1) {
  const view = freshView(offset)
  return { ...view, refreshing: true, groups: view.groups.map((group) => ({ ...group, data_complete: false, success_count: 1, cache_sample_status: "incomplete", collection_issue: "collecting", buckets: [{ total: 1, success_count: 1, data_complete: false }] })) }
}

const historicalSummary = { availability: 0.9, completeGroupCount: 1, cacheRate: 0.75, cacheGroupCount: 1 }

test("historical complete snapshots retain their measured totals while freshness is shown separately", () => {
  const view = freshView()
  assert.deepEqual(monitorSummary({ ...view, stale: true }, "90m"), historicalSummary)
  assert.deepEqual(monitorSummary({ ...view, refreshing: true }, "90m"), historicalSummary)
  assert.deepEqual(monitorSummary(view, "90m"), historicalSummary)
})

test("cache sample completeness stays independent of request availability", () => {
  const view = freshView()
  view.groups.push({ ...view.groups[0], external_id: 102, data_complete: false, cache_rate_prompt_tokens: 600, cache_rate_read_tokens: 150, buckets: [{ total: 1000000, success_count: 1000000, data_complete: false }] })
  view.groups.push({ ...view.groups[0], external_id: 103, data_complete: false, cache_sample_status: "incomplete", cache_rate_prompt_tokens: 1000000000, cache_rate_read_tokens: 1000000000 })
  assert.deepEqual(monitorSummary(view, "90m"), { availability: 0.9, completeGroupCount: 1, cacheRate: 0.45, cacheGroupCount: 2 })
})

test("cold placeholders have no last-update time, while fallback buckets use the current window", () => {
  for (const value of [undefined, null, "", "invalid", "0001-01-01T00:00:00Z", "1970-01-01T00:00:00Z"]) assert.equal(snapshotTime(value), undefined)
  const now = new Date().toISOString()
  assert.equal(snapshotTime(now), now)
  const cold = { ...partialView(), updated_at: "0001-01-01T00:00:00Z" }
  assert.equal(selectMonitorView(null, cold), null)
  const buckets = bucketsFor({ updated_at: cold.updated_at, buckets: [] }, "90m")
  assert.equal(buckets.length, 18)
  assert.ok(buckets.every((bucket) => bucket.data_complete === false && bucket.total === 0))
  assert.ok(new Date(buckets[0].start_at).getUTCFullYear() > 1970)
})

test("repeated incomplete replies retain the entire original complete snapshot and timestamp", () => {
  const original = freshView()
  let selected = original
  for (let offset = 1; offset <= 5; offset++) {
    selected = selectMonitorView(selected, partialView(offset))
    assert.equal(selected.updated_at, original.updated_at)
    assert.deepEqual(selected.groups, original.groups)
    assert.deepEqual(selected.summary, original.summary)
    assert.equal(selected.stale, true)
    assert.equal(selected.refreshing, true)
  }
  assert.equal(original.stale, undefined)
})

test("manually marked or failed-request stale data survives subsequent partial and cold replies", () => {
  const original = { ...freshView(), stale: true, refreshing: false }
  const cold = { ...partialView(), updated_at: "0001-01-01T00:00:00Z", refreshing: false }
  const selected = selectMonitorView(selectMonitorView(original, partialView()), cold)
  assert.deepEqual(selected, { ...original, refreshing: false })
})

test("saved stale data renders on initial entry and survives incomplete work", () => {
  const saved = { ...freshView(), stale: true, refreshing: true }
  assert.strictEqual(selectMonitorView(null, saved), saved)
  const selected = selectMonitorView(saved, partialView())
  assert.equal(selected.updated_at, saved.updated_at)
  assert.deepEqual(selected.groups, saved.groups)
})

test("a newer complete result replaces historical data even while the next refresh is running", () => {
  const original = { ...freshView(), stale: true }
  const next = { ...freshView(5), refreshing: true }
  next.groups[0].success_count = 123
  assert.strictEqual(selectMonitorView(original, next), next)
})

test("older complete and partial replies cannot roll back the completion timestamp", () => {
  const original = freshView(5)
  for (const next of [freshView(1), { ...freshView(2), stale: true }, partialView(3)]) {
    const selected = selectMonitorView(original, next)
    assert.equal(selected.updated_at, original.updated_at)
    assert.deepEqual(selected.groups, original.groups)
  }
})

test("range, station, metadata and source-only configuration changes never retain old statistics", () => {
  const original = freshView()
  const variants = [
    { ...partialView(), station_id: 2 },
    { ...partialView(), range: "24h" },
    { ...partialView(), station_name: "改名站" },
    { ...partialView(), configuration_key: "scope-b" },
    { ...partialView(), configuration_key: undefined },
  ]
  for (const field of ["name", "description", "platform", "group_status", "rate_multiplier", "enabled"]) {
    const changed = partialView()
    changed.groups[0][field] = field === "rate_multiplier" ? 0.8 : field === "enabled" ? false : "changed"
    variants.push(changed)
  }
  for (const next of variants) assert.strictEqual(selectMonitorView(original, next), next)
  const coldNewSource = { ...partialView(), configuration_key: "scope-b", updated_at: "0001-01-01T00:00:00Z" }
  assert.equal(selectMonitorView(original, coldNewSource), null)
})

test("authoritative empty monitored sets clear prior cards, including unchanged empty configurations", () => {
  const empty = { ...freshView(1), groups: [], configuration_key: "empty-scope" }
  assert.strictEqual(selectMonitorView(freshView(), empty), empty)
  const newerEmpty = { ...empty, updated_at: freshView(2).updated_at }
  assert.strictEqual(selectMonitorView(empty, newerEmpty), newerEmpty)
})

test("legacy replies without configuration tokens still honor displayed metadata and completeness", () => {
  const original = { ...freshView(), configuration_key: undefined }
  const partial = { ...partialView(), configuration_key: undefined }
  const selected = selectMonitorView(original, partial)
  assert.equal(selected.updated_at, original.updated_at)
  assert.deepEqual(selected.groups, original.groups)
})
