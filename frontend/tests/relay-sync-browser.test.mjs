// MOCK-ONLY: real RelayStationsPage + React StrictMode, no backend/upstream/probe calls.
// Run with PLAYWRIGHT_MODULE_PATH, PLAYWRIGHT_BROWSERS_PATH and LD_LIBRARY_PATH.
// RELAY_SYNC_TEST_PORT defaults to 3083; Vite caches are isolated outside the repo.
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
assert.ok(chromium, "PLAYWRIGHT_MODULE_PATH must expose Playwright Chromium")
const port = Number(process.env.RELAY_SYNC_TEST_PORT || 3083)
const origin = `http://127.0.0.1:${port}`
const cacheDir = await mkdtemp(resolve(tmpdir(), "gatewayops-relay-sync-vite-"))
const entryID = "\0relay-sync-test-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>MOCK-ONLY 中转站同步验收</title></head><body><div id="root"></div><script type="module" src="/__relay-sync-entry.tsx"></script></body></html>'
const entry = `
import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { Toaster } from 'sonner'
import RelayStationsPage from '/app/relay-stations-page.tsx'
import { RefreshProvider, useTriggerRefresh } from '/lib/refresh-context.tsx'
import '/app/globals.css'
function Harness() {
  const refresh = useTriggerRefresh()
  return <main style={{padding:16,minWidth:0}}><p>MOCK-ONLY · 无真实上游</p><button type="button" onClick={refresh}>读取测试数据</button><RelayStationsPage/><Toaster duration={60000}/></main>
}
createRoot(document.getElementById('root')).render(<StrictMode><RefreshProvider><Harness/></RefreshProvider></StrictMode>)
`
const unexpected = [], pageErrors = [], contexts = [], gates = new Set()
const server = await createServer({
  root, configFile: `${root}/vite.config.ts`, cacheDir: resolve(cacheDir, "node_modules/.vite"),
  server: { host: "127.0.0.1", port, strictPort: true, proxy: {}, watch: null },
  plugins: [{
    name: "relay-sync-acceptance", enforce: "pre",
    configResolved(config) { config.server.proxy = {}; config.server.watch = null },
    resolveId(id) { if (id === "/__relay-sync-entry.tsx") return entryID },
    async load(id) { if (id === entryID) return (await transformWithEsbuild(entry, "relay-sync-test-entry.tsx", { loader: "tsx", jsx: "automatic" })).code },
    configureServer(vite) { vite.middlewares.use(async (req, res, next) => {
      if (/^\/(?:api(?:\/|$)|healthz(?:[?\/]|$))/.test(req.url ?? "")) {
        unexpected.push(`unmocked server request: ${req.method} ${req.url}`)
        res.statusCode = 501; res.setHeader("Content-Type", "application/json")
        res.end(JSON.stringify({ error: "MOCK-ONLY: backend access is disabled" })); return
      }
      if (req.url?.startsWith("/__relay-sync__")) { res.setHeader("Content-Type", "text/html"); res.end(await vite.transformIndexHtml(req.url, html)); return }
      next()
    }) },
  }],
})

