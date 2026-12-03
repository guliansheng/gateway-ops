import assert from "node:assert/strict"
import { test } from "node:test"
// @ts-expect-error -- Node's native TS runner needs a source extension.
import { accessLogQuery, accessLogRangeOptions, dashboardRangeOptions, statisticsRangeLabels, statisticsRangeOptions, withTimeRange } from "./time-ranges.ts"
import type { AccessLogFilterDraft } from "./time-ranges"

const baseFilters: AccessLogFilterDraft = {
  scope: "admin", kind: "all", outcome: "all", source: "all",
  ip: "", fingerprint: "", q: "", range: "24", page: 1,
}

test("shared time menus include yesterday once, preserve 24h values, and put all last", () => {
  assert.deepEqual(dashboardRangeOptions.map((option) => option.value), ["today", "yesterday", "24h", "7d", "30d"])
  assert.deepEqual(statisticsRangeOptions.map((option) => option.value), ["today", "yesterday", "24h", "7d", "30d", "all"])
  assert.deepEqual(accessLogRangeOptions.map((option) => option.value), ["yesterday", "24", "168", "720", "all"])
  for (const options of [dashboardRangeOptions, statisticsRangeOptions, accessLogRangeOptions]) {
    assert.equal(options.filter((option) => option.value === "yesterday").length, 1)
    assert.equal(options.find((option) => option.value === "yesterday")?.label, "昨天")
    assert.equal(new Set(options.map((option) => option.value)).size, options.length)
    const all = options.findIndex((option) => String(option.value) === "all")
    if (all !== -1) assert.equal(all, options.length - 1)
    assert.equal(options.find((option) => option.value === "24h" || option.value === "24")?.label, "24小时")
  }
  assert.equal(statisticsRangeLabels.yesterday, "昨天")
  assert.equal(statisticsRangeLabels["24h"], "24小时")
  assert.doesNotMatch(Object.values(statisticsRangeLabels).join(" "), /整点/)
})

test("named yesterday URLs retain the server calendar-day contract for every statistics endpoint", () => {
  for (const path of [
    "/dashboard/summary", "/dashboard/balance-trend", "/dashboard/unlinked-accounts", "/channels/statistics",
    "/operations/summary", "/operations/ledger", "/relay-stations/7", "/relay-stations/7/usage", "/relay-stations/7/users",
  ]) {
    assert.equal(withTimeRange(path, "yesterday"), `${path}?range=yesterday`)
    assert.equal(withTimeRange(path, "24h"), `${path}?range=24h`, "the 24h interval is still resolved by the API")
  }
  const filtered = new URL(withTimeRange("/relay-stations/7/users?page=2&search=%E6%B5%8B%E8%AF%95", "yesterday"), "http://fixture.invalid")
  assert.equal(filtered.searchParams.get("page"), "2")
  assert.equal(filtered.searchParams.get("search"), "测试")
  assert.deepEqual(filtered.searchParams.getAll("range"), ["yesterday"])
})

test("access yesterday queries ask the server for the exact prior calendar day, never a rolling timestamp", () => {
  for (const timestamp of [
    "2026-01-01T00:30:00Z", "2026-03-01T23:55:00Z", "2026-03-09T04:30:00Z", "2026-11-02T05:30:00Z",
  ]) {
    const query = accessLogQuery({ ...baseFilters, range: "yesterday", ip: "2001:db8::7", q: "/admin?a=1&b=2", page: 3 }, new Date(timestamp))
    const url = new URL(`/access-logs?${query}`, "http://fixture.invalid")
    assert.equal(url.searchParams.get("range"), "yesterday")
    assert.equal(url.searchParams.has("from"), false)
    assert.equal(url.searchParams.has("to"), false)
    assert.equal(url.searchParams.get("ip"), "2001:db8::7")
    assert.equal(url.searchParams.get("q"), "/admin?a=1&b=2")
    assert.equal(url.searchParams.get("page"), "3")
    assert.equal(url.searchParams.get("page_size"), "20")
    assert.equal(url.searchParams.get("scope"), "admin")
  }
})

test("access rolling ranges retain their original arithmetic and all emits no time bound", () => {
  const now = new Date("2026-12-03T17:23:45.678Z")
  for (const hours of ["24", "168", "720"] as const) {
    const query = accessLogQuery({ ...baseFilters, range: hours }, now)
    assert.equal(query.get("from"), new Date(now.getTime() - Number(hours) * 3_600_000).toISOString())
    assert.equal(now.getTime() - Date.parse(query.get("from")!), Number(hours) * 3_600_000)
    assert.equal(query.has("range"), false)
    assert.equal(query.has("to"), false)
    assert.equal(query.has("ip"), false)
  }
  const all = accessLogQuery({ ...baseFilters, range: "all" }, now)
  for (const key of ["range", "from", "to"]) assert.equal(all.has(key), false)
})
