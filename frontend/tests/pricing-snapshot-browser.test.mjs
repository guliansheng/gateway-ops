// MOCK ONLY: isolated real pricing page, all APIs intercepted, no real upstream calls or writes.
import assert from "node:assert/strict"
import { createRequire } from "node:module"
import { dirname, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const { chromium } = await import(process.env.PLAYWRIGHT_MODULE_PATH
  ? pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH).href
  : pathToFileURL(requireProject.resolve("playwright")).href)
const entryID = "\0pricing-snapshot-test-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><div id="root"></div><script type="module" src="/__pricing-snapshot-entry.tsx"></script></body></html>'
const entry = `
import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { BrowserRouter, Link, Route, Routes } from 'react-router-dom'
import PublicModelPricingPage from '/app/public-model-pricing-page.tsx'
import '/app/globals.css'
createRoot(document.getElementById('root')).render(<StrictMode><BrowserRouter><div style={{padding:16}}><p>MOCK ONLY</p><nav><Link to="/public/model-pricing/1">模拟站一</Link> <Link to="/public/model-pricing/2">模拟站二</Link> <Link to="/public/model-pricing/3">模拟冷站</Link></nav><Routes><Route path="/public/model-pricing/:stationID" element={<PublicModelPricingPage />} /></Routes></div></BrowserRouter></StrictMode>)
`
const port = Number(process.env.PRICING_SNAPSHOT_TEST_PORT || 3067)
const base = `http://127.0.0.1:${port}`
const server = await createServer({
  root, configFile: `${root}/vite.config.ts`,
  server: { host: "127.0.0.1", port, strictPort: true, proxy: {}, watch: null },
  plugins: [{
    name: "isolated-pricing-snapshot-test", enforce: "pre",
    configResolved(config) { config.server.proxy = {}; config.server.watch = null },
    resolveId(id) { if (id === "/__pricing-snapshot-entry.tsx") return entryID },
    async load(id) { if (id === entryID) return (await transformWithEsbuild(entry, "pricing-snapshot-entry.tsx", { loader: "tsx", jsx: "automatic" })).code },
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        if (!req.url?.startsWith("/public/model-pricing/")) return next()
        res.setHeader("Content-Type", "text/html")
        res.end(await server.transformIndexHtml(req.url, html))
      })
    },
  }],
})
const cacheKey = (stationID) => `gatewayops:model-pricing:v8:${stationID}`
const snapshot = (stationID, model, updatedAt, price = 1.5e-6) => ({
  station_id: stationID, station_name: `模拟站${stationID}`, updated_at: updatedAt,
  currency: "USD", data_complete: true, refreshing: false, stale: false, public_groups_authoritative: true,
  public_groups: [{ id: stationID * 10, name: "模拟公开分组", rate_multiplier: 2, updated_at: updatedAt, stale: false }],
  items: [{ model, company: "OpenAI", channel_id: 1, channel_name: "模拟渠道", station_id: stationID, station_name: `模拟站${stationID}`, billing_mode: "token", price_source: "channel_override", input_price: price, output_price: 4.5e-6, groups: ["模拟公开分组"] }],
  summary: { models: 1, companies: 1, channels: 1, companies_list: ["OpenAI"], platforms: [], billing_modes: ["token"] },
})
const old = snapshot(1, "mock-persisted-model", "2024-01-01T10:11:12Z")
const fresh = snapshot(1, "mock-fresh-model", "2026-12-04T10:11:12Z")
const newest = snapshot(1, "mock-updated-model", "2026-12-04T10:12:12Z", 3e-6)
const second = snapshot(2, "mock-station-two-model", "2026-12-04T10:13:12Z")
const cold = (stationID) => ({ ...snapshot(stationID, "", "0001-01-01T00:00:00Z"), items: [], summary: { ...old.summary, models: 0 }, data_complete: false, refreshing: true, warnings: ["模拟分组暂未采集"] })
const groupHistory = {
  ...snapshot(1, "mock-public-shared", "2026-12-04T10:14:12Z"),
  public_groups: [
    { id: 11, name: "公开组A", rate_multiplier: 2, updated_at: "2026-12-04T10:14:12Z" },
    { id: 12, name: "公开组B", rate_multiplier: 3, updated_at: "2026-12-04T10:14:12Z" },
  ],
  items: [
    { ...newest.items[0], model: "mock-public-only-a", company: "OpenAI", platform: "openai", groups: ["公开组A"] },
    { ...newest.items[0], model: "mock-public-only-b", company: "Google", platform: "google", channel_id: 2, groups: ["公开组B"] },
    { ...newest.items[0], model: "mock-public-shared", company: "Google", platform: "google", channel_id: 2, input_price: 1.5e-6, groups: ["公开组A", "公开组B"] },
  ],
  summary: { models: 3, companies: 2, channels: 2, companies_list: ["Google", "OpenAI"], platforms: ["google", "openai"], billing_modes: ["token"] },
}
const groupCold = (names) => ({
  ...cold(1), updated_at: "", public_groups: groupHistory.public_groups.filter((group) => names.includes(group.name)).map((group) => ({ ...group, rate_multiplier: 99, updated_at: "" })),
})
const errors = [], unexpected = [], requests = []
let mode = "cold"
let malformed = null
let visibilityResponse = groupHistory
let pending = null
let heldStarted = null
const nextHeldRead = () => new Promise((resolve) => { heldStarted = resolve })
let browser
const settle = async (page) => {
  await page.getByRole("button", { name: "刷新模型价格", exact: true }).waitFor()
  await page.waitForFunction(() => !document.querySelector('button[aria-label="刷新模型价格"]')?.disabled)
}
const modelVisible = async (page, model) => page.getByRole("heading", { name: model, exact: true }).waitFor()
const displayedAt = (page) => page.locator("[data-public-page-header] time").getAttribute("datetime")
const setHidden = async (page, hidden) => page.evaluate((value) => {
  window.__mockHidden = value
  document.dispatchEvent(new Event("visibilitychange"))
}, hidden)
try {
  await server.listen()
  browser = await chromium.launch({ headless: true })
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, serviceWorkers: "block" })
  await context.addInitScript(({ old, key }) => {
    window.__mockHidden = false
    Object.defineProperty(document, "hidden", { configurable: true, get: () => window.__mockHidden })
    if (!localStorage.getItem(key)) localStorage.setItem(key, JSON.stringify({ at: 0, data: old }))
  }, { old, key: cacheKey(1) })
  await context.route("**/*", async (route) => {
    const url = new URL(route.request().url())
    if (url.origin === base) return route.continue()
    unexpected.push(`external ${route.request().method()} ${url.origin}${url.pathname}`)
    return route.abort("blockedbyclient")
  })
  await context.route("**/api/**", async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    requests.push(`${request.method()} ${url.pathname}`)
    const match = url.pathname.match(/^\/api\/public\/relay-stations\/(\d+)\/model-pricing$/)
    if (request.method() !== "GET" || !match) {
      unexpected.push(`${request.method()} ${url.pathname}`)
      return route.fulfill({ status: 501, json: { error: "Unexpected request in MOCK ONLY test" } })
    }
    const stationID = Number(match[1])
    if (stationID === 2) return route.fulfill({ json: { data: second } })
    if (stationID === 3) return route.fulfill({ json: { data: cold(3) } })
    if (mode === "hold") {
      const value = await new Promise((resolve) => { pending = resolve; heldStarted?.(); heldStarted = null })
      return route.fulfill({ json: { data: value } }).catch(() => {})
    }
    if (mode === "failure") return route.fulfill({ status: 503, json: { error: "模拟读取失败" } })
    if (mode === "malformed") return route.fulfill({ json: { data: malformed } })
    if (mode === "visibility") return route.fulfill({ json: { data: visibilityResponse } })
    return route.fulfill({ json: { data: mode === "cold" ? cold(1) : mode === "newest" ? newest : fresh } })
  })
  const page = await context.newPage()
  page.on("pageerror", (error) => errors.push(error.message))
  await page.goto(`${base}/public/model-pricing/1`)
  await modelVisible(page, old.items[0].model)
  await settle(page)
  assert.equal(requests.length, 1, "StrictMode setup sends one local snapshot read")
  assert.equal(await displayedAt(page), old.updated_at)
  assert.equal(await page.getByRole("alert").count(), 0)
  assert.equal(await page.getByText("部分分组价格暂未读取完整", { exact: true }).count(), 0)
  assert.equal(await page.evaluate((key) => JSON.parse(localStorage.getItem(key)).data.updated_at, cacheKey(1)), old.updated_at)
  console.log("PASS: an old v8 saved sample survives a cold response without changing its prices or collection time; no warning strip")

  // Pause browser time only after the page has loaded; network responses remain real mocked HTTP.
  await page.clock.install()
  await page.clock.pauseAt(new Date())
  // Start one manual read so its completion schedules the poll on the controlled clock.
  mode = "hold"
  const beforeHeld = requests.length
  const firstHeld = nextHeldRead()
  await page.getByRole("button", { name: "刷新模型价格", exact: true }).click()
  await firstHeld
  await page.waitForFunction(() => document.querySelector('button[aria-label="刷新模型价格"]')?.disabled)
  await setHidden(page, true)
  await setHidden(page, false)
  await setHidden(page, false)
  assert.equal(requests.length, beforeHeld + 1, "foreground/manual checks join the in-flight request")
  assert.equal(await page.getByRole("button", { name: "刷新模型价格" }).locator(".animate-spin").count(), 0)
  await page.clock.runFor(14000)
  assert.equal(requests.length, beforeHeld + 1, "no polling while the prior request is running")
  const release = pending; pending = null; release(fresh)
  await modelVisible(page, fresh.items[0].model)
  await settle(page)
  assert.equal(await displayedAt(page), fresh.updated_at)
  const afterHeld = requests.length
  mode = "newest"
  await page.clock.runFor(29999)
  assert.equal(requests.length, afterHeld, "a full 30 second quiet interval starts after completion")
  await page.clock.runFor(1)
  await modelVisible(page, newest.items[0].model)
  await settle(page)
  assert.equal(requests.length, afterHeld + 1)
  assert.equal(await displayedAt(page), newest.updated_at)
  assert.match(await page.getByRole("table", { name: `${newest.items[0].model}公开分组价格`, exact: true }).innerText(), /\$6/)
  console.log("PASS: manual and foreground checks do not duplicate or abort a running read; newer prices automatically replace after 30 seconds from completion")

  mode = "failure"
  const beforeHidden = requests.length
  await setHidden(page, true)
  await page.clock.runFor(90000)
  assert.equal(requests.length, beforeHidden, "hidden pages do not poll")
  await setHidden(page, false)
  await settle(page)
  assert.equal(requests.length, beforeHidden + 1, "visible pages immediately check the local snapshot")
  await modelVisible(page, newest.items[0].model)
  assert.equal(await displayedAt(page), newest.updated_at)
  assert.equal(await page.getByRole("alert").count(), 0, "automatic errors remain silent")
  mode = "cold"
  await page.clock.runFor(30000)
  await settle(page)
  await modelVisible(page, newest.items[0].model)
  assert.equal(await displayedAt(page), newest.updated_at)
  assert.equal(await page.evaluate((key) => JSON.parse(localStorage.getItem(key)).data.updated_at, cacheKey(1)), newest.updated_at)
  console.log("PASS: hiding pauses reads, foreground resumes immediately, and automatic failures/cold replies retain the original displayed and saved time")

  const savedBeforeMalformed = await page.evaluate((key) => localStorage.getItem(key), cacheKey(1))
  const invalidCases = [
    { ...newest, station_id: 2, updated_at: "2026-12-04T10:14:12Z" },
    { ...newest, updated_at: "2026-12-04T10:14:12Z", items: [{ ...newest.items[0], provider: 123 }] },
    { ...newest, updated_at: "2026-12-04T10:14:12Z", items: [{ ...newest.items[0], billing_model: {} }] },
    { ...newest, updated_at: "2026-12-04T10:14:12Z", items: [{ ...newest.items[0], input_price: "free" }] },
    { ...newest, updated_at: "2026-12-04T10:14:12Z", public_groups: [{ name: "模拟公开分组", rate_multiplier: -1 }] },
    { ...newest, updated_at: "2026-12-04T10:14:12Z", public_groups_authoritative: "true" },
  ]
  mode = "malformed"
  for (const invalid of invalidCases) {
    malformed = invalid
    const beforeInvalid = requests.length
    await page.clock.runFor(30000)
    await settle(page)
    assert.equal(requests.length, beforeInvalid + 1)
    await modelVisible(page, newest.items[0].model)
    assert.equal(await displayedAt(page), newest.updated_at)
    assert.equal(await page.getByRole("alert").count(), 0)
    assert.equal(await page.evaluate((key) => localStorage.getItem(key), cacheKey(1)), savedBeforeMalformed, "invalid replies never replace the exact saved snapshot")
    assert.match(await page.getByRole("table", { name: `${newest.items[0].model}公开分组价格`, exact: true }).innerText(), /\$6/)
  }
  await page.getByRole("textbox", { name: "搜索模型", exact: true }).fill(newest.items[0].model)
  await modelVisible(page, newest.items[0].model)
  await page.getByRole("button", { name: "清除筛选", exact: true }).click()
  console.log("PASS: wrong-station/malformed text, prices and multipliers preserve the exact saved snapshot and remain searchable without runtime errors")

  mode = "failure"
  await page.getByRole("button", { name: "刷新模型价格", exact: true }).click()
  await page.getByRole("alert").filter({ hasText: "模拟读取失败" }).waitFor()
  assert.equal(await displayedAt(page), newest.updated_at)
  mode = "newest"
  await page.getByRole("button", { name: "重试", exact: true }).click()
  await settle(page)
  assert.equal(await page.getByRole("alert").count(), 0)
  console.log("PASS: manual failure keeps the same sample and exposes a working explicit retry")

  mode = "hold"
  const switchedHeld = nextHeldRead()
  await page.getByRole("button", { name: "刷新模型价格", exact: true }).click()
  await switchedHeld
  await page.getByRole("link", { name: "模拟站二", exact: true }).click()
  await modelVisible(page, second.items[0].model)
  await settle(page)
  const abandoned = pending; pending = null; abandoned(snapshot(1, "mock-abandoned-model", "2026-12-04T10:14:12Z"))
  await page.clock.runFor(1)
  assert.equal(await page.getByRole("heading", { name: "mock-abandoned-model", exact: true }).count(), 0)
  assert.equal(await page.getByRole("heading", { name: newest.items[0].model, exact: true }).count(), 0)
  assert.equal(await displayedAt(page), second.updated_at)
  mode = "cold"
  await page.getByRole("link", { name: "模拟站一", exact: true }).click()
  await modelVisible(page, newest.items[0].model)
  await settle(page)
  assert.equal(await displayedAt(page), newest.updated_at)
  await page.reload()
  await modelVisible(page, newest.items[0].model)
  await settle(page)
  assert.equal(await displayedAt(page), newest.updated_at)
  console.log("PASS: station changes isolate and cancel old reads; returning and reloading restore the correct station's saved sample")

  for (const width of [390, 360, 320]) {
    await page.setViewportSize({ width, height: 844 })
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth + 1), `${width}px layout must not overflow horizontally`)
    await modelVisible(page, newest.items[0].model)
  }
  await page.getByRole("link", { name: "模拟冷站", exact: true }).click()
  await page.getByRole("heading", { name: "暂无公开模型", exact: true }).waitFor()
  await settle(page)
  assert.equal(await displayedAt(page), null, "Go zero time never masquerades as a displayed collection time")
  assert.match(await page.locator("[data-public-page-header] time").innerText(), /—/)
  assert.equal(await page.evaluate((key) => localStorage.getItem(key), cacheKey(3)), null, "cold results are never persisted")
  assert.equal(await page.getByRole("alert").count(), 0)
  console.log("PASS: 390/360/320px mobile layout has no horizontal overflow; a history-free cold station shows no fabricated timestamp")

  // Current public membership is authoritative even when prices are still cold.
  mode = "visibility"
  await page.getByRole("link", { name: "模拟站一", exact: true }).click()
  await modelVisible(page, "mock-public-only-a")
  await modelVisible(page, "mock-public-only-b")
  await settle(page)
  const sharedTable = page.getByRole("table", { name: "mock-public-shared公开分组价格", exact: true })
  const bothGroupsBeforeCold = await sharedTable.innerText()
  assert.match(bothGroupsBeforeCold, /公开组A/)
  assert.match(bothGroupsBeforeCold, /公开组B/)
  assert.match(bothGroupsBeforeCold, /\$4\.5/)
  assert.equal(await displayedAt(page), groupHistory.updated_at)

  visibilityResponse = groupCold(["公开组A", "公开组B"])
  await page.getByRole("button", { name: "刷新模型价格", exact: true }).click()
  await settle(page)
  assert.equal(await sharedTable.innerText(), bothGroupsBeforeCold, "unchanged cold groups preserve their exact historical rows and multipliers")
  assert.equal(await displayedAt(page), groupHistory.updated_at)
  const readStoredHistory = () => page.evaluate((key) => JSON.parse(localStorage.getItem(key)).data, cacheKey(1))
  const unchangedHistory = await readStoredHistory()
  assert.deepEqual(unchangedHistory.items, groupHistory.items)
  assert.deepEqual(unchangedHistory.summary, groupHistory.summary)

  for (const updated_at of ["", "0001-01-01T00:00:00Z", "2023-01-01T00:00:00Z"]) {
    for (const public_groups_authoritative of [false, undefined]) {
      for (const public_groups of [[], undefined]) {
        visibilityResponse = { ...groupCold([]), updated_at, public_groups, public_groups_authoritative }
        await page.getByRole("button", { name: "刷新模型价格", exact: true }).click()
        await settle(page)
        await modelVisible(page, "mock-public-only-a")
        await modelVisible(page, "mock-public-only-b")
        assert.equal(await sharedTable.innerText(), bothGroupsBeforeCold, "unknown group metadata cannot remove or reprice either historical group")
        assert.equal(await displayedAt(page), groupHistory.updated_at)
        const unknownHistory = await readStoredHistory()
        assert.deepEqual(unknownHistory.items, groupHistory.items)
        assert.deepEqual(unknownHistory.public_groups, unchangedHistory.public_groups)
        assert.deepEqual(unknownHistory.summary, groupHistory.summary)
        assert.equal(unknownHistory.updated_at, groupHistory.updated_at)
      }
    }
  }
  await page.reload()
  await modelVisible(page, "mock-public-only-a")
  await modelVisible(page, "mock-public-only-b")
  await settle(page)
  assert.equal(await sharedTable.innerText(), bothGroupsBeforeCold, "unknown visibility preserves saved group prices across reloads")
  assert.equal(await displayedAt(page), groupHistory.updated_at)
  console.log("PASS: false/missing authority with missing/empty groups on cold or older replies keeps both cached groups, exact prices, summary and original sample time across reloads")

  visibilityResponse = groupCold(["公开组B"])
  await page.getByRole("button", { name: "刷新模型价格", exact: true }).click()
  await settle(page)
  await modelVisible(page, "mock-public-only-b")
  assert.equal(await page.getByRole("heading", { name: "mock-public-only-a", exact: true }).count(), 0)
  assert.equal(await page.getByText("公开组A", { exact: true }).count(), 0, "hidden A disappears from every group filter and price table")
  assert.doesNotMatch(await sharedTable.innerText(), /公开组A/)
  assert.match(await sharedTable.innerText(), /公开组B/)
  assert.match(await sharedTable.innerText(), /\$4\.5/, "retained B keeps its old multiplier 3, not the cold multiplier 99")
  assert.equal(await displayedAt(page), groupHistory.updated_at)
  const onlyB = await readStoredHistory()
  assert.deepEqual(onlyB.public_groups.map((group) => group.name), ["公开组B"])
  assert.equal(onlyB.public_groups[0].rate_multiplier, 3)
  assert.deepEqual(onlyB.items.map((item) => [item.model, item.groups]), [["mock-public-only-b", ["公开组B"]], ["mock-public-shared", ["公开组B"]]])
  assert.deepEqual(onlyB.summary, { models: 2, companies: 1, channels: 1, companies_list: ["Google"], platforms: ["google"], billing_modes: ["token"] })
  await page.reload()
  await modelVisible(page, "mock-public-only-b")
  await settle(page)
  assert.equal(await page.getByText("公开组A", { exact: true }).count(), 0, "reload cannot resurrect private A from saved history")
  assert.equal(await displayedAt(page), groupHistory.updated_at)

  visibilityResponse = groupCold([])
  await page.getByRole("button", { name: "刷新模型价格", exact: true }).click()
  await settle(page)
  await page.getByRole("heading", { name: "暂无公开模型", exact: true }).waitFor()
  assert.equal(await page.getByRole("table").count(), 0)
  for (const name of ["公开组A", "公开组B"]) assert.equal(await page.getByText(name, { exact: true }).count(), 0)
  const noGroups = await readStoredHistory()
  assert.equal(noGroups.public_groups_authoritative, true)
  assert.deepEqual(noGroups.public_groups, [])
  assert.deepEqual(noGroups.items, [])
  assert.deepEqual(noGroups.summary, { models: 0, companies: 0, channels: 0, companies_list: [], platforms: [], billing_modes: [] })
  assert.equal(noGroups.updated_at, groupHistory.updated_at, "filtering never fabricates a fresh collection time")
  await page.reload()
  await settle(page)
  await page.getByRole("heading", { name: "暂无公开模型", exact: true }).waitFor()
  assert.equal(await page.getByRole("table").count(), 0, "reload cannot restore any row after the public set becomes empty")
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth + 1), "filtered cold history still fits mobile")
  assert.deepEqual(unexpected, [])
  assert.deepEqual(errors, [])
  console.log("PASS: unchanged cold A/B keeps old prices; cold B-only drops A and rebuilds summary/cache without repricing B; empty public groups hide all history across reloads; no unexpected APIs or browser errors")
} finally {
  if (pending) { pending(cold(1)); pending = null }
  await browser?.close()
  await server.close()
}
