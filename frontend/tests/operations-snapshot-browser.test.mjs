// MOCK-ONLY: real cost page + shared consumers. Isolated Vite has no backend
// proxy or file watcher; every API is fulfilled below and external traffic is blocked.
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
const port = Number(process.env.OPERATIONS_SNAPSHOT_TEST_PORT || 3073)
const origin = `http://127.0.0.1:${port}`
const entryID = "\0operations-snapshot-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>MOCK-ONLY 成本统计快照</title></head><body><div id="root"></div><script type="module" src="/__operations-snapshot-entry.tsx"></script></body></html>'
const entry = `
import { StrictMode, useState } from 'react'
import { createRoot } from 'react-dom/client'
import OperationsCostsPage from '/app/operations-costs-page.tsx'
import { useOperationSummary } from '/lib/queries.ts'
import { RefreshProvider, useTriggerRefresh } from '/lib/refresh-context.tsx'
import '/app/globals.css'
function Observer() {
  const query = useOperationSummary('today')
  return <output data-testid="observer">{JSON.stringify({data:query.data, reading:query.reading, error:query.error})}</output>
}
function Harness() {
  const [mounted, setMounted] = useState(true)
  const refresh = useTriggerRefresh()
  return <main style={{padding:16}}><p>MOCK-ONLY · 成本统计快照验收</p><button onClick={refresh}>测试失效</button><button onClick={()=>setMounted(!mounted)}>切换成本挂载</button>{mounted ? <section aria-label="成本验收"><OperationsCostsPage /></section> : null}<div hidden>{mounted ? <><Observer/><Observer/></> : null}</div></main>
}
createRoot(document.getElementById('root')).render(<StrictMode><RefreshProvider><Harness /></RefreshProvider></StrictMode>)
`
const unexpected = [], errors = []
const cacheDir = await mkdtemp(resolve(tmpdir(), "gateway-ops-operations-snapshot-vite-"))
const server = await createServer({
  root, configFile: `${root}/vite.config.ts`, cacheDir: resolve(cacheDir, "node_modules/.vite"),
  server: { host: "127.0.0.1", port, strictPort: true, watch: null },
  plugins: [{
    name: "isolated-operations-snapshot", enforce: "pre",
    config(config) { config.server ??= {}; config.server.proxy = {}; config.server.watch = null; config.server.hmr = false },
    resolveId(id) { if (id === "/__operations-snapshot-entry.tsx") return entryID },
    async load(id) { if (id === entryID) return (await transformWithEsbuild(entry, "operations-snapshot-entry.tsx", { loader: "tsx", jsx: "automatic" })).code },
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        if (/^\/(?:api(?:\/|$)|healthz(?:[?\/]|$))/.test(req.url ?? "")) {
          unexpected.push(`server API access: ${req.method} ${req.url}`)
          res.statusCode = 501; res.end("MOCK-ONLY: backend disabled"); return
        }
        if (req.url !== "/__operations-snapshot-test__") return next()
        res.setHeader("Content-Type", "text/html")
        res.end(await server.transformIndexHtml(req.url, html))
      })
    },
  }],
})
assert.deepEqual(server.config.server.proxy, {})
assert.equal(server.config.server.watch, null)
const now = Date.parse("2026-12-06T12:00:00Z")
const stamp = new Date(now).toISOString()
const ranges = ["today", "yesterday", "24h", "7d", "30d", "all"]
const labels = ["今天", "昨天", "24小时", "7 天", "30 天", "全部"]
const pool = { total_count: 0, ready_count: 0, deployed_count: 0, disabled_count: 0, unlinked_count: 0, purchase_cost: 0, active_purchase_cost: 0, expected_quota: 0 }
function snapshot(range, amount = 150, patch = {}) {
  return {
    range, configuration_key: "a".repeat(64), display_configuration_key: "b".repeat(64),
    range_start: "2026-12-06T00:00:00Z", range_end: stamp, updated_at: "2026-12-06T12:00:04Z", source_updated_at: "2026-12-06T11:59:58Z",
    interval_kind: range === "24h" ? "closed_24h" : "calendar", complete: true, display_complete: true, stale: false, refreshing: false,
    ledger: { income_amount: amount, expense_amount: 100, net_amount: amount - 100, account_purchase_amount: 40, upstream_recharge_amount: 60, relay_revenue_amount: amount - 25, entry_count: 2 },
    breakdown: [], local_pool: pool, ...patch,
  }
}
function cold(range) { return snapshot(range, 0, { complete: false, display_complete: false, updated_at: undefined, source_updated_at: undefined, refreshing: true }) }
function deferred() { let resolve; const promise = new Promise((a) => { resolve = a }); return { promise, resolve } }
const state = {
  replies: Object.fromEntries(ranges.map((range) => [range, cold(range)])), reads: [], writes: [], active: 0, maxActive: 0, held: null,
  entries: [{ id: 1, direction: "income", category: "other_income", amount: 25, currency: "CNY", description: "MOCK-ONLY 关联收入", source: "manual", channel_id: 1, channel_name: "模拟渠道", relay_station_id: 9, relay_station_name: "模拟中转站", occurred_at: stamp, created_at: stamp, updated_at: stamp }],
}
async function mockAPI(route) {
  const request = route.request(), url = new URL(request.url()), method = request.method()
  const send = (data) => route.fulfill({ json: { data } })
  if (method === "GET") {
    if (url.pathname === "/api/operations/summary") {
      const range = url.searchParams.get("range")
      assert.ok(ranges.includes(range), `explicit supported range: ${range}`)
      state.reads.push(range); state.active++; state.maxActive = Math.max(state.maxActive, state.active)
      const reply = structuredClone(state.replies[range]), held = state.held
      try {
        if (held && held.range === range) await held.promise
        if (reply.failure) return await route.fulfill({ status: 503, json: { error: "MOCK-ONLY: snapshot unavailable" } })
        return await send(reply)
      } finally { state.active-- }
    }
    if (url.pathname === "/api/operations/ledger") {
      const direction = url.searchParams.get("direction"), category = url.searchParams.get("category")
      return send(state.entries.filter((row) => (!direction || row.direction === direction) && (!category || row.category === category)))
    }
    if (url.pathname === "/api/channels") return send([{ id: 1, name: "模拟渠道", accounts: [] }])
    if (url.pathname === "/api/relay-stations") return send([{ id: 9, name: "模拟中转站" }])
  }
  if (url.pathname === "/api/operations/ledger" && method === "POST") {
    const body = request.postDataJSON()
    state.writes.push({ method, body }); state.entries.push({ ...state.entries[0], ...body, id: 2 })
    return send({ ...body, id: 2 })
  }
  if (/^\/api\/operations\/ledger\/\d+$/.test(url.pathname) && ["PUT", "DELETE"].includes(method)) {
    const id = Number(url.pathname.split("/").at(-1)), body = method === "PUT" ? request.postDataJSON() : null
    state.writes.push({ method, body, id })
    state.entries = body ? state.entries.map((row) => row.id === id ? { ...row, ...body } : row) : state.entries.filter((row) => row.id !== id)
    return send(body ?? { deleted: true })
  }
  unexpected.push(`${method} ${url.pathname}${url.search}`)
  return route.fulfill({ status: 501, json: { error: "MOCK-ONLY: unexpected request" } })
}
let browser, context, page
const reads = (range = "today") => state.reads.filter((value) => value === range).length
const scope = () => page.getByRole("region", { name: "成本验收", exact: true })
const cards = () => scope().locator('[aria-label="成本统计快照"]')
const money = (label) => cards().locator('[data-slot="card"]').filter({ has: page.getByText(label, { exact: true }) }).locator("p").nth(1)
async function settle() { await page.clock.runFor(150) }
async function refresh() { await scope().getByRole("button", { name: "刷新", exact: true }).click(); await settle() }
async function assertCapture(amount, time = "2026-12-06T12:00:04Z") {
  await page.waitForFunction(({ amount }) => {
    const box = document.querySelector('[aria-label="成本统计快照"]')
    return box?.textContent?.includes(`¥${amount.toLocaleString('zh-CN', { minimumFractionDigits:2, maximumFractionDigits:2 })}`)
  }, { amount })
  assert.equal(await money("总收入").innerText(), `¥${amount.toLocaleString("zh-CN", { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`)
  assert.equal(await money("支出").innerText(), "¥100.00")
  assert.equal(await cards().locator("time").getAttribute("datetime"), time)
  assert.equal(await scope().getByText(/汇总读取失败|采集中|刷新中|统计失败/).count(), 0)
}
async function visibility(hidden) {
  await page.evaluate((value) => { Object.defineProperty(document, "hidden", { configurable: true, value }); document.dispatchEvent(new Event("visibilitychange")) }, hidden)
  await settle()
}
try {
  await server.listen()
  browser = await chromium.launch({ headless: true, args: ["--no-sandbox"] })
  context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, locale: "zh-CN", serviceWorkers: "block" })
  await context.route("**/*", async (route) => {
    const request = route.request(), url = new URL(request.url())
    if (url.origin !== origin || request.method() !== "GET" && !url.pathname.startsWith("/api/")) {
      unexpected.push(`blocked: ${request.method()} ${request.url()}`); return route.abort("blockedbyclient")
    }
    if (url.pathname.startsWith("/api/") || url.pathname === "/healthz") return mockAPI(route)
    return route.continue()
  })
  page = await context.newPage(); page.setDefaultTimeout(12_000)
  page.on("pageerror", (error) => errors.push(error.message))
  page.on("response", (response) => { if (response.status() >= 400 && !new URL(response.url()).pathname.startsWith("/api/")) errors.push(`${response.status()} ${response.url()}`) })
  await page.clock.install({ time: now - 60_000 }); await page.clock.pauseAt(now)
  await page.goto(`${origin}/__operations-snapshot-test__`); await settle()
  await scope().getByRole("heading", { name: "成本管理", exact: true }).waitFor()
  assert.equal(reads(), 1, "StrictMode and three consumers share the initial GET")
  for (const label of ["总收入", "支出", "账号采购", "现金净额"]) assert.equal(await money(label).innerText(), "—")
  assert.equal(await cards().locator("time").count(), 0)
  assert.match(await scope().getByText(/中转站用户实际扣费/).innerText(), /扣费 —/)
  console.log("PASS: cold snapshot shows four em dashes and no invented timestamp; StrictMode and multiple consumers make one local GET")

  state.replies.today = snapshot("today", 150, { complete: false, stale: true, refreshing: true })
  await refresh(); await assertCapture(150)
  assert.match(await cards().locator("time").locator("..").innerText(), /^上次 /)
  const provenance = await cards().locator("time").locator("..").getAttribute("title")
  assert.match(provenance, /实际区间/); assert.match(provenance, /来源快照/)
  const original = JSON.parse(await page.getByTestId("observer").first().innerText()).data
  for (const reply of [
    cold("today"),
    snapshot("today", 999, { configuration_key: "c".repeat(64), display_configuration_key: "d".repeat(64), complete: false, display_complete: false, updated_at: undefined }),
    snapshot("today", 1, { updated_at: "2026-12-06T11:00:00Z" }),
    { failure: true },
    { range: "today", ledger: snapshot("today", 0).ledger, breakdown: [], local_pool: pool },
  ]) {
    state.replies.today = reply; await refresh(); await assertCapture(150)
    const retained = JSON.parse(await page.getByTestId("observer").first().innerText()).data
    for (const key of ["configuration_key", "display_configuration_key", "range_start", "range_end", "updated_at", "source_updated_at", "ledger", "local_pool"]) assert.deepEqual(retained[key], original[key], key)
  }
  console.log("PASS: persisted history restores immediately; cold, configuration change, older, failed and legacy replies preserve all amounts, original identity, actual range and both completion times without status bars")

  const held = deferred(); state.held = { range: "today", ...held }
  state.replies.today = snapshot("today", 225, { updated_at: "2026-12-06T12:01:04Z" })
  let before = reads()
  await refresh(); await page.getByRole("button", { name: "测试失效", exact: true }).click(); await settle()
  assert.equal(reads(), before + 1)
  await assertCapture(150)
  await page.clock.runFor(60_000); await settle()
  assert.equal(reads(), before + 1, "slow GET never overlaps polling or context invalidation")
  state.held = null; held.resolve(); await settle(); await assertCapture(225, "2026-12-06T12:01:04Z")
  before = reads(); await page.clock.runFor(14_000); await settle(); assert.equal(reads(), before)
  await page.clock.runFor(1_000); await settle(); assert.equal(reads(), before + 1)
  assert.equal(state.maxActive, 1)
  console.log("PASS: manual reads and invalidations join a slow request; polling is serial and resumes 15 seconds after completion")

  await visibility(true); before = reads()
  await page.clock.runFor(45_000); await settle(); assert.equal(reads(), before)
  state.replies.today = snapshot("today", 250, { updated_at: "2026-12-06T12:02:04Z" })
  await visibility(false); await assertCapture(250, "2026-12-06T12:02:04Z"); assert.equal(reads(), before + 1)
  await visibility(true); before = reads(); await visibility(false); assert.equal(reads(), before + 1)
  console.log("PASS: hidden pages pause; visibility recovery checks immediately once, including within the short remount window")

  for (let i = 1; i < ranges.length; i++) {
    const range = ranges[i]
    await scope().getByRole("button", { name: labels[i], exact: true }).click(); await settle()
    assert.equal(await money("总收入").innerText(), "—", `${range} cannot show today history`)
    assert.equal(await cards().locator("time").count(), 0)
    state.replies[range] = snapshot(range, 300 + i, { updated_at: `2026-12-06T12:0${i}:04Z` })
    await refresh(); await assertCapture(300 + i, `2026-12-06T12:0${i}:04Z`)
  }
  await scope().getByRole("button", { name: labels[0], exact: true }).click(); await settle()
  await assertCapture(250, "2026-12-06T12:02:04Z")
  await page.getByRole("button", { name: "切换成本挂载", exact: true }).click(); await settle()
  state.replies.today = { failure: true }
  await page.clock.runFor(1_000)
  await page.getByRole("button", { name: "切换成本挂载", exact: true }).click(); await settle()
  await assertCapture(250, "2026-12-06T12:02:04Z")
  console.log("PASS: today/yesterday/24h/7d/30d/all are isolated and same-range remount restores the retained capture during a failed GET")

  await scope().getByRole("button", { name: "记一笔", exact: true }).click(); await settle()
  let dialog = page.getByRole("dialog")
  assert.equal(await dialog.locator('[role="combobox"]').nth(0).innerText(), "支出")
  assert.equal(await dialog.locator('[role="combobox"]').nth(1).innerText(), "上游充值")
  await dialog.locator("#operation-amount").fill("60")
  await dialog.locator("#operation-description").fill("MOCK-ONLY 上游充值")
  await dialog.getByRole("button", { name: "添加记录", exact: true }).click(); await settle()
  assert.equal(state.writes[0].method, "POST"); assert.equal(state.writes[0].body.category, "upstream_recharge")
  await assertCapture(250, "2026-12-06T12:02:04Z")
  await scope().getByRole("button", { name: "编辑账本记录", exact: true }).first().click(); await settle()
  dialog = page.getByRole("dialog")
  assert.equal(await dialog.getByRole("combobox", { name: "关联渠道", exact: true }).innerText(), "模拟渠道")
  await dialog.locator("#operation-amount").fill("35")
  await dialog.getByRole("button", { name: "保存修改", exact: true }).click(); await settle()
  assert.equal(state.writes[1].method, "PUT"); assert.equal(state.writes[1].body.channel_id, 1); assert.equal(state.writes[1].body.direction, "income")
  await scope().getByRole("combobox").first().click(); await page.getByRole("option", { name: "支出", exact: true }).click(); await settle()
  assert.equal(await scope().getByRole("button", { name: "编辑账本记录", exact: true }).count(), 1)
  await scope().getByRole("button", { name: "重置", exact: true }).click(); await settle()
  assert.equal(await scope().getByRole("button", { name: "编辑账本记录", exact: true }).count(), 2)
  page.once("dialog", (dialog) => dialog.accept())
  await scope().getByRole("button", { name: "删除账本记录", exact: true }).first().click(); await settle()
  assert.equal(state.writes[2].method, "DELETE")
  await assertCapture(250, "2026-12-06T12:02:04Z")
  console.log("PASS: recharge creation, associated-income editing, filtering/reset and delete preserve immediate ledger CRUD while failed snapshots keep their original capture")

  for (const width of [320, 360, 390]) {
    await page.setViewportSize({ width, height: 844 }); await settle()
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= document.documentElement.clientWidth + 1), `${width}px page must not overflow`)
    await scope().getByRole("button", { name: "记一笔", exact: true }).click(); await settle()
    assert.ok(await page.evaluate(() => { const dialog = document.querySelector('[role="dialog"]'); return dialog.scrollWidth <= dialog.clientWidth + 1 }), `${width}px dialog must not overflow`)
    await page.getByRole("dialog").getByRole("button", { name: "取消", exact: true }).click(); await settle()
  }
  assert.deepEqual(unexpected, []); assert.deepEqual(errors, [])
  assert.equal(state.writes.length, 3, "only explicit fixture CRUD writes occurred; no notification or source collection request")
  console.log("PASS: 320/360/390px page and forms fit; no browser errors, unexpected API, external request, real business call or notification check")
} finally {
  if (context) await context.close()
  if (browser) await browser.close()
  await server.close()
}
