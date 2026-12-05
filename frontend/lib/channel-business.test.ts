import assert from "node:assert/strict"
import { test } from "node:test"
// @ts-expect-error -- Node's native TS runner needs a source extension.
import { channelBusinessRow, channelBusinessReport, formatChannelProfit, CHANNEL_PROFIT_EPSILON } from "./channel-business.ts"
import type { Channel, ChannelMetric } from "./api-types"

const channel = (id = 1, enabled = true): Channel => ({
  id, name: `渠道 ${id}`, type: "newapi", site_url: "https://mock-only.invalid", username: "",
  credential_mode: "token", login_headers: [], login_params: [], balance_mode: "manual",
  manual_balance: 0, recharge_multiplier: 1, turnstile_enabled: false,
  balance_threshold: 0, monitor_enabled: enabled, created_at: "", updated_at: "", group_names: [], accounts: [],
})
const metric = (patch: Partial<ChannelMetric> = {}): ChannelMetric => ({
  channel_id: 1, consumption_amount: 10, user_charge_amount: 12,
  cumulative_recharge_amount: 100, matched_account_count: 1, user_charge_complete: true,
  current_balance: 50, ...patch,
})

test("profit is interval user charge minus actual channel consumption, not recharge or current balance", () => {
  const row = channelBusinessRow(channel(), metric())
  assert.equal(row.profit, 2)
  assert.equal(row.negative, false)
  assert.equal(row.alertEligible, false)
  assert.equal(row.unavailableReason, null)
  const loss = channelBusinessRow(channel(), metric({ user_charge_amount: 7 }))
  assert.equal(loss.profit, -3)
  assert.equal(loss.negative, true)
  assert.equal(loss.alertEligible, true)
})

test("linked income uses backend net CNY consumption without a second deduction or multiplier conversion", () => {
  const refund = metric({ gross_consumption_amount: 100, linked_income_amount: 80, consumption_amount: 20, user_charge_amount: 30 })
  const row = channelBusinessRow({ ...channel(), recharge_multiplier: 0.1 }, refund)
  assert.equal(row.profit, 10, "100 CNY gross minus 80 CNY income leaves 20 CNY cost and 10 CNY profit")
  assert.equal(row.negative, false)
  assert.equal(row.alertEligible, false)

  const unlinked = channelBusinessRow(channel(), metric({ gross_consumption_amount: 100, linked_income_amount: 0, consumption_amount: 100, user_charge_amount: 30 }))
  assert.equal(unlinked.profit, -70, "unbound income is not deducted from this channel")
  assert.equal(unlinked.alertEligible, true)

  const clamped = channelBusinessRow(channel(), metric({ gross_consumption_amount: 100, linked_income_amount: 120, consumption_amount: 0, user_charge_amount: 30 }))
  assert.equal(clamped.profit, 30, "backend-clamped zero consumption cannot become negative cost")
  assert.equal(channelBusinessRow(channel(), metric()).profit, 2, "legacy snapshots without optional fields remain usable")
})

test("paused channels are excluded from report rows and negative-profit counts", () => {
  const paused = channelBusinessRow(channel(1, false), metric({ user_charge_amount: 0 }))
  assert.equal(paused.profit, -10)
  assert.equal(paused.negative, true)
  assert.equal(paused.alertEligible, false)
  const report = channelBusinessReport([channel(1, false)], [metric({ user_charge_amount: 0 })])
  assert.deepEqual(report.rows, [])
  assert.equal(report.negativeCount, 0)
  assert.equal(report.alertCount, 0)
})

test("only explicit boolean true includes a channel or enables a negative-profit alert", () => {
  for (const enabled of [false, null, undefined, "false", "true", 0, 1]) {
    const invalidChannel = { ...channel() }
    Reflect.set(invalidChannel, "monitor_enabled", enabled)
    assert.equal(channelBusinessRow(invalidChannel, metric({ user_charge_amount: 0 })).alertEligible, false)
    assert.deepEqual(channelBusinessReport([invalidChannel], [metric({ user_charge_amount: 0 })]).rows, [])
  }
  assert.equal(channelBusinessReport([channel()], [metric({ user_charge_amount: 0 })]).alertCount, 1)
})

