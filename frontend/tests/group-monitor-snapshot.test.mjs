import assert from "node:assert/strict"
import { readFileSync } from "node:fs"
import { createRequire } from "node:module"
import test from "node:test"

const require = createRequire(import.meta.url)
const ts = require("typescript")
const source = readFileSync(new URL("../app/public-relay-monitor-page.tsx", import.meta.url), "utf8")
const ast = ts.createSourceFile("public-relay-monitor-page.tsx", source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX)
// Exercise the page's actual pure functions without loading React, DOM or Vite.
const names = new Set(["rangeConfig", "statuses", "snapshotTime", "bucketsFor", "monitorCompleteSummary", "validMonitorSummary", "retainMonitorSummary", "monitorSummary", "monitorViewHasCompleteData", "sameMonitorConfiguration", "selectMonitorView"])
const declarations = ast.statements.filter((statement) => ts.isFunctionDeclaration(statement)
  ? names.has(statement.name?.text)
  : ts.isVariableStatement(statement) && statement.declarationList.declarations.some((declaration) => names.has(declaration.name.getText(ast))))
assert.equal(declarations.length, names.size)
const compiled = ts.transpileModule(declarations.map((statement) => statement.getText(ast)).join("\n"), {
  compilerOptions: { target: ts.ScriptTarget.ES2020, module: ts.ModuleKind.None },
}).outputText
const { snapshotTime, bucketsFor, monitorCompleteSummary, validMonitorSummary, retainMonitorSummary, monitorSummary, monitorViewHasCompleteData, sameMonitorConfiguration, selectMonitorView } = new Function(`${compiled}\nreturn { snapshotTime, bucketsFor, monitorCompleteSummary, validMonitorSummary, retainMonitorSummary, monitorSummary, monitorViewHasCompleteData, sameMonitorConfiguration, selectMonitorView };`)()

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

const summaryKeys = ["coherent", "hasDisplay", "historical", "updatedAt", "availability", "completeGroupCount", "cacheRate", "cacheGroupCount"]
function summaryShape(summary) {
  return Object.fromEntries(summaryKeys.map((key) => [key, summary[key]]))
}
const unknownSummary = { coherent: false, hasDisplay: false, historical: false, updatedAt: undefined, availability: null, completeGroupCount: null, cacheRate: null, cacheGroupCount: null }
function assertSummary(view, expected) {
  assert.deepEqual(summaryShape(monitorSummary(view, view?.range ?? "90m")), expected)
}
const currentSummary = { coherent: true, hasDisplay: true, historical: false, updatedAt: freshView().updated_at, availability: 0.9, completeGroupCount: 1, cacheRate: 0.75, cacheGroupCount: 1 }
const historicalSummary = { ...currentSummary, coherent: false, historical: true }
const twoGroupHistoricalSummary = { coherent: false, hasDisplay: true, historical: true, updatedAt: twoGroupView().updated_at, availability: 0.7, completeGroupCount: 2, cacheRate: 0.5, cacheGroupCount: 2 }
function lastCompleteSummary(view, overrides = {}) {
  return { ...monitorCompleteSummary(view, view.range), ...overrides }
}
function withLastCompleteSummary(view, overrides = {}) {
  return { ...view, last_complete_summary: lastCompleteSummary(view, overrides) }
}
const metricKeys = ["updated_at", "data_complete", "success_count", "failure_count", "cache_rate", "cache_sample_status", "cache_rate_prompt_tokens", "cache_rate_read_tokens", "first_token_ms", "buckets"]
function measuredGroup(group) {
  return Object.fromEntries(metricKeys.map((key) => [key, group[key]]))
}

test("coherent and stale snapshots report exact summary value and original frame time", () => {
  const view = freshView()
  assert.deepEqual(monitorCompleteSummary(view, "90m"), { station_id: 1, range: "90m", configuration_key: "scope-a", group_ids: [101], updated_at: view.updated_at, group_count: 1, summary: view.summary, availability: 0.9, cache_rate: 0.75, cache_group_count: 1 })
  assert.deepEqual(summaryShape(monitorSummary({ ...view, stale: true }, "90m")), { ...currentSummary, historical: true })
  assert.deepEqual(summaryShape(monitorSummary({ ...view, refreshing: true }, "90m")), currentSummary)
  assert.deepEqual(summaryShape(monitorSummary(view, "90m")), currentSummary)
  assert.equal(monitorViewHasCompleteData(view), true)
  assertSummary({ ...view, summary_complete: false }, unknownSummary)
  const partialWithFrame = { ...partialView(), last_complete_summary: lastCompleteSummary(view) }
  assert.deepEqual(summaryShape(monitorSummary(partialWithFrame, "90m")), { ...historicalSummary, updatedAt: view.updated_at })
  assertSummary(null, unknownSummary)
  const malformedFrame = { ...partialWithFrame, last_complete_summary: { ...partialWithFrame.last_complete_summary, group_count: 99 } }
  assertSummary(malformedFrame, unknownSummary)
})

