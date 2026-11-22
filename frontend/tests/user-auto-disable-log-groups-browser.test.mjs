// Ban-log grouping acceptance: isolated Vite dialog and mock-only GETs.
// No real station, account mutation, or backend database is contacted.
import assert from "node:assert/strict"
import { mkdir, readFile } from "node:fs/promises"
import { createRequire } from "node:module"
import { dirname, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH || requireProject.resolve("playwright")).href)
const port = Number(process.env.USER_AUTO_DISABLE_LOG_TEST_PORT || 3048)
const origin = `http://127.0.0.1:${port}`
const entryID = "\0user-auto-disable-log-groups-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><div id="root"></div><script type="module" src="/__ban-log-test-entry.tsx"></script></body></html>'
const entry = `
import { useEffect, useState } from 'react'
import { createRoot } from 'react-dom/client'
import { UserAutoDisableLogDialog } from '/components/relay/user-auto-disable-log-dialog.tsx'
import '/app/globals.css'
function App() {
  const [open, setOpen] = useState(true)
  const [stationID, setStationID] = useState(1)
  useEffect(() => {
    const change = (event) => setStationID(event.detail)
    window.addEventListener('test-station-change', change)
    return () => window.removeEventListener('test-station-change', change)
  }, [])
  return <><button onClick={() => setOpen(true)}>打开记录</button><UserAutoDisableLogDialog open={open} stationID={stationID} onOpenChange={setOpen} /></>
}
createRoot(document.getElementById('root')).render(<App />)
`
const server = await createServer({
  root,
  configFile: `${root}/vite.config.ts`,
  server: { host: "127.0.0.1", port, strictPort: true },
  plugins: [{
    name: "ban-log-grouping-acceptance",
    enforce: "pre",
    resolveId(id) { if (id === "/__ban-log-test-entry.tsx") return entryID },
    async load(id) {
      if (id === entryID) return (await transformWithEsbuild(entry, "ban-log-test-entry.tsx", { loader: "tsx", jsx: "automatic" })).code
    },
    configureServer(vite) {
      vite.middlewares.use(async (req, res, next) => {
        if (req.url !== "/__ban-log-test__") return next()
        res.setHeader("Content-Type", "text/html")
        res.end(await vite.transformIndexHtml(req.url, html))
      })
    },
  }],
})

const config = {
  enabled: true, lookback_minutes: 15, concurrency_window_seconds: 60,
  registration_ip_weight: 25, registration_ip_increment_weight: 20,
  same_ip_concurrent_weight: 25, same_ip_concurrent_increment_weight: 20,
  same_user_multi_ip_weight: 25, same_user_multi_ip_increment_weight: 20,
  suspicious_email_weight: 15, new_account_no_usage_weight: 5,
  registration_ip_min_accounts: 2, same_ip_concurrent_min_users: 2, same_user_multi_ip_min_ips: 2,
  auto_disable_enabled: true, auto_disable_threshold: 80, auto_disable_whitelist_user_ids: [99],
}
const reason = { key: "registration_ip", label: "同注册 IP", condition: "同一注册 IP 的账号数 ≥ 2", observed: 5, threshold: 2, base_score: 25, increment_score: 20, score: 85, calculation: "min(100, 25 + max(5 - 2, 0) × 20) = 85 分" }
const log = (id, userID, extra = {}) => ({ id, user_id: userID, email: `user-${userID}@example.com`, username: `用户${userID}`, risk_score: 85, threshold: 80, reasons: [reason], triggered_at: "2026-11-14T10:00:00Z", ...extra })
const initialLogs = [
  log(105, 1, { registration_ip: "203.0.113.1" }),
  log(104, 2, { registration_ip: "203.0.113.1", reasons: [{ ...reason, key: "same_ip_concurrent", related_user_ids: [3] }] }),
  log(103, 3, { registration_ip: "203.0.113.2" }),
  log(102, 4),
  log(101, 5),
  log(100, 1, { registration_ip: "203.0.113.1" }),
]
const cursor1 = Buffer.from("2026-11-14T10:00:00Z|103").toString("base64url")
let acceptedCursor = cursor1
let response = { logs: initialLogs.slice(0, 3), config, examples: [], association_data_complete: false, total: initialLogs.length, has_more: true, next_cursor: cursor1, history_incomplete: true }
let pageTwoResponse = { logs: initialLogs.slice(3), config, examples: [], association_data_complete: true, total: initialLogs.length, has_more: false, next_cursor: null, history_incomplete: false }
let failNext = false
let failSecond = false
let manyPages = false
let bulkTotal = 0
let bulkCalls = 0
let holdNextRequest
const unexpected = []
const pageErrors = []
const requests = []
const screenshotDir = process.env.USER_AUTO_DISABLE_LOG_SCREENSHOT_DIR