test("missing, unassociated and incomplete metrics are unknown, never zero or a negative-profit alert", () => {
  for (const missing of [undefined, metric({ matched_account_count: 0 }), metric({ matched_account_count: -1 }), metric({ user_charge_complete: false })]) {
    const row = channelBusinessRow(channel(), missing)
    assert.equal(row.profit, null)
    assert.equal(row.negative, false)
    assert.equal(row.alertEligible, false)
    assert.ok(row.unavailableReason)
  }
  // Runtime JSON from an older or incomplete response must explicitly say complete.
  const partial = metric()
  Reflect.deleteProperty(partial, "user_charge_complete")
  assert.equal(channelBusinessRow(channel(), partial).profit, null)
  const noCount = metric()
  Reflect.deleteProperty(noCount, "matched_account_count")
  assert.equal(channelBusinessRow(channel(), noCount).profit, null)
})

test("non-finite and negative financial inputs cannot invent losses or income", () => {
  for (const value of [NaN, Infinity, -Infinity, -1]) {
    for (const key of ["user_charge_amount", "consumption_amount"] as const) {
      const row = channelBusinessRow(channel(), metric({ [key]: value }))
      assert.equal(row.profit, null)
      assert.equal(row.alertEligible, false)
      assert.equal(row.unavailableReason, "金额异常")
    }
  }
})

test("invalid recharge multipliers are unknown while the legacy zero default stays calculable", () => {
  for (const recharge_multiplier of [NaN, Infinity, -Infinity, -1]) {
    const row = channelBusinessRow({ ...channel(), recharge_multiplier }, metric({ user_charge_amount: 0 }))
    assert.equal(row.profit, null)
    assert.equal(row.alertEligible, false)
    assert.equal(row.unavailableReason, "充值倍率异常")
  }
  assert.equal(channelBusinessRow({ ...channel(), recharge_multiplier: 0 }, metric()).profit, 2)
})

test("floating point tails normalize to zero while a real small loss stays negative", () => {
  assert.equal(CHANNEL_PROFIT_EPSILON, 1e-9)
  const roundoff = channelBusinessRow(channel(), metric({ consumption_amount: 0.1 + 0.2, user_charge_amount: 0.3 }))
  assert.equal(roundoff.profit, 0)
  assert.equal(roundoff.negative, false)
  assert.equal(Object.is(roundoff.profit, -0), false)
  const small = channelBusinessRow(channel(), metric({ consumption_amount: 1, user_charge_amount: 1 - 2e-9 }))
  assert.ok((small.profit ?? 0) < -CHANNEL_PROFIT_EPSILON)
  assert.equal(small.alertEligible, true)
  assert.equal(channelBusinessRow(channel(), metric({ consumption_amount: 0, user_charge_amount: 0 })).profit, 0)
})

test("report sorts by profit descending by default, keeps unknowns last, and excludes paused or orphan rows", () => {
  const channels = [channel(1), channel(2), channel(3), channel(4, false), channel(5), channel(6)]
  const metrics = [
    metric({ channel_id: 1, consumption_amount: 5, user_charge_amount: 8 }),
    metric({ channel_id: 2, consumption_amount: 10, user_charge_amount: 7 }),
    metric({ channel_id: 3, consumption_amount: 100, user_charge_amount: 50, user_charge_complete: false }),
    metric({ channel_id: 4, consumption_amount: 12, user_charge_amount: 0 }),
    metric({ channel_id: 5, consumption_amount: 5, user_charge_amount: 8 }),
    metric({ channel_id: 999, user_charge_amount: 100000 }),
  ]
  const report = channelBusinessReport(channels, metrics)
  assert.deepEqual(report.rows.map((row) => row.channel.id), [1, 5, 2, 3, 6])
  assert.equal(report.negativeCount, 1)
  assert.equal(report.alertCount, 1)
  assert.deepEqual(channelBusinessReport(channels, metrics, "revenue_asc").rows.map((row) => row.channel.id), [2, 1, 5, 3, 6])
  assert.deepEqual(channelBusinessReport(channels, metrics, "profit_desc").rows.map((row) => row.channel.id), [1, 5, 2, 3, 6])
  assert.deepEqual(channelBusinessReport(channels, metrics, "profit_asc").rows.map((row) => row.channel.id), [2, 1, 5, 3, 6])
  assert.deepEqual(channelBusinessReport(channels, metrics, "consumption_desc").rows.map((row) => row.channel.id), [2, 1, 5, 3, 6])
  assert.deepEqual(channelBusinessReport(channels, metrics, "consumption_asc").rows.map((row) => row.channel.id), [1, 5, 2, 3, 6])
})