test("coherent summary weights only ready cache samples while preserving request arithmetic", () => {
  const view = freshView()
  const second = { ...structuredClone(view.groups[0]), external_id: 102, cache_rate: 0.25, cache_rate_prompt_tokens: 600, cache_rate_read_tokens: 150, buckets: [{ total: 200, success_count: 100, data_complete: true }] }
  const noCache = { ...structuredClone(view.groups[0]), external_id: 103, cache_sample_status: "insufficient", cache_rate_prompt_tokens: 1000000000, cache_rate_read_tokens: 1000000000, buckets: [{ total: 0, success_count: 0, data_complete: true }] }
  view.groups.push(second, noCache)
  assert.deepEqual(summaryShape(monitorSummary(view, "90m")), { coherent: true, hasDisplay: true, historical: false, updatedAt: view.updated_at, availability: 190 / 300, completeGroupCount: 3, cacheRate: 450 / 1000, cacheGroupCount: 2 })
})

test("partial or mixed-time views never add per-group data unless carrying a valid complete frame", () => {
  const partial = twoGroupView()
  partial.groups[1] = { ...partial.groups[1], data_complete: false, success_count: 1000000, cache_rate_prompt_tokens: 1000000000, cache_rate_read_tokens: 1000000000 }
  assertSummary(partial, unknownSummary)
  const mixed = twoGroupView()
  mixed.summary_complete = false
  mixed.groups[0].stale = true
  mixed.groups[1].updated_at = freshView(30).updated_at
  assert.ok(mixed.groups.every((group) => group.data_complete))
  assertSummary(mixed, unknownSummary)
  const withFrame = { ...mixed, last_complete_summary: lastCompleteSummary(twoGroupView()) }
  assert.deepEqual(summaryShape(monitorSummary(withFrame, "90m")), { ...twoGroupHistoricalSummary, updatedAt: twoGroupView().updated_at }, "historical aggregates are sourced only from the same-frame summary, never recomputed from mixed group timestamps")
})

test("cold metadata remains available with unknown summary and no invented sample time", () => {
  for (const value of [undefined, null, "", "invalid", "0001-01-01T00:00:00Z", "1970-01-01T00:00:00Z"]) assert.equal(snapshotTime(value), undefined)
  const now = new Date().toISOString()
  assert.equal(snapshotTime(now), now)
  const cold = { ...partialView(), updated_at: "0001-01-01T00:00:00Z" }
  cold.groups = cold.groups.map((group) => ({ ...group, updated_at: cold.updated_at, buckets: [] }))
  assert.strictEqual(selectMonitorView(null, cold), cold, "first-entry metadata produces unknown cards instead of discarding the groups")
  assert.deepEqual(summaryShape(monitorSummary(cold, "90m")), unknownSummary)
  const buckets = bucketsFor(cold.groups[0], "90m")
  assert.equal(buckets.length, 18)
  assert.ok(buckets.every((bucket) => bucket.data_complete === false && bucket.total === 0))
  assert.ok(new Date(buckets[0].start_at).getUTCFullYear() > 1970)
})