function deferred() {
  let resolvePromise
  const promise = new Promise((resolve) => { resolvePromise = resolve })
  const value = { promise, release() { gates.delete(value); resolvePromise() } }
  gates.add(value)
  return value
}
function fixture() { return { versions: new Map([[1, 0], [2, 0]]), plans: new Map(), reads: [], posts: [] } }
function plan(fixture, key, options = {}) {
  const item = { ...options, entered: deferred(), gate: deferred() }
  const queue = fixture.plans.get(key) ?? []
  queue.push(item); fixture.plans.set(key, queue)
  return item
}
function station(id, version = 0) {
  return { id, name: id === 1 ? "甲站" : "乙站", base_url: `https://station-${id}.invalid`, api_key_configured: true, auto_adjust_enabled: false, auto_adjust_no_profit_enabled: false, auto_priority_enabled: false, auto_priority_recall_enabled: false, auto_priority_recall_minutes: 180, new_account_model_type_match_mode: "keyword", new_account_model_type_match_pattern: "", last_synced_at: `2026-01-01T12:00:${String(version).padStart(2, "0")}Z` }
}
function group(id, version = 0) {
  return { id: id * 100 + version, external_id: 91 + version, name: `${id === 1 ? "甲" : "乙"}站${version ? `新增分组${version}` : "原分组"}`, platform: "openai", status: "active", is_exclusive: false, account_types: ["apikey"], model_types: ["gpt"], rate_multiplier: 1, monitor_enabled: true, model_pricing_enabled: true, account_count: 1, priced_account_count: 0, channels: [{ external_id: 201 + version, name: `镜像渠道${id}-${version}`, apply_pricing_to_account_stats: false, pricing_model_count: 0, pricing_rule_count: 0, pricing_models: [] }] }
}
function mirror(id, version = 0, range = "today") {
  const groups = Array.from({ length: version + 1 }, (_, index) => group(id, index))
  const accounts = groups.map((currentGroup, index) => ({ external_id: 11 + index, name: index ? `${id === 1 ? "甲" : "乙"}站新增账号${index}` : `${id === 1 ? "甲" : "乙"}站账号`, platform: "openai", type: "apikey", status: "active", schedulable: true, concurrency: 10, current_concurrency: 0, priority: 2, pool_mode: false, pool_mode_retry_count: 0, model_type: "gpt", user_charge_excluded: false, created_at: `2026-01-01T12:00:${String(index).padStart(2, "0")}Z`, cost_multiplier: null, latency_samples: [], current_groups: [currentGroup], unsafe_groups: [], no_profit_groups: [], downgrade_groups: [], suggested_group_ids: [], risk_state: "cost_unknown", can_apply: false, cache_hit_rate: null, success_rate: null }))
  return { station: station(id, version), accounts, groups, summary: { account_count: accounts.length, risk_account_count: 0, no_profit_account_count: 0, no_safe_candidate_count: 0, unknown_cost_count: accounts.length, auto_adjusted_count: 0 }, adjustments: [], monitor_channels: [], sync_available: true, range, usage_complete: false, usage_failed_accounts: 0, dynamic_monitor: { enabled: false, groups: [], min_accounts_per_group: 0, allow_auto_open: false, auto_open_minutes: 0 }, dynamic_monitor_state: { closed_accounts: [] } }
}
const syncButton = (page) => page.getByRole("button", { name: "实时同步", exact: true })
const accountCheckbox = (page, name) => page.getByRole("checkbox", { name: `选择账号 ${name}`, exact: true })
const successes = (page) => page.locator('[data-sonner-toast][data-type="success"]')
const errors = (page) => page.locator('[data-sonner-toast][data-type="error"]')
const flush = (page) => page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
async function releaseResponse(page, gate, path) {
  const received = page.waitForResponse((response) => new URL(response.url()).pathname === path)
  gate.gate.release(); await received; await flush(page)
}
let browser
async function openPage(f = fixture(), module = "accounts") {
  const context = await browser.newContext({ viewport: { width: 1440, height: 1100 }, serviceWorkers: "block" })
  contexts.push(context)
  await context.addInitScript((module) => {
    localStorage.setItem("uh_relay_detail_module", module)
    localStorage.setItem("uh_relay_account_risk_open", "true")
    localStorage.setItem("uh_relay_group_management_open", "true")
    window.__relaySyncUnhandled = []
    window.addEventListener("unhandledrejection", (event) => window.__relaySyncUnhandled.push(String(event.reason)))
  }, module)
  await context.route("**/*", async (route) => {
    const request = route.request(), url = new URL(request.url()), path = url.pathname, method = request.method()
    if (url.origin !== origin) { unexpected.push(`external ${method} ${url.origin}${path}`); return route.abort("blockedbyclient") }
    if (!path.startsWith("/api/")) return route.continue()
    const respond = (data) => route.fulfill({ json: { data } })
    const fail = (error, status = 503) => route.fulfill({ status, json: { error } })
    try {
      const selected = path.match(/^\/api\/relay-stations\/(\d+)(?:\/(sync|usage|usage\/recent))?$/)
      const id = selected ? Number(selected[1]) : null
      const range = url.searchParams.get("range") ?? "today"
      const key = selected ? `${id}:${selected[2] ?? "overview"}${[undefined, "usage"].includes(selected[2]) ? `:${range}` : ""}` : path === "/api/relay-stations" ? "stations" : path === "/api/relay-stations/sync-all" ? "sync-all" : path
      const item = f.plans.get(key)?.shift()
      if (method === "POST" && (selected?.[2] === "sync" || key === "sync-all")) {
        f.posts.push({ path, method, body: request.postData() })
        item?.entered.release(); if (item) await item.gate.promise
        if (item?.error) return fail(item.error, item.status)
        if (key === "sync-all") {
          for (const stationID of f.versions.keys()) f.versions.set(stationID, f.versions.get(stationID) + 1)
          return respond({ synced: 2, failed: 0 })
        }
        const version = f.versions.get(id) + 1
        f.versions.set(id, version)
        // The manual POST returns the completed overview JSON, not an ACK requiring a GET.
        return route.fulfill({ json: mirror(id, version) })
      }
      assert.equal(method, "GET", `unexpected mutation ${method} ${path}`)
      f.reads.push({ path, range })
      let data
      if (key === "stations") data = [1, 2].map((id) => station(id, f.versions.get(id)))
      else if (path === "/api/sync-settings") data = { relay_rate_enabled: false, relay_rate_interval_seconds: 10, relay_snapshot_enabled: false, relay_snapshot_interval_seconds: 3600 }
      else if (selected && !selected[2]) data = mirror(id, f.versions.get(id), range)
      else if (selected?.[2] === "usage") data = { accounts: [{ external_id: 11, usage_total_tokens: id * 100, user_charge_amount: id * 10, account_cost_amount: 0 }], range, complete: true, failed_accounts: 0 }
      else if (selected?.[2] === "usage/recent") data = []
      else if (/^\/api\/relay-stations\/\d+\/(account-degradation\/latest|new-account-tests\/status)$/.test(path)) data = {}
      else if (/^\/api\/relay-stations\/\d+\/groups\/\d+\/degradation$/.test(path)) data = { config: { enabled: false, method: "pelican", history_limit: 20, interval_minutes: 60, pelican_interval_minutes: 60, candy_interval_minutes: 10, model: "candidate", preview_mode: "hover", result_visibility: "show" }, results: [] }
      else throw new Error(`unexpected endpoint ${method} ${path}`)
      // Capture the GET at request time so a delayed pre-POST response really is old.
      if (item && "data" in item) data = item.data
      item?.entered.release(); if (item) await item.gate.promise
      if (item?.error) return fail(item.error, item.status)
      return respond(data)
    } catch (error) {
      unexpected.push(error.message)
      return fail("Unexpected mock request", 500)
    }
  })
  const page = await context.newPage()
  page.on("pageerror", (error) => pageErrors.push(error.message))
  await page.goto(`${origin}/__relay-sync__`)
  await syncButton(page).waitFor()
  if (module === "accounts") await accountCheckbox(page, "甲站账号").waitFor()
  return { page, fixture: f, async close() { assert.deepEqual(await page.evaluate(() => window.__relaySyncUnhandled), []); await context.close() } }
}