test("default sorting follows displayed profit: positive, zero, then losses even when a loss has the highest revenue", () => {
  const channels = [channel(2), channel(6), channel(4), channel(3), channel(5), channel(1)]
  const metrics = [
    metric({ channel_id: 1, consumption_amount: 100, user_charge_amount: 150 }),
    metric({ channel_id: 2, consumption_amount: 230, user_charge_amount: 200 }),
    metric({ channel_id: 3, consumption_amount: 0, user_charge_amount: 0 }),
    metric({ channel_id: 4, consumption_amount: 100, user_charge_amount: 80 }),
    metric({ channel_id: 5, consumption_amount: 10, user_charge_amount: 30 }),
  ]
  const report = channelBusinessReport(channels, metrics)
  assert.deepEqual(report.rows.map((row) => row.channel.id), [1, 5, 3, 4, 2, 6])
  assert.deepEqual(report.rows.map((row) => row.profit), [50, 20, 0, -20, -30, null])
  assert.deepEqual(channelBusinessReport(channels, metrics, "revenue_desc").rows.map((row) => row.channel.id), [2, 1, 4, 5, 3, 6])
  assert.equal(report.negativeCount, 2)
  assert.equal(report.alertCount, 2)
})

test("sort directions affect only calculable values; negative profits do not override the chosen metric", () => {
  const channels = [channel(1), channel(2), channel(3)]
  const metrics = [
    metric({ channel_id: 1, consumption_amount: 100, user_charge_amount: 1 }),
    metric({ channel_id: 2, consumption_amount: 1, user_charge_amount: 100 }),
  ]
  assert.deepEqual(channelBusinessReport(channels, metrics).rows.map((row) => row.channel.id), [2, 1, 3])
  assert.deepEqual(channelBusinessReport(channels, metrics, "profit_desc").rows.map((row) => row.channel.id), [2, 1, 3])
  assert.deepEqual(channelBusinessReport(channels, metrics, "profit_asc").rows.map((row) => row.channel.id), [1, 2, 3])
})

test("profit formatting preserves the loss sign and small real amounts without displaying negative zero", () => {
  assert.equal(formatChannelProfit(-10), "-¥10.00")
  assert.equal(formatChannelProfit(1234.56), "¥1,234.56")
  assert.equal(formatChannelProfit(-0), "¥0.00")
  assert.equal(formatChannelProfit(-1e-10), "¥0.00")
  assert.equal(formatChannelProfit(-0.0001), "-¥0.0001")
  assert.equal(formatChannelProfit(-2e-9), "-¥0.000000002")
  assert.equal(formatChannelProfit(null), "—")
  assert.equal(formatChannelProfit(NaN), "—")
})

test("empty reports and unknown-only rows preserve honest empty and unavailable states", () => {
  const empty = channelBusinessReport([], [])
  assert.equal(empty.rows.length, 0)
  assert.equal(empty.negativeCount, 0)
  const unknown = channelBusinessReport([channel()], [])
  assert.equal(unknown.rows.length, 1)
  assert.equal(unknown.rows[0].profit, null)
})