test("repeated partial replies preserve measured groups and synthesize the same-scope last complete summary", () => {
  const original = freshView()
  const expectedSummary = lastCompleteSummary(original)
  let selected = original
  for (let offset = 1; offset <= 5; offset++) {
    selected = selectMonitorView(selected, partialView(offset))
    assert.equal(selected.updated_at, original.updated_at)
    assert.deepEqual(measuredGroup(selected.groups[0]), measuredGroup(original.groups[0]))
    assert.equal(selected.groups[0].stale, true)
    assert.equal(selected.stale, true)
    assert.equal(selected.summary_complete, false)
    assert.equal(selected.refreshing, true)
    assert.deepEqual(selected.last_complete_summary, expectedSummary, "partial responses preserve the full coherent frame rather than recomputing from mixed group timestamps")
    assert.deepEqual(summaryShape(monitorSummary(selected, "90m")), { ...historicalSummary, updatedAt: original.updated_at })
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
  assert.deepEqual(summaryShape(monitorSummary(selected, "90m")), { ...twoGroupHistoricalSummary, updatedAt: original.updated_at })
  assert.deepEqual(selected.last_complete_summary, lastCompleteSummary(original))
})

test("mixed group replacement advances only the completed group while retaining the exact prior summary frame", () => {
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
  assert.deepEqual(selected.last_complete_summary, lastCompleteSummary(original))
  assert.deepEqual(summaryShape(monitorSummary(selected, "90m")), { ...twoGroupHistoricalSummary, updatedAt: original.updated_at })
})

for (const hasPreviousSummary of [false, true]) {
  test(`a newer API summary survives older retained groups ${hasPreviousSummary ? "with" : "without"} a previous complete summary`, () => {
    const original = twoGroupView()
    if (hasPreviousSummary) {
      original.last_complete_summary = lastCompleteSummary(original)
    } else {
      original.summary_complete = false
      original.groups[1] = { ...original.groups[1], data_complete: false, cache_sample_status: "incomplete" }
    }
    const originalBefore = structuredClone(original)
    const completed = twoGroupView(10)
    for (const group of completed.groups) {
      group.success_count = 80
      group.failure_count = 20
      group.buckets[0].success_count = 80
      group.buckets[0].failure_count = 20
      group.buckets[0].availability = 0.8
      group.cache_rate = 0.875
      group.cache_rate_read_tokens = 350
    }
    const apiSummary = lastCompleteSummary(completed)
    const next = twoGroupView(20)
    next.summary_complete = false
    next.groups = next.groups.map((group) => ({ ...group, data_complete: false, cache_sample_status: "incomplete" }))
    next.last_complete_summary = apiSummary
    assert.equal(validMonitorSummary(next, apiSummary), true)

    let selected = selectMonitorView(original, next)
    for (const followup of [null, { ...next, last_complete_summary: undefined }, { ...next, updated_at: "0001-01-01T00:00:00Z", last_complete_summary: undefined }]) {
      if (followup) selected = selectMonitorView(selected, followup)
      assert.equal(selected.updated_at, original.updated_at, "retained view time is not rewritten to make a summary appear valid")
      assert.deepEqual(measuredGroup(selected.groups[0]), measuredGroup(original.groups[0]))
      assert.equal(selected.groups[0].stale, true)
      assert.equal(selected.summary_complete, false)
      assert.deepEqual(selected.last_complete_summary, apiSummary)
      assert.equal(validMonitorSummary(selected, selected.last_complete_summary), true)
      assertSummary(selected, { ...twoGroupHistoricalSummary, updatedAt: completed.updated_at, availability: 0.8, cacheRate: 0.875 })
    }
    assert.deepEqual(original, originalBefore, "history selection does not mutate prior group data or summary")
    assert.deepEqual(next.last_complete_summary, apiSummary, "the API summary keeps its actual completion time and metrics")
  })
}

test("independent summary times remain bounded by the present and exact summary scope", () => {
  const view = { ...twoGroupView(), summary_complete: false }
  const summary = lastCompleteSummary(twoGroupView(10))
  assert.equal(validMonitorSummary(view, summary), true, "an independent complete frame may be newer than retained group history")
  const variants = [
    { ...summary, updated_at: "0001-01-01T00:00:00Z" },
    { ...summary, updated_at: new Date(Date.now() + 60000).toISOString() },
    { ...summary, station_id: 2 },
    { ...summary, range: "24h" },
    { ...summary, configuration_key: "different-private-scope" },
    { ...summary, group_ids: [101, 999] },
    { ...summary, group_ids: [101, 101] },
  ]
  for (const invalid of variants) {
    assert.equal(validMonitorSummary(view, invalid), false)
    assertSummary({ ...view, last_complete_summary: invalid }, unknownSummary)
  }
})

test("failed-request history survives cold replies without changing original group metrics or time", () => {
  const original = { ...freshView(), stale: true, refreshing: false }
  original.groups = original.groups.map((group) => ({ ...group, stale: true }))
  const cold = { ...partialView(), updated_at: "0001-01-01T00:00:00Z", refreshing: false }
  cold.groups = cold.groups.map((group) => ({ ...group, updated_at: cold.updated_at }))
  const originalWithFrame = withLastCompleteSummary(original)
  const selected = selectMonitorView(selectMonitorView(originalWithFrame, partialView()), cold)
  assert.equal(selected.updated_at, original.updated_at)
  assert.deepEqual(selected.groups, original.groups)
  assert.equal(selected.refreshing, false)
  assert.equal(selected.summary_complete, false)
  assert.deepEqual(selected.last_complete_summary, originalWithFrame.last_complete_summary)
  assert.deepEqual(summaryShape(monitorSummary(selected, "90m")), { ...historicalSummary, updatedAt: original.updated_at })
})

test("cold reopen immediately displays an API-provided last complete summary without requiring old group data", () => {
  const cached = withLastCompleteSummary(freshView())
  const coldAPI = partialView(8)
  coldAPI.updated_at = "0001-01-01T00:00:00Z"
  coldAPI.groups = coldAPI.groups.map((group) => ({ ...group, updated_at: coldAPI.updated_at, buckets: [] }))
  coldAPI.last_complete_summary = structuredClone(cached.last_complete_summary)
  const selected = selectMonitorView(null, coldAPI)
  assert.strictEqual(selected, coldAPI)
  assert.equal(selected.groups[0].data_complete, false)
  assert.deepEqual(summaryShape(monitorSummary(selected, "90m")), { ...historicalSummary, updatedAt: cached.updated_at })
  assert.equal(validMonitorSummary(coldAPI, coldAPI.last_complete_summary), true)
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

test("a newer complete response replaces the historical frame and exposes its new timestamp and values", () => {
  const first = withLastCompleteSummary(freshView())
  const original = selectMonitorView(first, partialView())
  const next = { ...freshView(5), refreshing: true }
  next.groups[0].success_count = 80
  next.groups[0].buckets[0].success_count = 80
  const selected = selectMonitorView(original, next)
  assert.strictEqual(selected, next)
  assert.deepEqual(summaryShape(monitorSummary(selected, "90m")), { ...currentSummary, updatedAt: next.updated_at, availability: 0.8 })
  assert.deepEqual(monitorCompleteSummary(selected, "90m").updated_at, next.updated_at)
})

test("older complete and partial replies cannot roll back each group's completion timestamp", () => {
  const original = withLastCompleteSummary(freshView(5))
  for (const next of [freshView(1), { ...freshView(2), stale: true }]) {
    const selected = selectMonitorView(original, next)
    assert.equal(selected.updated_at, original.updated_at)
    assert.deepEqual(measuredGroup(selected.groups[0]), measuredGroup(original.groups[0]))
    assert.deepEqual(selected.last_complete_summary, original.last_complete_summary, "older replies cannot roll back the previous coherent top-level frame")
    assert.deepEqual(summaryShape(monitorSummary(selected, "90m")), { ...currentSummary, updatedAt: original.updated_at }, "an older rejected reply does not turn a still-current complete frame into historical data")
  }
  const olderPartial = selectMonitorView(original, partialView(3))
  assert.equal(olderPartial.updated_at, original.updated_at)
  assert.deepEqual(measuredGroup(olderPartial.groups[0]), measuredGroup(original.groups[0]))
  assert.deepEqual(olderPartial.last_complete_summary, original.last_complete_summary, "older partial replies cannot roll back the previous coherent top-level frame")
  assert.deepEqual(summaryShape(monitorSummary(olderPartial, "90m")), { ...historicalSummary, updatedAt: original.updated_at })
})

test("station, range, private source or credential scope and monitored group-set changes never borrow history", () => {
  const original = withLastCompleteSummary(freshView())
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
    next.last_complete_summary = structuredClone(original.last_complete_summary)
    assert.equal(sameMonitorConfiguration(original, next), false)
    assert.strictEqual(selectMonitorView(original, next), next)
    assert.deepEqual(summaryShape(monitorSummary(next, next.range)), unknownSummary, "summary from another station/range/source/credential/group set is not accepted as current-scope history")
  }
  const coldNewSource = { ...partialView(), configuration_key: "changed-source-scope", updated_at: "0001-01-01T00:00:00Z" }
  coldNewSource.last_complete_summary = structuredClone(original.last_complete_summary)
  assert.strictEqual(selectMonitorView(original, coldNewSource), coldNewSource)
  assert.equal(coldNewSource.groups[0].data_complete, false)
  assertSummary(coldNewSource, unknownSummary)
})

for (const [configuration, groupIDs] of [["AC", [101, 103]], ["ABC", [101, 102, 103]]]) {
  test(`changed ${configuration} configuration displays API-validated group history without borrowing the old AB summary`, () => {
    const original = withLastCompleteSummary(twoGroupView())
    const originalBefore = structuredClone(original)
    const coldGroup = { ...partialView(10).groups[0], external_id: 103, name: "新增丙组", updated_at: "0001-01-01T00:00:00Z", buckets: [] }
    const next = {
      ...partialView(10), configuration_key: `scope-${configuration}`, updated_at: original.updated_at, stale: true,
      groups: groupIDs.map((id) => id === 103 ? coldGroup : { ...structuredClone(original.groups.find((group) => group.external_id === id)), name: id === 101 ? "更新甲组" : "保留乙组", stale: true }),
      summary: { total: groupIDs.length, available: 0, degraded: 0, unavailable: 0, idle: 0, disabled: 0, unknown: groupIDs.length },
    }
    const nextBefore = structuredClone(next)
    assert.equal(sameMonitorConfiguration(original, next), false)
    assert.equal(validMonitorSummary(next, original.last_complete_summary), false, "the former AB aggregate does not belong to the new configuration")
    let selected = selectMonitorView(original, next)
    assert.strictEqual(selected, next, "history is supplied by the API, not borrowed across configuration keys by the browser")
    assert.deepEqual(selected.groups.map((group) => group.external_id), groupIDs)
    for (const group of selected.groups.filter((group) => group.external_id !== 103)) {
      const old = original.groups.find((item) => item.external_id === group.external_id)
      assert.deepEqual(measuredGroup(group), measuredGroup(old), "unaffected groups keep their actual measurements and completion time")
      assert.equal(group.stale, true)
    }
    assert.strictEqual(selected.groups.find((group) => group.external_id === 103), coldGroup)
    assert.equal(coldGroup.data_complete, false)
    assert.equal(coldGroup.cache_sample_status, "incomplete")
    assert.equal(snapshotTime(coldGroup.updated_at), undefined)
    if (configuration === "AC") assert.equal(selected.groups.some((group) => group.external_id === 102), false, "removed B cannot be resurrected from client history")
    assert.equal(selected.summary_complete, false)
    assert.equal(selected.last_complete_summary, undefined)
    assertSummary(selected, unknownSummary)

    const independentlyCompleted = {
      ...next, updated_at: freshView(20).updated_at,
      groups: next.groups.map((group) => group.external_id === 103 ? { ...freshView(20).groups[0], external_id: 103, name: group.name } : group),
    }
    selected = selectMonitorView(selected, independentlyCompleted)
    assert.ok(selected.groups.every((group) => group.data_complete))
    assert.notEqual(selected.groups[0].updated_at, selected.groups.at(-1).updated_at)
    assert.equal(selected.summary_complete, false)
    assert.equal(selected.last_complete_summary, undefined)
    assert.equal(monitorCompleteSummary(selected, "90m"), null)
    assertSummary(selected, unknownSummary)

    const completed = {
      ...independentlyCompleted, updated_at: freshView(30).updated_at, stale: false, refreshing: false, summary_complete: true,
      groups: groupIDs.map((id) => ({ ...freshView(30).groups[0], external_id: id, name: next.groups.find((group) => group.external_id === id).name })),
    }
    selected = selectMonitorView(selected, completed)
    assert.strictEqual(selected, completed, "a complete new frame replaces the mixed per-group histories")
    assertSummary(selected, { ...currentSummary, updatedAt: completed.updated_at, completeGroupCount: groupIDs.length, cacheGroupCount: groupIDs.length })
    assert.deepEqual(monitorCompleteSummary(selected, "90m").group_ids, groupIDs)
    assert.deepEqual(original, originalBefore)
    assert.deepEqual(next, nextBefore)
  })
}

test("authoritative empty monitored sets clear prior cards and produce an empty coherent summary", () => {
  const empty = { ...freshView(1), groups: [], configuration_key: "empty-scope" }
  assert.strictEqual(selectMonitorView(freshView(), empty), empty)
  assert.deepEqual(summaryShape(monitorSummary(empty, "90m")), { coherent: true, hasDisplay: true, historical: false, updatedAt: empty.updated_at, availability: null, completeGroupCount: 0, cacheRate: null, cacheGroupCount: 0 })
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
