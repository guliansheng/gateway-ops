import assert from "node:assert/strict"
import { test } from "node:test"
// @ts-expect-error -- Node's native TS runner needs a source extension.
import { operationStatisticsHasDisplay, selectOperationStatisticsSnapshot, validateOperationStatisticsSnapshot } from "./operation-statistics.ts"
import type { OperationSummary } from "./api-types"

function snapshot(patch: Partial<OperationSummary> = {}): OperationSummary {
  return {
    range: "today", configuration_key: "a".repeat(64), display_configuration_key: "b".repeat(64),
    range_start: "2026-12-03T00:00:00Z", range_end: "2026-12-03T12:00:00Z", interval_kind: "calendar",
    updated_at: "2026-12-03T12:00:04Z", source_updated_at: "2026-12-03T12:00:02Z",
    complete: true, display_complete: true, stale: false, refreshing: false,
    ledger: { income_amount: 150, expense_amount: 100, net_amount: 50, account_purchase_amount: 40, upstream_recharge_amount: 60, relay_revenue_amount: 125, entry_count: 2 },
    breakdown: [{ direction: "expense", category: "account_purchase", amount: 40, count: 1 }],
    local_pool: { total_count: 1, ready_count: 1, deployed_count: 0, disabled_count: 0, unlinked_count: 1, purchase_cost: 40, active_purchase_cost: 40, expected_quota: 100 },
    ...patch,
  }
}

function assertCapture(actual: OperationSummary, expected: OperationSummary) {
  for (const key of ["range", "configuration_key", "display_configuration_key", "range_start", "range_end", "interval_kind", "updated_at", "source_updated_at", "ledger", "breakdown", "local_pool"] as const) {
    assert.deepEqual(actual[key], expected[key], key)
  }
}

test("strict snapshot contract rejects legacy metadata, wrong ranges, malformed times and invalid totals", () => {
  validateOperationStatisticsSnapshot(snapshot(), "today")
  const cold = snapshot({ complete: false, display_complete: false, updated_at: undefined, source_updated_at: undefined, range_start: undefined, range_end: undefined })
  validateOperationStatisticsSnapshot(cold, "today")
  assert.equal(operationStatisticsHasDisplay(cold), false)
  assert.equal(operationStatisticsHasDisplay(null), false)
  for (const patch of [
    { range: "7d" }, { configuration_key: "old-format" }, { display_configuration_key: undefined },
    { complete: undefined }, { display_complete: undefined }, { stale: undefined }, { refreshing: undefined },
    { complete: true, display_complete: false }, { updated_at: undefined }, { updated_at: "not-a-date" }, { updated_at: "2026-12-03" },
    { source_updated_at: "not-a-date" }, { range_start: "2026-12-04T00:00:00Z" }, { interval_kind: "rolling" },
    { ledger: null }, { breakdown: null }, { local_pool: null },
    { ledger: { ...snapshot().ledger, income_amount: Number.NaN } },
    { ledger: { ...snapshot().ledger, expense_amount: -1 } },
    { ledger: { ...snapshot().ledger, entry_count: 0.1 } },
    { local_pool: { ...snapshot().local_pool, expected_quota: Infinity } },
    { breakdown: [{ direction: "expense", category: "account_purchase", amount: -1, count: 1 }] },
  ]) {
    assert.throws(() => validateOperationStatisticsSnapshot({ ...snapshot(), ...patch }, "today"), /成本统计响应/, JSON.stringify(patch))
  }
  validateOperationStatisticsSnapshot(snapshot({ ledger: { ...snapshot().ledger, net_amount: -10 } }), "today")
})

test("cold backend history restores actual original values, interval and source timestamp", () => {
  const history = snapshot({ complete: false, display_complete: true, stale: true, refreshing: true })
  assert.equal(operationStatisticsHasDisplay(history), true)
  assert.equal(selectOperationStatisticsSnapshot(null, history), history)
  const cold = snapshot({ complete: false, display_complete: false, updated_at: undefined })
  assert.equal(selectOperationStatisticsSnapshot(cold, history), history)
})

test("partial, old, and display-only responses cannot replace an existing capture even after scope changes", () => {
  const previous = snapshot()
  for (const next of [
    snapshot({ complete: false, display_complete: false, updated_at: undefined, range_start: "2026-12-04T00:00:00Z", range_end: "2026-12-04T12:00:00Z" }),
    snapshot({ complete: false, display_complete: true, updated_at: "2026-12-04T12:00:04Z" }),
    snapshot({ configuration_key: "c".repeat(64), display_configuration_key: "d".repeat(64), complete: false, display_complete: false, updated_at: undefined }),
    snapshot({ updated_at: "2026-12-03T11:00:04Z" }),
  ]) {
    const selected = selectOperationStatisticsSnapshot(previous, next)
    assertCapture(selected, previous)
    assert.equal(selected.complete, false)
    assert.equal(selected.stale, true)
    assert.equal(selected.refreshing, next.refreshing)
  }
})

test("equal capture time cannot relabel money; only newer complete replaces the full projection", () => {
  const previous = snapshot({ complete: false, stale: true })
  const equal = snapshot({ configuration_key: "e".repeat(64), ledger: { ...previous.ledger, income_amount: 999 } })
  assertCapture(selectOperationStatisticsSnapshot(previous, equal), previous)
  const newer = snapshot({ configuration_key: "e".repeat(64), updated_at: "2026-12-03T12:15:04Z", source_updated_at: "2026-12-03T12:14:59Z", ledger: { ...previous.ledger, income_amount: 999 } })
  assert.equal(selectOperationStatisticsSnapshot(previous, newer), newer)
})

test("all six selected ranges remain isolated, including yesterday and all", () => {
  for (const range of ["today", "yesterday", "24h", "7d", "30d", "all"] as const) {
    const cold = snapshot({ range, complete: false, display_complete: false, updated_at: undefined })
    validateOperationStatisticsSnapshot(cold, range)
    if (range !== "today") assert.equal(selectOperationStatisticsSnapshot(snapshot(), cold), cold)
    assert.equal(operationStatisticsHasDisplay(cold), false)
  }
})
