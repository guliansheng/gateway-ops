import assert from "node:assert/strict"
import { test } from "node:test"
// @ts-expect-error -- Node's native TS runner needs a source extension.
import { channelStatisticsDisplayMetrics, channelStatisticsIsFresh, channelStatisticsStatus, selectChannelStatisticsSnapshot } from "./channel-statistics.ts"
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
  assert.match(channelStatisticsStatus(selected)!, /历史统计.*后台更新中/)
})

test("site, range, configuration and backend calendar/hour tokens never reuse another scope", () => {
  const previous = snapshot()
  for (const next of [
    snapshot({ configuration_key: "another-site" }),
    snapshot({ configuration_key: "next-configuration" }),
    snapshot({ configuration_key: "next-calendar-day" }),
    snapshot({ range: "24h", configuration_key: "next-closed-hour" }),
    snapshot({ range: "7d" }),
  ]) {
    const cold = { ...next, complete: false, metrics: [], updated_at: undefined }
    assert.equal(selectChannelStatisticsSnapshot(previous, cold), cold)
    assert.deepEqual(channelStatisticsDisplayMetrics(cold), [])
    assert.equal(channelStatisticsIsFresh(cold), false)
  }
})

test("only fresh complete snapshots can be alert candidates; cold zero metrics are unavailable", () => {
  const complete = snapshot()
  assert.equal(channelStatisticsIsFresh(complete), true)
  for (const candidate of [null, snapshot({ complete: false }), snapshot({ stale: true }), snapshot({ refreshing: true })]) {
    assert.equal(channelStatisticsIsFresh(candidate), false)
  }
  assert.deepEqual(channelStatisticsDisplayMetrics(snapshot({ complete: false })), [])
  assert.match(channelStatisticsStatus(snapshot({ complete: false, refreshing: true }))!, /后台更新中，金额暂不可用/)
})

test("an older complete response cannot roll back a newer completed snapshot", () => {
  const previous = snapshot()
  const selected = selectChannelStatisticsSnapshot(previous, snapshot({ updated_at: "2026-12-02T11:00:00Z", metrics: [] }))
  assert.deepEqual(selected.metrics, previous.metrics)
  assert.equal(selected.updated_at, previous.updated_at)
})

test("concise KPI state omits interval boundaries and collection timestamps", () => {
  const closed = snapshot({ range: "24h", interval_kind: "closed_24h", range_start: "2026-12-01T12:00:00Z", range_end: "2026-12-02T12:00:00Z" })
  assert.equal(channelStatisticsStatus(closed), null)
  assert.equal(channelStatisticsStatus(snapshot()), null)
  assert.equal(channelStatisticsStatus(snapshot({ stale: true, refreshing: false })), "历史统计 · 等待完整快照")
  assert.equal(channelStatisticsStatus(snapshot({ stale: true, refreshing: true })), "历史统计 · 后台更新中")
  assert.equal(channelStatisticsStatus(snapshot({ complete: false, refreshing: true })), "后台更新中，金额暂不可用")
})
