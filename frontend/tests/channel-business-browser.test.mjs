// Channel business statistics: isolated Vite + React StrictMode harness.
// Every API (including profit-alert POSTs) is mocked; no upstream, notification,
// production API, or backend proxy is reachable. No credentials are used.
// Run with PLAYWRIGHT_MODULE_PATH, PLAYWRIGHT_BROWSERS_PATH and LD_LIBRARY_PATH.
// CHANNEL_BUSINESS_TEST_PORT defaults to 3051. Optional screenshots go to
// CHANNEL_BUSINESS_SCREENSHOT_DIR (or BROWSER_ARTIFACT_DIR).
import assert from "node:assert/strict"
import { mkdir, mkdtemp } from "node:fs/promises"
import { createRequire } from "node:module"
import { tmpdir } from "node:os"
import { dirname, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const playwright = await import(process.env.PLAYWRIGHT_MODULE_PATH
  ? pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH).href
  : pathToFileURL(requireProject.resolve("playwright")).href)
const chromium = playwright.chromium ?? playwright.default?.chromium
assert.ok(chromium, "PLAYWRIGHT_MODULE_PATH must expose Playwright Chromium")
const port = Number(process.env.CHANNEL_BUSINESS_TEST_PORT || 3051)
const origin = `http://127.0.0.1:${port}`
const artifactDir = process.env.CHANNEL_BUSINESS_SCREENSHOT_DIR || process.env.BROWSER_ARTIFACT_DIR
const entryID = "\0channel-business-test-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>MOCK-ONLY 渠道营业统计验收</title></head><body><div id="root"></div><script type="module" src="/__channel-business-test-entry.tsx"></script></body></html>'
const entry = `
import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import ChannelsPage from '/app/channels-page.tsx'
import { RefreshProvider, useTriggerRefresh } from '/lib/refresh-context.tsx'
import { channelStatisticsQuery } from '/lib/channel-statistics-query.ts'
import '/app/globals.css'
// Read-only inspection for original time/bounds and scope assertions; no store
// behavior or widget is mocked/replaced by the acceptance harness.
window.__channelStatisticsState = (range) => channelStatisticsQuery(range).getSnapshot()
function Harness() {
  const refresh = useTriggerRefresh()
  return <main style={{padding:24}}><p style={{fontSize:12}}>MOCK-ONLY · 浏览器隔离验收（无真实上游 / 通知）</p><button onClick={refresh}>刷新测试数据</button><ChannelsPage /></main>
}
createRoot(document.getElementById('root')).render(<StrictMode><RefreshProvider><Harness /></RefreshProvider></StrictMode>)
`
const unexpectedRequests = []
const runtimeErrors = []
const assetErrors = []
const pendingGates = new Set()
const contexts = []
const scenarios = []
const clockedPages = new WeakSet()
const cacheDir = await mkdtemp(resolve(tmpdir(), "gateway-ops-channel-business-vite-"))
const server = await createServer({
  root, configFile: `${root}/vite.config.ts`, cacheDir: resolve(cacheDir, "node_modules/.vite"),
  // An isolated acceptance run must not reload midway when a teammate edits
  // an unrelated source/test file and consumes one-shot mocked POST plans.
  server: { host: "127.0.0.1", port, strictPort: true, watch: null },
  plugins: [{
    name: "isolated-channel-business-test", enforce: "pre",
    config(config) {
      // The project's normal Vite proxy must not provide a route to a backend,
      // even if a future component accidentally bypasses a browser mock.
      config.server ??= {}
      config.server.proxy = {}
    },
    resolveId(id) { if (id === "/__channel-business-test-entry.tsx") return entryID },
    async load(id) {
      if (id === entryID) return (await transformWithEsbuild(entry, "channel-business-test-entry.tsx", { loader: "tsx", jsx: "automatic" })).code
    },
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        if (/^\/(?:api(?:\/|$)|healthz(?:[?\/]|$))/.test(req.url ?? "")) {
          unexpectedRequests.push(`unmocked server request: ${req.method} ${req.url}`)
          res.statusCode = 501
          res.setHeader("Content-Type", "application/json")
          res.end(JSON.stringify({ error: "MOCK-ONLY: backend access is disabled" }))
          return
        }
        if (req.url !== "/__channel-business-test__") return next()
        res.setHeader("Content-Type", "text/html")
        res.end(await server.transformIndexHtml(req.url, html))
      })
    },
  }],
})
assert.deepEqual(server.config.server.proxy, {}, "isolated Vite has no API or health proxy")