try {
  await server.listen()
  browser = await chromium.launch({ headless: true })

  {
    const view = await openPage(), { page, fixture: f } = view
    const post = plan(f, "1:sync")
    const read = plan(f, "1:overview:today", { error: "模拟镜像读取失败" })
    const usage = plan(f, "1:usage:today", { error: "模拟消费统计失败" })
    const stations = plan(f, "stations", { error: "模拟站点列表失败" })
    await syncButton(page).click(); await post.entered.promise
    assert.equal(await syncButton(page).isDisabled(), true, "POST 尚未完成时保持 busy")
    assert.equal(await accountCheckbox(page, "甲站新增账号1").count(), 0)
    post.gate.release()
    await accountCheckbox(page, "甲站新增账号1").waitFor({ timeout: 3000 })
    await Promise.all([read.entered.promise, usage.entered.promise, stations.entered.promise])
    await successes(page).filter({ hasText: "快照已同步" }).waitFor()
    assert.equal(await syncButton(page).isDisabled(), false, "慢 usage/overview/stations GET 均不能阻塞同步按钮")
    assert.equal(await syncButton(page).locator(".animate-spin").count(), 0)
    assert.match(await successes(page).innerText(), /倍率探测与自动策略按既有计划后台执行/)
    assert.doesNotMatch(await successes(page).innerText(), /已实时探测/)
    assert.doesNotMatch(await page.locator("header").first().innerText(), /同步时实时探测/)
    await releaseResponse(page, read, "/api/relay-stations/1")
    await releaseResponse(page, usage, "/api/relay-stations/1/usage")
    await releaseResponse(page, stations, "/api/relay-stations")
    await page.getByText("刷新失败，正在显示上次数据", { exact: true }).waitFor()
    await accountCheckbox(page, "甲站新增账号1").waitFor()
    assert.equal(await errors(page).count(), 0, "附加 GET 失败不将成功的同步报错")
    assert.equal(await syncButton(page).isDisabled(), false)
    await page.getByRole("tab", { name: "分组管理", exact: true }).click()
    await page.getByRole("textbox", { name: "甲站新增分组1分组名称", exact: true }).waitFor()
    assert.equal(f.posts.length, 1, "StrictMode 手动同步只提交一次")
    console.log("PASS: POST 新账号/分组即时展示，慢统计不阻塞 busy，附加读取失败保留镜像且不误报同步失败")
    await view.close()
  }

  {
    const view = await openPage(), { page, fixture: f } = view
    const oldRead = plan(f, "1:overview:today")
    await page.getByRole("button", { name: "读取测试数据", exact: true }).click(); await oldRead.entered.promise
    const newRead = plan(f, "1:overview:today")
    await syncButton(page).click()
    await accountCheckbox(page, "甲站新增账号1").waitFor({ timeout: 3000 }); await newRead.entered.promise
    await releaseResponse(page, oldRead, "/api/relay-stations/1")
    assert.equal(await accountCheckbox(page, "甲站新增账号1").count(), 1, "旧在途 GET 不能覆盖 POST 的新镜像")
    assert.equal(await syncButton(page).isDisabled(), false)
    await releaseResponse(page, newRead, "/api/relay-stations/1")
    assert.equal(await accountCheckbox(page, "甲站新增账号1").count(), 1)
    assert.equal(f.posts.length, 1)
    console.log("PASS: 既有 updateData 缓存 API 隔离同步前 GET/POST ACK 竞态")
    await view.close()
  }

  {
    const view = await openPage(fixture(), "usage"), { page, fixture: f } = view
    const recent = plan(f, "1:usage/recent", { error: "模拟最近记录失败" })
    await syncButton(page).click(); await recent.entered.promise
    await successes(page).filter({ hasText: "快照已同步" }).waitFor({ timeout: 3000 })
    assert.equal(await syncButton(page).isDisabled(), false, "慢 recentUsage 不能阻塞同步按钮")
    await releaseResponse(page, recent, "/api/relay-stations/1/usage/recent")
    assert.equal(await errors(page).count(), 0)
    await page.getByRole("tab", { name: "账号列表", exact: true }).click()
    await accountCheckbox(page, "甲站新增账号1").waitFor()
    console.log("PASS: 最近使用记录慢/失败不影响同步结束或新账号镜像")
    await view.close()
  }

  {
    const f = fixture()
    const oldUsage = plan(f, "1:usage:today", { data: { accounts: [{ external_id: 11, usage_total_tokens: 999, user_charge_amount: 999, account_cost_amount: 0 }], range: "today", complete: true, failed_accounts: 0 } })
    const otherStation = plan(f, "2:overview:today")
    const view = await openPage(f), { page } = view
    const post = plan(f, "1:sync")
    await syncButton(page).click(); await post.entered.promise
    await page.getByRole("button", { name: "乙站", exact: true }).click(); await otherStation.entered.promise
    post.gate.release()
    await successes(page).filter({ hasText: "“甲站”" }).waitFor()
    assert.equal(await accountCheckbox(page, "甲站新增账号1").count(), 0, "甲站 ACK 不能显示在乙站")
    await releaseResponse(page, otherStation, "/api/relay-stations/2")
    await accountCheckbox(page, "乙站账号").waitFor({ timeout: 3000 })
    assert.equal(f.reads.filter((read) => read.path === "/api/relay-stations/2").length, 1, "旧同步不能使新站在途 GET 失效或重发")
    await releaseResponse(page, oldUsage, "/api/relay-stations/1/usage")
    const otherRow = page.locator(".relay-account-grid").filter({ has: accountCheckbox(page, "乙站账号") })
    assert.doesNotMatch(await otherRow.innerText(), /999\.000000/, "相同外部账号 ID 的旧站统计不能污染新站")
    assert.equal(await errors(page).count(), 0)
    const returning = plan(f, "1:overview:today")
    await page.getByRole("button", { name: "甲站", exact: true }).click(); await returning.entered.promise
    await accountCheckbox(page, "甲站新增账号1").waitFor({ timeout: 3000 })
    assert.equal(await accountCheckbox(page, "乙站账号").count(), 0)
    assert.equal(await syncButton(page).isDisabled(), false)
    await releaseResponse(page, returning, "/api/relay-stations/1")
    console.log("PASS: 同步中切站不污染新站/取消其 GET，切回立即恢复已确认的新账号镜像")
    await view.close()
  }

  {
    const view = await openPage(), { page, fixture: f } = view
    const post = plan(f, "1:sync")
    await syncButton(page).click(); await post.entered.promise
    const oldRangeRead = plan(f, "1:overview:yesterday")
    await page.getByRole("combobox", { name: "账号消费统计时间范围", exact: true }).click()
    await page.getByRole("option", { name: "昨天", exact: true }).click(); await oldRangeRead.entered.promise
    const currentRangeRead = plan(f, "1:overview:yesterday")
    post.gate.release()
    await accountCheckbox(page, "甲站新增账号1").waitFor({ timeout: 3000 }); await currentRangeRead.entered.promise
    assert.match(await page.getByRole("combobox", { name: "账号消费统计时间范围", exact: true }).innerText(), /昨天/)
    assert.equal(f.reads.filter((read) => read.path === "/api/relay-stations/1").at(-1).range, "yesterday")
    assert.equal(f.reads.filter((read) => read.path === "/api/relay-stations/1/usage").at(-1).range, "yesterday")
    await releaseResponse(page, oldRangeRead, "/api/relay-stations/1")
    assert.equal(await accountCheckbox(page, "甲站新增账号1").count(), 1)
    await releaseResponse(page, currentRangeRead, "/api/relay-stations/1")
    assert.equal(await errors(page).count(), 0)
    console.log("PASS: 同步中切换统计范围使用最新查询，不回读旧范围或丢失 POST 新账号")
    await view.close()
  }

  {
    const view = await openPage(), { page, fixture: f } = view
    const post = plan(f, "1:sync", { error: "模拟上游限流，请稍后重试", status: 429 })
    const read = plan(f, "1:overview:today", { error: "模拟失败后的读取失败" })
    const usage = plan(f, "1:usage:today", { error: "模拟统计再次失败" })
    await syncButton(page).click(); await post.entered.promise
    post.gate.release()
    await errors(page).filter({ hasText: "模拟上游限流" }).waitFor()
    await Promise.all([read.entered.promise, usage.entered.promise])
    assert.equal(await syncButton(page).isDisabled(), false)
    await releaseResponse(page, read, "/api/relay-stations/1")
    await releaseResponse(page, usage, "/api/relay-stations/1/usage")
    assert.equal(await successes(page).count(), 0)
    assert.equal(await errors(page).count(), 1, "失败后的刷新错误不再抛出未处理拒绝或制造第二个同步错误")
    assert.equal(f.posts.length, 1, "429 不重试 POST")
    await accountCheckbox(page, "甲站账号").waitFor()
    console.log("PASS: POST 429 保留真实失败、单次提交、释放 busy，刷新失败无未处理 Promise")
    await view.close()
  }

  {
    const view = await openPage(), { page, fixture: f } = view
    const read = plan(f, "1:overview:today")
    const usage = plan(f, "1:usage:today")
    await page.getByRole("button", { name: "同步全部", exact: true }).click()
    await successes(page).filter({ hasText: "已同步 2 个中转站" }).waitFor({ timeout: 3000 })
    await Promise.all([read.entered.promise, usage.entered.promise])
    assert.equal(await page.getByRole("button", { name: "同步全部", exact: true }).isDisabled(), false)
    assert.equal(await syncButton(page).isDisabled(), false)
    await releaseResponse(page, read, "/api/relay-stations/1")
    await releaseResponse(page, usage, "/api/relay-stations/1/usage")
    assert.equal(f.posts.length, 1)
    console.log("PASS: 同步全部同样不等待额外远端消费统计才结束 busy")
    await view.close()
  }

  assert.deepEqual(unexpected, [])
  assert.deepEqual(pageErrors, [])
  console.log("PASS: 所有业务 API 严格 mock，无真实上游/倍率探测/策略写入、无浏览器异常")
} finally {
  for (const gate of [...gates]) gate.release()
  await browser?.close()
  await server.close()
}
