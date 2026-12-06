// MOCK-ONLY: real channel/cost components, isolated Vite, no backend proxy.
// All APIs and writes below are in-memory fixtures; external requests are blocked.
// Run with the existing Playwright environment. CHANNEL_INCOME_TEST_PORT defaults to 3071.
import assert from "node:assert/strict"
import { mkdtemp } from "node:fs/promises"
import { createRequire } from "node:module"
import { tmpdir } from "node:os"
import { dirname, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const playwright = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH || requireProject.resolve("playwright")).href)
const chromium = playwright.chromium ?? playwright.default?.chromium
assert.ok(chromium, "Playwright module must export chromium")
const port = Number(process.env.CHANNEL_INCOME_TEST_PORT || 3071)
const origin = `http://127.0.0.1:${port}`
const entryID = "\0channel-income-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>MOCK-ONLY 渠道收入抵扣</title></head><body><div id="root"></div><script type="module" src="/__channel-income-entry.tsx"></script></body></html>'
const entry = `
import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import ChannelsPage from '/app/channels-page.tsx'
import OperationsCostsPage from '/app/operations-costs-page.tsx'
import { RefreshProvider, useRefreshTick, useTriggerRefresh } from '/lib/refresh-context.tsx'
import '/app/globals.css'
function Harness() {
  const tick = useRefreshTick()
  const refresh = useTriggerRefresh()
  return <main style={{padding:16}}><p>MOCK-ONLY · 收入抵扣验收</p><output data-testid="refresh-tick">{tick}</output><button onClick={refresh}>刷新测试数据</button><section aria-label="渠道验收"><ChannelsPage /></section><section aria-label="成本验收" style={{marginTop:24}}><OperationsCostsPage /></section></main>
}
createRoot(document.getElementById('root')).render(<StrictMode><RefreshProvider><Harness /></RefreshProvider></StrictMode>)
`
const unexpected = []
const errors = []
const cacheDir = await mkdtemp(resolve(tmpdir(), "gateway-ops-channel-income-vite-"))
const server = await createServer({
  root, configFile: `${root}/vite.config.ts`, cacheDir: resolve(cacheDir, "node_modules/.vite"),
  server: { host: "127.0.0.1", port, strictPort: true, watch: null },
  plugins: [{
    name: "isolated-channel-income-test", enforce: "pre",
    config(config) { config.server ??= {}; config.server.proxy = {} },
    resolveId(id) { if (id === "/__channel-income-entry.tsx") return entryID },
    async load(id) { if (id === entryID) return (await transformWithEsbuild(entry, "channel-income-entry.tsx", { loader: "tsx", jsx: "automatic" })).code },
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        if (/^\/(?:api(?:\/|$)|healthz(?:[?\/]|$))/.test(req.url ?? "")) {
          unexpected.push(`server API access: ${req.method} ${req.url}`)
          res.statusCode = 501
          res.end("MOCK-ONLY: backend disabled")
          return
        }
        if (req.url !== "/__channel-income-test__") return next()
        res.setHeader("Content-Type", "text/html")
        res.end(await server.transformIndexHtml(req.url, html))
      })
    },
  }],
})
assert.deepEqual(server.config.server.proxy, {})
const now = Date.now()
const stamp = new Date(now).toISOString()
function channel(id, name, balance, multiplier) {
  return {
    id, name, type: "newapi", site_url: `https://mock-only-${id}.invalid`, username: "",
    credential_mode: "token", login_headers: [], login_params: [], balance_mode: "manual",
    manual_balance: balance, recharge_multiplier: multiplier, last_balance: balance,
    turnstile_enabled: false, balance_threshold: 0, monitor_enabled: true,
    created_at: stamp, updated_at: stamp, accounts: [], group_names: [],
  }
}
const channels = [channel(1, "退款清空余额渠道", 0, 0.1), channel(2, "未绑定收入渠道", 40, 1)]
const state = {
  generation: 1, legacy: false, requests: [], writes: [],
  entries: [
    { id: 1, direction: "income", category: "other_income", amount: 80, channel_id: 1, channel_name: channels[0].name, description: "MOCK-ONLY 余额退款收入" },
    { id: 2, direction: "income", category: "other_income", amount: 80, channel_id: null, description: "MOCK-ONLY 未关联收入" },
    { id: 3, direction: "expense", category: "refund", amount: 500, channel_id: 1, channel_name: channels[0].name, description: "MOCK-ONLY 支出退款" },
  ].map((row) => ({ ...row, currency: "CNY", source: "manual", relay_station_id: 9, relay_station_name: "模拟中转站", occurred_at: stamp, created_at: stamp, updated_at: stamp })),
}
function metric(id, gross, revenue) {
  const linked = state.entries.filter((row) => row.direction === "income" && row.channel_id === id).reduce((sum, row) => sum + row.amount, 0)
  // These are the backend contract's already-converted CNY fields. Production
  // browser code must display consumption_amount without applying 0.1 again.
  return {
    channel_id: id, ...(state.legacy === "omitted" ? {} : { gross_consumption_amount: state.legacy === "zero" ? 0 : gross, linked_income_amount: state.legacy === "zero" ? 0 : linked }),
    consumption_amount: Math.max(0, gross - linked), user_charge_amount: revenue,
    current_balance: channels.find((row) => row.id === id).manual_balance,
    cumulative_recharge_amount: 200, matched_account_count: 1, user_charge_complete: true,
  }
}
function statistics(range) {
  const metrics = [metric(1, 100, 30), metric(2, 10, 15)]
  return {
    range, configuration_key: "mock-income-config", range_start: stamp, range_end: stamp,
    updated_at: new Date(now + state.generation * 1000).toISOString(), collection_started_at: stamp,
    complete: true, stale: false, refreshing: false, metrics,
    summary: {
      ...(state.legacy === "omitted" ? {} : { gross_consumption_amount: state.legacy === "zero" ? 0 : 110, linked_income_amount: metrics.reduce((sum, row) => sum + row.linked_income_amount, 0) }),
      consumption_amount: metrics.reduce((sum, row) => sum + row.consumption_amount, 0),
      cumulative_recharge_amount: 400, user_charge_amount: 45, excluded_user_charge_amount: 0,
      matched_account_count: 2, user_charge_complete: true,
      user_charge_breakdown: { channel_amount: 45, channel_complete: true, unlinked_amount: 0 },
    },
  }
}
async function mockAPI(route) {
  const request = route.request()
  const url = new URL(request.url())
  const method = request.method()
  state.requests.push(`${method} ${url.pathname}${url.search}`)
  const send = (data) => route.fulfill({ json: { data } })
  if (method === "GET") {
    const range = url.searchParams.get("range") || "today"
    if (url.pathname === "/api/channels") return send(channels)
    if (url.pathname === "/api/channels/statistics") return send(statistics(range))
    if (url.pathname === "/api/dashboard/summary") return send({
      ...statistics(range).summary, range, total_channels: 2, active_channels: 2, failed_channels: 0,
      total_balance: 40, lowest_balance: null, channels: [], rate_change_count: 0,
      recent_rate_changes: [], recent_groups: [], recent_notification_logs: [], relay: [], recent_relay_adjustments: [],
    })
    if (url.pathname === "/api/sync-settings") return send({ channel_enabled: false, channel_interval_minutes: 30, channel_rate_enabled: false, channel_rate_interval_seconds: 60 })
    if (["/api/channels/latency-trends", "/api/captcha-configs"].includes(url.pathname) || /^\/api\/channels\/\d+\/rates$/.test(url.pathname)) return send([])
    if (url.pathname === "/api/relay-stations") return send([{ id: 9, name: "模拟中转站" }])
    if (url.pathname === "/api/operations/ledger") return send(state.entries)
    if (url.pathname === "/api/operations/summary") {
      const income = state.entries.filter((row) => row.direction === "income").reduce((sum, row) => sum + row.amount, 45)
      const expense = state.entries.filter((row) => row.direction === "expense").reduce((sum, row) => sum + row.amount, 0)
      return send({ range, configuration_key: "a".repeat(64), display_configuration_key: "b".repeat(64), range_start: stamp, range_end: stamp, updated_at: new Date(now + state.generation * 1000).toISOString(), source_updated_at: stamp, interval_kind: range === "24h" ? "closed_24h" : "calendar", complete: true, display_complete: true, stale: false, refreshing: false, ledger: { income_amount: income, expense_amount: expense, net_amount: income - expense, account_purchase_amount: 0, upstream_recharge_amount: 0, entry_count: state.entries.length, relay_revenue_amount: 45 }, breakdown: [], local_pool: { total_count: 0, ready_count: 0, deployed_count: 0, disabled_count: 0, unlinked_count: 0, purchase_cost: 0, active_purchase_cost: 0, expected_quota: 0 } })
    }
  }
  if (method === "POST" && url.pathname === "/api/channels/profit-alerts/check") {
    assert.deepEqual(request.postDataJSON(), { range: "today" })
    return send({ range: "today", checked_count: 2, negative_count: metric(1, 100, 30).consumption_amount > 30 ? 1 : 0, skipped_count: 0, dispatch_error_count: 0 })
  }
  if (["PUT", "DELETE"].includes(method) && url.pathname === "/api/operations/ledger/1") {
    assert.ok(state.entries.some((row) => row.id === 1))
    const body = method === "PUT" ? request.postDataJSON() : null
    state.writes.push({ method, pathname: url.pathname, body })
    if (body) state.entries = state.entries.map((row) => row.id === 1 ? { ...row, ...body } : row)
    else state.entries = state.entries.filter((row) => row.id !== 1)
    state.generation++
    return send(body ?? { deleted: true })
  }
  unexpected.push(`${method} ${url.pathname}${url.search}`)
  return route.fulfill({ status: 501, json: { error: "MOCK-ONLY: unexpected request" } })
}
let browser
let context
let page
function amount(text) {
  const match = text.match(/(-?)¥([\d,.]+)/)
  assert.ok(match, `CNY amount expected in ${text}`)
  return Number(`${match[1]}${match[2].replaceAll(",", "")}`)
}
function kpi(label) { return page.locator('[data-kpi-row] [data-slot="card"]').filter({ has: page.getByText(label, { exact: true }) }) }
function card(name) { return page.locator('[data-slot="card"]').filter({ has: page.getByText(name, { exact: true }) }).last() }
async function settle() { await page.clock.runFor(150) }
async function assertAmounts(cost, profit, totalCost, totalProfit) {
  await page.waitForFunction(({ cost }) => {
    const row = document.querySelector('li[data-channel-id="1"]')
    return row?.textContent?.includes(`消耗 ¥${cost.toFixed(2)}`)
  }, { cost })
  assert.equal(amount(await page.getByTestId("channel-profit-1").innerText()), profit)
  assert.equal(amount(await kpi("今日渠道消耗").locator("p").first().innerText()), totalCost)
  assert.equal(amount(await kpi("今日收益").locator("p").first().innerText()), totalProfit)
  const consumption = card(channels[0].name).locator('span.font-mono[title*="净消耗最低"]')
  assert.equal(amount(await consumption.innerText()), cost)
  assert.equal(amount(await card(channels[1].name).locator('span.font-mono[title*="净消耗最低"]').innerText()), 10)
  assert.equal(amount(await kpi("总余额").locator("p").first().innerText()), 40)
  assert.equal(await kpi("今日用户扣费").locator("p").first().innerText(), "$45.0000")
}
async function assertNoOverflow(width, scope) {
  const result = await page.evaluate((selector) => {
    const target = selector ? document.querySelector(selector) : document.documentElement
    return { scroll: target.scrollWidth, client: target.clientWidth }
  }, scope)
  assert.ok(result.scroll <= result.client + 1, `${width}px ${scope || "document"}: ${JSON.stringify(result)}`)
}
try {
  await server.listen()
  browser = await chromium.launch({ headless: true, args: ["--no-sandbox"] })
  context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, locale: "zh-CN", serviceWorkers: "block" })
  await context.route("**/*", async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    if (url.origin !== origin || request.method() !== "GET" && !url.pathname.startsWith("/api/")) {
      unexpected.push(`blocked: ${request.method()} ${request.url()}`)
      return route.abort("blockedbyclient")
    }
    if (url.pathname.startsWith("/api/") || url.pathname === "/healthz") return mockAPI(route)
    return route.continue()
  })
  page = await context.newPage()
  page.setDefaultTimeout(12000)
  page.on("pageerror", (error) => errors.push(error.message))
  page.on("response", (response) => { if (response.status() >= 400 && !new URL(response.url()).pathname.startsWith("/api/")) errors.push(`${response.status()} ${response.url()}`) })
  await page.clock.install({ time: now - 60_000 })
  await page.clock.pauseAt(now)
  await page.goto(`${origin}/__channel-income-test__`)
  await settle()
  await assertAmounts(20, 10, 30, 15)
  const title = await card(channels[0].name).locator('span.font-mono[title*="净消耗最低"]').getAttribute("title")
  assert.match(title, /原始消耗 ¥100\.00，关联收入 ¥80\.00/)
  assert.match(title, /支出方向的退款不参与抵扣/)
  assert.match(await kpi("今日渠道消耗").innerText(), /扣除同期关联收入/)
  assert.equal(state.writes.length, 0, "read-only mount creates no ledger entry")
  console.log("PASS: gross CNY 100, linked income 80, net 20 and profit 10; 0.1 multiplier is not applied twice; unbound income/expense refund do not alter channel 2; balances and user charges unchanged")

  const costs = page.getByRole("region", { name: "成本验收", exact: true })
  await costs.getByRole("button", { name: "记一笔", exact: true }).click()
  let dialog = page.getByRole("dialog")
  await dialog.waitFor()
  assert.equal(await dialog.locator('[role="combobox"]').nth(0).innerText(), "支出")
  assert.equal(await dialog.locator('[role="combobox"]').nth(1).innerText(), "上游充值")
  assert.equal(await dialog.locator("#operation-amount").inputValue(), "")
  assert.equal(await dialog.getByRole("combobox", { name: "关联渠道", exact: true }).innerText(), "不关联渠道")
  assert.equal(await dialog.locator('[role="combobox"]').last().innerText(), "模拟中转站")
  assert.match(await dialog.locator("#operation-channel-help").innerText(), /收入绑定渠道后抵扣同期渠道消耗/)
  await dialog.getByRole("button", { name: "取消", exact: true }).click()
  await settle()
  assert.equal(state.writes.length, 0, "opening and cancelling the form never creates automatic records")

  for (const width of [320, 360, 390]) {
    await page.setViewportSize({ width, height: 844 })
    await settle()
    await assertNoOverflow(width)
    await costs.getByRole("button", { name: "记一笔", exact: true }).click()
    await settle()
    dialog = page.getByRole("dialog")
    await assertNoOverflow(width)
    await assertNoOverflow(width, '[role="dialog"]')
    await dialog.getByRole("combobox", { name: "关联渠道", exact: true }).click()
    await page.getByRole("option", { name: channels[0].name, exact: true }).waitFor()
    await assertNoOverflow(width)
    await page.getByRole("option", { name: channels[0].name, exact: true }).click()
    await dialog.getByRole("button", { name: "取消", exact: true }).click()
    await settle()
  }
  console.log("PASS: add form defaults preserved, help is associated with channel selector; 320/360/390px pages, dialog and channel dropdown have no horizontal overflow")

  await page.setViewportSize({ width: 1440, height: 1000 })
  const tickBefore = Number(await page.getByTestId("refresh-tick").innerText())
  const readsBefore = state.requests.filter((item) => item.startsWith("GET /api/channels/statistics?")).length
  await costs.getByRole("button", { name: "编辑账本记录", exact: true }).first().click()
  await settle()
  dialog = page.getByRole("dialog")
  assert.equal(await dialog.locator('[role="combobox"]').nth(0).innerText(), "收入")
  assert.equal(await dialog.locator('[role="combobox"]').nth(1).innerText(), "其他收入")
  assert.equal(await dialog.getByRole("combobox", { name: "关联渠道", exact: true }).innerText(), channels[0].name)
  assert.equal(await dialog.locator("#operation-amount").inputValue(), "80")
  await dialog.locator("#operation-amount").fill("90")
  await dialog.getByRole("button", { name: "保存修改", exact: true }).click()
  await settle()
  await assertAmounts(10, 20, 20, 25)
  assert.equal(Number(await page.getByTestId("refresh-tick").innerText()), tickBefore + 1)
  assert.ok(state.requests.filter((item) => item.startsWith("GET /api/channels/statistics?")).length > readsBefore)
  assert.equal(state.writes.length, 1)
  assert.equal(state.writes[0].method, "PUT")
  assert.deepEqual({ ...state.writes[0].body, occurred_at: "preserved" }, { direction: "income", category: "other_income", amount: 90, description: "MOCK-ONLY 余额退款收入", occurred_at: "preserved", channel_id: 1, relay_station_id: 9 })
  console.log("PASS: editing linked income preserves category/relations, submits only the requested amount change, bumps global refresh and updates shared KPI/business/card net consumption and profit")

  page.once("dialog", (confirmation) => confirmation.accept())
  await costs.getByRole("button", { name: "删除账本记录", exact: true }).first().click()
  await settle()
  await assertAmounts(100, -70, 110, -65)
  assert.equal(Number(await page.getByTestId("refresh-tick").innerText()), tickBefore + 2)
  assert.deepEqual(state.writes.map((row) => row.method), ["PUT", "DELETE"])
  assert.deepEqual(state.entries.map((row) => row.id), [2, 3], "unbound income and expense refund remain untouched")
  assert.equal(await page.getByTestId("channel-profit-1").evaluate((element) => element.className.includes("text-danger")), true)
  console.log("PASS: deleting linked income triggers global refresh, restores full consumption and negative profit; unrelated income and expense refund remain unchanged")

  for (const legacy of ["omitted", "zero"]) {
    state.legacy = legacy
    state.generation++
    const nextSnapshot = new Date(now + state.generation * 1000).toISOString()
    const snapshotRead = page.waitForResponse((response) => response.request().method() === "GET" && new URL(response.url()).pathname === "/api/channels/statistics")
    await page.getByRole("button", { name: "刷新测试数据", exact: true }).click()
    assert.equal((await (await snapshotRead).json()).data.updated_at, nextSnapshot)
    await settle()
    await assertAmounts(100, -70, 110, -65)
    const legacyTitle = await card(channels[0].name).locator('span.font-mono[title*="净消耗最低"]').getAttribute("title")
    assert.ok(!legacyTitle.includes("原始消耗 ¥"), `${legacy} legacy snapshots do not invent gross/linked numbers`)
  }
  assert.deepEqual(state.writes.map((row) => row.method), ["PUT", "DELETE"])
  assert.deepEqual(unexpected, [])
  assert.deepEqual(errors, [])
  console.log("PASS: old snapshots with omitted or zero-filled gross/income fields still display backend net without misleading gross values; no runtime/asset errors, unmocked API writes, external requests, upstream access or login")
} catch (error) {
  console.error(`REQUESTS: ${JSON.stringify(state.requests)}`)
  console.error(`WRITES: ${JSON.stringify(state.writes)}`)
  console.error(`ERRORS: ${JSON.stringify(errors)}`)
  console.error(`UNEXPECTED: ${JSON.stringify(unexpected)}`)
  if (page) console.error(`DOM: ${(await page.locator("body").innerText().catch(() => "unavailable")).slice(0, 6000)}`)
  throw error
} finally {
  if (context) await context.close()
  if (browser) await browser.close()
  await server.close()
}