const now = Date.now()
function channel(id, name, overrides = {}) {
  return {
    id, name, type: id % 2 ? "newapi" : "sub2api",
    site_url: `https://channel-${id}.example.invalid/`, username: `mock-account-${id}`,
    credential_mode: "password", login_headers: [], login_params: [],
    balance_mode: "manual", manual_balance: 100, recharge_multiplier: 1,
    turnstile_enabled: false, captcha_config_id: null, balance_threshold: 0,
    monitor_enabled: true, last_balance: 100, last_error: "",
    created_at: new Date(now).toISOString(), updated_at: new Date(now).toISOString(),
    accounts: [], group_names: [], ...overrides,
  }
}
function metric(id, revenue, consumption, overrides = {}) {
  return {
    channel_id: id, user_charge_amount: revenue, consumption_amount: consumption,
    cumulative_recharge_amount: 500, matched_account_count: 1,
    user_charge_complete: true, current_balance: 100, ...overrides,
  }
}
const longEnabledName = `监控亏损渠道-${"超长渠道名称".repeat(22)}`
// Deliberately scrambled input: ties and unavailable rows must use numeric ID,
// not API insertion order. High raw amounts on unavailable/paused rows must not
// outrank complete, explicitly enabled channels in any of the six sorts.
const baseChannels = [
  channel(12, "同值盈利渠道"),
  channel(1, "盈利渠道"),
  channel(10, "充值倍率异常渠道", { recharge_multiplier: -1 }),
  channel(3, "暂停亏损渠道", { monitor_enabled: false }),
  channel(8, "金额异常渠道"),
  channel(11, "高营收亏损渠道"),
  channel(5, "缺失统计渠道"),
  channel(2, longEnabledName),
  channel(7, "扣费不完整渠道"),
  channel(4, "真实零收益渠道"),
  channel(6, "未关联账号渠道"),
  channel(9, "浮点尾差渠道"),
  channel(13, "未显式启用监控渠道", { monitor_enabled: null }),
  channel(14, "旧数据无监控字段渠道", { monitor_enabled: undefined }),
]
const todayMetrics = [
  metric(12, 150, 100), metric(1, 150, 100), metric(2, 80, 100),
  metric(11, 200, 230), metric(3, 5000, 6000), metric(4, 0, 0),
  // Missing channel 5 must not acquire an invented zero metric.
  metric(6, 5000, 8000, { matched_account_count: 0 }),
  metric(7, 6000, 9000, { user_charge_complete: false }),
  metric(8, null, 8000),
  metric(9, 0.3, 0.1 + 0.2),
  metric(10, 7000, 10000),
  metric(13, 8000, 9000), metric(14, 8000, 9000),
]
const unavailableIDs = [5, 6, 7, 8, 10]
const sortCases = [
  { value: "revenue_desc", label: "营收从高到低", completeIDs: [11, 1, 12, 2, 9, 4] },
  { value: "revenue_asc", label: "营收从低到高", completeIDs: [4, 9, 2, 1, 12, 11] },
  { value: "profit_desc", label: "收益从高到低", completeIDs: [1, 12, 4, 9, 2, 11] },
  { value: "profit_asc", label: "收益从低到高", completeIDs: [11, 2, 4, 9, 1, 12] },
  { value: "consumption_desc", label: "消耗从高到低", completeIDs: [11, 1, 2, 12, 9, 4] },
  { value: "consumption_asc", label: "消耗从低到高", completeIDs: [4, 9, 1, 2, 12, 11] },
]
const validRanges = new Set(["today", "yesterday", "24h", "7d", "30d", "all"])
function makeScenario(channels = baseChannels, metrics = { today: todayMetrics }, extra = {}) {
  return {
    channels: structuredClone(channels), metrics: structuredClone(metrics),
    generation: 1, channelsError: null, metricErrors: {}, metricGates: {}, snapshotOverrides: {}, configurationKeys: {},
    postPlans: {}, results: {}, requests: [], posts: [], statisticsActive: 0, statisticsMaxActive: 0, ...extra,
  }
}
function gate() {
  let release
  const wait = new Promise((resolve) => { release = resolve })
  const value = { wait, release: () => { pendingGates.delete(value); release() } }
  pendingGates.add(value)
  return value
}
function summaryFor(state, range) {
  const timestamp = new Date(now).toISOString()
  return {
    range, total_channels: state.channels.length,
    active_channels: state.channels.filter((item) => item.monitor_enabled).length,
    failed_channels: 0, total_balance: 100,
    // Whole-site amounts are deliberately different. Individual business rows
    // and sorting must use each channel's metric, never this summary.
    cumulative_recharge_amount: 20000, consumption_amount: 8888, user_charge_amount: 9999,
    excluded_user_charge_amount: 0, matched_account_count: 30, user_charge_complete: true,
    user_charge_breakdown: { channel_amount: 100, channel_complete: true, unlinked_amount: 9899 },
    lowest_balance: null, channels: [], rate_change_count: 1,
    recent_rate_changes: [
      { id: 101, channel_id: 1, model_name: `${range} · 倍率组 ${state.generation}`, old_ratio: 1, new_ratio: 1.5, changed_at: timestamp },
      { id: 102, channel_id: 12, model_name: `${range} · 样式对照倍率`, old_ratio: 2, new_ratio: 1.8, changed_at: new Date(now - 60000).toISOString() },
    ],
    recent_groups: [
      { id: 201, channel_id: 3, model_name: `${range} · 新增分组 ${state.generation}-${"超长分组名称".repeat(15)}`, description: "MOCK-ONLY 分组说明", ratio: 1.234, completion_ratio: 1, first_seen_at: timestamp, last_seen_at: timestamp },
      { id: 202, channel_id: 1, model_name: `${range} · 样式对照分组`, description: "MOCK-ONLY 次条分隔线", ratio: 1.1, completion_ratio: 1, first_seen_at: new Date(now - 60000).toISOString(), last_seen_at: timestamp },
    ],
    recent_notification_logs: [], relay: [], recent_relay_adjustments: [],
  }
}
function statisticsFor(state, range) {
  const summary = summaryFor(state, range)
  const intervalEnd = range === "24h" ? Math.floor(now / 3600000) * 3600000 : now
  const snapshot = {
    range, configuration_key: state.configurationKeys[range] ?? `mock-site-config-${range}-1`,
    range_start: range === "all" ? undefined : new Date(intervalEnd - (range === "today" ? 0 : range === "7d" ? 6 : range === "30d" ? 29 : 1) * 86400000).toISOString(),
    range_end: new Date(intervalEnd).toISOString(), updated_at: new Date(now + state.generation * 1000).toISOString(),
    collection_started_at: new Date(now).toISOString(), interval_kind: range === "24h" ? "closed_24h" : "calendar",
    complete: true, stale: false, refreshing: false,
    metrics: structuredClone(state.metrics[range] ?? []),
    summary: {
      consumption_amount: summary.consumption_amount, cumulative_recharge_amount: summary.cumulative_recharge_amount,
      user_charge_amount: summary.user_charge_amount, excluded_user_charge_amount: summary.excluded_user_charge_amount,
      matched_account_count: summary.matched_account_count, user_charge_complete: summary.user_charge_complete,
      user_charge_breakdown: summary.user_charge_breakdown,
    },
    ...structuredClone(state.snapshotOverrides[range] ?? {}),
  }
  return snapshot
}
function countRequest(state, method, pathname, range) {
  return state.requests.filter((request) => request.method === method && request.pathname === pathname && (range == null || request.range === range)).length
}
function countPosts(state, range) { return state.posts.filter((request) => range == null || request.body.range === range).length }
function isResponse(response, method, pathname, range) {
  const request = response.request()
  const url = new URL(response.url())
  return request.method() === method && url.pathname === pathname && (range == null || (method === "POST" ? request.postDataJSON()?.range : url.searchParams.get("range")) === range)
}
async function mockAPI(route, state) {
  const request = route.request()
  const url = new URL(request.url())
  const record = { method: request.method(), pathname: url.pathname, range: url.searchParams.get("range"), search: url.search }
  state.requests.push(record)
  if (request.method() === "POST" && url.pathname === "/api/channels/profit-alerts/check") {
    let body
    try { body = request.postDataJSON() } catch { body = null }
    if (!body || !validRanges.has(body.range) || Object.keys(body).length !== 1 || url.search) {
      unexpectedRequests.push(`invalid profit check: ${request.method()} ${url.pathname}${url.search} ${request.postData()}`)
      return route.fulfill({ status: 501, json: { error: "Only POST body {range} is allowed" } })
    }
    assert.match(request.headers()["content-type"], /application\/json/)
    state.posts.push({ ...record, body, rawBody: request.postData() })
    const plan = state.postPlans[body.range]?.shift() ?? {}
    const result = structuredClone(plan.result ?? state.results[body.range] ?? { range: body.range, checked_count: 1, negative_count: 1, skipped_count: 0, dispatch_error_count: 0 })
    if (plan.gate) await plan.gate.wait
    if (plan.error) return route.fulfill({ status: plan.status ?? 503, json: { error: plan.error } })
    return route.fulfill({ json: { data: result } })
  }
  if (request.method() !== "GET") {
    unexpectedRequests.push(`${request.method()} ${url.pathname}${url.search}`)
    return route.fulfill({ status: 501, json: { error: "MOCK-ONLY: unexpected write" } })
  }
  if (url.pathname === "/api/dashboard/summary") {
    assert.ok(validRanges.has(record.range))
    return route.fulfill({ json: { data: summaryFor(state, record.range) } })
  }
  if (url.pathname === "/api/channels") {
    if (state.channelsError) return route.fulfill({ status: 503, json: { error: state.channelsError } })
    return route.fulfill({ json: { data: structuredClone(state.channels) } })
  }
  if (url.pathname === "/api/channels/statistics") {
    assert.ok(validRanges.has(record.range))
    const error = state.metricErrors[record.range]
    const data = statisticsFor(state, record.range)
    const held = state.metricGates[record.range]
    delete state.metricGates[record.range]
    state.statisticsActive++
    state.statisticsMaxActive = Math.max(state.statisticsMaxActive, state.statisticsActive)
    try {
      if (held) await held.wait
      if (error) return await route.fulfill({ status: 503, json: { error } })
      return await route.fulfill({ json: { data } })
    } finally {
      state.statisticsActive--
    }
  }
  if (["/api/channels/latency-trends", "/api/captcha-configs"].includes(url.pathname) || /^\/api\/channels\/\d+\/rates$/.test(url.pathname)) {
    return route.fulfill({ json: { data: [] } })
  }
  if (url.pathname === "/api/sync-settings") {
    return route.fulfill({ json: { data: { channel_enabled: false, channel_interval_minutes: 30, channel_rate_enabled: false, channel_rate_interval_seconds: 60 } } })
  }
  unexpectedRequests.push(`${request.method()} ${url.pathname}${url.search}`)
  return route.fulfill({ status: 501, json: { error: `Unexpected mocked endpoint: ${url.pathname}` } })
}
let browser
async function openScenario(state, { clock = true } = {}) {
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, locale: "zh-CN", serviceWorkers: "block" })
  contexts.push(context)
  await context.route("**/*", async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    if (url.origin !== origin) {
      unexpectedRequests.push(`blocked external request: ${request.method()} ${request.url()}`)
      return route.abort("blockedbyclient")
    }
    if (url.pathname.startsWith("/api/") || url.pathname === "/healthz") return mockAPI(route, state)
    if (request.method() !== "GET") {
      unexpectedRequests.push(`blocked non-API write: ${request.method()} ${request.url()}`)
      return route.abort("blockedbyclient")
    }
    return route.continue()
  })
  const page = await context.newPage()
  scenarios.push({ page, state })
  page.setDefaultTimeout(12000)
  page.on("pageerror", (error) => runtimeErrors.push(error.message))
  page.on("response", (response) => {
    const url = new URL(response.url())
    if (response.status() >= 400 && url.origin === origin && !url.pathname.startsWith("/api/")) assetErrors.push(`${response.status()} ${response.url()}`)
  })
  page.on("requestfailed", (request) => {
    if (["document", "script", "stylesheet"].includes(request.resourceType())) assetErrors.push(`${request.failure()?.errorText} ${request.url()}`)
  })
  // Pause only wall-clock time: every test still renders the real ChannelsPage
  // and runs real effects. Expensive layout checks cannot accidentally consume
  // a 15-second poll or the unrelated 30-second global refresh.
  if (clock) {
    // install() starts ticking immediately. Reserve blank-page headroom before
    // pauseAt(), so IPC latency cannot put an identical timestamp in the past;
    // no application timer exists yet and navigation still sees fixture `now`.
    await page.clock.install({ time: new Date(now - 60_000) })
    await page.clock.pauseAt(new Date(now))
    clockedPages.add(page)
  }
  await page.goto(`${origin}/__channel-business-test__`)
  try {
    await page.getByRole("heading", { name: "渠道管理", exact: true }).waitFor()
  } catch (error) {
    console.error(`FAILED PAGE HEADINGS: ${JSON.stringify(await page.locator("h1").evaluateAll((headings) => headings.map((heading) => ({ html: heading.outerHTML, text: heading.textContent, display: getComputedStyle(heading).display, visibility: getComputedStyle(heading).visibility, bounds: heading.getBoundingClientRect().toJSON() }))))}`)
    console.error(`FAILED PAGE ACCESSIBILITY: ${await page.locator("main").ariaSnapshot()}`)
    throw error
  }
  if (clock) {
    // Initial mock GETs settle before advancing zero-delay notification effects.
    await page.waitForFunction(() => !document.querySelector('button[aria-busy="true"]'))
    await settle(page)
  }
  return { context, page, business: page.locator('[role="region"][aria-label="区间营业统计"]') }
}
async function settle(page) {
  // Clocked runs use bounded time rather than sleep/rAF (both freeze under the
  // clock). An async evaluate lets React finish publishing network responses.
  await page.evaluate(async () => { for (let i = 0; i < 5; i++) await Promise.resolve() })
  if (clockedPages.has(page)) {
    await page.clock.runFor(100)
    await page.evaluate(async () => { for (let i = 0; i < 5; i++) await Promise.resolve() })
  } else {
    await page.evaluate(async () => {
      await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))
      await new Promise((resolve) => setTimeout(resolve, 25))
    })
  }
}
async function settleStatistics(page) {
  await page.waitForFunction(() => !document.querySelector('button[aria-busy="true"]'))
  await settle(page)
}
async function refreshScenario(page, { pending = false } = {}) {
  await page.getByRole("button", { name: "刷新测试数据", exact: true }).click()
  if (pending) await settle(page)
  else await settleStatistics(page)
}
async function amount(locator, expected) {
  const text = (await locator.innerText()).trim()
  assert.match(text, /^-?¥-?\d[\d,]*(?:\.\d+)?$/, `expected a real currency amount, got ${text}`)
  assert.ok(Math.abs(Number(text.replace(/[¥,]/g, "")) - expected) < 1e-8, `${text} must represent ${expected}`)
}
function profit(business, id) { return business.getByTestId(`channel-profit-${id}`) }
function kpi(page, label) { return page.locator('[data-slot="card"]').filter({ has: page.getByText(label, { exact: true }) }).first() }
function channelCard(page, name) { return page.locator('[data-slot="card"]').filter({ has: page.getByText(name, { exact: true }) }).last() }
async function assertSnapshotUpdateHint(page, updatedAt) {
  const trigger = page.getByRole("button", { name: "查看当前快照更新时间", exact: true })
  assert.equal(await trigger.count(), 1, "only the profit KPI has a snapshot hint")
  assert.ok(await trigger.evaluate((button) => button.parentElement.querySelector("span")?.textContent.endsWith("收益")), "the hint is beside the profit label")
  await trigger.click()
  await settle(page)
  const tooltip = page.locator('[data-slot="tooltip-content"]').filter({ hasText: "当前快照更新时间" })
  await tooltip.waitFor({ state: "visible" })
  if (updatedAt) {
    const timestamp = tooltip.locator("time").first()
    assert.equal(await timestamp.getAttribute("datetime"), updatedAt, "hint keeps the original displayed snapshot timestamp")
    const expected = await page.evaluate((iso) => new Date(iso).toLocaleString("zh-CN", {
      year: "numeric", month: "2-digit", day: "2-digit",
      hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false,
    }), updatedAt)
    assert.equal(await timestamp.innerText(), expected, "hint uses local date and time down to seconds")
  } else {
    assert.match(await tooltip.innerText(), /暂无已完成快照/)
    assert.equal(await tooltip.locator("time").count(), 0, "cold/invalid data never invents an update time")
  }
  await page.keyboard.press("Escape")
  await page.mouse.move(0, 0)
  await trigger.evaluate((button) => button.blur())
  await settle(page)
}
function row(business, id) { return business.locator(`li[data-channel-id="${id}"]`) }
async function rowIDs(business) {
  return business.locator("li[data-channel-id]").evaluateAll((items) => items.map((item) => Number(item.dataset.channelId)))
}
async function assertOrder(business, expected, message) {
  assert.deepEqual(await rowIDs(business), expected, message)
}
async function compactUI(business) {
  assert.equal(await business.locator("dl, dt, dd").count(), 0, "the three aggregate blocks are removed")
  assert.equal(await business.getByText("用户扣费", { exact: true }).count(), 0)
  assert.equal(await business.getByText("渠道消耗", { exact: true }).count(), 0)
  assert.equal(await business.getByText("区间收益", { exact: true }).count(), 0)
  assert.equal(await business.getByRole("link", { name: "通知记录", exact: true }).count(), 0, "the footer notification-record link is removed")
  assert.doesNotMatch(await business.innerText(), /仅汇总|个待核算|不据此告警|仅统计渠道关联账号|后台每|按订阅发送|小时内不重复/, "no summary or notification-policy footer remains")
  assert.doesNotMatch(await business.innerText(), /已核算|实际发送|正在核算负收益|等待通知检查|已(?:成功)?发送|发送成功|已真实发送|通知已送达/, "checking and success are silent, never claims of delivery")
  assert.equal(await business.getByText("已暂停", { exact: true }).count(), 0, "paused badges are not rendered because paused rows are excluded")
}
async function silentCheck(business) {
  await compactUI(business)
  assert.doesNotMatch((await business.getByRole("status").allTextContents()).join(" "), /通知检查|正在核算|检查成功|发送成功/, "notification checking/success remains silent")
  assert.equal(await business.getByRole("alert").count(), 0)
  assert.equal(await business.getByRole("button", { name: "重试", exact: true }).count(), 0)
}
async function selectSort(page, business, state, value) {
  const item = sortCases.find((option) => option.value === value)
  assert.ok(item, `known business sort ${value}`)
  const before = { requests: structuredClone(state.requests), posts: structuredClone(state.posts) }
  const trigger = business.getByRole("combobox", { name: "营业统计排序", exact: true })
  await trigger.click()
  const menu = page.getByRole("listbox")
  await menu.waitFor()
  assert.deepEqual(await menu.getByRole("option").allTextContents(), sortCases.map((option) => option.label), "six accessible sort labels are available")
  await menu.getByRole("option", { name: item.label, exact: true }).click()
  await settle(page)
  assert.equal((await trigger.innerText()).trim(), item.label)
  assert.equal(await trigger.getAttribute("aria-expanded"), "false")
  assert.deepEqual(state.requests, before.requests, "changing only sort does not request any GET or POST")
  assert.deepEqual(state.posts, before.posts, "changing only sort never rechecks or retries a notification")
}
async function assertSortLabel(business, value) {
  assert.equal((await business.getByRole("combobox", { name: "营业统计排序", exact: true }).innerText()).trim(), sortCases.find((option) => option.value === value).label)
}
async function styles(locator, properties) {
  return locator.evaluate((element, properties) => {
    const computed = getComputedStyle(element)
    return Object.fromEntries(properties.map((property) => [property, computed[property]]))
  }, properties)
}
async function alignedCardStyles(changes, groups, business, width) {
  const cardProps = ["paddingTop", "paddingBottom", "rowGap", "borderRadius", "borderWidth", "borderColor", "boxShadow", "backgroundColor"]
  const headerProps = ["paddingLeft", "paddingRight", "paddingBottom", "columnGap", "rowGap", "alignItems", "justifyContent", "flexDirection"]
  const titleProps = ["fontSize", "fontWeight", "lineHeight", "color"]
  const rowProps = ["paddingLeft", "paddingRight", "paddingTop", "paddingBottom", "columnGap", "alignItems", "backgroundColor"]
  const dividerProps = ["borderBottomWidth", "borderBottomStyle", "borderBottomColor"]
  const headingProps = ["fontSize", "fontWeight", "lineHeight"]
  const countProps = ["fontSize", "fontWeight", "backgroundColor", "paddingLeft", "paddingRight"]
  // Capture one real layout, avoiding hundreds of independent locator walks
  // while a paused clock is holding Radix's viewport/resize work in place.
  const view = await business.evaluate((element, props) => {
    const required = (root, selector) => {
      const node = root.querySelector(selector)
      if (!node) throw new Error(`Missing layout node ${selector} in ${root.getAttribute('aria-label') || root.outerHTML.slice(0, 180)}`)
      return node
    }
    const style = (node, keys) => {
      const computed = getComputedStyle(node)
      return Object.fromEntries(keys.map((key) => [key, computed[key]]))
    }
    const text = (root, value) => {
      const node = [...root.querySelectorAll('span,p')].find((node) => node.textContent.trim() === value)
      if (!node) throw new Error(`Missing layout text ${value}`)
      return node
    }
    const readCard = (node, business = false) => {
      const header = required(node, '[data-slot="card-header"]')
      const title = required(node, '[data-slot="card-title"]')
      const row = required(node, business ? 'li[data-channel-id]' : 'li')
      const heading = required(row, business ? 'span[title]' : 'span.break-all.text-sm')
      return { label: node.getAttribute('aria-label'), card: style(node, props.cardProps), header: style(header, props.headerProps), title: style(title, props.titleProps), row: style(row, props.rowProps), divider: style(row, props.dividerProps), heading: style(heading, props.headingProps) }
    }
    const changes = required(document, '[role="region"][aria-label="最近倍率变动"]')
    const groups = required(document, '[role="region"][aria-label="最近新增分组"]')
    const first = required(element, 'li[data-channel-id]')
    const title = required(element, '[data-slot="card-title"]')
    const header = required(element, '[data-slot="card-header"]')
    const selector = required(element, '[role="combobox"][aria-label="营业统计排序"]')
    const rateBadge = text(required(changes, 'li'), '+50.0%')
    const groupBadge = required(required(groups, 'li'), 'span[title]')
    const count = text(header, '2 个亏损')
    const peerCount = text(required(groups, '[data-slot="card-header"]'), '2 条')
    const badgeProps = ['borderRadius', 'paddingLeft', 'paddingRight', 'paddingTop', 'paddingBottom', 'fontSize', 'fontWeight', 'lineHeight', 'alignItems']
    const shapeProps = badgeProps.filter((key) => key !== 'alignItems')
    const badges = [11, 1, 5].map((id) => {
      const badge = required(element, `[data-testid="channel-profit-${id}"]`)
      const dot = required(required(element, `li[data-channel-id="${id}"]`), 'span.rounded-full')
      const range = document.createRange()
      range.selectNodeContents(badge)
      const fragments = [...range.getClientRects()].filter((rect) => rect.width > 0)
      const bounds = badge.getBoundingClientRect()
      return { badge: style(badge, badgeProps), shape: style(badge, shapeProps), palette: style(badge, ['color', 'backgroundColor']), dot: style(dot, ['width', 'height', 'borderRadius']), fits: new Set(fragments.map((rect) => Math.round(rect.y))).size === 1 && badge.scrollWidth <= badge.clientWidth && fragments.every((rect) => rect.left >= bounds.left && rect.right <= bounds.right) }
    })
    const sortBox = selector.getBoundingClientRect(), titleBox = title.getBoundingClientRect()
    return {
      business: readCard(element, true), peers: [readCard(changes), readCard(groups)], titleIcons: title.querySelectorAll('svg').length, titleText: title.innerText,
      detail: style(required(first, 'p'), ['fontSize', 'color']),
      peerDetail: style(text(required(groups, 'li'), 'MOCK-ONLY 分组说明'), ['fontSize', 'color']),
      count: style(count, props.countProps), peerCount: style(peerCount, props.countProps), countColor: getComputedStyle(count).color,
      selector: style(selector, ['borderTopWidth', 'backgroundColor', 'height']), sortBelowTitle: sortBox.y >= titleBox.y + titleBox.height,
      rateBadge: style(rateBadge, badgeProps), groupBadge: style(groupBadge, shapeProps), ratePalette: style(rateBadge, ['color', 'backgroundColor']),
      groupDot: style(required(required(groups, 'li'), 'span.rounded-full'), ['width', 'height', 'borderRadius']), badges, rowIcons: element.querySelectorAll('li svg').length,
    }
  }, { cardProps, headerProps, titleProps, rowProps, dividerProps, headingProps, countProps })
  for (const peer of view.peers) {
    assert.deepEqual(view.business.card, peer.card, `${width}px business Card uses the same padding/gap/border as ${peer.label}`)
    assert.deepEqual(view.business.header, peer.header, `${width}px header spacing matches its activity-card peer`)
    assert.deepEqual(view.business.title, peer.title, `${width}px title typography matches its activity-card peer`)
    assert.deepEqual(view.business.row, peer.row, `${width}px row horizontal/vertical padding, gap and unfilled background match its peer`)
    assert.deepEqual(view.business.divider, peer.divider, `${width}px list dividers match its peer`)
    assert.deepEqual(view.business.heading, peer.heading, 'channel names use the same text-sm semibold typography as activity content')
  }
  assert.equal(view.titleIcons, 0, 'the business title has no extra icon')
  assert.equal(view.titleText, '区间营业统计')
  assert.equal(view.business.card.paddingTop, '24px')
  assert.equal(view.business.row.paddingLeft, width < 640 ? '16px' : '24px')
  assert.equal(view.business.heading.fontSize, '14px')
  assert.deepEqual(view.detail, view.peerDetail, 'accounting detail uses the same text-xs muted style as activity detail')
  assert.deepEqual(view.count, view.peerCount, 'the header count uses plain text rather than an extra badge, like the first two cards')
  assert.equal(view.countColor, view.badges[0].palette.color, 'the plain loss count retains red emphasis')
  assert.equal(view.selector.borderTopWidth, '0px', 'sort is a compact borderless subtitle control')
  assert.equal(view.selector.backgroundColor, 'rgba(0, 0, 0, 0)', 'sort uses the same unfilled subtitle surface')
  assert.ok(parseFloat(view.selector.height) <= 20, 'sort is compact rather than the default 32px input height')
  assert.ok(view.sortBelowTitle, 'sorting sits below the title rather than beside it')
  for (const badge of view.badges) {
    assert.deepEqual(badge.badge, view.rateBadge, 'profit, loss and unknown badges match rate-change badge spacing/type')
    assert.deepEqual(badge.shape, view.groupBadge, 'profit badges also match recent-group badge rounding/spacing/type')
    assert.ok(badge.fits, 'ordinary profit/unknown badge text stays on one line and within the badge, without prescribing nowrap for large amounts')
    assert.deepEqual(badge.dot, view.groupDot, 'rows share the activity-card left dot marker')
  }
  assert.deepEqual(view.badges[0].palette, view.ratePalette, 'loss uses the same red badge palette as an upward multiplier')
  assert.equal(view.rowIcons, 0, 'a colored dot replaces the old warning-icon row design')
}
async function wrappedChannelName(business) {
  const name = row(business, 2).locator("span[title]")
  assert.equal(await name.textContent(), longEnabledName, "the full long channel name remains in the row")
  assert.equal(await name.getAttribute("title"), longEnabledName)
  assert.ok(await name.evaluate((element) => {
    const style = getComputedStyle(element)
    const range = document.createRange()
    range.selectNodeContents(element)
    const fragments = [...range.getClientRects()].filter((rect) => rect.width > 0)
    const column = element.parentElement.getBoundingClientRect()
    const badge = element.closest("li").querySelector("[data-testid]").getBoundingClientRect()
    return style.wordBreak === "break-all" && style.whiteSpace !== "nowrap" && style.textOverflow !== "ellipsis"
      && new Set(fragments.map((rect) => Math.round(rect.y))).size > 1
      && fragments.every((rect) => rect.left >= column.left - 1 && rect.right <= column.right + 1 && rect.right <= badge.left)
  }), "long names visibly wrap to multiple lines instead of truncating or overflowing")
}
async function screenshot(page, name) {
  if (!artifactDir) return
  const path = resolve(artifactDir, name)
  await page.evaluate(() => window.scrollTo(0, 0))
  await page.screenshot({ path, fullPage: true })
  console.log(`SCREENSHOT: ${path}`)
}
async function screenshotCard(card, name) {
  if (!artifactDir) return
  const path = resolve(artifactDir, name)
  await card.screenshot({ path })
  console.log(`SCREENSHOT: ${path}`)
}
async function screenshotThreeCards(page, cards, name) {
  if (!artifactDir) return
  await page.evaluate(() => window.scrollTo(0, 0))
  const boxes = await Promise.all(cards.map((card) => card.boundingBox()))
  assert.ok(boxes.every(Boolean))
  const x = Math.max(0, Math.floor(Math.min(...boxes.map((box) => box.x)) - 4))
  const y = Math.max(0, Math.floor(Math.min(...boxes.map((box) => box.y)) - 4))
  const right = Math.ceil(Math.max(...boxes.map((box) => box.x + box.width)) + 4)
  const bottom = Math.ceil(Math.max(...boxes.map((box) => box.y + box.height)) + 4)
  const path = resolve(artifactDir, name)
  await page.screenshot({ path, clip: { x, y, width: right - x, height: bottom - y } })
  console.log(`SCREENSHOT: ${path}`)
}
async function selectRange(page, label) {
  const group = page.getByRole("group", { name: "渠道统计时间范围", exact: true })
  await group.getByRole("button", { name: label, exact: true }).click()
  assert.equal(await group.getByRole("button", { name: label, exact: true }).getAttribute("aria-pressed"), "true")
  await settle(page)
}
async function closeScenario(context) {
  await context.close()
  contexts.splice(contexts.indexOf(context), 1)
}

