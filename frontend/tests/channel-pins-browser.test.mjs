// MOCK-ONLY channel pins: real ChannelCards under React StrictMode.
// Every API is mocked, Vite's backend proxy is disabled, external requests and
// all writes are rejected. No credentials, real notifications or upstream calls.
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
import { ChannelCards } from '/components/monitor/channel-cards.tsx'
import '/app/globals.css'
createRoot(document.getElementById('root')).render(<StrictMode><main style={{padding:16}}><p>MOCK-ONLY · 无真实上游</p><ChannelCards /></main></StrictMode>)
`
const unexpected = [], runtimeErrors = [], assetErrors = [], requests = []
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
    id, name, type: "newapi", site_url: `https://mock-channel-${id}.example.invalid/`, username: "mock-only",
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
async function order(page, expected, message) {
  await page.waitForFunction((expectedNames) => {
    const buttons = [...document.querySelectorAll('button[aria-label^="置顶："], button[aria-label^="取消置顶："]')]
    return JSON.stringify(buttons.map((button) => button.getAttribute("aria-label").replace(/^(取消)?置顶：/, ""))) === JSON.stringify(expectedNames)
  }, expected.map(name))
  const actual = await cards(page).evaluateAll((items) => items.map((item) => item.querySelector('a[target="_blank"]').textContent.trim()))
  assert.deepEqual(actual, expected.map(name), message)
}
async function saved(page, expected) {
  await page.waitForFunction(({ key, expected }) => JSON.stringify(JSON.parse(localStorage.getItem(key))) === JSON.stringify(expected), { key: pinKey, expected })
}
async function writes(page) { return page.evaluate(() => window.__pinWrites.length) }
async function toggle(page, id, pressed = false, keyboard = null) {
  const before = await writes(page)
  const button = pin(page, id, pressed)
  assert.equal(await button.getAttribute("aria-pressed"), String(pressed))
  if (keyboard) { await button.focus(); await button.press(keyboard) }
  else await button.click()
  await pin(page, id, !pressed).waitFor()
  await page.waitForFunction((before) => window.__pinWrites.length > before, before)
  assert.equal(await writes(page), before + 1, "StrictMode writes storage once per committed pin change")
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
let browser
async function open({ stored = null, blocked = false } = {}) {
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, locale: "zh-CN", serviceWorkers: "block" })
  await context.addInitScript(({ stored, pinKey, blocked }) => {
    if (stored !== null && localStorage.getItem(pinKey) === null) localStorage.setItem(pinKey, stored)
    window.__pinWrites = []
    const setItem = Storage.prototype.setItem
    Storage.prototype.setItem = function(key, value) {
      if (key === pinKey) {
        if (blocked) throw new DOMException("MOCK-ONLY storage unavailable", "QuotaExceededError")
        window.__pinWrites.push(value)
      }
      return setItem.call(this, key, value)
    }
  }, { stored, pinKey, blocked })
  await context.route("**/*", async (route) => {
    const request = route.request(), url = new URL(request.url())
    if (url.origin !== origin) { unexpected.push(`external ${request.method()} ${request.url()}`); return route.abort("blockedbyclient") }
    if (!url.pathname.startsWith("/api/") && url.pathname !== "/healthz") {
      if (request.method() === "GET") return route.continue()
      unexpected.push(`non-API write ${request.method()} ${url.pathname}`)
      return route.abort("blockedbyclient")
    }
    requests.push(`${request.method()} ${url.pathname}${url.search}`)
    if (request.method() !== "GET") {
      unexpected.push(`API write ${request.method()} ${url.pathname}`)
      return route.fulfill({ status: 501, json: { error: "MOCK-ONLY: no writes" } })
    }
    if (url.pathname === "/api/channels") return route.fulfill({ json: { data: channels } })
    if (url.pathname === "/api/channels/statistics") return route.fulfill({ json: { data: {
      range: "today", configuration_key: "mock-pins-only", range_start: now, range_end: now,
      updated_at: now, collection_started_at: now, interval_kind: "calendar", complete: true, stale: false, refreshing: false,
      metrics: [], summary: { consumption_amount: 0, cumulative_recharge_amount: 0, user_charge_amount: 0, excluded_user_charge_amount: 0, matched_account_count: 0, user_charge_complete: true, user_charge_breakdown: { channel_amount: 0, channel_complete: true, unlinked_amount: 0 } },
    } } })
    if (["/api/channels/latency-trends", "/api/captcha-configs"].includes(url.pathname) || /^\/api\/channels\/\d+\/rates$/.test(url.pathname)) return route.fulfill({ json: { data: [] } })
    unexpected.push(`${request.method()} ${url.pathname}${url.search}`)
    return route.fulfill({ status: 501, json: { error: "Unexpected mock endpoint" } })
  })
  const page = await context.newPage()
  page.setDefaultTimeout(12000)
  page.on("pageerror", (error) => runtimeErrors.push(error.message))
  page.on("response", (response) => {
    if (response.status() >= 400 && !new URL(response.url()).pathname.startsWith("/api/")) assetErrors.push(`${response.status()} ${response.url()}`)
  })
  await page.goto(`${origin}/__channel-pins-test__`)
  await page.getByRole("heading", { name: "渠道列表", exact: true }).waitFor()
  await pin(page, 8).waitFor()
  return { context, page }
}
try {
  await server.listen()
  browser = await chromium.launch({ headless: true })
  const { context, page } = await open()
  await order(page, defaultOrder, "default follows backend order")
  await toggle(page, 5)
  await order(page, [5, 8, 2, 1, 7, 6], "pin comes first before the default order")
  await toggle(page, 2)
  await order(page, [2, 5, 8, 1, 7, 6], "multiple pins preserve API order, regardless of click order")
  await saved(page, [5, 2])
  await chooseSort(page, "余额从高到低")
  await order(page, [2, 5, 7, 6, 8, 1], "pins precede balance descending, missing balance rows stay in source order")
  await chooseSort(page, "余额从低到高")
  await order(page, [5, 2, 6, 7, 8, 1], "pins precede balance ascending, missing balances remain last")
  await toggle(page, 2, true)
  await order(page, [5, 6, 7, 2, 8, 1], "unpin restores the underlying balance order")
  await toggle(page, 5, true)
  await order(page, ascOrder, "all unpinned preserves the original balance comparator")
  await chooseSort(page, "余额从高到低")
  await order(page, descOrder, "both missing balances retain source order under descending sort")
  await chooseSort(page, "默认（倍率变动）")
  await order(page, defaultOrder)
  console.log("PASS: default/ascending/descending sorts prioritize pins stably; unpin restores each original order and missing balances never reorder by name")

  await toggle(page, 6, false, "Enter")
  assert.ok(await pin(page, 6, true).evaluate((element) => element === document.activeElement), "keyboard focus survives card reordering")
  assert.ok(await pin(page, 6, true).evaluate((element) => getComputedStyle(element).boxShadow !== "none"), "keyboard pin has a visible focus ring")
  await toggle(page, 6, true, "Space")
  await toggle(page, 5)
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
  await toggle(page, 9)
  await page.getByRole("combobox", { name: "渠道监控状态筛选", exact: true }).click()
  await page.getByRole("option", { name: "全部状态", exact: true }).click()
  await order(page, [5, 9, 8, 2, 1, 7, 6], "paused pins work when included by the filter")
  await toggle(page, 9, true)
  await page.getByRole("combobox", { name: "渠道监控状态筛选", exact: true }).click()
  await page.getByRole("option", { name: "监控中", exact: true }).click()
  await order(page, [5, 8, 2, 1, 7, 6])
  console.log("PASS: Enter/Space toggle accessible aria-pressed buttons with retained focus; name/group/remark/status filters all preserve priority without leaking filtered pins")

  await chooseSort(page, "余额从高到低")
  await saved(page, [5])
  await page.reload()
  await order(page, [5, 2, 7, 6, 8, 1], "reload restores both saved pins and balance sort")
  assert.equal(await pin(page, 5, true).getAttribute("aria-pressed"), "true")
  assert.equal(await page.evaluate((key) => localStorage.getItem(key), sortKey), "balance_desc")
  assert.deepEqual(await page.evaluate(() => window.__pinWrites), ["[5]"], "StrictMode hydration never overwrites saved pins with an empty set")
  await toggle(page, 5, true)
  await order(page, descOrder)
  await toggle(page, 5)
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
  await toggle(page, 5, true, "Enter")
  assert.equal(await card(page, 5).evaluate((element) => getComputedStyle(element).borderColor), await card(page, 8).evaluate((element) => getComputedStyle(element).borderColor), "unpin removes amber border in dark mode")
  await toggle(page, 5, false, "Space")
  await amber(page, 5, true)
  await noOverflow(page, 320)
  await context.close()
  console.log("PASS: reload preserves pins and sort without empty StrictMode writes; 390/360/320px light/dark borders render amber, unpin removes amber and mobile pin targets remain 44px")

  const malformed = await open({ stored: "{not-json" })
  await order(malformed.page, defaultOrder)
  await saved(malformed.page, [])
  await malformed.context.close()
  const sanitized = await open({ stored: '[5,5,"2",-1,0,1.5,null,999]' })
  await order(sanitized.page, [5, 8, 2, 1, 7, 6], "invalid and deleted IDs never reorder unrelated channels")
  await saved(sanitized.page, [5, 999])
  await sanitized.context.close()
  const unavailable = await open({ blocked: true })
  await order(unavailable.page, defaultOrder)
  await pin(unavailable.page, 5).click()
  await order(unavailable.page, [5, 8, 2, 1, 7, 6], "storage failures retain in-session pin functionality")
  await unavailable.context.close()
  assert.deepEqual(unexpected, [])
  assert.deepEqual(runtimeErrors, [])
  assert.deepEqual(assetErrors, [])
  assert.ok(requests.every((item) => item.startsWith("GET ")), "pins never write API data")
  console.log("PASS: malformed/invalid/unavailable storage is tolerated; every request was mock-only GET with no external requests or browser errors")
} finally {
  await browser?.close()
  await server.close()
}
