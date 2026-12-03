import assert from "node:assert/strict"
import { test } from "node:test"
// @ts-expect-error -- Node's native TS runner needs a source extension.
import { channelStatisticsDisplayMetrics, channelStatisticsIsFresh, channelStatisticsScopeIdentity, channelStatisticsStatus, selectChannelStatisticsSnapshot } from "./channel-statistics.ts"
import type { ChannelStatisticsSnapshot } from "./api-types"

function snapshot(patch: Partial<ChannelStatisticsSnapshot> = {}): ChannelStatisticsSnapshot {
  return {
    range: "today", configuration_key: "mock-site-and-configuration-1",
    range_start: "2026-12-02T00:00:00Z", range_end: "2026-12-02T12:00:00Z", updated_at: "2026-12-02T12:00:04Z",
    interval_kind: "calendar", complete: true, stale: false, refreshing: false,
    metrics: [{ channel_id: 1, user_charge_amount: 80, consumption_amount: 100, cumulative_recharge_amount: 200, matched_account_count: 1, user_charge_complete: true, current_balance: 100 }],
    summary: { consumption_amount: 100, cumulative_recharge_amount: 200, user_charge_amount: 80, excluded_user_charge_amount: 0, matched_account_count: 1, user_charge_complete: true, user_charge_breakdown: { channel_amount: 80, channel_complete: true, unlinked_amount: 0 } },
    ...patch,
  }
}

test("partial candidates retain completed values and original collection time for the same identity", () => {
  const previous = snapshot()
  const partial = snapshot({ complete: false, metrics: [], range_end: "2026-12-02T12:05:00Z", updated_at: undefined, refreshing: true, collection_issue: "collecting" })
  const selected = selectChannelStatisticsSnapshot(previous, partial)
  assert.deepEqual(selected.metrics, previous.metrics)
  assert.deepEqual(selected.summary, previous.summary)
  assert.equal(selected.updated_at, previous.updated_at)
  assert.equal(selected.range_end, previous.range_end)
  assert.equal(selected.complete, true)
  assert.equal(selected.stale, true)
  assert.equal(selected.refreshing, true)
  assert.equal(channelStatisticsIsFresh(selected), false)
  assert.equal(channelStatisticsStatus(selected), null, "partial refresh state stays silent while retained amounts remain visible")
})

test("site, range, configuration and backend calendar/hour tokens never reuse another scope", () => {
  const previous = snapshot()
  for (const next of [
    snapshot({ configuration_key: "another-site" }),
    snapshot({ configuration_key: "next-configuration" }),
    snapshot({ configuration_key: "next-calendar-day" }),
    snapshot({ range: "24h", configuration_key: "next-closed-hour" }),
    snapshot({ range: "yesterday" }),
    snapshot({ range: "7d" }),
  ]) {
    const cold = { ...next, complete: false, metrics: [], updated_at: undefined }
    assert.equal(selectChannelStatisticsSnapshot(previous, cold), cold)
    assert.deepEqual(channelStatisticsDisplayMetrics(cold), [])
    assert.equal(channelStatisticsIsFresh(cold), false)
  }
})

test("stable display keys retain original money and provenance across calendar days and closed hours without notification freshness", () => {
  for (const range of ["today", "yesterday", "24h"] as const) {
    const previous = snapshot({ range, display_configuration_key: "same-source-and-configuration", configuration_key: `${range}-old-window` })
    const next = snapshot({ range, display_configuration_key: previous.display_configuration_key, configuration_key: `${range}-new-window`, complete: false, metrics: [], updated_at: undefined, range_start: "2026-12-03T00:00:00Z", range_end: "2026-12-03T12:00:00Z", refreshing: true, collection_issue: "collecting" })
    const selected = selectChannelStatisticsSnapshot(previous, next)
    assert.equal(channelStatisticsScopeIdentity(selected), channelStatisticsScopeIdentity(next))
    assert.equal(selected.configuration_key, previous.configuration_key, "display retention does not relabel an old snapshot with the fresh-window token")
    for (const key of ["range", "range_start", "range_end", "updated_at", "collection_started_at"] as const) assert.equal(selected[key], previous[key], key)
    assert.deepEqual(selected.metrics, previous.metrics)
    assert.deepEqual(selected.summary, previous.summary)
    assert.equal(channelStatisticsIsFresh(selected), false, "historical retained losses cannot notify")
    assert.equal(channelStatisticsStatus(selected), null)
    const fresh = { ...next, complete: true, updated_at: "2026-12-03T12:00:04Z", metrics: previous.metrics, stale: false, refreshing: false }
    assert.equal(selectChannelStatisticsSnapshot(selected, fresh), fresh)
    assert.equal(channelStatisticsIsFresh(fresh), true)
    const changedSource = { ...next, display_configuration_key: "another-source-or-configuration" }
    assert.equal(selectChannelStatisticsSnapshot(previous, changedSource), changedSource)
    assert.deepEqual(channelStatisticsDisplayMetrics(changedSource), [])
    const changedRange = { ...next, range: "7d" as const }
    assert.equal(selectChannelStatisticsSnapshot(previous, changedRange), changedRange)
  }
})

test("only fresh complete snapshots can be alert candidates; cold zero metrics are unavailable", () => {
  const complete = snapshot()
  assert.equal(channelStatisticsIsFresh(complete), true)
  for (const candidate of [null, snapshot({ complete: false }), snapshot({ stale: true }), snapshot({ refreshing: true })]) {
    assert.equal(channelStatisticsIsFresh(candidate), false)
  }
  assert.deepEqual(channelStatisticsDisplayMetrics(snapshot({ complete: false })), [])
  assert.equal(channelStatisticsStatus(snapshot({ complete: false, refreshing: true })), null, "cold incomplete state stays silent and exposes no synthetic amount")
})

test("an older complete response cannot roll back a newer completed snapshot", () => {
  const previous = snapshot()
  const selected = selectChannelStatisticsSnapshot(previous, snapshot({ updated_at: "2026-12-02T11:00:00Z", metrics: [] }))
  assert.deepEqual(selected.metrics, previous.metrics)
  assert.equal(selected.updated_at, previous.updated_at)
})

test("silent KPI state omits interval boundaries, collection timestamps and transient status rows", () => {
  const closed = snapshot({ range: "24h", interval_kind: "closed_24h", range_start: "2026-12-01T12:00:00Z", range_end: "2026-12-02T12:00:00Z" })
  assert.equal(channelStatisticsStatus(closed), null)
  assert.equal(channelStatisticsStatus(snapshot()), null)
  assert.equal(channelStatisticsStatus(snapshot({ stale: true, refreshing: false })), null)
  assert.equal(channelStatisticsStatus(snapshot({ stale: true, refreshing: true })), null)
  assert.equal(channelStatisticsStatus(snapshot({ complete: false, refreshing: true })), null)
})