try {
  if (artifactDir) await mkdir(resolve(artifactDir), { recursive: true })
  await server.listen()
  await server.watcher.close()
  browser = await chromium.launch({ headless: true })

  // No earlier successful GET exists in this page: these are explicitly
  // backend-validated historical projections, not arbitrary partial amounts.
  const historyToday = {
    complete: false, display_complete: true, stale: true, refreshing: true, collection_issue: "collecting",
    configuration_key: "original-real-private-configuration", display_configuration_key: "this-instance-today-zone",
    range_start: new Date(now - 2 * 86400000).toISOString(), range_end: new Date(now - 86460000).toISOString(),
    collection_started_at: new Date(now - 86450000).toISOString(), updated_at: new Date(now - 86400000).toISOString(),
    summary: { consumption_amount: 100, cumulative_recharge_amount: 500, user_charge_amount: 111, excluded_user_charge_amount: 0, matched_account_count: 1, user_charge_complete: true, user_charge_breakdown: { channel_amount: 80, channel_complete: true, unlinked_amount: 31 } },
  }
  const historySeven = {
    ...historyToday, configuration_key: "original-real-seven-day-configuration", display_configuration_key: "this-instance-seven-day-zone",
    summary: { ...historyToday.summary, consumption_amount: 20, user_charge_amount: 22, user_charge_breakdown: { channel_amount: 16, channel_complete: true, unlinked_amount: 6 } },
  }
  const displayHistoryState = makeScenario([channel(1, "已保存历史渠道")], { today: [metric(1, 80, 100)], "7d": [metric(1, 16, 20)] }, {
    snapshotOverrides: { today: historyToday, "7d": historySeven },
  })
  const displayHistory = await openScenario(displayHistoryState)
  const historyProvenance = () => displayHistory.page.evaluate(() => {
    const snapshot = window.__channelStatisticsState("today").data
    return Object.fromEntries(["range", "configuration_key", "display_configuration_key", "range_start", "range_end", "collection_started_at", "updated_at", "metrics", "summary"].map((key) => [key, snapshot[key]]))
  })
  await displayHistory.business.getByTestId("channel-profit-1").waitFor()
  await amount(profit(displayHistory.business, 1), -20)
  assert.match(await kpi(displayHistory.page, "今日用户扣费").innerText(), /\$111/)
  assert.match(await kpi(displayHistory.page, "今日渠道消耗").innerText(), /¥100/)
  assert.match(await channelCard(displayHistory.page, "已保存历史渠道").innerText(), /区间用户扣费\s*\$80/)
  assert.match(await channelCard(displayHistory.page, "已保存历史渠道").innerText(), /区间消耗\s*¥100/)
  const realHistory = await historyProvenance()
  assert.equal(countRequest(displayHistoryState, "GET", "/api/channels/statistics", "today"), 1)
  assert.equal(countPosts(displayHistoryState), 0, "complete=false historical loss displays on cold mount but never notifies")

  // Name/multiplier/account-set changes and a newly collecting channel cannot
  // turn the already real prior snapshot into blanks or a fabricated new total.
  displayHistoryState.channels[0].name = "历史已更名渠道"
  displayHistoryState.channels[0].recharge_multiplier = 2 // a valid current ratio change must not recalculate historical snapshot profit
  displayHistoryState.channels.push(channel(2, "首次采集新渠道"))
  displayHistoryState.configurationKeys.today = "current-config-after-multiplier-account-and-channel-change"
  displayHistoryState.metrics.today = [metric(1, 0, 0), metric(2, 0, 0)]
  displayHistoryState.snapshotOverrides.today = { display_configuration_key: "this-instance-today-zone", complete: false, display_complete: false, stale: false, refreshing: false, collection_issue: "upstream_error", updated_at: undefined, summary: { ...historyToday.summary, consumption_amount: 0, cumulative_recharge_amount: 0, user_charge_amount: 0 } }
  await refreshScenario(displayHistory.page)
  assert.deepEqual(await historyProvenance(), realHistory, "partial collection and mild configuration changes retain the entire prior real amount/time/source projection")
  await amount(profit(displayHistory.business, 1), -20)
  assert.match(await kpi(displayHistory.page, "今日用户扣费").innerText(), /\$111/, "the old real overview is not recomputed as a pretend total for the new channel set")
  assert.match(await channelCard(displayHistory.page, "历史已更名渠道").innerText(), /区间用户扣费\s*\$80/)
  assert.equal((await profit(displayHistory.business, 2).innerText()).trim(), "暂不可核算", "the new cold channel receives no invented profit")
  assert.match(await channelCard(displayHistory.page, "首次采集新渠道").innerText(), /区间用户扣费\s*—/)
  assert.match(await channelCard(displayHistory.page, "首次采集新渠道").innerText(), /区间消耗\s*—/)
  assert.equal(countPosts(displayHistoryState), 0)

  displayHistoryState.metricErrors.today = "MOCK-ONLY: 整体统计读取失败"
  await refreshScenario(displayHistory.page)
  assert.deepEqual(await historyProvenance(), realHistory, "HTTP failure preserves the original collection time and source")
  await amount(profit(displayHistory.business, 1), -20)
  assert.match(await kpi(displayHistory.page, "今日用户扣费").innerText(), /\$111/)
  assert.equal(countPosts(displayHistoryState), 0)

  await selectRange(displayHistory.page, "7 天")
  await settleStatistics(displayHistory.page)
  await amount(profit(displayHistory.business, 1), -4)
  assert.match(await kpi(displayHistory.page, "7 天用户扣费").innerText(), /\$22/)
  await selectRange(displayHistory.page, "今天")
  await settleStatistics(displayHistory.page)
  await amount(profit(displayHistory.business, 1), -20)
  assert.match(await kpi(displayHistory.page, "今日用户扣费").innerText(), /\$111/, "returning to a range immediately restores that range's real history after a failed GET")
  assert.deepEqual(await historyProvenance(), realHistory)
  assert.equal(countPosts(displayHistoryState), 0, "range remount and failed re-read never notify historical losses")

  delete displayHistoryState.metricErrors.today
  displayHistoryState.metrics.today = [metric(1, 80, 100)]
  displayHistoryState.snapshotOverrides.today = historyToday
  await displayHistory.page.reload()
  await displayHistory.page.getByRole("heading", { name: "渠道管理", exact: true }).waitFor()
  await settleStatistics(displayHistory.page)
  await amount(profit(displayHistory.business, 1), -20)
  assert.deepEqual(await historyProvenance(), realHistory, "a true page reload restores verified history even without the previous in-memory query")
  assert.match(await channelCard(displayHistory.page, "历史已更名渠道").innerText(), /区间用户扣费\s*\$80/)
  assert.match(await channelCard(displayHistory.page, "首次采集新渠道").innerText(), /区间用户扣费\s*—/)
  assert.equal(countPosts(displayHistoryState), 0)
  await closeScenario(displayHistory.context)

  // A channel-list outage is independent of the retained finance store. Once
  // the metadata error recovers, range switches still reuse the mounted query's
  // true snapshot and must not need a new collection to restore its amounts.
  const metadataRecoveryState = makeScenario([channel(1, "元数据恢复渠道")], { today: [metric(1, 80, 100)], "7d": [metric(1, 20, 30)] }, {
    snapshotOverrides: {
      today: { complete: false, display_complete: true, stale: true, configuration_key: "original-today", display_configuration_key: "this-instance-today-zone", updated_at: new Date(now - 86400000).toISOString() },
      "7d": { complete: false, display_complete: true, stale: true, configuration_key: "original-seven-day", display_configuration_key: "this-instance-seven-day-zone", updated_at: new Date(now - 86400000).toISOString() },
    },
  })
  const metadataRecovery = await openScenario(metadataRecoveryState)
  await amount(profit(metadataRecovery.business, 1), -20)
  const retainedMetadataScope = await metadataRecovery.page.evaluate(() => window.__channelStatisticsState("today").data)
  metadataRecoveryState.channelsError = "MOCK-ONLY: channel metadata GET failed"
  metadataRecoveryState.metricErrors.today = "MOCK-ONLY: same-range statistics GET failed"
  await refreshScenario(metadataRecovery.page)
  assert.match(await metadataRecovery.business.innerText(), /元数据恢复渠道/)
  await amount(profit(metadataRecovery.business, 1), -20)
  assert.equal(countPosts(metadataRecoveryState), 0, "metadata and finance GET failures do not trigger a historical notification")
  await selectRange(metadataRecovery.page, "7 天")
  await settleStatistics(metadataRecovery.page)
  await amount(profit(metadataRecovery.business, 1), -10)
  metadataRecoveryState.channelsError = "MOCK-ONLY: metadata fails during range transition"
  await selectRange(metadataRecovery.page, "今天")
  await settleStatistics(metadataRecovery.page)
  assert.match(await metadataRecovery.business.innerText(), /元数据恢复渠道/, "the unkeyed channel query keeps previously loaded row labels across range remount")
  await amount(profit(metadataRecovery.business, 1), -20)
  const recoveredMetadataScope = await metadataRecovery.page.evaluate(() => window.__channelStatisticsState("today").data)
  assert.equal(recoveredMetadataScope.updated_at, retainedMetadataScope.updated_at)
  assert.deepEqual(recoveredMetadataScope.metrics, retainedMetadataScope.metrics)
  assert.deepEqual(recoveredMetadataScope.summary, retainedMetadataScope.summary)
  assert.equal(countPosts(metadataRecoveryState), 0, "returning to a range after metadata failure restores its original amounts without checking history")
  await closeScenario(metadataRecovery.context)

  const neverCompletedState = makeScenario([channel(1, "从无历史渠道")], { today: [metric(1, 0, 0)] }, {
    snapshotOverrides: { today: { complete: false, stale: true, refreshing: true, collection_issue: "collecting", updated_at: undefined, summary: { ...historyToday.summary, consumption_amount: 0, cumulative_recharge_amount: 0, user_charge_amount: 0 } } },
  })
  const neverCompleted = await openScenario(neverCompletedState)
  assert.equal(await neverCompleted.business.locator("li[data-channel-id]").count(), 0)
  assert.match(await kpi(neverCompleted.page, "今日用户扣费").innerText(), /—/)
  assert.doesNotMatch(await kpi(neverCompleted.page, "今日用户扣费").innerText(), /[¥$]/)
  assert.match(await channelCard(neverCompleted.page, "从无历史渠道").innerText(), /区间用户扣费\s*—/)
  assert.match(await channelCard(neverCompleted.page, "从无历史渠道").innerText(), /区间消耗\s*—/)
  assert.equal(countPosts(neverCompletedState), 0, "unvalidated partial zero on first load remains unavailable")
  await assertSnapshotUpdateHint(neverCompleted.page, null)
  await closeScenario(neverCompleted.context)
  console.log("PASS: display-only history on cold mount/reload, mild configuration and channel-set changes, partial/HTTP failures, range-return retention, original provenance and no historical POST; no-history remains —")

  const state = makeScenario(baseChannels, {
    today: todayMetrics,
    "7d": [metric(1, 10, 130), metric(2, 45, 10)],
    "24h": baseChannels.map((item) => metric(item.id, 20 + item.id, 10)),
    all: [metric(1, 0, 400)],
  }, {
    postPlans: { today: [
      { error: "模拟通知检查失败" },
      { result: { range: "today", checked_count: 6, negative_count: 2, skipped_count: 5, dispatch_error_count: 1 } },
      { result: { range: "today", checked_count: 6, negative_count: 2, skipped_count: 5, dispatch_error_count: 0 } },
    ] },
    results: { today: { range: "today", checked_count: 6, negative_count: 2, skipped_count: 5, dispatch_error_count: 0 } },
  })
  const { context, page, business } = await openScenario(state)
  await business.getByRole("alert").filter({ hasText: "模拟通知检查失败" }).waitFor()
  assert.equal(await business.locator("li[data-channel-id]").count(), baseChannels.filter((item) => item.monitor_enabled === true).length)
  await assertSortLabel(business, "profit_desc")
  await assertOrder(business, [...sortCases[2].completeIDs, ...unavailableIDs], "default order is profit descending: positive, zero, then negative; high revenue never gives a loss priority")
  assert.ok((await rowIDs(business)).indexOf(1) < (await rowIDs(business)).indexOf(11), "¥50 profit on ¥150 revenue precedes -¥30 profit on ¥200 revenue")
  for (const id of [3, 13, 14]) {
    assert.equal(await row(business, id).count(), 0, "false/null/missing monitor flags are excluded entirely")
    assert.equal(await profit(business, id).count(), 0)
    assert.equal(await business.getByText(baseChannels.find((item) => item.id === id).name, { exact: true }).count(), 0)
  }
  await amount(profit(business, 1), 50)
  await amount(profit(business, 12), 50)
  await amount(profit(business, 2), -20)
  await amount(profit(business, 11), -30)
  assert.match(await row(business, 1).innerText(), /扣费\s*¥150\.00\s*−\s*消耗\s*¥100\.00/)
  assert.match(await row(business, 2).innerText(), /扣费\s*¥80\.00\s*−\s*消耗\s*¥100\.00/)
  assert.match(await row(business, 11).innerText(), /扣费\s*¥200\.00\s*−\s*消耗\s*¥230\.00/)
  assert.equal(await business.getByText("2 个亏损", { exact: true }).count(), 1, "only the two explicitly enabled complete losses count; paused and unknown losses do not")
  assert.deepEqual(await business.locator("li[data-negative='true']").evaluateAll((items) => items.map((item) => Number(item.dataset.channelId))), [2, 11], "losses follow profit-desc order after positive/zero rows, not a separate loss-first rule")
  for (const id of [2, 11]) {
    assert.equal(await row(business, id).getAttribute("data-negative"), "true")
    assert.ok(await profit(business, id).evaluate((element) => element.classList.contains("text-danger")), "negative profit is red")
    assert.equal(await row(business, id).evaluate((element) => getComputedStyle(element).backgroundColor), "rgba(0, 0, 0, 0)", "losses use the same unfilled row as the activity cards")
    assert.ok(await profit(business, id).evaluate((element) => element.classList.contains("bg-danger/10")), "loss emphasis is confined to the red profit badge")
  }
  assert.ok(await profit(business, 1).evaluate((element) => element.classList.contains("text-success")), "positive profit is green")
  await amount(profit(business, 4), 0)
  await amount(profit(business, 9), 0)
  assert.doesNotMatch(await profit(business, 9).innerText(), /-/, "floating-point cancellation does not produce negative zero")
  const reasons = { 5: "统计缺失", 6: "未关联账号", 7: "扣费统计不完整", 8: "金额异常", 10: "充值倍率异常" }
  for (const [id, reason] of Object.entries(reasons)) {
    assert.equal(await profit(business, id).innerText(), "暂不可核算")
    assert.equal(await row(business, id).getAttribute("data-negative"), "false", "unknown accounting never becomes a loss")
    assert.match(await row(business, id).innerText(), new RegExp(reason))
    assert.ok(await profit(business, id).evaluate((element) => element.classList.contains("text-warning")))
  }
  assert.match(await row(business, 5).innerText(), /扣费\s*—\s*−\s*消耗\s*—/, "missing source amounts stay unknown")
  await compactUI(business)
  assert.equal(countRequest(state, "GET", "/api/dashboard/summary", "today"), 1)
  assert.equal(countRequest(state, "GET", "/api/channels"), 1)
  assert.equal(countRequest(state, "GET", "/api/channels/statistics", "today"), 1)
  assert.equal(countPosts(state), 1, "StrictMode must not duplicate the automatic profit check")
  assert.deepEqual(state.posts[0].body, { range: "today" })
  assert.equal(state.posts[0].rawBody, JSON.stringify({ range: "today" }))
  console.log("PASS: per-channel arithmetic, explicit-monitor filtering/loss counts, red losses without forced priority, unavailable accounting and epsilon-safe zero")
  console.log("PASS: simplified UI omits aggregates/summary/notification footer and check/success status; StrictMode dedupes GETs and POST body is only {range}")

  // Sorting while a check has failed must not act as an implicit retry either.
  for (const option of sortCases) {
    await selectSort(page, business, state, option.value)
    await assertOrder(business, [...option.completeIDs, ...unavailableIDs], `${option.value}: complete values, numeric-ID ties, and a fixed unavailable tail`)
    assert.equal(await business.getByText("2 个亏损", { exact: true }).count(), 1)
    assert.match(await business.getByRole("alert").innerText(), /模拟通知检查失败/)
    await compactUI(business)
  }
  await selectSort(page, business, state, "profit_desc")
  console.log("PASS: default profits are positive/zero/negative; all six accessible sorts use the correct field/direction, resolve ties by ID, keep unknown last and make no GET/POST or implicit retry")

  const changes = page.getByRole("region", { name: "最近倍率变动", exact: true })
  const groups = page.getByRole("region", { name: "最近新增分组", exact: true })
  const boxes = await Promise.all([changes, groups, business].map((card) => card.boundingBox()))
  assert.ok(boxes.every(Boolean))
  assert.ok(boxes.every((box) => Math.abs(box.y - boxes[0].y) < 1), "all three desktop cards share one row")
  assert.ok(boxes.every((box) => Math.abs(box.height - boxes[0].height) < 1), "all three desktop cards have equal heights")
  assert.ok(boxes.every((box) => Math.abs(box.width - boxes[0].width) < 1), "all three desktop cards have equal widths")
  assert.ok(boxes[1].x >= boxes[0].x + boxes[0].width, "recent groups are right of multiplier changes")
  assert.ok(boxes[2].x >= boxes[1].x + boxes[1].width, "business statistics are right of recent groups")
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "desktop has no horizontal overflow")
  await alignedCardStyles(changes, groups, business, 1440)
  await wrappedChannelName(business)
  const viewport = business.locator("[data-radix-scroll-area-viewport]")
  assert.ok(await viewport.evaluate((element) => element.clientHeight > 0 && element.scrollHeight > element.clientHeight), "channel rows scroll inside the fixed-height card")
  await viewport.evaluate((element) => { element.scrollTop = element.scrollHeight })
  assert.ok(await viewport.evaluate((element) => element.scrollTop > 0))
  assert.equal(await groups.locator("[data-radix-scroll-area-viewport]").evaluate((element) => element.scrollTop), 0, "business and activity cards scroll independently")
  await viewport.evaluate((element) => { element.scrollTop = 0 })
  await screenshot(page, "channel-business-notification-error.png")
  console.log("PASS: three equal desktop cards; title/padding/fonts/dividers/dots/profit badges match activity cards; subtitle sorting, wrapped names and independent scrolling have no overflow")

  const failedRetryResponse = page.waitForResponse((response) => isResponse(response, "POST", "/api/channels/profit-alerts/check", "today"))
  await business.getByRole("button", { name: "重试", exact: true }).click()
  await settle(page)
  await failedRetryResponse
  await business.getByRole("alert").filter({ hasText: "1 个渠道通知处理失败" }).waitFor()
  assert.equal(countPosts(state), 2, "a dispatch failure remains retryable")
  await compactUI(business)
  const retryGate = gate()
  state.postPlans.today[0].gate = retryGate
  const retryRequest = page.waitForRequest((request) => request.method() === "POST" && new URL(request.url()).pathname === "/api/channels/profit-alerts/check")
  await business.getByRole("button", { name: "重试", exact: true }).click()
  await settle(page)
  await retryRequest
  assert.equal(countPosts(state), 3)
  await silentCheck(business)
  // A sort change during an in-flight check neither restarts/cancels the
  // request nor introduces checking/status text.
  await selectSort(page, business, state, "revenue_desc")
  await assertOrder(business, [...sortCases[0].completeIDs, ...unavailableIDs])
  await silentCheck(business)
  const retryResponse = page.waitForResponse((response) => isResponse(response, "POST", "/api/channels/profit-alerts/check", "today"))
  retryGate.release()
  await retryResponse
  await settle(page)
  assert.equal(countPosts(state), 3)
  await silentCheck(business)
  await selectSort(page, business, state, "profit_desc")
  await silentCheck(business)
  await screenshot(page, "channel-business-desktop.png")
  await screenshotThreeCards(page, [changes, groups, business], "channel-business-desktop-three-cards.png")
  console.log("PASS: HTTP/dispatch failures remain retryable; checking and success are silent, sorting does not recheck, and no text claims actual delivery")

  for (const width of [390, 360]) {
    await page.setViewportSize({ width, height: 844 })
    // A paused clock also pauses rAF-driven ScrollArea/ResizeObserver work.
    // Let the real components consume the viewport change before layout reads.
    await settle(page)
    const mobileBoxes = await Promise.all([changes, groups, business].map((card) => card.boundingBox()))
    for (let index = 1; index < mobileBoxes.length; index++) {
      assert.ok(mobileBoxes[index].y >= mobileBoxes[index - 1].y + mobileBoxes[index - 1].height, `${width}px stacks all three cards in their original order`)
    }
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `${width}px page has no horizontal overflow`)
    for (const card of [changes, groups, business]) {
      assert.ok(await card.evaluate((element) => element.scrollWidth <= element.clientWidth), `${width}px card has no horizontal overflow`)
    }
    await alignedCardStyles(changes, groups, business, width)
    await wrappedChannelName(business)
    assert.ok(await business.locator("li[data-channel-id]").evaluateAll((items) => items.every((item) => item.querySelector("[data-testid]").getBoundingClientRect().right <= item.getBoundingClientRect().right + 1)), "profits do not push past the mobile row edge")
    assert.ok(await business.getByRole("combobox", { name: "营业统计排序", exact: true }).evaluate((element) => {
      const bounds = element.getBoundingClientRect()
      const card = element.closest('[role="region"]').getBoundingClientRect()
      return bounds.left >= card.left && bounds.right <= card.right
    }), "the mobile sort selector stays within the business card")
    await selectSort(page, business, state, "revenue_asc")
    await assertOrder(business, [...sortCases[1].completeIDs, ...unavailableIDs])
    await selectSort(page, business, state, "profit_desc")
    await silentCheck(business)
    await viewport.evaluate((element) => { element.scrollTop = 0 })
    await screenshot(page, `channel-business-mobile-${width}.png`)
    await screenshotCard(business, `channel-business-mobile-${width}-card.png`)
    await row(business, 2).evaluate((element) => {
      const viewport = element.closest("[data-radix-scroll-area-viewport]")
      viewport.scrollTop += element.getBoundingClientRect().top - viewport.getBoundingClientRect().top
    })
    await screenshotCard(business, `channel-business-mobile-${width}-long-name.png`)
    await viewport.evaluate((element) => { element.scrollTop = 0 })
  }
  console.log("PASS: 390px/360px stacked cards share activity typography/spacing/badges; full long names wrap with no page/card/profit/selector overflow, and mobile sorts stay local")
  await page.setViewportSize({ width: 1440, height: 1000 })
  // Keep a non-default sort through refreshes and range changes below.
  await selectSort(page, business, state, "consumption_asc")
  await assertOrder(business, [...sortCases[5].completeIDs, ...unavailableIDs])

  state.generation = 2
  state.channels.find((item) => item.id === 2).name = "刷新后的亏损渠道"
  state.metrics.today = todayMetrics.map((item) => item.channel_id === 1 ? metric(1, 250, 100) : item.channel_id === 2 ? metric(2, 80, 150) : item)
  const refreshGate = gate()
  state.metricGates.today = refreshGate
  await page.getByRole("button", { name: "刷新测试数据", exact: true }).click()
  await settle(page)
  assert.equal(await business.getByRole("status").count(), 0, "business panel omits the duplicate background status")
  assert.equal(countPosts(state), 3, "no new notification check runs with stale metrics during refresh")
  await amount(profit(business, 2), -20)
  await assertSortLabel(business, "consumption_asc")
  await compactUI(business)
  const refreshedPost = page.waitForResponse((response) => isResponse(response, "POST", "/api/channels/profit-alerts/check", "today"))
  refreshGate.release()
  await settleStatistics(page)
  await refreshedPost
  await amount(profit(business, 1), 150)
  await amount(profit(business, 2), -70)
  assert.match(await row(business, 2).innerText(), /刷新后的亏损渠道/)
  assert.match(await row(business, 2).innerText(), /扣费\s*¥80\.00\s*−\s*消耗\s*¥150\.00/)
  await assertSortLabel(business, "consumption_asc")
  await assertOrder(business, [4, 9, 1, 12, 2, 11, ...unavailableIDs], "refresh reorders changed consumption using the retained selection")
  assert.equal(await business.getByText("2 个亏损", { exact: true }).count(), 1)
  await changes.getByText("today · 倍率组 2", { exact: true }).waitFor()
  assert.match(await groups.innerText(), /today · 新增分组 2/)
  assert.equal(countRequest(state, "GET", "/api/channels"), 2)
  assert.equal(countRequest(state, "GET", "/api/channels/statistics", "today"), 2)
  assert.equal(countRequest(state, "GET", "/api/dashboard/summary", "today"), 2)
  assert.equal(countPosts(state), 4)
  await silentCheck(business)
  await screenshot(page, "channel-business-refreshed.png")
  console.log("PASS: global refresh updates names/amounts and reorders the retained sort plus activity cards; no POST uses stale refreshing metrics")

  state.metricErrors.today = "模拟刷新统计读取失败"
  await page.getByRole("button", { name: "刷新测试数据", exact: true }).click()
  await page.waitForFunction(() => window.__channelStatisticsState("today").error === "模拟刷新统计读取失败" && !window.__channelStatisticsState("today").reading)
  await settle(page)
  assert.equal(await business.getByRole("alert").count(), 0, "financial GET errors stay silent")
  assert.doesNotMatch(await business.innerText(), /模拟刷新统计读取失败|下方保留上次数据/)
  await compactUI(business)
  await assertSortLabel(business, "consumption_asc")
  await amount(profit(business, 2), -70)
  assert.equal(countPosts(state), 4, "failed refresh GET does not check stale negative profits")
  assert.equal(await business.getByRole("button", { name: "重试", exact: true }).count(), 0, "a GET failure cannot be retried by POST")
  await screenshot(page, "channel-business-get-error.png")
  delete state.metricErrors.today
  await refreshScenario(page)
  await business.getByRole("alert").waitFor({ state: "detached" })
  await silentCheck(business)
  await assertSortLabel(business, "consumption_asc")
  await assertOrder(business, [4, 9, 1, 12, 2, 11, ...unavailableIDs])
  assert.equal(countPosts(state), 4, "recovery of the same completed snapshot reuses its successful check")
  console.log("PASS: failed metrics refresh silently retains amounts and the sort, forbids POST/notification retry, and recovers without rechecking the same snapshot")

  const sevenMetricsGate = gate()
  const sevenPostGate = gate()
  state.metricGates["7d"] = sevenMetricsGate
  // A late failure is observable even after success/check status was removed.
  // It must never place its error or retry button in the new range.
  state.postPlans["7d"] = [{ gate: sevenPostGate, error: "模拟旧7天通知检查失败" }]
  await selectRange(page, "7 天")
  await page.waitForFunction(() => window.__channelStatisticsState("7d").reading)
  assert.equal(await business.getByText("加载中…", { exact: true }).count(), 0, "cold loading does not add a status line")
  assert.equal(await business.locator("li[data-channel-id]").count(), 0, "a new range never renders old channel rows while loading")
  await compactUI(business)
  await assertSortLabel(business, "consumption_asc")
  assert.doesNotMatch(await business.innerText(), /模拟刷新统计读取失败|正在刷新，暂显示上次统计/)
  assert.equal(countPosts(state, "7d"), 0, "new-range metrics must finish before POST")
  const sevenPostRequest = page.waitForRequest((request) => request.method() === "POST" && new URL(request.url()).pathname === "/api/channels/profit-alerts/check" && request.postDataJSON().range === "7d")
  sevenMetricsGate.release()
  await settleStatistics(page)
  await sevenPostRequest
  await business.getByText("加载中…", { exact: true }).waitFor({ state: "detached" })
  await settle(page)
  await amount(profit(business, 1), -120)
  await amount(profit(business, 2), 35)
  await assertOrder(business, [2, 1, 4, 5, 6, 7, 8, 9, 10, 11, 12], "consumption-ascending survives the range remount; unavailable IDs stay last")
  await silentCheck(business)
  assert.equal(countRequest(state, "GET", "/api/channels/statistics", "7d"), 1)
  assert.equal(countRequest(state, "GET", "/api/dashboard/summary", "7d"), 1)
  await selectSort(page, business, state, "profit_desc")
  await assertOrder(business, [2, 1, 4, 5, 6, 7, 8, 9, 10, 11, 12])
  await selectRange(page, "24小时")
  await profit(business, 1).getByText("¥11.00", { exact: true }).waitFor()
  const latePostResponse = page.waitForResponse((response) => isResponse(response, "POST", "/api/channels/profit-alerts/check", "7d"))
  sevenPostGate.release()
  await latePostResponse
  await settle(page)
  assert.equal(await business.getByText("24小时", { exact: true }).count(), 1, "subtitle is the current range only")
  assert.equal(await business.getByRole("status").count(), 0, "fresh business statistics do not repeat interval or capture details")
  assert.doesNotMatch(await business.innerText(), /模拟旧7天通知检查失败|通知检查失败/)
  await assertSortLabel(business, "profit_desc")
  await assertOrder(business, [12, 11, 9, 8, 7, 6, 5, 4, 2, 1, 10], "new range keeps profit-descending, while invalid multiplier remains unavailable")
  assert.equal(countPosts(state, "24h"), 0, "nonnegative new-range data does not trigger an alert")
  await silentCheck(business)
  console.log("PASS: cross-range sort persistence and fresh loading rows; a late old-range POST failure cannot leak an alert or retry into the new range")

  const allMetricsGate = gate()
  state.metricGates.all = allMetricsGate
  state.metricErrors["30d"] = "模拟30天统计读取失败"
  await selectRange(page, "全部")
  await page.waitForFunction(() => window.__channelStatisticsState("all").reading)
  assert.equal(await business.getByText("加载中…", { exact: true }).count(), 0, "cold loading stays silent")
  assert.equal(await business.locator("li").count(), 0)
  await selectRange(page, "30 天")
  await page.waitForFunction(() => window.__channelStatisticsState("30d").error === "模拟30天统计读取失败")
  assert.equal(await business.getByRole("alert").count(), 0, "cold financial GET errors stay silent")
  await compactUI(business)
  await assertSortLabel(business, "profit_desc")
  assert.equal(await business.locator("li[data-channel-id]").count(), 0)
  assert.equal(await business.getByRole("button", { name: "重试", exact: true }).count(), 0)
  assert.equal(await business.getByText("暂无启用监控的渠道", { exact: true }).count(), 0, "GET failure is not an empty success")
  const lateMetricsResponse = page.waitForResponse((response) => isResponse(response, "GET", "/api/channels/statistics", "all"))
  allMetricsGate.release()
  await lateMetricsResponse
  await settle(page)
  assert.equal(await business.getByText("30 天", { exact: true }).count(), 1, "late GET cannot replace the selected range subtitle")
  assert.doesNotMatch(await business.innerText(), /模拟30天统计读取失败/, "late range response cannot introduce a GET error banner")
  assert.equal(await business.locator("li").count(), 0, "late old-range GET cannot restore its negative rows")
  assert.equal(countPosts(state, "all"), 0, "cancelled-range GET must not cause a POST")
  assert.equal(countPosts(state, "30d"), 0, "failed new-range GET must not cause a POST")
  assert.equal(countPosts(state), 5)
  await selectSort(page, business, state, "revenue_desc")
  assert.equal(await business.locator("li[data-channel-id]").count(), 0, "sort during failed GET cannot synthesize rows or trigger POST")
  assert.equal(await business.getByRole("alert").count(), 0, "financial GET errors do not add an alert banner")
  assert.equal(await page.evaluate(() => window.__channelStatisticsState("30d").error), "模拟30天统计读取失败")
  for (const post of state.posts) {
    assert.deepEqual(post.body, { range: post.body.range })
    assert.equal(post.rawBody, JSON.stringify({ range: post.body.range }))
  }
  console.log("PASS: initial range GET failure is distinct from empty data; late old-range GET is ignored and neither failed nor cancelled ranges POST")
  await closeScenario(context)

  const pausedChannels = baseChannels.filter((item) => [1, 3, 5, 6, 7, 8, 10, 13, 14].includes(item.id))
  const pausedState = makeScenario(pausedChannels, {
    today: [metric(1, 10, 4), metric(3, 0, 100), metric(13, 0, 5000), metric(14, 0, 6000), metric(6, 0, 1000, { matched_account_count: 0 }), metric(7, 0, 900, { user_charge_complete: false }), metric(8, null, 800), metric(10, 0, 700)],
    "24h": [metric(6, 0, 1000, { matched_account_count: 0 }), metric(7, 0, 900, { user_charge_complete: false }), metric(8, null, 800), metric(10, 0, 700)],
    all: [metric(1, 0, 0)],
  })
  const paused = await openScenario(pausedState)
  await profit(paused.business, 1).getByText("¥6.00", { exact: true }).waitFor()
  await assertSortLabel(paused.business, "profit_desc")
  await assertOrder(paused.business, [1, ...unavailableIDs])
  assert.equal(await paused.business.getByText("6 个渠道", { exact: true }).count(), 1, "visible channel count excludes false/null/missing monitor flags")
  assert.equal(await paused.business.getByText(/个亏损/).count(), 0)
  for (const id of [3, 13, 14]) assert.equal(await row(paused.business, id).count(), 0)
  await settle(paused.page)
  assert.equal(countPosts(pausedState), 0, "paused/unspecified losses plus unavailable raw losses produce no automatic check candidates")
  await silentCheck(paused.business)
  await screenshot(paused.page, "channel-business-paused-only.png")
  await selectRange(paused.page, "24小时")
  await paused.business.getByText("统计缺失", { exact: false }).first().waitFor()
  assert.equal(await paused.business.getByText("暂不可核算", { exact: true }).count(), 6)
  assert.equal(await paused.business.locator("li[data-negative='true']").count(), 0)
  await assertOrder(paused.business, [1, ...unavailableIDs], "an all-unavailable range is ordered by numeric ID")
  await settle(paused.page)
  assert.equal(countPosts(pausedState), 0, "all-unavailable accounting is neither zero profit nor an alert")
  await silentCheck(paused.business)
  await selectSort(paused.page, paused.business, pausedState, "profit_asc")
  await assertOrder(paused.business, [1, ...unavailableIDs])
  await selectRange(paused.page, "全部")
  await profit(paused.business, 1).getByText("¥0.00", { exact: true }).waitFor()
  assert.match(await row(paused.business, 1).innerText(), /扣费\s*¥0\.00\s*−\s*消耗\s*¥0\.00/)
  assert.equal(await paused.business.getByText("暂不可核算", { exact: true }).count(), 5)
  await assertSortLabel(paused.business, "profit_asc")
  await settle(paused.page)
  assert.equal(countPosts(pausedState), 0, "genuine complete zero is displayable without an alert")
  await silentCheck(paused.business)
  // A manual global refresh must apply monitor-flag changes, not just metrics.
  pausedState.channels.find((item) => item.id === 1).monitor_enabled = false
  pausedState.channels.find((item) => item.id === 3).monitor_enabled = true
  pausedState.metrics.all = [metric(1, 0, 10000), metric(3, 10, 60)]
  const newlyEnabledPost = paused.page.waitForResponse((response) => isResponse(response, "POST", "/api/channels/profit-alerts/check", "all"))
  await refreshScenario(paused.page)
  await newlyEnabledPost
  assert.equal(await row(paused.business, 1).count(), 0)
  await amount(profit(paused.business, 3), -50)
  assert.equal(await paused.business.getByText("1 个亏损", { exact: true }).count(), 1)
  await assertOrder(paused.business, [3, ...unavailableIDs])
  await assertSortLabel(paused.business, "profit_asc")
  assert.equal(countPosts(pausedState), 1)
  assert.deepEqual(pausedState.posts[0].body, { range: "all" })
  await silentCheck(paused.business)
  console.log("PASS: paused/unspecified channels disappear and are not counted or checked; unknown data are not zeros/alerts, real zeros display, and refresh applies monitor changes")
  await closeScenario(paused.context)

  const channelErrorState = makeScenario([channel(1, "渠道读取失败恢复")], { today: [metric(1, 0, 50)] }, { channelsError: "模拟渠道列表读取失败" })
  const channelError = await openScenario(channelErrorState)
  await channelError.page.waitForFunction(() => window.__channelStatisticsState("today").data?.complete === true && !window.__channelStatisticsState("today").reading)
  await settle(channelError.page)
  assert.equal(countRequest(channelErrorState, "GET", "/api/channels"), 1, "the failed channel list is read once")
  assert.equal(await channelError.business.getByRole("alert").count(), 0, "a channel GET failure does not add a financial banner")
  await compactUI(channelError.business)
  await assertSortLabel(channelError.business, "profit_desc")
  assert.equal(await channelError.business.locator("li[data-channel-id]").count(), 0)
  assert.equal(await channelError.business.getByRole("button", { name: "重试", exact: true }).count(), 0)
  await settle(channelError.page)
  assert.equal(countPosts(channelErrorState), 0, "negative metrics alone cannot trigger POST without a successful channel GET")
  channelErrorState.channelsError = null
  const channelRecoveryPost = channelError.page.waitForResponse((response) => isResponse(response, "POST", "/api/channels/profit-alerts/check", "today"))
  await refreshScenario(channelError.page)
  await channelRecoveryPost
  await channelError.business.getByRole("alert").waitFor({ state: "detached" })
  await settle(channelError.page)
  await amount(profit(channelError.business, 1), -50)
  assert.equal(countPosts(channelErrorState), 1)
  await silentCheck(channelError.business)
  console.log("PASS: failed channel GET cannot POST despite negative metrics; global refresh restores usable data and one mocked check")
  await closeScenario(channelError.context)

  const emptyState = makeScenario([], { today: [] })
  const empty = await openScenario(emptyState)
  await empty.business.getByText("暂无启用监控的渠道", { exact: true }).waitFor()
  assert.equal(await empty.business.getByText("0 个渠道", { exact: true }).count(), 1)
  await assertSortLabel(empty.business, "profit_desc")
  await settle(empty.page)
  assert.equal(countPosts(emptyState), 0)
  await silentCheck(empty.business)
  await selectSort(empty.page, empty.business, emptyState, "profit_asc")
  assert.equal(await empty.business.locator("li[data-channel-id]").count(), 0)
  await closeScenario(empty.context)

  const disabledChannels = [
    channel(3, "全暂停亏损渠道", { monitor_enabled: false }),
    channel(13, "全未设置亏损渠道", { monitor_enabled: null }),
    channel(14, "全缺失字段亏损渠道", { monitor_enabled: undefined }),
    channel(15, "非布尔字符串监控值", { monitor_enabled: "false" }),
    channel(16, "非布尔数字监控值", { monitor_enabled: 1 }),
  ]
  const disabledState = makeScenario(disabledChannels, { today: disabledChannels.map((item) => metric(item.id, 0, 9000)) })
  const disabled = await openScenario(disabledState)
  await disabled.business.getByText("暂无启用监控的渠道", { exact: true }).waitFor()
  assert.equal(await disabled.business.getByText("0 个渠道", { exact: true }).count(), 1)
  assert.equal(await disabled.business.locator("li[data-channel-id]").count(), 0)
  await settle(disabled.page)
  assert.equal(countPosts(disabledState), 0, "no explicitly true monitor flag means no rows/counts/POST despite real raw losses")
  await silentCheck(disabled.business)
  await closeScenario(disabled.context)
  const snapshotState = makeScenario([channel(1, "快照验收渠道")], { today: [metric(1, 80, 100)] }, {
    snapshotOverrides: { today: { display_configuration_key: "stable-display-scope-one", stale: true, refreshing: true, collection_issue: "collecting", summary: { consumption_amount: 120, cumulative_recharge_amount: 500, user_charge_amount: 111, excluded_user_charge_amount: 0, matched_account_count: 1, user_charge_complete: true, user_charge_breakdown: { channel_amount: 80, channel_complete: true, unlinked_amount: 31 } } } },
  })
  const saved = await openScenario(snapshotState)
  await amount(profit(saved.business, 1), -20)
  assert.equal(await saved.page.getByRole("status").count(), 0, "historical financial state does not insert status text")
  assert.doesNotMatch(await saved.business.innerText(), /统计区间|采集完成|逐站采集，非同秒切片|后台更新中/, "business panel omits duplicate range/capture/status details")
  await settle(saved.page)
  assert.equal(countPosts(snapshotState), 0, "restored historical losses never start a notification POST")
  const consumptionKpi = kpi(saved.page, "今日渠道消耗")
  const footerLayout = () => consumptionKpi.evaluate((card) => {
    const row = card.closest("[data-kpi-row]")
    const rect = (node) => {
      const box = node.getBoundingClientRect()
      return { top: box.top, bottom: box.bottom, height: box.height }
    }
    return { card: rect(card), row: rect(row) }
  })
  const retainedLayout = await footerLayout()
  assert.equal(await saved.page.locator("[data-kpi-row]").count(), 1, "refresh never adds a flow row above the KPIs")
  assert.equal(await saved.page.locator("[data-kpi-row] > [role=status]").count(), 0, "refresh never adds a status row above KPIs")
  assert.equal(await saved.page.locator("[data-kpi-statistics-status]").count(), 0, "financial state stays silent inside the existing footer")
  assert.equal(await kpi(saved.page, "今日用户扣费").innerText().then((text) => /\$111/.test(text)), true, "KPI uses the shared snapshot summary")
  assert.equal(countRequest(snapshotState, "GET", "/api/channels/statistics", "today"), 1, "all three financial widgets share one snapshot request")
  assert.equal(countRequest(snapshotState, "GET", "/api/channels/metrics"), 0, "compatibility metrics endpoint is not independently collected")
  assert.match(await kpi(saved.page, "今日用户扣费").innerText(), /\$111/, "KPI uses the shared snapshot summary")
  assert.match(await channelCard(saved.page, "快照验收渠道").innerText(), /区间用户扣费\s*\$80/, "channel card uses the same snapshot metrics")

  const displayedProvenance = () => saved.page.evaluate(() => {
    const snapshot = window.__channelStatisticsState("today").data
    return Object.fromEntries(["range", "configuration_key", "display_configuration_key", "range_start", "range_end", "collection_started_at", "updated_at", "metrics", "summary"].map((key) => [key, snapshot[key]]))
  })
  const originalProvenance = await displayedProvenance()
  const requestsBeforeHint = snapshotState.requests.length
  await assertSnapshotUpdateHint(saved.page, originalProvenance.updated_at)
  for (const width of [320, 360, 390]) {
    await saved.page.setViewportSize({ width, height: 844 })
    const trigger = saved.page.getByRole("button", { name: "查看当前快照更新时间", exact: true })
    await trigger.click()
    await settle(saved.page)
    const tooltip = saved.page.locator('[data-slot="tooltip-content"]').filter({ hasText: "当前快照更新时间" })
    const box = await tooltip.boundingBox()
    assert.ok(box && box.x >= 0 && box.x + box.width <= width + 1, `${width}px snapshot tooltip stays within the viewport`)
    assert.ok(await saved.page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `${width}px snapshot hint does not overflow the page`)
    await saved.page.keyboard.press("Escape")
    await saved.page.mouse.move(0, 0)
    await trigger.evaluate((button) => button.blur())
    await settle(saved.page)
  }
  await saved.page.setViewportSize({ width: 1440, height: 1000 })
  await saved.page.evaluate(() => window.scrollTo(0, 0))
  assert.equal(snapshotState.requests.length, requestsBeforeHint, "reading the hint never collects statistics or sends notifications")
  snapshotState.configurationKeys.today = "next-calendar-day-same-private-configuration"
  snapshotState.snapshotOverrides.today = { display_configuration_key: "stable-display-scope-one", complete: false, stale: false, refreshing: true, collection_issue: "collecting", metrics: [], updated_at: undefined, range_start: new Date(now + 86400000).toISOString(), range_end: new Date(now + 86400000).toISOString() }
  await refreshScenario(saved.page)
  await saved.page.waitForFunction(() => window.__channelStatisticsState("today").data?.complete === true && window.__channelStatisticsState("today").data?.stale === true && !window.__channelStatisticsState("today").reading)
  assert.deepEqual(await displayedProvenance(), originalProvenance, "same stable configuration across midnight retains original money, exact token, actual bounds and capture timestamps")
  await assertSnapshotUpdateHint(saved.page, originalProvenance.updated_at)
  await amount(profit(saved.business, 1), -20)
  assert.equal(countPosts(snapshotState), 0, "changed exact calendar token cannot qualify retained history for notifications")
  assert.equal(await saved.page.getByRole("status").count(), 0, "calendar rollover does not add a financial status row")

  snapshotState.snapshotOverrides.today = { display_configuration_key: "stable-display-scope-one", complete: false, stale: false, refreshing: false, collection_issue: "upstream_error", metrics: [], updated_at: undefined, range_end: new Date(now + 60000).toISOString() }
  await saved.page.getByRole("button", { name: "刷新测试数据", exact: true }).click()
  await amount(profit(saved.business, 1), -20)
  await saved.page.waitForFunction(() => window.__channelStatisticsState("today").data?.complete === true && window.__channelStatisticsState("today").data?.collection_issue === "upstream_error")
  assert.equal(await saved.page.getByRole("status").count(), 0, "partial refresh remains silent")
  assert.doesNotMatch(await saved.business.innerText(), /统计区间|采集完成|逐站采集，非同秒切片/, "partial response still omits duplicate interval details")
  assert.equal(countPosts(snapshotState), 0, "incomplete response retaining a loss cannot POST")
  assert.deepEqual(await displayedProvenance(), originalProvenance, "partial refresh preserves the original amount/time/range projection")
  assert.match(await kpi(saved.page, "今日用户扣费").innerText(), /\$111/)
  assert.match(await channelCard(saved.page, "快照验收渠道").innerText(), /区间用户扣费\s*\$80/)

  snapshotState.configurationKeys.today = "changed-site-or-configuration"
  snapshotState.snapshotOverrides.today = { complete: false, refreshing: true, collection_issue: "collecting", metrics: [metric(1, 0, 0)], updated_at: undefined, summary: { consumption_amount: 0, cumulative_recharge_amount: 0, user_charge_amount: 0, excluded_user_charge_amount: 0, matched_account_count: 0, user_charge_complete: false, user_charge_breakdown: { channel_amount: 0, channel_complete: false, unlinked_amount: null } } }
  await saved.page.getByRole("button", { name: "刷新测试数据", exact: true }).click()
  await settleStatistics(saved.page)
  assert.deepEqual(await displayedProvenance(), originalProvenance, "a collecting new scope must not erase the same-range prior true snapshot or relabel it")
  assert.equal(await saved.page.getByRole("status").count(), 0, "changed-configuration pending state does not insert a banner")
  await amount(profit(saved.business, 1), -20)
  assert.match(await kpi(saved.page, "今日用户扣费").innerText(), /\$111/)
  assert.match(await channelCard(saved.page, "快照验收渠道").innerText(), /区间用户扣费\s*\$80/)
  assert.equal(countPosts(snapshotState), 0)

  snapshotState.snapshotOverrides.today = {}
  snapshotState.generation = 5
  const freshPost = saved.page.waitForResponse((response) => isResponse(response, "POST", "/api/channels/profit-alerts/check", "today"))
  await refreshScenario(saved.page)
  await freshPost
  await amount(profit(saved.business, 1), -20)
  assert.equal(countPosts(snapshotState), 1, "only a new current complete fresh snapshot can initiate the mocked check")
  const freshTimestamp = (await displayedProvenance()).updated_at
  assert.notEqual(freshTimestamp, originalProvenance.updated_at)
  await assertSnapshotUpdateHint(saved.page, freshTimestamp)
  assert.equal(await saved.page.getByRole("status").count(), 0, "fresh snapshot needs no historical-state message")
  snapshotState.metricErrors.today = "模拟快照网络失败"
  await saved.page.getByRole("button", { name: "刷新测试数据", exact: true }).click()
  await saved.page.waitForFunction(() => window.__channelStatisticsState("today").error === "模拟快照网络失败")
  await assertSnapshotUpdateHint(saved.page, freshTimestamp)
  assert.equal(await saved.business.getByRole("alert").count(), 0, "financial GET error stays silent")
  assert.equal(await saved.page.getByRole("status").count(), 0, "failed refresh does not add a KPI status line")
  await amount(profit(saved.business, 1), -20)
  const failedLayout = await footerLayout()
  assert.deepEqual(failedLayout.card, retainedLayout.card, "switching from partial to failed state does not move/resize the KPI card")
  assert.deepEqual(failedLayout.row, retainedLayout.row, "KPI row keeps the same height and position while status changes")
  assert.equal(countPosts(snapshotState), 1)

  const lastTrueProjection = await displayedProvenance()
  delete snapshotState.metricErrors.today
  snapshotState.configurationKeys.today = "next-calendar-day-token"
  snapshotState.snapshotOverrides.today = { complete: false, metrics: [], updated_at: undefined, range_start: new Date(now + 86400000).toISOString(), range_end: new Date(now + 86400000).toISOString(), refreshing: false, collection_issue: "collecting" }
  await saved.page.getByRole("button", { name: "刷新测试数据", exact: true }).click()
  await settleStatistics(saved.page)
  assert.deepEqual(await displayedProvenance(), lastTrueProjection, "new calendar-window collection preserves the prior original real snapshot")
  assert.equal(await saved.page.getByRole("status").count(), 0, "historical changed-scope state stays silent")
  await amount(profit(saved.business, 1), -20)
  assert.equal(countPosts(snapshotState), 1)
  await closeScenario(saved.context)
  console.log("PASS: shared snapshot request, restored historical loss safety, partial/error amount-and-time retention across site/configuration/calendar changes and fresh-only POST")

  // The production page, shared store and all three real consumers run under a
  // deterministic browser clock. Advancing layout/effects does not wait 15s.
  const pollingState = makeScenario([channel(1, "自动快照渠道")], { today: [metric(1, 10, 20)] }, {
    results: { today: { range: "today", checked_count: 1, negative_count: 1, skipped_count: 0, dispatch_error_count: 0 } },
    postPlans: { today: [{ error: "MOCK-ONLY: 首次检查失败" }, {}, {}] },
  })
  const polling = await openScenario(pollingState, { clock: true })
  await polling.page.waitForFunction(() => {
    const state = window.__channelStatisticsState("today")
    return state.data?.complete === true && !state.reading
  })
  await settle(polling.page)
  await polling.business.getByRole("alert").filter({ hasText: "MOCK-ONLY: 首次检查失败" }).waitFor()
  assert.equal(countRequest(pollingState, "GET", "/api/channels/statistics", "today"), 1)
  assert.equal(countPosts(pollingState), 1, "fresh initial snapshot starts one real-page mocked check")
  await polling.page.getByRole("button", { name: "重试", exact: true }).click()
  await settle(polling.page)
  await polling.business.getByRole("alert").waitFor({ state: "detached" })
  assert.equal(countPosts(pollingState), 2, "explicit retry clears one failed result and succeeds")
  const originalSnapshot = await polling.page.evaluate(() => window.__channelStatisticsState("today").data)

  const periodicRead = polling.page.waitForResponse((response) => isResponse(response, "GET", "/api/channels/statistics", "today"))
  await polling.page.clock.runFor(15_000)
  await periodicRead
  await settle(polling.page)
  assert.equal(countRequest(pollingState, "GET", "/api/channels/statistics", "today"), 2, "visible page automatically reads after 15 seconds")
  assert.equal(countPosts(pollingState), 2, "same configuration/range/capture does not check profit again after the explicit retry")
  assert.equal(pollingState.statisticsMaxActive, 1, "shared widgets never make concurrent statistics GETs")

  const sameManualRead = polling.page.waitForResponse((response) => isResponse(response, "GET", "/api/channels/statistics", "today"))
  await polling.page.getByRole("button", { name: "刷新统计", exact: true }).click()
  await sameManualRead
  await settle(polling.page)
  assert.equal(countRequest(pollingState, "GET", "/api/channels/statistics", "today"), 3, "manual refresh reads a shared snapshot")
  assert.equal(countPosts(pollingState), 2, "manual refresh of the same snapshot does not repeat its check")

  const retained = await polling.page.evaluate(() => window.__channelStatisticsState("today").data)
  assert.equal(retained.updated_at, originalSnapshot.updated_at)
  assert.deepEqual(retained.metrics, originalSnapshot.metrics, "same-snapshot polling leaves its amounts untouched")

  pollingState.generation = 2
  pollingState.metrics.today = [metric(1, 12, 20)]
  const newerSnapshotRead = polling.page.waitForResponse((response) => isResponse(response, "GET", "/api/channels/statistics", "today"))
  await polling.page.clock.runFor(15_000)
  await newerSnapshotRead
  await settle(polling.page)
  assert.equal(countPosts(pollingState), 3, "new complete capture timestamp starts exactly one check")
  await amount(profit(polling.business, 1), -8)
  assert.match(await channelCard(polling.page, "自动快照渠道").innerText(), /区间用户扣费\s*\$12/, "new complete snapshot automatically replaces displayed card money")
  const updatedSnapshot = await polling.page.evaluate(() => window.__channelStatisticsState("today").data)
  assert.notEqual(updatedSnapshot.updated_at, originalSnapshot.updated_at)
  await polling.page.evaluate(() => {
    Object.defineProperty(document, "hidden", { configurable: true, value: true })
    document.dispatchEvent(new Event("visibilitychange"))
  })
  await polling.page.clock.runFor(45_000)
  assert.equal(countRequest(pollingState, "GET", "/api/channels/statistics", "today"), 4, "hidden tab pauses automatic polling")
  const resumedRead = polling.page.waitForResponse((response) => isResponse(response, "GET", "/api/channels/statistics", "today"))
  await polling.page.evaluate(() => {
    Object.defineProperty(document, "hidden", { configurable: true, value: false })
    document.dispatchEvent(new Event("visibilitychange"))
  })
  await resumedRead
  await settle(polling.page)
  assert.equal(countRequest(pollingState, "GET", "/api/channels/statistics", "today"), 5, "visibility restoration reads immediately")
  assert.equal(countPosts(pollingState), 3, "visibility resumption keeps snapshot-specific notification dedupe")

  const slowRead = gate()
  pollingState.metricGates.today = slowRead
  const pendingRead = polling.page.waitForRequest((request) => request.method() === "GET" && new URL(request.url()).pathname === "/api/channels/statistics" && new URL(request.url()).searchParams.get("range") === "today")
  await polling.page.getByRole("button", { name: "刷新统计", exact: true }).click()
  await pendingRead
  await polling.page.waitForFunction(() => document.querySelector('button[aria-busy="true"]'))
  assert.equal(await polling.page.getByRole("button", { name: "刷新统计", exact: true }).isDisabled(), true)
  await polling.page.clock.runFor(60_000)
  assert.equal(countRequest(pollingState, "GET", "/api/channels/statistics", "today"), 6, "a slow request suppresses polling and cannot overlap itself")
  assert.equal(pollingState.statisticsMaxActive, 1)
  slowRead.release()
  await settleStatistics(polling.page)
  assert.equal(pollingState.statisticsActive, 0)
  assert.equal(countPosts(pollingState), 3, "a failed check is neither repeated by polling nor retried automatically")
  await closeScenario(polling.context)
  console.log("PASS: actual ChannelsPage 15s polling, shared/manual/slow GET dedupe, hidden pause/immediate resume, same-snapshot POST suppression, new-snapshot POST and explicit failed-check retry")

  assert.deepEqual(unexpectedRequests, [], "only explicitly mocked APIs and local Vite assets were requested")
  assert.deepEqual(runtimeErrors, [], "no browser runtime errors")
  assert.deepEqual(assetErrors, [], "the isolated Vite entry and its modules/styles load successfully")
  console.log("PASS: empty/all-disabled states omit rows/counts/checks; no runtime/asset errors, unmocked writes, external requests or backend/notification delivery")
} catch (error) {
  for (const { page, state } of scenarios.filter(({ page }) => !page.isClosed())) {
    console.error(`FAILED REQUESTS: ${JSON.stringify(state.requests)}`)
    console.error(`FAILED POSTS: ${JSON.stringify(state.posts)}`)
    console.error(`FAILED DOM STATE: ${JSON.stringify(await page.evaluate(() => ({ regions: [...document.querySelectorAll('[role="region"]')].map((element) => ({ label: element.getAttribute('aria-label'), rows: element.querySelectorAll('li[data-channel-id]').length, hidden: element.closest('[aria-hidden="true"]')?.tagName })), popups: [...document.querySelectorAll('[role="listbox"],[role="dialog"]')].map((element) => element.textContent?.slice(0, 120)), active: document.activeElement?.outerHTML.slice(0, 200) })).catch((error) => ({ error: error.message })))}`)
    const business = page.locator('[role="region"][aria-label="区间营业统计"]')
    console.error(`FAILED BUSINESS UI: ${await business.innerText().catch(() => "unavailable")}`)
    await screenshot(page, "channel-business-failure.png").catch(() => {})
  }
  console.error(`FAILED RUNTIME ERRORS: ${JSON.stringify(runtimeErrors)}`)
  console.error(`FAILED ASSET ERRORS: ${JSON.stringify(assetErrors)}`)
  console.error(`FAILED UNEXPECTED REQUESTS: ${JSON.stringify(unexpectedRequests)}`)
  throw error
} finally {
  for (const held of [...pendingGates]) held.release()
  for (const context of contexts) await context.close()
  if (browser) await browser.close()
  await server.close()
}