let browser
try {
  await server.listen()
  browser = await chromium.launch({ headless: true })
  const context = await browser.newContext({ viewport: { width: 1280, height: 1000 }, locale: "zh-CN", serviceWorkers: "block" })
  await context.route("**/*", async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    if (url.origin !== origin) {
      unexpected.push(`external ${request.method()} ${url.href}`)
      return route.abort("blockedbyclient")
    }
    if (!url.pathname.startsWith("/api/")) return route.continue()
    requests.push(`${request.method()} ${url.pathname}${url.search}`)
    const isHistoryRequest = request.method() === "GET" && /^\/api\/relay-stations\/[12]\/user-risk-auto-disable-logs$/.test(url.pathname)
    if (bulkTotal && isHistoryRequest && url.pathname.includes("/1/")) {
      bulkCalls++
      const previous = url.searchParams.get("cursor")
      const firstID = previous ? Number(Buffer.from(previous, "base64url").toString().split("|")[1]) - 1 : 3000
      const logs = Array.from({ length: 100 }, (_, i) => log(firstID - i, 7))
      const more = bulkCalls * 100 < bulkTotal
      const next = more ? Buffer.from(`2026-11-14T10:00:00Z|${logs.at(-1).id}`).toString("base64url") : null
      return route.fulfill({ json: { data: { logs, config, examples: [], association_data_complete: true, total: bulkTotal, has_more: more, next_cursor: next, history_incomplete: more } } })
    }
    if (manyPages && isHistoryRequest && url.pathname.includes("/1/")) {
      const previous = url.searchParams.get("cursor")
      const id = previous ? Number(Buffer.from(previous, "base64url").toString().split("|")[1]) - 1 : 1000
      const next = Buffer.from(`2026-11-14T10:00:00Z|${id}`).toString("base64url")
      return route.fulfill({ json: { data: { logs: [log(id, id)], config, examples: [], association_data_complete: true, total: 3000, has_more: true, next_cursor: next, history_incomplete: true } } })
    }
    const isFirstPage = url.search === "?limit=100"
    const isSecondPage = url.search === `?limit=100&cursor=${acceptedCursor}`
    if (!isHistoryRequest || (!isFirstPage && !isSecondPage)) {
      unexpected.push(`${request.method()} ${url.pathname}${url.search}`)
      return route.fulfill({ status: 501, json: { error: "Unexpected mocked endpoint" } })
    }
    if (url.pathname.includes("/2/")) return route.fulfill({ json: { data: { logs: [log(201, 201)], config, examples: [], association_data_complete: true, total: 1, has_more: false, history_incomplete: false } } })
    if (holdNextRequest) {
      const notify = holdNextRequest
      holdNextRequest = undefined
      notify(route)
      return
    }
    if (failNext || (failSecond && isSecondPage)) {
      failNext = false
      failSecond = false
      return route.fulfill({ status: 500, json: { error: "mock history refresh failed" } })
    }
    return route.fulfill({ json: { data: isSecondPage ? pageTwoResponse : response } })
  })
  const page = await context.newPage()
  page.on("pageerror", (error) => pageErrors.push(error.message))
  await page.goto(`${origin}/__ban-log-test__`)
  const dialog = page.getByRole("dialog", { name: "成功自动禁用历史记录", exact: true })
  await dialog.getByText("自动禁用只依据已核验规则的动作分。当前仅支持同站当前用户 ID 的邮箱格式规则；处置前按 ID 重新读取账号。注册身份、并发 IP 与时间语义、零使用证据未核验，相关分数仅供观察，不补足自动禁用阈值。成功历史保存实际动作分与原因；邮箱格式命中不证明机器注册或账号关联。", { exact: true }).waitFor()
  const consistencyWarning = dialog.getByText("历史读取的一致性尚未验证；计数和跨页记录可能来自不同时点，无法保证当前列表是同一时刻的完整快照。", { exact: true })
  await consistencyWarning.waitFor()
  await dialog.getByText("当前记录 6 条 · 关联账号 1 组", { exact: true }).waitFor()
  assert.ok(requests.some((request) => request.includes(`cursor=${cursor1}`)), "the dialog must fetch the next history cursor")
  assert.equal(await dialog.getByText("历史记录未能完整读取", { exact: false }).count(), 0, "normal completed pagination must clear the interim history warning")
  const mainGroup = dialog.getByRole("region", { name: "关联账号组 #1、#2、#3", exact: true })
  assert.equal(await mainGroup.getByRole("article").count(), 4, "transitive associations and repeated bans stay in one group")
  await mainGroup.getByText("3 个账号 · 4 条记录", { exact: true }).waitFor()
  await mainGroup.getByText("已确认同 IP 并发关联", { exact: true }).waitFor()
  assert.equal(await dialog.getByRole("region").count(), 3, "equal counts do not merge unrelated historical accounts")
  await dialog.getByText("部分历史记录的关联信息暂不可用；", { exact: false }).waitFor()
  const firstRecord = mainGroup.getByRole("article").first()
  assert.equal(await firstRecord.locator("details").getAttribute("open"), null, "long reason snapshots start compact")
  await firstRecord.locator("summary").click()
  await firstRecord.getByText(reason.calculation, { exact: true }).waitFor({ state: "visible" })
  await firstRecord.getByText("风险 85 分", { exact: true }).waitFor()
  await firstRecord.getByText("/ 阈值 80 分", { exact: true }).waitFor()
  if (screenshotDir) {
    await mkdir(screenshotDir, { recursive: true })
    await page.screenshot({ path: resolve(screenshotDir, "ban-log-groups-desktop.png"), fullPage: true })
  }
  console.log("PASS: confirmed/transitive associations, distinct account counts, repeat-ban history, independent records, and expandable original score details")

  const refresh = dialog.getByRole("button", { name: "刷新", exact: true })
  const settled = () => page.waitForFunction(() => Array.from(document.querySelectorAll("button")).some((button) => button.textContent?.includes("刷新") && !button.disabled))
  const incomplete = dialog.getByText("历史记录未能完整读取", { exact: false })
  const firstPage = { ...response, association_data_complete: true }
  response = firstPage
  await refresh.click()
  await settled()
  await dialog.getByText("当前记录 6 条 · 关联账号 1 组", { exact: true }).waitFor()
  assert.equal(await incomplete.count(), 0, "a complete second page must clear page-one history_incomplete")
  assert.equal(await dialog.getByText("部分历史记录的关联信息暂不可用；", { exact: false }).count(), 0)
  assert.equal(await consistencyWarning.count(), 1, "stable pagination still has no snapshot proof")
  const ordinarySecond = pageTwoResponse
  // A concurrent delete+insert can keep the same total and yield a perfectly
  // ordered but mixed-time page. Correct cursors and equal totals cannot prove
  // a single snapshot, even when this anomaly is not mechanically detectable.
  pageTwoResponse = { ...ordinarySecond, logs: [initialLogs[3], initialLogs[4], log(99, 6)] }
  await refresh.click()
  await settled()
  await dialog.getByText("user-6@example.com", { exact: false }).waitFor()
  await dialog.getByText("当前记录 6 条 · 关联账号 1 组", { exact: true }).waitFor()
  assert.equal(await incomplete.count(), 0, "same-count replacement can be undetectable, not falsely called an observed truncation")
  assert.equal(await consistencyWarning.count(), 1, "same-count replacement never proves snapshot consistency")
  // Model the actual later database contents. An insertion newer than the
  // first-page cursor is invisible to the continuation; deleting a pending
  // row shortens the second page. Both alter the later COUNT.
  const insertedSnapshot = [log(106, 7), ...initialLogs]
  const deletedSnapshot = initialLogs.filter((item) => item.id !== 100)
  for (const snapshot of [insertedSnapshot, deletedSnapshot]) {
    pageTwoResponse = { ...ordinarySecond, logs: snapshot.filter((item) => item.id < 103), total: snapshot.length }
    await refresh.click()
    await settled()
    await incomplete.waitFor()
    await dialog.getByText(`当前记录 ${pageTwoResponse.logs.length + 3} 条 · 关联账号 1 组`, { exact: true }).waitFor()
    assert.equal(await consistencyWarning.count(), 1, "insert/delete keeps the consistency warning")
  }
  pageTwoResponse = ordinarySecond
  acceptedCursor = Buffer.from("2026-11-14T10:00:00.123456787Z|103").toString("base64url")
  response = { ...firstPage, next_cursor: acceptedCursor, logs: initialLogs.slice(0, 3).map((item, i) => ({ ...item, triggered_at: `2026-11-14T10:00:00.12345678${9 - i}Z` })) }
  pageTwoResponse = { ...ordinarySecond, logs: initialLogs.slice(3).map((item, i) => ({ ...item, triggered_at: `2026-11-14T18:00:00.12345678${6 - i}+08:00` })) }
  await refresh.click()
  await settled()
  assert.equal(await incomplete.count(), 0, "nanosecond ordering and equivalent non-UTC timestamps must be accepted")
  pageTwoResponse = { ...pageTwoResponse, logs: [{ ...pageTwoResponse.logs[0], triggered_at: "2026-11-14T18:00:00.123456788+08:00" }, ...pageTwoResponse.logs.slice(1)] }
  await refresh.click()
  await settled()
  await incomplete.waitFor()
  acceptedCursor = cursor1
  response = firstPage
  pageTwoResponse = ordinarySecond
  for (const badCursor of [null, "not-a-valid-cursor"]) {
    response = { ...firstPage, next_cursor: badCursor }
    await refresh.click()
    await settled()
    await incomplete.waitFor()
  }
  response = firstPage
  for (const nextCursor of [cursor1, Buffer.from("2026-11-14T10:00:00Z|104").toString("base64url")]) {
    pageTwoResponse = { ...pageTwoResponse, has_more: true, next_cursor: nextCursor, history_incomplete: true }
    await refresh.click()
    await settled()
    await incomplete.waitFor()
    await dialog.getByText("当前记录 6 条 · 关联账号 1 组", { exact: true }).waitFor()
  }
  pageTwoResponse = { ...pageTwoResponse, logs: initialLogs.slice(0, 3), has_more: false, next_cursor: null, history_incomplete: false }
  await refresh.click()
  await settled()
  await incomplete.waitFor()
  pageTwoResponse = { ...pageTwoResponse, logs: initialLogs.slice(3) }
  // A cursor that skips rows, absent metadata, or a final count smaller than
  // total must never be presented as a complete history.
  for (const invalidFirst of [
    { ...firstPage, next_cursor: Buffer.from("2026-11-14T10:00:00Z|101").toString("base64url") },
    { ...firstPage, has_more: undefined },
    { ...firstPage, total: undefined },
    { ...firstPage, logs: [initialLogs[0], initialLogs[0], initialLogs[2]] },
    { ...firstPage, logs: [initialLogs[0], { ...initialLogs[1], triggered_at: "2026-02-30T10:00:00Z" }, initialLogs[2]] },
  ]) {
    response = invalidFirst
    await refresh.click()
    await settled()
    await incomplete.waitFor()
    if (invalidFirst.logs[0] === invalidFirst.logs[1]) {
      await dialog.getByText("当前记录 2 条 · 关联账号 0 组", { exact: true }).waitFor()
      assert.equal(await dialog.getByRole("article", { name: /用户 #\d+ 的封禁记录 \d+/ }).count(), 2, "first-page duplicates must not display or count twice")
    }
  }
  // Shared with the Go API projection test: genuine legacy columns remain
  // compatible, but damaged/unsupported snapshots cannot reuse old reasons or
  // a top-level IP to create an edge in the actual rendered dialog.
  const crossLayer = JSON.parse(await readFile(resolve(root, "../backend/internal/api/testdata/user-auto-disable-snapshot-cases.json"), "utf8"))
  const snapshotLogs = crossLayer.cases.map((item, index) => log(500 - index, 100 + index, {
    registration_ip: "203.0.113.20",
    reasons: [{ ...reason, registration_ip: "203.0.113.20" }],
    association_evidence: item.projection,
  }))
  response = { ...firstPage, logs: snapshotLogs, total: snapshotLogs.length, has_more: false, next_cursor: null, history_incomplete: false }
  await refresh.click()
  await settled()
  await dialog.getByText(`当前记录 ${snapshotLogs.length} 条 · 关联账号 1 组`, { exact: true }).waitFor()
  assert.equal(await consistencyWarning.count(), 1, "a completed single page also lacks a count/page snapshot")
  assert.equal(await incomplete.count(), 0, "unverified consistency does not mean records were observed missing")
  assert.equal(await dialog.getByRole("article", { name: /用户 #\d+ 的封禁记录 \d+/ }).count(), snapshotLogs.length)
  const legacyGroup = dialog.getByRole("region", { name: "关联账号组 #100、#101、#102、#109", exact: true })
  assert.equal(await legacyGroup.getByRole("article").count(), 4, "only genuine legacy and fully structured snapshots may link")
  console.log("PASS: shared API projection fixture prevents broken snapshot fallback in the rendered grouping")
  const unavailableReason = { ...initialLogs[3], reasons: [], reasons_unavailable: true }
  response = { ...response, logs: [initialLogs[0], unavailableReason], total: 2 }
  await refresh.click()
  await settled()
  const damagedCard = dialog.getByRole("article", { name: "用户 #4 的封禁记录 102", exact: true })
  await damagedCard.locator("summary").click()
  await damagedCard.getByText("此条记录的原始计分明细无法读取，保留已保存的风险分数和阈值。", { exact: true }).waitFor()
  await damagedCard.getByText("风险 85 分", { exact: true }).waitFor()
  await damagedCard.getByText("/ 阈值 80 分", { exact: true }).waitFor()
  await dialog.getByRole("article", { name: "用户 #1 的封禁记录 105", exact: true }).waitFor()
  console.log("PASS: damaged reason details do not hide the successful record or its saved score")
  response = firstPage
  for (const invalidSecond of [
    { ...pageTwoResponse, logs: initialLogs.slice(3, 5), total: 6 },
    { ...pageTwoResponse, total: 7 },
    { ...pageTwoResponse, has_more: undefined },
    { ...pageTwoResponse, logs: [initialLogs[2], initialLogs[4], initialLogs[5]] },
  ]) {
    pageTwoResponse = invalidSecond
    await refresh.click()
    await settled()
    await incomplete.waitFor()
  }
  pageTwoResponse = { ...pageTwoResponse, logs: initialLogs.slice(3), total: 6, has_more: false, next_cursor: null, history_incomplete: false }
  console.log("PASS: skipped-page cursor, missing/changing metadata, final count, first/cross-page duplicates fail closed")
  failSecond = true
  await refresh.click()
  await settled()
  await dialog.getByText("mock history refresh failed", { exact: true }).waitFor()
  await dialog.getByText("历史记录未能完整读取：请求失败，保留已读取的记录。", { exact: true }).waitFor()
  assert.equal(await consistencyWarning.count(), 1)
  console.log("PASS: completed pagination, missing/malformed/repeated/backward cursor, duplicate page, and later-page failure")
  manyPages = true
  await refresh.click()
  await settled()
  await dialog.getByText("当前记录 20 条 · 关联账号 0 组", { exact: true }).waitFor()
  await dialog.getByText("历史记录未能完整读取：达到读取上限，后续记录未加载。", { exact: true }).waitFor()
  assert.equal(await consistencyWarning.count(), 1)
  manyPages = false
  console.log("PASS: page safety limit retains incomplete status")
  // Exercise the real record boundary, not merely twenty tiny pages.
  for (const total of [2000, 2001]) {
    bulkTotal = total
    bulkCalls = 0
    await refresh.click()
    await dialog.getByText("当前记录 2000 条 · 关联账号 0 组", { exact: true }).waitFor({ timeout: 90000 })
    await settled()
    assert.equal(bulkCalls, 20, "bulk history must stop at twenty 100-record pages")
    assert.equal(await incomplete.count(), total === 2001 ? 1 : 0, `incorrect incomplete flag at total=${total}`)
    assert.equal(await consistencyWarning.count(), 1, `snapshot remains unverified at total=${total}`)
    if (total === 2001) await dialog.getByText("历史记录未能完整读取：达到读取上限，后续记录未加载。", { exact: true }).waitFor()
  }
  bulkTotal = 0
  console.log("PASS: exactly 2000 records completes; 2001 records marks actual truncation")
  await refresh.click()
  await settled()
  await dialog.getByText("当前记录 6 条 · 关联账号 1 组", { exact: true }).waitFor()

  failNext = true
  await dialog.getByRole("button", { name: "刷新", exact: true }).click()
  await dialog.getByText("mock history refresh failed", { exact: true }).waitFor()
  assert.equal(await dialog.getByRole("article", { name: /^用户 #/ }).count(), 6, "a failed refresh retains existing ban records")
  response = { ...response, logs: [log(106, 4, { registration_ip: "203.0.113.2" }), ...initialLogs], association_data_complete: true, total: 7, has_more: false, next_cursor: null, history_incomplete: false }
  await dialog.getByRole("button", { name: "刷新", exact: true }).click()
  await dialog.getByText("4 个账号 · 6 条记录", { exact: true }).waitFor()
  assert.equal(await dialog.getByRole("region").count(), 2)
  assert.equal(await dialog.getByText("部分历史记录的关联信息暂不可用；", { exact: false }).count(), 0)
  console.log("PASS: refresh recomputes grouping and removes stale association warnings; refresh errors preserve history")

  // An old station refresh must never replace the new station's records.
  const requestHeld = new Promise((resolve) => { holdNextRequest = resolve })
  await dialog.getByRole("button", { name: "刷新", exact: true }).click()
  const heldRoute = await requestHeld
  await page.evaluate(() => window.dispatchEvent(new CustomEvent("test-station-change", { detail: 2 })))
  await dialog.getByText("user-201@example.com", { exact: false }).waitFor()
  const staleFinished = page.waitForResponse((r) => r.url() === `${origin}/api/relay-stations/1/user-risk-auto-disable-logs?limit=100`)
  await heldRoute.fulfill({ json: { data: response } })
  await staleFinished
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
  assert.equal(await dialog.getByRole("article", { name: /^用户 #/ }).count(), 1)
  await dialog.getByText("user-201@example.com", { exact: false }).waitFor()
  assert.equal(await dialog.getByText("user-1@example.com", { exact: false }).count(), 0)
  console.log("PASS: station switches discard old grouping and ignore late responses")

  response = { logs: [], config, examples: [], association_data_complete: true, total: 0, has_more: false, next_cursor: null, history_incomplete: false }
  await page.evaluate(() => window.dispatchEvent(new CustomEvent("test-station-change", { detail: 1 })))
  await dialog.getByText("暂无自动禁用记录", { exact: true }).waitFor()
  assert.equal(await consistencyWarning.count(), 1, "even an empty count/page pair has no snapshot proof")
  assert.equal(await incomplete.count(), 0)
  assert.equal(await dialog.getByRole("article", { name: /^用户 #/ }).count(), 0)
  console.log("PASS: empty history clears all previous groups")

  const ip = "2001:db8:1234:5678:abcd:ef01:2345:6789"
  response = { ...response, total: 2, logs: [log(302, 302, { registration_ip: ip }), log(301, 301, { email: `${"long-account-".repeat(8)}@example.com`, registration_ip: ip })] }
  await page.setViewportSize({ width: 375, height: 812 })
  await dialog.getByRole("button", { name: "刷新", exact: true }).click()
  await dialog.getByText("2 个账号 · 2 条记录", { exact: true }).waitFor()
  await dialog.locator("summary").first().click()
  const geometry = await dialog.evaluate((el) => {
    const box = el.getBoundingClientRect()
    return { left: box.left, right: box.right, viewport: innerWidth, pageWidth: document.documentElement.scrollWidth, contentWidth: el.clientWidth, scrollWidth: el.scrollWidth }
  })
  assert.ok(geometry.left >= 0 && geometry.right <= geometry.viewport, JSON.stringify(geometry))
  assert.ok(geometry.pageWidth <= geometry.viewport, JSON.stringify(geometry))
  assert.ok(geometry.scrollWidth <= geometry.contentWidth + 1, JSON.stringify(geometry))
  if (screenshotDir) await page.screenshot({ path: resolve(screenshotDir, "ban-log-groups-mobile.png"), fullPage: true })
  await dialog.getByRole("button", { name: "关闭", exact: true }).click()
  await dialog.waitFor({ state: "hidden" })
  await page.getByRole("button", { name: "打开记录", exact: true }).click()
  await page.getByRole("dialog").getByText("2 个账号 · 2 条记录", { exact: true }).waitFor()
  console.log("PASS: mobile long email/IPv6 wrapping, accessible score disclosure, close and reopen")

  assert.deepEqual(unexpected, [], "all API requests must be mocked history GETs; no mutation or upstream traffic")
  assert.deepEqual(pageErrors, [], "the dialog must not throw browser errors")
  assert.ok(requests.length >= 7)
  await context.close()
} finally {
  await browser?.close()
  await server.close()
}
