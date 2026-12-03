// MOCK-ONLY: real management pages, large fixtures, no backend proxy, writes or external traffic.
// Default: all four acceptance groups. --station-switch-only: focused race diagnosis
// with the same 300-account fixtures and full station-isolation/mobile assertions.
import assert from "node:assert/strict"
import { mkdtempSync } from "node:fs"
import { createRequire } from "node:module"
import { tmpdir } from "node:os"
import { dirname, join, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH || requireProject.resolve("playwright")).href)
const port = Number(process.env.MANAGEMENT_PERFORMANCE_TEST_PORT || 3069)
const base = `http://127.0.0.1:${port}`
const artifacts = mkdtempSync(join(tmpdir(), "gatewayops-management-performance-"))
const stationSwitchOnly = process.argv.includes("--station-switch-only")
const entryID = "\0management-performance-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><div id="root"></div><script type="module" src="/__management-performance-entry.tsx"></script></body></html>'
const entry = `import {StrictMode} from 'react';import {createRoot} from 'react-dom/client';import RelayStationsPage from '/app/relay-stations-page.tsx';import ChannelsPage from '/app/channels-page.tsx';import {RefreshProvider} from '/lib/refresh-context.tsx';import '/app/globals.css';createRoot(document.getElementById('root')).render(<StrictMode><RefreshProvider><main style={{padding:16,minWidth:0}}>{location.search.includes('channels') ? <ChannelsPage/> : <RelayStationsPage/>}</main></RefreshProvider></StrictMode>);`
const server = await createServer({
  root, configFile: `${root}/vite.config.ts`, cacheDir: join(artifacts, "node_modules/.vite"),
  server: { host: "127.0.0.1", port, strictPort: true, proxy: {}, watch: null },
  plugins: [{
    name: "management-performance-acceptance", enforce: "pre",
    configResolved(config) { config.server.proxy = {}; config.server.watch = null },
    resolveId(id) { if (id === "/__management-performance-entry.tsx") return entryID },
    async load(id) { if (id === entryID) return (await transformWithEsbuild(entry, "management-performance-entry.tsx", { loader: "tsx", jsx: "automatic" })).code },
    configureServer(instance) { instance.middlewares.use(async (req, res, next) => {
      if (!req.url?.startsWith("/__management-performance__")) return next()
      res.setHeader("Content-Type", "text/html")
      res.end(await instance.transformIndexHtml(req.url, html))
    }) },
  }],
})
const station = (id) => ({ id, name: `模拟站${id}`, base_url: `https://station-${id}.invalid`, api_key_configured: true, auto_adjust_enabled: false, auto_adjust_no_profit_enabled: false, auto_priority_enabled: false, auto_priority_recall_enabled: false, auto_priority_recall_minutes: 180, new_account_model_type_match_mode: "keyword", new_account_model_type_match_pattern: "", last_synced_at: "2026-01-01T12:00:00Z" })
const accounts = (stationID) => Array.from({ length: 300 }, (_, index) => ({ external_id: index + 1, name: `站${stationID}-账号${String(index + 1).padStart(3, "0")}`, platform: "openai", type: "apikey", status: "active", schedulable: index % 2 === 0, concurrency: 10, current_concurrency: 1, priority: index + 2, pool_mode: false, pool_mode_retry_count: 0, model_type: index % 2 ? "claude" : "gpt", user_charge_excluded: false, created_at: new Date(Date.UTC(2026, 0, 1, 0, index)).toISOString(), cost_multiplier: 0.5, margin: 0.5, current_groups: [], unsafe_groups: [], no_profit_groups: [], downgrade_groups: [], suggested_group_ids: [], risk_state: "unassigned", can_apply: false, cache_hit_rate: null, success_rate: null, latency_samples: Array.from({ length: 60 }, (_, sample) => ({ created_at: new Date(Date.UTC(2026, 0, 1, 0, sample)).toISOString(), first_token_ms: 100 + index, duration_ms: 1_000 + sample })) }))
const stationAccounts = new Map([1, 2].map((id) => [id, accounts(id)]))
const overview = (id) => ({ station: station(id), accounts: stationAccounts.get(id), groups: [], summary: { account_count: 300, risk_account_count: 0, no_profit_account_count: 0, no_safe_candidate_count: 0, unknown_cost_count: 0, auto_adjusted_count: 0 }, adjustments: [], monitor_channels: [], sync_available: true, range: "today", usage_complete: true, usage_failed_accounts: 0, dynamic_monitor: { enabled: false, groups: [], min_accounts_per_group: 0, allow_auto_open: false, auto_open_minutes: 0 }, dynamic_monitor_state: { closed_accounts: [] } })
const channels = Array.from({ length: 80 }, (_, index) => ({ id: index + 1, name: `模拟渠道${String(index + 1).padStart(3, "0")}`, type: "newapi", site_url: "https://channel.invalid", username: "", credential_mode: "token", login_headers: [], login_params: [], balance_mode: "manual", manual_balance: index, recharge_multiplier: 1, turnstile_enabled: false, balance_threshold: 0, monitor_enabled: true, created_at: "", updated_at: "", group_names: [`组${index % 4}`], accounts: [] }))
const summary = { total_channels: 80, active_channels: 80, failed_channels: 0, total_balance: 0, cumulative_recharge_amount: 0, consumption_amount: 0, user_charge_amount: 0, excluded_user_charge_amount: 0, matched_account_count: 0, user_charge_complete: true, user_charge_breakdown: { channel_amount: 0, channel_complete: true, unlinked_amount: 0 }, lowest_balance: null, channels: [], rate_change_count: 0, recent_rate_changes: [], recent_groups: [], recent_notification_logs: [], relay: [], recent_relay_adjustments: [] }
const requests = [], unexpected = [], errors = [], navigations = [], assetErrors = []
let holdStation = false, releaseStation, stationHeld
let holdUsage = false, releaseUsage, usageHeld
let browser
const contexts = []
async function resetAccountScroll(page, stationID) {
  // These >100-account rows use content-visibility:auto. Earlier runs stalled
  // in scrollIntoViewIfNeeded even though four successive DOM rectangles were
  // unchanged. Move the actual table scroller, rather than probing an offscreen
  // row's layout, and retain the first-account visibility assertion.
  await page.locator('[data-relay-account-scroll]').evaluate((element) => { element.scrollTop = 0 })
  await page.locator(`[aria-label="选择账号 站${stationID}-账号001"]`).waitFor({ state: "visible" })
}
try {
  await server.listen()
  // A parallel agent may edit another page during acceptance; do not let HMR
  // turn a completed click into an unrelated navigation or skew the timings.
  await server.watcher.close()
  browser = await chromium.launch({ headless: true })
  async function openManagement(suffix = "") {
    const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, serviceWorkers: "block" })
    contexts.push(context)
    await context.addInitScript(() => { localStorage.setItem("uh_relay_detail_module", "accounts"); localStorage.setItem("uh_relay_account_risk_open", "true") })
    await context.route("**/*", async (route) => {
    const request = route.request(), url = new URL(request.url()), path = url.pathname
    if (url.origin !== base) { unexpected.push(`external ${request.method()} ${url.origin}${path}`); return route.abort("blockedbyclient") }
    if (!path.startsWith("/api/")) return route.continue()
    requests.push(`${request.method()} ${path}${url.search}`)
    const respond = (data) => route.fulfill({ json: { data } })
    if (request.method() !== "GET") { unexpected.push(`${request.method()} ${path}`); return route.fulfill({ status: 500, json: { error: "No writes allowed" } }) }
    if (path === "/api/relay-stations") return respond([station(1), station(2)])
    if (path === "/api/sync-settings") return respond({ channel_enabled: false, channel_interval_minutes: 30, channel_rate_enabled: false, channel_rate_interval_seconds: 60, relay_rate_enabled: false, relay_rate_interval_seconds: 10, relay_snapshot_enabled: false, relay_snapshot_interval_seconds: 3600 })
    const selected = path.match(/^\/api\/relay-stations\/(\d+)$/)
    if (selected) {
      if (holdStation && selected[1] === "2") {
        holdStation = false
        await new Promise((resolve) => { releaseStation = resolve; stationHeld?.() })
      }
      return respond(overview(Number(selected[1])))
    }
    const usage = path.match(/^\/api\/relay-stations\/(\d+)\/usage$/)
    if (usage) {
      const range = url.searchParams.get("range")
      if (holdUsage && range === "7d") {
        holdUsage = false
        await new Promise((resolve) => { releaseUsage = resolve; usageHeld?.() })
      }
      return respond({ accounts: stationAccounts.get(Number(usage[1])).map((account) => ({ external_id: account.external_id, usage_total_tokens: range === "7d" ? 700 : 100, user_charge_amount: range === "7d" ? 7 : 1, account_cost_amount: 0.5 })), range, complete: true, failed_accounts: 0 })
    }
    if (/^\/api\/relay-stations\/\d+\/(account-degradation\/latest|new-account-tests\/status)$/.test(path)) return respond({})
    if (/^\/api\/relay-stations\/\d+\/usage\/recent$/.test(path)) return respond([])
    if (path === "/api/channels") return respond(channels)
    if (path === "/api/channels/statistics") {
      const range = url.searchParams.get("range")
      return respond({
        range, configuration_key: `management-fixture-${range}`,
        range_start: "2026-01-01T00:00:00Z", range_end: "2026-01-02T00:00:00Z",
        collection_started_at: "2026-01-02T00:00:00Z", updated_at: "2026-01-02T00:00:01Z",
        interval_kind: range === "24h" ? "closed_24h" : "calendar",
        complete: true, stale: false, refreshing: false,
        metrics: channels.map((channel) => ({ channel_id: channel.id, consumption_amount: 1, user_charge_amount: 2, current_balance: channel.id, cumulative_recharge_amount: 0, matched_account_count: 0, user_charge_complete: true })),
        summary: { consumption_amount: 80, cumulative_recharge_amount: 0, user_charge_amount: 160, excluded_user_charge_amount: 0, matched_account_count: 0, user_charge_complete: true, user_charge_breakdown: { channel_amount: 160, channel_complete: true, unlinked_amount: 0 } },
      })
    }
    if (path === "/api/dashboard/summary") return respond({ ...summary, range: url.searchParams.get("range") })
    if (path === "/api/channels/latency-trends" || /^\/api\/channels\/\d+\/rates$/.test(path) || path === "/api/captcha-configs") return respond([])
    unexpected.push(`${request.method()} ${path}`)
    return route.fulfill({ status: 500, json: { error: "Unexpected mock endpoint" } })
  })
    const page = await context.newPage()
    page.setDefaultTimeout(12_000)
    page.on("pageerror", (error) => errors.push(error.stack ?? error.message))
    page.on("framenavigated", (frame) => { if (frame === page.mainFrame()) navigations.push(frame.url()) })
    page.on("requestfailed", (request) => { if (!new URL(request.url()).pathname.startsWith('/api/')) assetErrors.push(`${request.url()}: ${request.failure()?.errorText}`) })
    const initialStart = performance.now()
    const requestStart = requests.length
    await page.goto(`${base}/__management-performance__${suffix}`)
    // content-visibility:auto intentionally skips offscreen accessibility nodes.
    // Identify the complete table by its actual named checkbox DOM, not by a
    // descendant role filter that can temporarily exclude already-rendered rows.
    const rows = page.locator('[data-relay-account-scroll] .relay-account-grid:has([role="checkbox"][aria-label^="选择账号 "])')
    if (!suffix) {
      await resetAccountScroll(page, 1)
      assert.equal(await rows.count(), 300)
      const initialRequests = requests.slice(requestStart)
      assert.equal(initialRequests.filter((request) => request === "GET /api/relay-stations").length, 1, "StrictMode shares station-list request")
      assert.equal(initialRequests.filter((request) => request === "GET /api/relay-stations/1?range=today").length, 1, "StrictMode shares large overview request")
      console.log(`MEASURE: initial 300-account render ${(performance.now() - initialStart).toFixed(0)}ms`)
    }
    return { context, page, rows }
  }
  let { context, page, rows } = await openManagement()
  if (!stationSwitchOnly) {
    const filterStart = performance.now()
    await page.getByRole("textbox", { name: "按账号名称筛选", exact: true }).fill("  站1-账号00  ")
    assert.equal(await rows.count(), 9, "trimmed filter matches nine accounts")
    await page.getByRole("checkbox", { name: "选择筛选结果", exact: true }).check()
    await page.getByText("已选 9 个账号", { exact: true }).waitFor()
    await page.getByRole("textbox", { name: "按账号名称筛选", exact: true }).fill("站1-账号01")
    await page.getByRole("checkbox", { name: "选择筛选结果", exact: true }).check()
    await page.getByText("已选 19 个账号", { exact: true }).waitFor()
    await page.getByRole("checkbox", { name: "选择筛选结果", exact: true }).uncheck()
    await page.getByText("已选 9 个账号", { exact: true }).waitFor()
    await page.getByRole("textbox", { name: "按账号名称筛选", exact: true }).fill("")
    assert.equal(await rows.count(), 300)
    console.log(`MEASURE: filter/select/deselect/restore sequence ${(performance.now() - filterStart).toFixed(0)}ms`)
    const sortStart = performance.now()
    await page.getByRole("button", { name: "优先级排序", exact: true }).click()
    await page.getByRole("button", { name: "优先级排序，当前升序", exact: true }).waitFor()
    assert.equal(await rows.first().getByRole("checkbox").getAttribute("aria-label"), "选择账号 站1-账号001")
    await page.getByRole("button", { name: "优先级排序，当前升序", exact: true }).click()
    await page.getByRole("button", { name: "优先级排序，当前降序", exact: true }).waitFor()
    assert.equal(await rows.first().getByRole("checkbox").getAttribute("aria-label"), "选择账号 站1-账号300")
    const sortDuration = performance.now() - sortStart
    assert.ok(sortDuration < 10_000, `two 300-row priority sorts exceeded 10s: ${sortDuration}ms`)
    console.log(`MEASURE: two 300-account priority sorts ${sortDuration.toFixed(0)}ms`)
    const latencyBars = rows.first().getByLabel("最近 30 次调用延迟", { exact: true })
    await latencyBars.scrollIntoViewIfNeeded()
    await latencyBars.focus()
    await page.getByRole("tooltip").waitFor()
    assert.equal(await page.getByRole("tooltip").locator("time").count(), 30, "latency details still show all 30 samples when opened")
    await page.getByRole("textbox", { name: "按账号名称筛选", exact: true }).focus()
    const lastProfit = rows.last().locator('p[title^="成本利润率"]')
    await rows.last().scrollIntoViewIfNeeded()
    await lastProfit.scrollIntoViewIfNeeded()
    await page.waitForFunction(() => [...document.querySelectorAll('[data-relay-account-scroll] .relay-account-grid')].at(-1)?.querySelector('p[title^="成本利润率"]')?.innerText.trim() === '100.0%')
    assert.equal((await lastProfit.innerText()).trim(), "100.0%", "offscreen row's financial text renders after vertical and horizontal scrolling")
    const lastAccountCopy = rows.last().getByRole("button", { name: "复制账号 站1-账号001 到其他中转站", exact: true })
    await lastAccountCopy.click()
    await page.getByRole("dialog", { name: "复制账号到其他中转站", exact: true }).waitFor()
    await page.getByRole("dialog").getByRole("button", { name: "取消", exact: true }).click()
    await page.getByRole("dialog", { name: "复制账号到其他中转站", exact: true }).waitFor({ state: "detached" })
    console.log("PASS: 300-account large list, both sort directions, lazy 30-sample details, offscreen financial text/copy action, trimmed filtering and cross-filter batch selection preserve all rows")
    await context.close()
    ;({ context, page, rows } = await openManagement())

    holdUsage = true
    const usagePending = new Promise((resolve) => { usageHeld = resolve })
    const usageRange = page.getByRole("combobox", { name: "账号消费统计时间范围", exact: true })
    // Use real keyboard navigation without a pointer scroll/layout probe. Wait
    // for Radix's focus effect before sending navigation keys, rather than
    // typing into the trigger during popup mounting.
    async function chooseUsageRange(label) {
      await usageRange.focus()
      await usageRange.press("Enter")
      const options = page.getByRole("option")
      await page.getByRole("listbox").waitFor({ state: "visible" })
      assert.deepEqual(await options.allTextContents(), ["今天", "昨天", "24小时", "7 天", "30 天", "全部"])
      await page.waitForFunction(() => document.activeElement?.getAttribute("role") === "option")
      await page.keyboard.press("Home")
      await page.waitForFunction(() => document.activeElement?.textContent.trim() === "今天")
      const index = ["今天", "昨天", "24小时", "7 天", "30 天", "全部"].indexOf(label)
      assert.ok(index >= 0)
      // Radix schedules each focus move; await it before the next key so two
      // ArrowDown events cannot both navigate from the same focused option.
      for (let i = 0; i < index; i++) {
        await page.keyboard.press("ArrowDown")
        await page.waitForFunction((value) => document.activeElement?.textContent.trim() === value, ["今天", "昨天", "24小时", "7 天", "30 天", "全部"][i + 1])
      }
      await page.waitForFunction((value) => document.activeElement?.textContent.trim() === value, label)
      await page.keyboard.press("Enter")
      await page.getByRole("listbox").waitFor({ state: "detached" })
      await page.waitForFunction((label) => document.querySelector('[role="combobox"][aria-label="账号消费统计时间范围"]')?.textContent.trim() === label, label)
      assert.equal(await usageRange.isVisible(), true, "selected time-range trigger remains visible")
    }
    await chooseUsageRange("7 天")
    await usagePending
    await chooseUsageRange("24小时")
    await page.waitForFunction(() => document.querySelector('[data-relay-account-scroll]')?.textContent.includes('用户扣费 $1.000000'))
    const usageResponse = page.waitForResponse((response) => response.url().includes('/usage?range=7d'))
    releaseUsage(); holdUsage = false
    await usageResponse
    assert.doesNotMatch(await rows.first().innerText(), /用户扣费 \$7\.000000/, "late range response must not overwrite active range")
    assert.equal(await rows.count(), 300, "range races never drop large-list accounts")
    console.log("PASS: delayed seven-day usage does not overwrite the active 24-hour large account list")
    await context.close()
    ;({ context, page, rows } = await openManagement())
  }

  // Isolate the request race from repeatedly laying out 300 offscreen rows.
  // The same account name exists at both stations; restore the full table at
  // each station below so filtering cannot conceal a wrong-station snapshot.
  const accountFilter = page.getByRole("textbox", { name: "按账号名称筛选", exact: true })
  await accountFilter.fill("账号001")
  assert.equal(await rows.count(), 1)
  assert.equal(await rows.first().getByRole("checkbox").getAttribute("aria-label"), "选择账号 站1-账号001")
  await page.getByRole("checkbox", { name: "选择筛选结果", exact: true }).check()
  await page.getByText("已选 1 个账号", { exact: true }).waitFor()
  assert.equal(await page.getByRole("button", { name: /^复制选中账号/ }).isDisabled(), false, "selection-reset assertion starts with an enabled batch action")

  holdStation = true
  const stationPending = new Promise((resolve) => { stationHeld = resolve })
  await page.getByRole("button", { name: "模拟站2", exact: true }).click({ timeout: 5_000 })
  await stationPending
  await page.getByRole("button", { name: "模拟站1", exact: true }).click({ timeout: 5_000 })
  await page.waitForFunction(() => [...document.querySelectorAll('button')].some((button) => button.textContent.trim() === '模拟站1' && button.classList.contains('font-medium')))
  const stationResponse = page.waitForResponse((response) => new URL(response.url()).pathname === '/api/relay-stations/2')
  releaseStation()
  await stationResponse
  await page.getByRole("checkbox", { name: "选择账号 站1-账号001", exact: true }).waitFor({ state: "visible", timeout: 5_000 })
  assert.equal(await page.getByRole("checkbox", { name: /^选择账号 站2-/ }).count(), 0, "late station response remains isolated")
  assert.equal(await page.getByRole("button", { name: /^复制选中账号/ }).isDisabled(), true, "switching stations clears batch selection")
  await accountFilter.fill("")
  assert.equal(await page.getByRole("checkbox", { name: /^选择账号 站1-/ }).count(), 300, "active station keeps all 300 account rows after the late response")
  assert.equal(await page.getByRole("checkbox", { name: /^选择账号 站2-/ }).count(), 0, "restoring all rows does not reveal wrong-station data")
  await accountFilter.fill("账号001")
  await page.getByRole("button", { name: "模拟站2", exact: true }).click({ timeout: 5_000 })
  await page.locator('[aria-label="选择账号 站2-账号001"]').waitFor({ state: "visible", timeout: 5_000 })
  assert.equal(await rows.count(), 1)
  assert.equal(await page.getByRole("checkbox", { name: /^选择账号 站1-/ }).count(), 0, "selecting station two replaces station one's filtered row")
  await accountFilter.fill("")
  await resetAccountScroll(page, 2)
  assert.equal(await rows.count(), 300)
  assert.equal(await page.getByRole("checkbox", { name: /^选择账号 站2-/ }).count(), 300)
  assert.equal(await page.getByRole("checkbox", { name: /^选择账号 站1-/ }).count(), 0, "station two's full table remains isolated")
  await page.setViewportSize({ width: 390, height: 844 })
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1), "large account list stays within the mobile page")
  // Scope directly to the four-tab module strip instead of repeatedly walking
  // the entire 300-row accessibility tree after the mobile reflow.
  const usageTab = page.locator('[role="tablist"][aria-label="中转站详情模块"] [role="tab"]').filter({ hasText: /^最近使用记录$/ })
  await usageTab.focus()
  await usageTab.press("Enter")
  assert.equal(await usageTab.getAttribute("aria-selected"), "true")
  await page.getByText("当前筛选没有使用记录", { exact: true }).waitFor()
  assert.equal(await page.getByRole("checkbox", { name: /^选择账号 / }).count(), 0, "hidden account module is not rendered")
  console.log("PASS: slow station-switch race, selection reset, 390px internal table scrolling and module switching")

  if (!stationSwitchOnly) {
    await context.close()
    ;({ context, page, rows } = await openManagement("?channels"))
    await page.setViewportSize({ width: 390, height: 844 })
    const channelFilter = page.getByRole("textbox", { name: "按渠道名称筛选", exact: true })
    await channelFilter.waitFor()
    await page.getByRole("link", { name: "模拟渠道080", exact: true }).waitFor()
    const beforeSettings = requests.length
    await page.getByRole("switch", { name: "启用渠道余额同步", exact: true }).click()
    assert.equal(requests.length, beforeSettings, "editing local sync settings does not refetch channel data")
    await channelFilter.fill("渠道080")
    assert.equal(await page.getByRole("link", { name: /^模拟渠道/ }).count(), 1)
    await channelFilter.fill("")
    assert.equal(await page.getByRole("link", { name: /^模拟渠道/ }).count(), 80)
    await Promise.all([
      page.waitForResponse((response) => response.url().endsWith("/api/channels/statistics?range=24h")),
      page.getByRole("button", { name: "24小时", exact: true }).click(),
    ])
    await page.getByRole("region", { name: "区间营业统计", exact: true }).getByText("24小时", { exact: true }).waitFor()
    assert.equal(requests.filter((request) => request === "GET /api/dashboard/summary?range=24h").length, 1)
    assert.equal(requests.filter((request) => request === "GET /api/channels/statistics?range=24h").length, 1)
    assert.equal(requests.filter((request) => request.startsWith("GET /api/channels/metrics")).length, 0)
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1), "large channel list stays within the mobile page")
    console.log("PASS: 80 channels, local settings isolation, channel-name filtering, shared range requests and mobile layout; no writes or external traffic")
  }
  assert.deepEqual(errors, [])
  assert.deepEqual(unexpected, [])
  assert.deepEqual(assetErrors, [], "isolated Vite serves all assets without optimizer reload races")
  const expectedNavigations = Array(stationSwitchOnly ? 1 : 3).fill(`${base}/__management-performance__`)
  if (!stationSwitchOnly) expectedNavigations.push(`${base}/__management-performance__?channels`)
  assert.deepEqual(navigations, expectedNavigations, "only the explicit document navigations occur")
} catch (error) {
  const pages = await Promise.all(contexts.flatMap((context) => context.pages()).filter((page) => !page.isClosed()).map((page) => page.evaluate(() => ({ url: location.href, tabs: [...document.querySelectorAll('[role="tab"]')].map((element) => ({ text: element.textContent, selected: element.getAttribute('aria-selected') })), dialogs: [...document.querySelectorAll('[role="dialog"],[role="listbox"]')].map((element) => element.textContent?.slice(0, 120)), hiddenAncestors: [...document.querySelectorAll('[aria-hidden="true"]')].filter((element) => element.querySelector('[role="tab"]')).map((element) => element.outerHTML.slice(0, 200)), body: document.body.innerText.slice(0, 500) })).catch((error) => ({ error: error.message }))))
  console.error("MOCK-ONLY failure diagnostics:", JSON.stringify({ artifacts, navigations, assetErrors, errors, unexpected, pages, recentRequests: requests.slice(-30) }, null, 2))
  throw error
} finally {
  releaseStation?.(); releaseUsage?.()
  for (const context of contexts) await context.close()
  await browser?.close()
  await server.close()
}
