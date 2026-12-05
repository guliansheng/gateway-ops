// MOCK-ONLY channel pins: real ChannelCards/RefreshProvider under React StrictMode.
// Every API is intercepted, Vite's backend proxy is disabled and external calls
// are blocked. The only allowed write is an exact, validated pin PUT to a shared
// in-memory backend. No credentials, real upstreams, notifications or DELETEs.
// Run with PLAYWRIGHT_MODULE_PATH, PLAYWRIGHT_BROWSERS_PATH and LD_LIBRARY_PATH.
// CHANNEL_PINS_TEST_PORT defaults to 3068.
import assert from "node:assert/strict"
import { mkdtemp } from "node:fs/promises"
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
assert.ok(chromium, "PLAYWRIGHT_MODULE_PATH must expose Chromium")
const port = Number(process.env.CHANNEL_PINS_TEST_PORT || 3068)
const origin = `http://127.0.0.1:${port}`
const cacheDir = await mkdtemp(resolve(tmpdir(), "gateway-ops-channel-pins-vite-"))
const entryID = "\0channel-pins-test-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>MOCK-ONLY 渠道置顶验收</title></head><body><div id="root"></div><script type="module" src="/__channel-pins-test-entry.tsx"></script></body></html>'
const entry = `
import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { Toaster } from 'sonner'
import { ChannelCards } from '/components/monitor/channel-cards.tsx'
import { RefreshProvider, useTriggerRefresh } from '/lib/refresh-context.tsx'
import '/app/globals.css'
function TestPage() {
  const refresh = useTriggerRefresh()
  return <main style={{padding:16}}><p>MOCK-ONLY · 无真实上游</p><button type="button" onClick={refresh}>刷新测试数据</button><ChannelCards /><Toaster /></main>
}
createRoot(document.getElementById('root')).render(<StrictMode><RefreshProvider><TestPage /></RefreshProvider></StrictMode>)
`
const unexpected = [], runtimeErrors = [], assetErrors = [], requests = []
const contexts = new Set(), scenarios = [], pendingGates = new Set(), clockedPages = new Set()
const server = await createServer({
  root, configFile: `${root}/vite.config.ts`, cacheDir: resolve(cacheDir, "node_modules/.vite"),
  server: { host: "127.0.0.1", port, strictPort: true, watch: null },
  plugins: [{
    name: "isolated-channel-pins-test", enforce: "pre",
    config(config) { config.server ??= {}; config.server.proxy = {} },
    resolveId(id) { if (id === "/__channel-pins-test-entry.tsx") return entryID },
    async load(id) { if (id === entryID) return (await transformWithEsbuild(entry, "channel-pins-test-entry.tsx", { loader: "tsx", jsx: "automatic" })).code },
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        if (/^\/(?:api(?:\/|$)|healthz(?:[?\/]|$))/.test(req.url ?? "")) {
          unexpected.push(`unmocked server request: ${req.method} ${req.url}`)
          res.statusCode = 501
          res.setHeader("Content-Type", "application/json")
          res.end(JSON.stringify({ error: "MOCK-ONLY: backend disabled" }))
          return
        }
        if (req.url !== "/__channel-pins-test__") return next()
        res.setHeader("Content-Type", "text/html")
        res.end(await server.transformIndexHtml(req.url, html))
      })
    },
  }],
})
assert.deepEqual(server.config.server.proxy, {}, "test has no backend proxy")
const pinKey = "uh_pinned_channel_ids"
const sortKey = "uh_channel_sort_mode"
const now = new Date().toISOString()
function channel(id, name, balance, extra = {}) {
  return {
    id, name, pinned: null, type: "newapi", site_url: `https://mock-channel-${id}.example.invalid/`, username: "mock-only",
    credential_mode: "token", login_headers: [], login_params: [], balance_mode: "auto", manual_balance: null,
    recharge_multiplier: 1, turnstile_enabled: false, balance_threshold: 0, monitor_enabled: true,
    last_balance: balance, last_balance_at: now, last_error: "", created_at: now, updated_at: now,
    accounts: [], group_names: ["共同分组"], remark: "共同备注", ...extra,
  }
}
// Deliberately non-alphabetical missing balances detect a changed return 0.
const channels = [
  channel(8, "Z-共同未知", null),
  channel(2, "B-共同高余额", 100),
  channel(5, "C-共同低余额", 10),
  channel(1, "A-共同未知", null),
  channel(7, "D-其他渠道", 50, { group_names: ["其他分组"], remark: "其他备注" }),
  channel(9, "E-共同暂停", 200, { monitor_enabled: false }),
  channel(6, "F-共同同余额", 10),
]
const defaultOrder = [8, 2, 5, 1, 7, 6]
const descOrder = [2, 7, 5, 6, 8, 1]
const ascOrder = [5, 6, 7, 2, 8, 1]
const name = (id) => channels.find((item) => item.id === id).name
const pin = (page, id, pressed = false) => page.getByRole("button", { name: `${pressed ? "取消置顶" : "置顶"}：${name(id)}`, exact: true })
const cards = (page) => page.locator('[data-slot="card"]').filter({ has: page.locator('button[aria-label^="置顶："], button[aria-label^="取消置顶："]') })
const card = (page, id) => page.locator('[data-slot="card"]').filter({ has: page.getByRole("link", { name: name(id), exact: true }) })
function backend(initial = {}) {
  return { pins: new Map(channels.map((item) => [item.id, Object.hasOwn(initial, item.id) ? initial[item.id] : null])) }
}
function gate() {
  let resolveGate
  const wait = new Promise((resolve) => { resolveGate = resolve })
  const held = { wait, release: () => { pendingGates.delete(held); resolveGate() } }
  pendingGates.add(held)
  return held
}
function clientState(db, label) {
  return { db, label, gets: [], puts: [], getPlans: [], putPlans: [], getStatus: 200 }
}
const putCount = (client, id = null) => client.puts.filter((item) => id === null || item.id === id).length
function isPinRequest(request, id = null) {
  const pathname = new URL(request.url()).pathname
  return request.method() === "PUT" && (id === null ? /^\/api\/channels\/\d+\/pin$/.test(pathname) : pathname === `/api/channels/${id}/pin`)
}
async function mockAPI(route, client) {
  const request = route.request(), url = new URL(request.url()), method = request.method()
  requests.push(`${method} ${url.pathname}${url.search}`)
  if (method !== "GET") {
    const match = /^\/api\/channels\/([1-9]\d*)\/pin$/.exec(url.pathname)
    let body
    try { body = request.postDataJSON() } catch { body = null }
    const id = match ? Number(match[1]) : NaN
    const validBody = body && !Array.isArray(body) && typeof body === "object"
      && typeof body.pinned === "boolean"
      && Object.keys(body).every((key) => key === "pinned" || key === "only_if_unset")
      && (!Object.hasOwn(body, "only_if_unset") || typeof body.only_if_unset === "boolean")
    if (method !== "PUT" || !match || url.search || !Number.isSafeInteger(id) || !client.db.pins.has(id) || !validBody) {
      unexpected.push(`rejected write: ${method} ${url.pathname}${url.search} ${request.postData()}`)
      return route.fulfill({ status: 501, json: { error: "MOCK-ONLY: write outside pin contract" } })
    }
    const record = { id, body, status: null, acknowledged: null }
    client.puts.push(record)
    const index = client.putPlans.findIndex((plan) => plan.id === undefined || plan.id === id)
    const plan = index < 0 ? {} : client.putPlans.splice(index, 1)[0]
    if (plan.hold) await plan.hold.wait
    if (plan.abort) {
      record.status = "aborted"
      return route.abort("connectionfailed")
    }
    if (plan.status && plan.status !== 200) {
      record.status = plan.status
      return route.fulfill({ status: plan.status, json: { error: plan.error ?? "MOCK-ONLY pin save failed" } })
    }
    // The conditional is checked at commit time, including when another context
    // has explicitly saved false while this migration request was held.
    const current = client.db.pins.get(id)
    if (body.only_if_unset !== true || current === null) client.db.pins.set(id, body.pinned)
    const pinned = client.db.pins.get(id)
    assert.equal(typeof pinned, "boolean", "pin ACK is the backend's current boolean")
    record.status = 200
    record.acknowledged = pinned
    return route.fulfill({ json: { data: { id, pinned } } })
  }
  if (url.pathname === "/api/channels") {
    const plan = client.getPlans.shift() ?? {}
    const record = { status: null, pins: null }
    client.gets.push(record)
    // Default GET reads current shared state after its hold. A capture plan can
    // intentionally deliver an old response to exercise an in-flight race.
    const captured = plan.capture ? channels.map((item) => ({ ...item, pinned: client.db.pins.get(item.id) })) : null
    if (plan.hold) await plan.hold.wait
    const status = plan.status ?? client.getStatus
    record.status = status
    if (status !== 200) return route.fulfill({ status, json: { error: plan.error ?? "MOCK-ONLY channels refresh failed" } })
    const data = captured ?? channels.map((item) => ({ ...item, pinned: client.db.pins.get(item.id) }))
    record.pins = data.map(({ id, pinned }) => [id, pinned])
    return route.fulfill({ json: { data } })
  }
  if (url.pathname === "/api/channels/statistics") return route.fulfill({ json: { data: {
    range: "today", configuration_key: "mock-pins-only", range_start: now, range_end: now,
    updated_at: now, collection_started_at: now, interval_kind: "calendar", complete: true, stale: false, refreshing: false,
    metrics: [], summary: { consumption_amount: 0, cumulative_recharge_amount: 0, user_charge_amount: 0, excluded_user_charge_amount: 0, matched_account_count: 0, user_charge_complete: true, user_charge_breakdown: { channel_amount: 0, channel_complete: true, unlinked_amount: 0 } },
  } } })
  if (["/api/channels/latency-trends", "/api/captcha-configs"].includes(url.pathname) || /^\/api\/channels\/\d+\/rates$/.test(url.pathname)) return route.fulfill({ json: { data: [] } })
  unexpected.push(`${method} ${url.pathname}${url.search}`)
  return route.fulfill({ status: 501, json: { error: "Unexpected mock endpoint" } })
}
async function settle(page, milliseconds = 100) {
  await page.evaluate(async () => { for (let i = 0; i < 5; i++) await Promise.resolve() })
  if (clockedPages.has(page)) await page.clock.runFor(milliseconds)
  else await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
  await page.evaluate(async () => { for (let i = 0; i < 5; i++) await Promise.resolve() })
}
async function order(page, expected, message) {
  await page.waitForFunction((expectedNames) => {
    const buttons = [...document.querySelectorAll('button[aria-label^="置顶："], button[aria-label^="取消置顶："]')]
    return JSON.stringify(buttons.map((button) => button.getAttribute("aria-label").replace(/^(取消)?置顶：/, ""))) === JSON.stringify(expectedNames)
  }, expected.map(name), { polling: 20 })
  const actual = await cards(page).evaluateAll((items) => items.map((item) => item.querySelector('a[target="_blank"]').textContent.trim()))
  assert.deepEqual(actual, expected.map(name), message)
}
async function ready(page, id, pressed) {
  const label = `${pressed ? "取消置顶" : "置顶"}：${name(id)}`
  await page.waitForFunction(({ label, pressed }) => {
    const button = [...document.querySelectorAll("button")].find((item) => item.getAttribute("aria-label") === label)
    return button && button.getAttribute("aria-pressed") === String(pressed) && !button.disabled && button.getAttribute("aria-busy") !== "true"
  }, { label, pressed }, { polling: 20 })
}
async function busy(page, id, pressed) {
  const label = `${pressed ? "取消置顶" : "置顶"}：${name(id)}`
  await page.waitForFunction((label) => {
    const button = [...document.querySelectorAll("button")].find((item) => item.getAttribute("aria-label") === label)
    return button?.disabled && button.getAttribute("aria-busy") === "true"
  }, label, { polling: 20 })
  assert.equal(await pin(page, id, pressed).getAttribute("aria-pressed"), String(pressed), "saving keeps the last acknowledged state")
}
async function noPinStorageWrites(page) {
  assert.deepEqual(await page.evaluate(() => window.__pinSets), [], "normal pins never write the legacy localStorage key")
}
async function toggle(scenario, id, pressed = false, keyboard = null) {
  const { page, client, db } = scenario
  await ready(page, id, pressed)
  const before = putCount(client)
  const response = page.waitForResponse((response) => isPinRequest(response.request(), id))
  const button = pin(page, id, pressed)
  if (keyboard) { await button.focus(); await button.press(keyboard) }
  else await button.click()
  assert.equal((await response).status(), 200)
  await ready(page, id, !pressed)
  await settle(page)
  assert.equal(putCount(client), before + 1, "StrictMode submits exactly one PUT per click")
  assert.deepEqual(client.puts.at(-1).body, { pinned: !pressed }, "normal pin uses an absolute per-channel boolean")
  assert.equal(db.pins.get(id), !pressed, "mock backend persisted the acknowledged state")
  await noPinStorageWrites(page)
}
async function refresh(scenario) {
  const response = scenario.page.waitForResponse((response) => response.request().method() === "GET" && new URL(response.url()).pathname === "/api/channels")
  await scenario.page.getByRole("button", { name: "刷新测试数据", exact: true }).click()
  await response
  await settle(scenario.page)
}
async function chooseSort(page, label) {
  await page.getByRole("combobox", { name: "渠道排序方式", exact: true }).click()
  await page.getByRole("option", { name: label, exact: true }).click()
}
async function noOverflow(page, width) {
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth + 1), `${width}px root has no horizontal overflow`)
  const dimensions = await cards(page).evaluateAll((items) => items.map((item) => ({ width: item.clientWidth, scroll: item.scrollWidth })))
  assert.ok(dimensions.every((item) => item.scroll <= item.width + 1), `${width}px cards have no horizontal overflow`)
}
async function amber(page, id, dark) {
  const computed = await card(page, id).evaluate((element, dark) => {
    const probe = document.createElement("div")
    probe.style.borderColor = getComputedStyle(document.documentElement).getPropertyValue(dark ? "--color-amber-400" : "--color-amber-500")
    document.body.append(probe)
    const expected = getComputedStyle(probe).borderColor
    const style = getComputedStyle(element)
    const result = { actual: style.borderColor, expected, width: style.borderWidth }
    probe.remove()
    return result
  }, dark)
  assert.equal(computed.width, "1px")
  assert.equal(computed.actual, computed.expected, `${dark ? "dark" : "light"} pin border is the actual amber color`)
  assert.notEqual(await card(page, 8).evaluate((element) => getComputedStyle(element).borderColor), computed.actual, "unpinned card keeps its normal border")
}
async function legacyContains(page, id) {
  return page.evaluate(({ pinKey, id }) => {
    try { return JSON.parse(localStorage.getItem(pinKey))?.includes(id) === true } catch { return false }
  }, { pinKey, id })
}
async function noSuccessToast(page) {
  assert.equal(await page.locator('[data-sonner-toast][data-type="success"]').count(), 0, "failed write never reports success")
}
async function errorToast(page, text = null) {
  // Sonner queues its subscriber update through a timer; flush the fake clock
  // before waiting for a visible toast in the frozen polling/retry scenarios.
  await settle(page)
  const toast = page.locator('[data-sonner-toast][data-type="error"]')
  await (text ? toast.filter({ hasText: text }) : toast).first().waitFor()
  if (text) assert.ok((await toast.allTextContents()).some((value) => value.includes(text)), "save failure is visibly reported")
}
let browser
async function open({ db = backend(), stored = null, blocked = false, clock = false, wait = true, label = `client-${scenarios.length + 1}`, configure = null } = {}) {
  const client = clientState(db, label)
  configure?.(client)
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, locale: "zh-CN", serviceWorkers: "block" })
  contexts.add(context)
  await context.addInitScript(({ stored, pinKey, blocked }) => {
    // Seed once per browser context, rather than once per reload: a successful
    // migration must not be resurrected by the fixture's initialization itself.
    const marker = "__mock_only_channel_pins_seeded"
    if (stored !== null && !sessionStorage.getItem(marker)) {
      localStorage.setItem(pinKey, stored)
      sessionStorage.setItem(marker, "true")
    }
    window.__pinSets = []
    window.__pinRemoves = []
    const getItem = Storage.prototype.getItem, setItem = Storage.prototype.setItem, removeItem = Storage.prototype.removeItem
    Storage.prototype.getItem = function(key) {
      if (key === pinKey && blocked) throw new DOMException("MOCK-ONLY storage unavailable", "SecurityError")
      return getItem.call(this, key)
    }
    Storage.prototype.setItem = function(key, value) {
      if (key === pinKey) {
        window.__pinSets.push(value)
        if (blocked) throw new DOMException("MOCK-ONLY storage unavailable", "QuotaExceededError")
      }
      return setItem.call(this, key, value)
    }
    Storage.prototype.removeItem = function(key) {
      if (key === pinKey) {
        window.__pinRemoves.push(key)
        if (blocked) throw new DOMException("MOCK-ONLY storage unavailable", "SecurityError")
      }
      return removeItem.call(this, key)
    }
  }, { stored, pinKey, blocked })
  await context.route("**/*", async (route) => {
    const request = route.request(), url = new URL(request.url())
    if (url.origin !== origin) { unexpected.push(`external ${request.method()} ${request.url()}`); return route.abort("blockedbyclient") }
    if (url.pathname === "/api" || url.pathname.startsWith("/api/") || url.pathname === "/healthz") return mockAPI(route, client)
    if (request.method() === "GET") return route.continue()
    unexpected.push(`non-API write ${request.method()} ${url.pathname}`)
    return route.abort("blockedbyclient")
  })
  const page = await context.newPage()
  const scenario = { context, page, client, db }
  scenarios.push(scenario)
  page.setDefaultTimeout(12000)
  page.on("pageerror", (error) => runtimeErrors.push(error.message))
  page.on("response", (response) => {
    if (response.status() >= 400 && !new URL(response.url()).pathname.startsWith("/api/")) assetErrors.push(`${response.status()} ${response.url()}`)
  })
  page.on("requestfailed", (request) => {
    if (["document", "script", "stylesheet"].includes(request.resourceType())) assetErrors.push(`${request.failure()?.errorText} ${request.url()}`)
  })
  if (clock) {
    await page.clock.install({ time: new Date(Date.parse(now) - 60_000) })
    await page.clock.pauseAt(new Date(now))
    clockedPages.add(page)
  }
  await page.goto(`${origin}/__channel-pins-test__`)
  await page.getByRole("heading", { name: "渠道列表", exact: true }).waitFor()
  if (wait) {
    await cards(page).first().waitFor()
    await settle(page)
  }
  return scenario
}
async function close(scenario) {
  await scenario.context.close()
  contexts.delete(scenario.context)
}
try {
  await server.listen()
  browser = await chromium.launch({ headless: true })
  const main = await open()
  const { page, db } = main
  await order(page, defaultOrder, "default follows backend order")
  await toggle(main, 5)
  await order(page, [5, 8, 2, 1, 7, 6], "pin comes first before the default order")
  await toggle(main, 2)
  await order(page, [2, 5, 8, 1, 7, 6], "multiple pins preserve API order, regardless of click order")
  await chooseSort(page, "余额从高到低")
  await order(page, [2, 5, 7, 6, 8, 1], "pins precede balance descending, missing balance rows stay in source order")
  await chooseSort(page, "余额从低到高")
  await order(page, [5, 2, 6, 7, 8, 1], "pins precede balance ascending, missing balances remain last")
  await toggle(main, 2, true)
  await order(page, [5, 6, 7, 2, 8, 1], "unpin restores the underlying balance order")
  await toggle(main, 5, true)
  await order(page, ascOrder, "all unpinned preserves the original balance comparator")
  await chooseSort(page, "余额从高到低")
  await order(page, descOrder, "both missing balances retain source order under descending sort")
  await chooseSort(page, "默认（倍率变动）")
  await order(page, defaultOrder)
  console.log("PASS: backend pins preserve default/ascending/descending ordering, stable missing balances, per-click StrictMode PUTs and absolute cancellation")

  await toggle(main, 6, false, "Enter")
  assert.ok(await pin(page, 6, true).evaluate((element) => element === document.activeElement), "keyboard focus survives card reordering")
  assert.ok(await pin(page, 6, true).evaluate((element) => getComputedStyle(element).boxShadow !== "none"), "keyboard pin has a visible focus ring")
  await toggle(main, 6, true, "Space")
  await toggle(main, 5)
  for (const [label, value] of [["按渠道名称筛选", "共同"], ["按分组名称筛选", "共同分组"], ["按渠道备注筛选", "共同备注"]]) {
    await page.getByRole("textbox", { name: label, exact: true }).fill(value)
    await order(page, [5, 8, 2, 1, 6], `${label} keeps pins first while removing non-matches`)
    await page.getByRole("textbox", { name: label, exact: true }).fill("")
  }
  await page.getByRole("textbox", { name: "按渠道名称筛选", exact: true }).fill("其他")
  await order(page, [7], "a pin never bypasses search filtering")
  await page.getByRole("textbox", { name: "按渠道名称筛选", exact: true }).fill("")
  await page.getByRole("combobox", { name: "渠道监控状态筛选", exact: true }).click()
  await page.getByRole("option", { name: "已暂停", exact: true }).click()
  await order(page, [9], "pin never bypasses monitoring-status filter")
  await toggle(main, 9)
  await page.getByRole("combobox", { name: "渠道监控状态筛选", exact: true }).click()
  await page.getByRole("option", { name: "全部状态", exact: true }).click()
  await order(page, [5, 9, 8, 2, 1, 7, 6], "paused pins work when included by the filter")
  await toggle(main, 9, true)
  await page.getByRole("combobox", { name: "渠道监控状态筛选", exact: true }).click()
  await page.getByRole("option", { name: "监控中", exact: true }).click()
  await order(page, [5, 8, 2, 1, 7, 6])
  console.log("PASS: Enter/Space retain focus and aria-pressed; name/group/remark/status filters preserve priority without leaking filtered pins")

  await chooseSort(page, "余额从高到低")
  await page.reload()
  await order(page, [5, 2, 7, 6, 8, 1], "reload reads backend pins and retains only the local balance sort preference")
  assert.equal(await page.evaluate((key) => localStorage.getItem(key), sortKey), "balance_desc")
  await noPinStorageWrites(page)
  const second = await open({ db })
  assert.equal(await second.page.evaluate((key) => localStorage.getItem(key), pinKey), null, "fresh browser has no local pin data")
  await order(second.page, [5, 8, 2, 1, 7, 6], "fresh browser reads the persisted true from shared backend")
  await toggle(second, 5, true)
  await refresh(main)
  await order(page, descOrder, "global refresh observes another browser's persisted false")
  const third = await open({ db })
  assert.equal(await third.page.evaluate((key) => localStorage.getItem(key), pinKey), null)
  await order(third.page, defaultOrder, "second fresh browser reads cancellation without any local pin data")
  assert.equal(third.client.puts.length, 0, "hydrating backend state never writes it back")
  await close(second)
  await close(third)
  await toggle(main, 5)
  await amber(page, 5, false)
  for (const width of [390, 360, 320]) {
    await page.setViewportSize({ width, height: 844 })
    await noOverflow(page, width)
    // Button transition-all animates from desktop 28px to mobile 44px.
    await page.waitForFunction((label) => {
      const button = [...document.querySelectorAll("button")].find((item) => item.getAttribute("aria-label") === label)
      const box = button?.getBoundingClientRect()
      return box && box.width >= 44 && box.height >= 44
    }, `取消置顶：${name(5)}`)
    const box = await pin(page, 5, true).boundingBox()
    assert.ok(box.width >= 44 && box.height >= 44, `${width}px pin target is at least 44px`)
    await amber(page, 5, false)
  }
  await page.evaluate(() => document.documentElement.classList.add("dark"))
  await amber(page, 5, true)
  await toggle(main, 5, true, "Enter")
  assert.equal(await card(page, 5).evaluate((element) => getComputedStyle(element).borderColor), await card(page, 8).evaluate((element) => getComputedStyle(element).borderColor), "unpin removes amber border in dark mode")
  await toggle(main, 5, false, "Space")
  await amber(page, 5, true)
  await noOverflow(page, 320)
  await close(main)
  console.log("PASS: reload plus two fresh browsers read persisted true/false; 390/360/320px light/dark borders stay amber and keyboard/mobile targets remain 44px")

  const held = gate()
  const saving = await open({ db: backend({ 5: false }), clock: true, configure: (client) => client.putPlans.push({ id: 5, hold: held }) })
  const beforeBorder = await card(saving.page, 5).evaluate((element) => getComputedStyle(element).borderColor)
  const pendingPin = saving.page.waitForRequest((request) => isPinRequest(request, 5))
  // A native double click produces two click events. The first in-flight PUT
  // must disable the same button before the second can submit another write.
  await pin(saving.page, 5).dblclick()
  await pendingPin
  await busy(saving.page, 5, false)
  assert.equal(putCount(saving.client, 5), 1, "double click sends one in-flight PUT")
  assert.equal(saving.db.pins.get(5), false, "held request has not committed")
  await order(saving.page, defaultOrder, "saving never anticipates the backend order")
  assert.equal(await card(saving.page, 5).evaluate((element) => getComputedStyle(element).borderColor), beforeBorder, "saving never anticipates amber color")
  assert.equal(await pin(saving.page, 2).isDisabled(), false, "saving disables only the affected channel")
  await saving.page.clock.runFor(2_000)
  assert.equal(putCount(saving.client, 5), 1, "held write is not automatically duplicated")
  held.release()
  await ready(saving.page, 5, true)
  await amber(saving.page, 5, false)
  await order(saving.page, [5, 8, 2, 1, 7, 6])
  await noPinStorageWrites(saving.page)
  assert.equal(putCount(saving.client, 5), 1)
  const movedFocusHold = gate()
  saving.client.putPlans.push({ id: 2, hold: movedFocusHold })
  await pin(saving.page, 2).focus()
  await pin(saving.page, 2).press("Enter")
  await busy(saving.page, 2, false)
  const focusDestination = saving.page.getByRole("textbox", { name: "按渠道名称筛选", exact: true })
  await focusDestination.focus()
  movedFocusHold.release()
  await ready(saving.page, 2, true)
  assert.equal(await focusDestination.evaluate((element) => element === document.activeElement), true, "save completion never steals focus after the user moved to another control")
  await close(saving)
  console.log("PASS: held double-click PUT disables only its channel, exposes aria-busy, keeps color/order until ACK and respects user-moved focus")

  const failing = await open({ db: backend({ 5: false }), clock: true })
  const failureBorder = await card(failing.page, 5).evaluate((element) => getComputedStyle(element).borderColor)
  failing.client.putPlans.push({ id: 5, status: 500, error: "MOCK-ONLY pin save rejected" })
  const failedResponse = failing.page.waitForResponse((response) => isPinRequest(response.request(), 5))
  await pin(failing.page, 5).click()
  assert.equal((await failedResponse).status(), 500)
  await errorToast(failing.page, "MOCK-ONLY pin save rejected")
  await ready(failing.page, 5, false)
  await order(failing.page, defaultOrder, "failed PUT preserves order")
  assert.equal(await card(failing.page, 5).evaluate((element) => getComputedStyle(element).borderColor), failureBorder, "failed PUT preserves border")
  assert.equal(failing.db.pins.get(5), false)
  await noSuccessToast(failing.page)
  await failing.page.clock.runFor(31_000)
  await settle(failing.page)
  assert.equal(putCount(failing.client, 5), 1, "500 PUT is never retried by timers or global polling")
  await toggle(failing, 5)
  failing.client.putPlans.push({ id: 5, status: 500, error: "MOCK-ONLY unpin rejected" })
  const failedCancel = failing.page.waitForResponse((response) => isPinRequest(response.request(), 5))
  await pin(failing.page, 5, true).click()
  assert.equal((await failedCancel).status(), 500)
  await errorToast(failing.page, "MOCK-ONLY unpin rejected")
  await ready(failing.page, 5, true)
  await order(failing.page, [5, 8, 2, 1, 7, 6], "failed cancellation keeps the acknowledged pin priority")
  await amber(failing.page, 5, false)
  assert.equal(failing.db.pins.get(5), true, "failed cancellation keeps persisted true")
  await noSuccessToast(failing.page)
  await close(failing)

  const aborted = await open({ db: backend({ 5: false }), clock: true, configure: (client) => client.putPlans.push({ id: 5, abort: true }) })
  const failedNetwork = aborted.page.waitForEvent("requestfailed", (request) => isPinRequest(request, 5))
  await pin(aborted.page, 5).click()
  await failedNetwork
  await ready(aborted.page, 5, false)
  await errorToast(aborted.page)
  await noSuccessToast(aborted.page)
  await aborted.page.clock.runFor(31_000)
  await settle(aborted.page)
  await order(aborted.page, defaultOrder, "network failure retains the last acknowledged state")
  assert.equal(putCount(aborted.client, 5), 1, "network-aborted PUT is never automatically retried")
  assert.equal(aborted.db.pins.get(5), false)
  await noPinStorageWrites(aborted.page)
  await close(aborted)
  console.log("PASS: PUT 500/network abort preserve old border/order, expose an error toast, never fake success or auto-retry, and allow an explicit later click")

  const ackReadHold = gate()
  const delayedRead = await open({ db: backend({ 5: false }), clock: true })
  delayedRead.client.getPlans.push({ hold: ackReadHold })
  const delayedReadRequest = delayedRead.page.waitForRequest((request) => request.method() === "GET" && new URL(request.url()).pathname === "/api/channels")
  const delayedPinResponse = delayedRead.page.waitForResponse((response) => isPinRequest(response.request(), 5))
  await pin(delayedRead.page, 5).click()
  await delayedPinResponse
  await delayedReadRequest
  await busy(delayedRead.page, 5, true)
  await order(delayedRead.page, [5, 8, 2, 1, 7, 6], "ACK changes priority while its confirming GET is still pending")
  await amber(delayedRead.page, 5, false)
  assert.equal(delayedRead.db.pins.get(5), true)
  assert.equal(delayedRead.client.puts.length, 1, "pending post-ACK GET keeps the same channel protected from duplicate writes")
  ackReadHold.release()
  await ready(delayedRead.page, 5, true)
  await close(delayedRead)

  const oldReadHold = gate()
  const oldReadRace = await open({ db: backend({ 5: false }), clock: true })
  oldReadRace.client.getPlans.push({ hold: oldReadHold, capture: true })
  const oldReadRequest = oldReadRace.page.waitForRequest((request) => request.method() === "GET" && new URL(request.url()).pathname === "/api/channels")
  await oldReadRace.page.getByRole("button", { name: "刷新测试数据", exact: true }).click()
  const capturedRequest = await oldReadRequest
  const oldReadResponse = oldReadRace.page.waitForResponse((response) => response.request() === capturedRequest)
  await toggle(oldReadRace, 5)
  await order(oldReadRace.page, [5, 8, 2, 1, 7, 6])
  oldReadHold.release()
  await oldReadResponse
  await settle(oldReadRace.page)
  await order(oldReadRace.page, [5, 8, 2, 1, 7, 6], "a stale pre-save GET arriving after ACK cannot roll back its true")
  assert.equal(oldReadRace.client.puts.length, 1)
  await close(oldReadRace)
  console.log("PASS: ACK changes color/priority during a held confirmation GET; a late stale pre-save GET cannot overwrite the acknowledged value")

  const ackReadFailure = await open({ db: backend({ 5: false }), clock: true })
  ackReadFailure.client.getStatus = 500
  const readsBeforeACK = ackReadFailure.client.gets.length
  await toggle(ackReadFailure, 5)
  await order(ackReadFailure.page, [5, 8, 2, 1, 7, 6], "failed post-save GET cannot roll back an acknowledged true")
  await amber(ackReadFailure.page, 5, false)
  await refresh(ackReadFailure)
  await order(ackReadFailure.page, [5, 8, 2, 1, 7, 6], "further GET failures retain acknowledged pin and visible cards")
  assert.ok(ackReadFailure.client.gets.length > readsBeforeACK)
  assert.ok(ackReadFailure.client.gets.slice(readsBeforeACK).every((item) => item.status === 500))
  ackReadFailure.client.getStatus = 200
  await refresh(ackReadFailure)
  await toggle(ackReadFailure, 5, true)
  await close(ackReadFailure)
  console.log("PASS: failed post-ACK GETs preserve visible cards, acknowledged pin order and amber state until a later successful refresh")

  const authoritative = await open({ db: backend({ 5: true, 2: false }), stored: "[2,5,999]", clock: true })
  await order(authoritative.page, [5, 8, 2, 1, 7, 6], "existing server true/false override local pins")
  await authoritative.page.clock.runFor(31_000)
  await settle(authoritative.page)
  assert.equal(authoritative.client.puts.length, 0, "already configured true/false and unknown IDs are never migrated")
  assert.equal(authoritative.db.pins.get(2), false, "legacy local pin cannot resurrect explicit false")
  await close(authoritative)

  const coldReadFailure = await open({ stored: "[5]", clock: true, wait: false, configure: (client) => { client.getStatus = 500 } })
  const coldError = coldReadFailure.page.getByText("MOCK-ONLY channels refresh failed", { exact: true })
  await coldError.waitFor()
  await settle(coldReadFailure.page)
  assert.equal(coldReadFailure.client.puts.length, 0, "failed cold GET never authorizes migration")
  assert.equal(await legacyContains(coldReadFailure.page, 5), true, "failed cold GET preserves the legacy pin")
  coldReadFailure.client.getStatus = 200
  await refresh(coldReadFailure)
  await ready(coldReadFailure.page, 5, true)
  assert.deepEqual(coldReadFailure.client.puts.map(({ id, body }) => ({ id, body })), [{ id: 5, body: { pinned: true, only_if_unset: true } }], "a later successful GET can confirm null and authorize migration")
  await close(coldReadFailure)

  const firstRead = gate()
  const migration = await open({
    db: backend(), stored: '[5,5,6,6,"2",-1,0,1.5,null,999,9007199254740992]', clock: true, wait: false,
    configure: (client) => client.getPlans.push({ hold: firstRead }),
  })
  await settle(migration.page)
  assert.equal(migration.client.puts.length, 0, "migration waits for a successful GET confirming a null pin")
  firstRead.release()
  await ready(migration.page, 5, true)
  await ready(migration.page, 6, true)
  await order(migration.page, [5, 6, 8, 2, 1, 7], "only unique positive safe IDs matching backend null are migrated")
  assert.deepEqual(migration.client.puts.map(({ id, body }) => ({ id, body })), [
    { id: 5, body: { pinned: true, only_if_unset: true } },
    { id: 6, body: { pinned: true, only_if_unset: true } },
  ], "StrictMode migrates one conditional PUT per eligible ID")
  assert.equal(migration.db.pins.get(2), null, "numeric strings are not IDs")
  assert.equal(migration.db.pins.has(999), false, "deleted ID is not inserted by migration")
  await migration.page.reload()
  await ready(migration.page, 5, true)
  await ready(migration.page, 6, true)
  assert.equal(putCount(migration.client, 5), 1, "successful migration is not repeated on reload")
  assert.equal(putCount(migration.client, 6), 1, "per-ID dedup survives a multi-ID migration and reload")
  await close(migration)

  for (const stored of ["{not-json", '{"5":true}', '["5",0,-1,2.5,null,9007199254740992]']) {
    const malformed = await open({ stored, clock: true })
    await order(malformed.page, defaultOrder)
    assert.equal(malformed.client.puts.length, 0, "malformed/invalid legacy data never emits a migration write")
    await close(malformed)
  }
  const unavailable = await open({ blocked: true, clock: true })
  await order(unavailable.page, defaultOrder)
  await toggle(unavailable, 5)
  await order(unavailable.page, [5, 8, 2, 1, 7, 6], "unavailable legacy storage never blocks normal backend persistence")
  await close(unavailable)
  console.log("PASS: server true/false dominate legacy data; migration waits for GET, accepts only unique positive-safe existing null IDs once under StrictMode, and tolerates malformed/unavailable storage")

  const retry = await open({ stored: "[5,5]", clock: true, configure: (client) => client.putPlans.push({ id: 5, status: 500, error: "MOCK-ONLY migration failed" }) })
  await ready(retry.page, 5, false)
  await settle(retry.page)
  assert.equal(putCount(retry.client, 5), 1)
  assert.equal(retry.db.pins.get(5), null, "failed conditional migration does not commit")
  assert.equal(await legacyContains(retry.page, 5), true, "failed migration keeps legacy data for a future reload")
  await retry.page.clock.runFor(31_000)
  await settle(retry.page)
  assert.equal(putCount(retry.client, 5), 1, "failed migration does not automatically retry within the document")
  await retry.page.reload()
  await ready(retry.page, 5, true)
  assert.equal(putCount(retry.client, 5), 2, "reload can retry the retained legacy migration once")
  assert.ok(retry.client.puts.every(({ body }) => body.pinned === true && body.only_if_unset === true))
  await close(retry)
  console.log("PASS: failed legacy migration retains its local ID, does not retry on polling and retries once after reload")

  const shared = backend({ 5: false, 2: false })
  const holdA = gate(), holdB = gate()
  const concurrentA = await open({ db: shared, clock: true, configure: (client) => client.putPlans.push({ id: 5, hold: holdA }) })
  const concurrentB = await open({ db: shared, clock: true, configure: (client) => client.putPlans.push({ id: 2, hold: holdB }) })
  await pin(concurrentA.page, 5).click()
  await busy(concurrentA.page, 5, false)
  await pin(concurrentB.page, 2).click()
  await busy(concurrentB.page, 2, false)
  holdB.release()
  await ready(concurrentB.page, 2, true)
  holdA.release()
  await ready(concurrentA.page, 5, true)
  assert.equal(shared.pins.get(5), true)
  assert.equal(shared.pins.get(2), true, "different-ID writes never replace the whole pin collection")
  await refresh(concurrentA)
  await order(concurrentA.page, [2, 5, 8, 1, 7, 6], "manual global refresh accepts another browser's pin")
  const pollRead = concurrentB.page.waitForResponse((response) => response.request().method() === "GET" && new URL(response.url()).pathname === "/api/channels")
  await concurrentB.page.clock.runFor(30_000)
  await pollRead
  await order(concurrentB.page, [2, 5, 8, 1, 7, 6], "30-second RefreshProvider polling accepts another browser's pin")
  assert.equal(concurrentA.client.puts.length, 1)
  assert.equal(concurrentB.client.puts.length, 1, "polling only reads and never rewrites a pin collection")
  await close(concurrentA)
  await close(concurrentB)

  const sameDB = backend()
  const migrationHold = gate()
  const staleMigration = await open({ db: sameDB, stored: "[5]", clock: true, configure: (client) => client.putPlans.push({ id: 5, hold: migrationHold }) })
  await busy(staleMigration.page, 5, false)
  const explicit = await open({ db: sameDB, clock: true })
  await toggle(explicit, 5)
  await toggle(explicit, 5, true)
  assert.equal(sameDB.pins.get(5), false)
  migrationHold.release()
  await ready(staleMigration.page, 5, false)
  await order(staleMigration.page, defaultOrder, "late conditional ACK false cannot resurrect another browser's cancellation")
  assert.equal(sameDB.pins.get(5), false)
  assert.equal(staleMigration.client.puts[0].acknowledged, false, "conditional response reports the current persisted false")
  assert.deepEqual(staleMigration.client.puts[0].body, { pinned: true, only_if_unset: true })
  await staleMigration.page.reload()
  await ready(staleMigration.page, 5, false)
  assert.equal(staleMigration.client.puts.length, 1, "server false prevents migration replay after reload")
  await close(staleMigration)
  await close(explicit)
  console.log("PASS: concurrent browsers preserve different-ID writes; manual/30s global refresh reads changes, and a late conditional migration cannot resurrect an explicit cancellation")

  assert.deepEqual(unexpected, [], "all APIs are mocked; only exact per-channel pin PUTs are allowed")
  assert.deepEqual(runtimeErrors, [], "no browser runtime errors")
  assert.deepEqual(assetErrors, [], "isolated Vite assets load without failures")
  assert.ok(requests.some((item) => item.startsWith("PUT /api/channels/")), "backend pin persistence was exercised")
  assert.ok(requests.every((item) => item.startsWith("GET ") || /^PUT \/api\/channels\/[1-9]\d*\/pin$/.test(item)), "no notification, DELETE, upstream or unrelated writes")
  console.log("PASS: every API and pin write stayed inside the mock backend; no external/upstream/production/notification requests or browser errors")
} catch (error) {
  for (const { page, client, db } of scenarios.filter(({ page }) => !page.isClosed())) {
    console.error(`FAILED CLIENT: ${client.label}`)
    console.error(`FAILED MOCK DB: ${JSON.stringify([...db.pins])}`)
    console.error(`FAILED PUTS: ${JSON.stringify(client.puts)}`)
    console.error(`FAILED GETS: ${JSON.stringify(client.gets)}`)
    console.error(`FAILED PIN UI: ${JSON.stringify(await page.locator('button[aria-label*="置顶："]').evaluateAll((buttons) => buttons.map((button) => ({ label: button.getAttribute("aria-label"), pressed: button.getAttribute("aria-pressed"), busy: button.getAttribute("aria-busy"), disabled: button.disabled }))).catch(() => []))}`)
    console.error(`FAILED TOASTS: ${JSON.stringify(await page.locator("[data-sonner-toast]").allTextContents().catch(() => []))}`)
  }
  console.error(`FAILED RUNTIME ERRORS: ${JSON.stringify(runtimeErrors)}`)
  console.error(`FAILED ASSET ERRORS: ${JSON.stringify(assetErrors)}`)
  console.error(`FAILED UNEXPECTED REQUESTS: ${JSON.stringify(unexpected)}`)
  throw error
} finally {
  for (const held of [...pendingGates]) held.release()
  for (const context of contexts) await context.close()
  await browser?.close()
  await server.close()
}
