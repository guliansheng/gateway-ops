// Automatic account status/result refresh acceptance. MOCK-ONLY: no backend, station or model traffic.
import assert from "node:assert/strict"
import { mkdir, writeFile } from "node:fs/promises"
import { createRequire } from "node:module"
import { dirname, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH || requireProject.resolve("playwright")).href)
const port = Number(process.env.ACCOUNT_AUTO_TEST_REFRESH_PORT || 3063)
const origin = `http://127.0.0.1:${port}`
const artifacts = resolve(process.env.ACCOUNT_AUTO_TEST_REFRESH_SCREENSHOT_DIR || "/tmp/gatewayops-account-auto-test-refresh")
const entryID = "\0account-auto-test-refresh-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><div id="root"></div><script type="module" src="/__account-auto-test-refresh-entry.tsx"></script></body></html>'
const entry = `
import { useState } from 'react';
import { createRoot } from 'react-dom/client';
import RelayStationsPage from '/app/relay-stations-page.tsx';
import { AccountDegradationTestForm } from '/components/monitor/account-degradation-test.tsx';
import { AccountCacheTest } from '/components/monitor/account-cache-test.tsx';
import '/app/globals.css';
function Harness() {
 const [stationID, setStationID] = useState(1);
 const [accountID, setAccountID] = useState(11);
 const mode = new URLSearchParams(location.search).get('mode') || 'page';
 return <main style={{ padding:16, minWidth:0 }}>
  {mode !== 'page' ? <section data-testid="independent-components">
   <nav style={{ display:'flex', gap:8, marginBottom:16 }}><button onClick={() => setStationID(1)}>独立切站1</button><button onClick={() => setStationID(2)}>独立切站2</button><button onClick={() => setAccountID(11)}>独立切账号11</button><button onClick={() => setAccountID(12)}>独立切账号12</button></nav>
   <p data-testid="independent-identity">{stationID}:{accountID}</p>
   <div data-testid="independent-form"><AccountDegradationTestForm stationID={stationID} accountID={accountID} accountName="独立验收账号" /></div>
   <div data-testid="independent-cache" style={{ marginTop:24 }}><AccountCacheTest stationID={stationID} accountID={accountID} accountName="独立缓存账号" initialModel="candidate" /></div>
  </section> : null}
  {mode !== 'components' ? <section data-testid="real-page" style={{ marginTop:24 }}><RelayStationsPage /></section> : null}
 </main>;
}
createRoot(document.getElementById('root')).render(<Harness />);`
const server = await createServer({
  root, configFile: `${root}/vite.config.ts`,
  server: { host: "127.0.0.1", port, strictPort: true },
  plugins: [{
    name: "account-auto-test-refresh-acceptance", enforce: "pre",
    resolveId(id) { if (id === "/__account-auto-test-refresh-entry.tsx") return entryID },
    async load(id) { if (id === entryID) return (await transformWithEsbuild(entry, "account-auto-test-refresh-entry.tsx", { loader: "tsx", jsx: "automatic" })).code },
    configureServer(vite) { vite.middlewares.use(async (req, res, next) => {
      if (req.url?.split("?")[0] !== "/__account-auto-test-refresh__") return next()
      res.setHeader("Content-Type", "text/html")
      res.end(await vite.transformIndexHtml(req.url, html))
    }) },
  }],
})

const clone = (value) => value == null ? value : JSON.parse(JSON.stringify(value))
const station = (id) => ({ id, name: id === 1 ? "自动刷新验收甲站" : "自动刷新验收乙站", base_url: "https://station.invalid", api_key_configured: true, auto_adjust_enabled: false, auto_adjust_no_profit_enabled: false, auto_priority_enabled: false, auto_priority_recall_enabled: false, auto_priority_recall_minutes: 180, new_account_model_type_match_mode: "keyword", new_account_model_type_match_pattern: "", last_synced_at: "2026-01-01T12:00:00Z" })
const accountName = (id) => id === 11 ? "自动刷新账号甲" : id === 12 ? "自动刷新账号乙" : `未打开账号${id}`
const accounts = Array.from({ length: 16 }, (_, index) => ({ external_id: 11 + index, name: accountName(11 + index), platform: "openai", type: "apikey", status: "active", schedulable: true, concurrency: 10, current_concurrency: 0, priority: index + 2, pool_mode: false, pool_mode_retry_count: 0, model_type: "gpt", user_charge_excluded: false, created_at: "2026-01-01T12:00:00Z", cost_multiplier: 1, latency_samples: [], current_groups: [], unsafe_groups: [], no_profit_groups: [], downgrade_groups: [], suggested_group_ids: [], risk_state: "unassigned", can_apply: false, cache_hit_rate: 0.5, success_rate: 1 }))
const overview = (id) => ({ station: station(id), accounts, groups: [], summary: { account_count: accounts.length, risk_account_count: 0, no_profit_account_count: 0, no_safe_candidate_count: 0, unknown_cost_count: 0, auto_adjusted_count: 0 }, adjustments: [], monitor_channels: [], sync_available: true, range: "today", usage_complete: true, usage_failed_accounts: 0, dynamic_monitor: { enabled: false, groups: [], min_accounts_per_group: 0, allow_auto_open: false, auto_open_minutes: 0 }, dynamic_monitor_state: { closed_accounts: [] } })
const config = { enabled: false, method: "pelican", model: "candidate", judge_model: "", effort: "none", pelican_interval_minutes: 60, candy_interval_minutes: 10, history_limit: 20, disable_on_degraded: false, protocol: "" }
const qualityResult = (id, method = "candy", model = "auto-both-candy") => ({ id, method, model, judge_model: "candidate", effort: "none", status: "normal", reason: `MOCK-ONLY 自动记录 ${id}`, created_at: `2026-01-01T12:${String(id % 60).padStart(2, "0")}:00Z`, ...(method === "candy" ? { answer: `自动糖果结果 ${id}：21 颗` } : { html: '<!doctype html><html><body><svg width="160" height="80"><text x="4" y="30">MOCK-ONLY 鹈鹕</text></svg></body></html>' }) })
const cacheResult = (label = "自动缓存完成结果", accountID = 11) => ({ verdict: "hit", requested_model: "candidate", actual_model: "candidate-resolved", protocol: "chat", account_id: accountID, direct_upstream: true, estimated_tokens: 1600, rounds: 3, conversation: true, usage_accounting: "sub2api", started_at: "2026-01-01T12:00:01Z", finished_at: "2026-01-01T12:00:02Z", reason: `MOCK-ONLY ${label}`, calls: Array.from({ length: 3 }, (_, index) => ({ index: index + 1, status_code: 200, duration_ms: 40 + index, request_id: `mock-auto-cache-${accountID}-${index + 1}`, actual_model: "candidate-resolved", input_tokens: 1600, uncached_input_tokens: index ? 64 : 1600, cache_creation_tokens: 0, cached_tokens: index ? 1536 : 0, output_tokens: 8, usage_available: true })) })
let generation = 0
const summaries = new Map([[1, {}], [2, {}]])
const latestCache = new Map(), latestQuality = new Map(), histories = new Map(), latestMaps = new Map([[1, {}], [2, {}]])
function setTask(kind, status, { stationID = 1, accountID = 11, model = "candidate", result = null, reason = `MOCK-ONLY ${status}` } = {}) {
  const id = ++generation
  const stamp = new Date(Date.UTC(2026, 0, 1, 12, 0, id)).toISOString()
  const terminal = !["pending", "running"].includes(status)
  const task = { id, account_id: accountID, account_type: "openai", model, protocol: "chat", status, reason, created_at: stamp, updated_at: stamp, ...(status !== "pending" ? { started_at: stamp } : {}), ...(terminal ? { finished_at: stamp } : {}), result }
  const map = kind === "cache" ? latestCache : latestQuality
  map.set(`${stationID}:${accountID}`, task)
  const summary = summaries.get(stationID) || {}
  summary[accountID] = { ...summary[accountID], [kind]: { id, status, model, updated_at: stamp, ...(terminal ? { finished_at: stamp } : {}), ...(result?.id ? { result_id: result.id } : {}) } }
  summaries.set(stationID, summary)
  return task
}
function setHistory(stationID, accountID, results) {
  histories.set(`${stationID}:${accountID}`, results)
  const map = latestMaps.get(stationID) || {}
  if (results.length) map[accountID] = results[0]
  else delete map[accountID]
  latestMaps.set(stationID, map)
}
const requests = [], unexpected = [], pageErrors = [], screenshots = [], gates = [], contexts = []
let failStatus = 0, failCacheLatest = 0, failQualityLatest = 0, failHistory = 0, failLatestMap = 0
let manualReply = null
let browser, page
function holdNext(path) {
  let entered, release
  const gate = { path, entered: new Promise((done) => { entered = done }), promise: new Promise((done) => { release = done }), used: false, signal: () => entered(), release: () => release() }
  gates.push(gate)
  return gate
}
async function waitForGate(gate, label) {
  let timer
  try {
    await Promise.race([
      gate.entered,
      new Promise((_, reject) => { timer = setTimeout(() => reject(new Error(`mock request gate timed out: ${label}; requests=${JSON.stringify(requests.map(({ method, path, held, done }) => ({ method, path, held, done })) )}`)), 10000) }),
    ])
  } finally {
    if (timer) clearTimeout(timer)
  }
}
const count = (path, method = "GET") => requests.filter((request) => request.path === path && request.method === method).length
const statusPath = (id = 1) => `/api/relay-stations/${id}/new-account-tests/status`
const cachePath = (stationID = 1, accountID = 11) => `/api/relay-stations/${stationID}/accounts/${accountID}/cache-test/latest`
const qualityPath = (stationID = 1, accountID = 11) => `/api/relay-stations/${stationID}/accounts/${accountID}/degradation-test/latest`
const historyPath = (stationID = 1, accountID = 11) => `/api/relay-stations/${stationID}/accounts/${accountID}/degradation`
const mapPath = (stationID = 1) => `/api/relay-stations/${stationID}/account-degradation/latest`
const mutations = () => requests.filter((request) => request.method !== "GET")
async function until(check, message, timeout = 6000) {
  const deadline = Date.now() + timeout
  do {
    if (await check()) return
    await new Promise((done) => setTimeout(done, 25))
  } while (Date.now() < deadline)
  assert.fail(message)
}
async function textMatches(locator, expression) {
  await until(async () => (await locator.count()) && expression.test(await locator.innerText()), `expected ${expression} in ${await locator.allTextContents()}`)
}
async function tick(milliseconds = 5000, target = page) {
  // Browser timers are accelerated only by Playwright. No product polling settings are injected.
  await target.clock.runFor(milliseconds)
  await target.evaluate(() => Promise.resolve())
}
async function settle(target = page) {
  await until(() => requests.every((request) => request.done || request.held), "mock reads did not settle")
  await tick(50, target)
}
async function openContext(mode = "page", width = 1840) {
  const context = await browser.newContext({ viewport: { width, height: 1080 }, serviceWorkers: "block" })
  contexts.push(context)
  await context.addInitScript(() => {
    // This init script also runs inside the product's sandboxed result iframes;
    // only the top-level harness document has same-origin storage.
    if (window.top === window) {
      localStorage.setItem("uh_relay_detail_module", "accounts")
      localStorage.setItem("uh_relay_account_risk_open", "true")
    }
    let visibility = "visible"
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => visibility })
    Object.defineProperty(document, "hidden", { configurable: true, get: () => visibility === "hidden" })
    window.__setTestVisibility = (value) => { visibility = value; document.dispatchEvent(new Event("visibilitychange")) }
  })
  await context.route("**/*", async (route) => {
    const request = route.request(), url = new URL(request.url()), path = url.pathname, method = request.method()
    if (url.origin !== origin) {
      unexpected.push(`external ${method} ${url.origin}${path}`)
      return route.abort("blockedbyclient")
    }
    if (!path.startsWith("/api/")) return route.continue()
    const log = { method, path, done: false, held: false }
    requests.push(log)
    const respond = async (data, status = 200) => {
      const snapshot = clone(data)
      const gate = gates.find((item) => !item.used && item.path === path)
      if (gate) { gate.used = true; log.held = true; gate.signal(); await gate.promise; log.held = false }
      try { await route.fulfill({ status, json: status === 200 ? { data: snapshot } : { error: snapshot } }) }
      catch (error) { if (!/closed|canceled|cancelled|handled/i.test(String(error))) throw error }
      finally { log.done = true }
    }
    try {
      const summaryMatch = path.match(/^\/api\/relay-stations\/(\d+)\/new-account-tests\/status$/)
      if (summaryMatch && method === "GET") {
        if (failStatus > 0) { failStatus--; return respond("MOCK-ONLY 状态摘要读取失败", 503) }
        return respond(summaries.get(Number(summaryMatch[1])) || {})
      }
      const cacheMatch = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/(\d+)\/cache-test\/latest$/)
      if (cacheMatch && method === "GET") {
        if (failCacheLatest > 0) { failCacheLatest--; return respond("MOCK-ONLY 自动缓存结果读取失败", 503) }
        return respond(latestCache.get(`${cacheMatch[1]}:${cacheMatch[2]}`) || null)
      }
      const qualityMatch = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/(\d+)\/degradation-test\/latest$/)
      if (qualityMatch && method === "GET") {
        if (failQualityLatest > 0) { failQualityLatest--; return respond("MOCK-ONLY 自动降智状态读取失败", 503) }
        return respond(latestQuality.get(`${qualityMatch[1]}:${qualityMatch[2]}`) || null)
      }
      const historyMatch = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/(\d+)\/degradation$/)
      if (historyMatch && method === "GET") {
        if (failHistory > 0) { failHistory--; return respond("MOCK-ONLY 历史读取失败", 503) }
        return respond({ results: histories.get(`${historyMatch[1]}:${historyMatch[2]}`) || [] })
      }
      const mapMatch = path.match(/^\/api\/relay-stations\/(\d+)\/account-degradation\/latest$/)
      if (mapMatch && method === "GET") {
        if (failLatestMap > 0) { failLatestMap--; return respond("MOCK-ONLY 最近结果读取失败", 503) }
        return respond(latestMaps.get(Number(mapMatch[1])) || {})
      }
      const manualMatch = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/(\d+)\/cache-test$/)
      if (manualMatch && method === "POST" && manualReply) {
        log.body = request.postDataJSON()
        const reply = manualReply
        manualReply = null
        return respond(reply)
      }
      if (method !== "GET") throw new Error(`unplanned mutation ${method} ${path}`)
      if (path === "/api/relay-stations") return respond([station(1), station(2)])
      if (path === "/api/sync-settings") return respond({ relay_rate_enabled: false, relay_rate_interval_seconds: 10, relay_snapshot_enabled: false, relay_snapshot_interval_seconds: 3600 })
      const stationMatch = path.match(/^\/api\/relay-stations\/(\d+)$/)
      if (stationMatch) return respond(overview(Number(stationMatch[1])))
      if (/^\/api\/relay-stations\/\d+\/accounts\/\d+\/models$/.test(path)) return respond(["candidate", "backup"])
      if (/^\/api\/relay-stations\/\d+\/accounts\/\d+\/degradation\/config$/.test(path)) return respond(config)
      if (/^\/api\/relay-stations\/\d+\/usage$/.test(path)) return respond({ accounts: [], range: "today", complete: true, failed_accounts: 0 })
      if (/^\/api\/relay-stations\/\d+\/usage\/recent$/.test(path)) return respond([])
      throw new Error(`unexpected endpoint ${method} ${path}`)
    } catch (error) {
      unexpected.push(String(error))
      log.done = true
      return route.fulfill({ status: 500, json: { error: "unexpected mock request" } }).catch(() => undefined)
    }
  })
  const tab = await context.newPage()
  tab.on("pageerror", (error) => pageErrors.push(error.message))
  await tab.clock.install({ time: new Date("2026-01-01T12:00:00Z") })
  await tab.clock.pauseAt(new Date("2026-01-01T12:00:01Z"))
  await tab.goto(`${origin}/__account-auto-test-refresh__?mode=${mode}`)
  return { context, page: tab }
}
async function shot(name, locator = page) {
  const path = resolve(artifacts, name)
  await locator.screenshot({ path, animations: "disabled", style: 'body::after { content:"MOCK-ONLY · 全 API 模拟 / 外网阻断"; position:fixed; right:8px; top:8px; z-index:99999; color:#334155; background:#f1f5f9; padding:4px 8px; font-size:11px; pointer-events:none; }' })
  screenshots.push(path)
  console.log(`SCREENSHOT: ${path}`)
}
async function closeDialog(dialog) {
  await dialog.getByRole("button", { name: "Close", exact: true }).click()
  await tick(250)
  await dialog.waitFor({ state: "hidden" })
}
const row = (accountID = 11) => page.locator(".relay-account-grid").filter({ has: page.locator(`[role="checkbox"][aria-label="选择账号 ${accountName(accountID)}"]`) })
const cacheRegion = (scope) => scope.getByRole("region", { name: "账号缓存测试", exact: true })
const qualityRegion = (scope) => scope.getByRole("region", { name: "新增账号一次性降智检测状态", exact: true })
const historyRegion = (scope) => scope.getByRole("region", { name: "账号降智测试历史", exact: true })
async function openHistory(accountID = 11) {
  await page.getByRole("button", { name: `查看${accountName(accountID)}降智测试历史`, exact: true }).click()
  await tick(250)
  const dialog = page.getByRole("dialog", { name: "账号降智与缓存测试", exact: true })
  await historyRegion(dialog).waitFor()
  return dialog
}
async function selectRadix(scope, name, value) {
  await scope.getByRole("combobox", { name, exact: true }).click()
  await page.getByRole("option", { name: value, exact: true }).click()
}

try {
  await mkdir(artifacts, { recursive: true })
  await server.listen()
  browser = await chromium.launch({ headless: true })
  ;({ page } = await openContext())
  await row().waitFor()
  await settle()
  assert.equal(await page.locator('.relay-account-grid [role="checkbox"][aria-label^="选择账号 "]').count(), 16)
  assert.equal(count(statusPath()), 1, "16 closed account rows share one initial station-summary request")
  assert.equal(requests.filter(({ path }) => /accounts\/\d+\/(cache-test|degradation-test)\/latest$/.test(path)).length, 0, "closed rows must not issue per-account detail GETs")
  await textMatches(row(), /暂无测试/)
  let dialog = await openHistory()
  await qualityRegion(dialog).getByText("暂无新增账号一次性检测任务", { exact: true }).waitFor()
  assert.equal(await historyRegion(dialog).locator("article").count(), 0)
  const tabs = () => dialog.getByRole("tablist", { name: "账号测试类型", exact: true })
  const qualityPanel = () => dialog.getByRole("tabpanel", { name: /^降智测试/ })
  const cachePanel = () => dialog.getByRole("tabpanel", { name: "缓存测试", exact: true })
  await selectRadix(qualityPanel(), "调用模型", "手动输入模型")
  await qualityPanel().getByRole("textbox", { name: "调用模型", exact: true }).fill("draft-quality-model")
  await qualityPanel().getByLabel("思考强度", { exact: true }).selectOption("high")
  await tabs().getByRole("tab", { name: /^缓存测试/ }).click()
  await selectRadix(cacheRegion(dialog), "连续对话轮数", "5 轮")
  await selectRadix(cacheRegion(dialog), "请求协议", "Responses")
  await tabs().getByRole("tab", { name: /^降智测试/ }).click()
  await settle()
  console.log("PASS: null initial state, real page/form/cache tabs, 16-row station-summary sharing and no per-row detail requests")

  const beforePendingSummary = count(statusPath())
  setTask("degradation", "pending")
  setTask("cache", "pending")
  await tick()
  await textMatches(qualityRegion(dialog), /等待执行/)
  await textMatches(row(), /等待.*降智|降智.*等待/)
  await textMatches(row(), /等待.*缓存|缓存.*等待/)
  assert.equal(count(statusPath()), beforePendingSummary + 1, "page, row buttons and both mounted tabs share a single 5-second request")
  assert.equal(await qualityPanel().locator("button").filter({ hasText: /立即测试|测试中|等待自动降智检测/ }).first().isDisabled(), true)
  assert.equal(await tabs().getByRole("tab", { name: /^缓存测试/ }).locator("svg.animate-spin").count(), 1)
  await tabs().getByRole("tab", { name: /^缓存测试/ }).click()
  await textMatches(cacheRegion(dialog), /自动缓存测试[：:].*(等待|排队)/)
  assert.equal(await cacheRegion(dialog).getByRole("button", { name: /开始缓存测试|缓存测试中|等待.*缓存测试/ }).first().isDisabled(), true)
  assert.equal(await cacheRegion(dialog).getByRole("region", { name: "缓存测试结果", exact: true }).count(), 0, "pending result:null is not a result table")
  await shot("01-auto-cache-pending.png", dialog)
  setTask("degradation", "running")
  setTask("cache", "running")
  await tick()
  await textMatches(cacheRegion(dialog), /自动缓存测试[：:].*(执行中|运行中|检测中)/)
  assert.equal(await tabs().getByRole("tab", { name: /^缓存测试/ }).locator("svg.animate-spin").count(), 1)
  assert.equal(await cacheRegion(dialog).getByRole("region", { name: "缓存测试结果", exact: true }).count(), 0)
  await tabs().getByRole("tab", { name: /^降智测试/ }).click()
  await textMatches(qualityRegion(dialog), /执行中/)
  await textMatches(row(), /自动降智检测中/)
  await textMatches(row(), /自动缓存测试中/)
  assert.equal(await qualityPanel().getByRole("textbox", { name: "调用模型", exact: true }).inputValue(), "draft-quality-model")
  console.log("PASS: null -> pending -> running automatically updates both kinds, list busy labels and cache-tab spinner; manual duplicate starts disabled")

  // A background metadata reread must retain old UI and drafts, not remount a loading form.
  await page.evaluate(() => {
    window.__historyFlickers = []
    const dialog = document.querySelector('[role="dialog"]')
    window.__draftNode = dialog.querySelector('input[aria-label="调用模型"]')
    window.__historyObserver = new MutationObserver(() => {
      if (dialog.textContent.includes("读取测试记录") || !dialog.querySelector('[aria-label="账号降智测试历史"]')) window.__historyFlickers.push("history replaced by loader")
    })
    window.__historyObserver.observe(dialog, { childList: true, subtree: true })
  })
  const candy = qualityResult(101), pelican = qualityResult(102, "pelican", "auto-both-pelican")
  setHistory(1, 11, [candy, pelican])
  setTask("degradation", "completed", { result: candy })
  setTask("cache", "completed", { result: cacheResult() })
  await tick()
  await textMatches(qualityRegion(dialog), /已完成/)
  await until(async () => await historyRegion(dialog).locator("article").count() === 2, "both-method automatic completion must read both history rows, not append only latest.result")
  await textMatches(historyRegion(dialog), /auto-both-candy/)
  await textMatches(historyRegion(dialog), /auto-both-pelican/)
  await textMatches(row(), /糖果 · auto-both-candy/)
  assert.equal(await row().locator("svg.animate-spin").count(), 0, "automatic completion clears list busy spinner")
  assert.equal(await tabs().getByRole("tab", { name: /^缓存测试/ }).locator("svg.animate-spin").count(), 0)
  assert.equal(await qualityPanel().getByRole("textbox", { name: "调用模型", exact: true }).inputValue(), "draft-quality-model")
  assert.equal(await qualityPanel().getByLabel("思考强度", { exact: true }).inputValue(), "high")
  await tabs().getByRole("tab", { name: /^缓存测试/ }).click()
  await cacheRegion(dialog).getByRole("heading", { name: "观测到缓存命中", exact: true }).waitFor()
  assert.equal(await cacheRegion(dialog).locator("tbody tr").count(), 3)
  assert.match(await cacheRegion(dialog).locator("tbody").innerText(), /mock-auto-cache-11-3/)
  assert.match(await cacheRegion(dialog).getByRole("combobox", { name: "连续对话轮数", exact: true }).innerText(), /5 轮/)
  assert.match(await cacheRegion(dialog).getByRole("combobox", { name: "请求协议", exact: true }).innerText(), /Responses/)
  await shot("02-auto-cache-completed.png", dialog)
  await tabs().getByRole("tab", { name: /^降智测试/ }).click()
  await shot("03-auto-quality-both-history.png", dialog)
  assert.deepEqual(await page.evaluate(() => window.__historyFlickers), [])
  assert.equal(await page.evaluate(() => window.__draftNode === document.querySelector('[role="dialog"] input[aria-label="调用模型"]')), true)
  await page.evaluate(() => window.__historyObserver.disconnect())
  console.log("PASS: completed automatically refreshes both history rows/latest map/cache table, clears spinners and preserves draft controls without loader flicker")

  // No summary changes: regular server-side quality schedules still update history + list in ~10s.
  const scheduled = qualityResult(103, "candy", "periodic-quality-result")
  const beforePeriodicHistory = count(historyPath())
  setHistory(1, 11, [scheduled, candy, pelican])
  await tick(10000)
  await until(async () => await historyRegion(dialog).locator("article").count() === 3, "10-second history refresh must include scheduled quality result even when once-summary is unchanged")
  await textMatches(row(), /periodic-quality-result/)
  assert.ok(count(historyPath()) > beforePeriodicHistory)
  // The dialog history callback updates the list's latest-result map locally; no extra map GET is needed.
  assert.equal(await qualityPanel().getByRole("textbox", { name: "调用模型", exact: true }).inputValue(), "draft-quality-model")
  await closeDialog(dialog)
  setTask("degradation", "running", { accountID: 12 })
  setTask("cache", "running", { accountID: 12 })
  await tick()
  await textMatches(row(12), /自动降智检测中/)
  await textMatches(row(12), /自动缓存测试中/)
  const closedResult = qualityResult(104, "candy", "closed-dialog-complete")
  setHistory(1, 12, [closedResult])
  setTask("degradation", "completed", { accountID: 12, result: closedResult })
  setTask("cache", "completed", { accountID: 12, result: cacheResult("乙账号完成", 12) })
  await tick(10000)
  await textMatches(row(12), /closed-dialog-complete/)
  assert.equal(await row(12).locator("svg.animate-spin").count(), 0)
  assert.equal(count(cachePath(1, 12)), 0, "never-opened row relies on shared summary/map instead of polling cache detail")
  console.log("PASS: unchanged-summary 10s scheduled history/list refresh and closed-dialog busy -> recent-result update require no overview refresh or user click")

  // Read errors cannot silently convert known active work to idle; subsequent GETs recover.
  dialog = await openHistory()
  setTask("degradation", "running")
  setTask("cache", "running")
  await tick()
  await textMatches(qualityRegion(dialog), /执行中/)
  await tabs().getByRole("tab", { name: /^缓存测试/ }).click()
  await textMatches(cacheRegion(dialog), /自动缓存测试[：:].*(执行中|运行中|检测中)/)
  failStatus = 1
  await tick()
  await textMatches(row(), /自动缓存测试中/)
  assert.equal(await cacheRegion(dialog).getByRole("button", { name: /开始缓存测试|缓存测试中|等待.*缓存测试/ }).first().isDisabled(), true)
  failCacheLatest = 2 // Cover a due detail read plus its coalesced summary invalidation, if both coincide.
  setTask("cache", "running", { reason: "MOCK-ONLY 新状态必须重读" })
  await tick()
  await cacheRegion(dialog).getByRole("alert").filter({ hasText: /读取失败/ }).waitFor()
  assert.equal(await tabs().getByRole("tab", { name: /^缓存测试/ }).locator("svg.animate-spin").count(), 1)
  failCacheLatest = 0
  setTask("cache", "completed", { result: cacheResult("读取恢复完成") })
  setTask("degradation", "completed", { result: scheduled })
  await tick()
  await cacheRegion(dialog).getByText("MOCK-ONLY 读取恢复完成", { exact: true }).waitFor()
  assert.equal(await cacheRegion(dialog).getByRole("alert").count(), 0)
  assert.equal(await tabs().getByRole("tab", { name: /^缓存测试/ }).locator("svg.animate-spin").count(), 0)
  console.log("PASS: failed summary/detail reads retain known active state and disabled manual start; subsequent read recovers without false idle")

  for (const [status, label] of [["failed", "执行失败"], ["skipped", "已跳过"], ["cancelled", "已取消"]]) {
    setTask("cache", status)
    setTask("degradation", status)
    await tick()
    await textMatches(cacheRegion(dialog), new RegExp(`自动缓存测试[：:]${label}`))
    assert.equal(await cacheRegion(dialog).getByRole("region", { name: "缓存测试结果", exact: true }).count(), 0, `${status} result:null must not invent a table`)
    assert.equal(await tabs().getByRole("tab", { name: /^缓存测试/ }).locator("svg.animate-spin").count(), 0)
    await tabs().getByRole("tab", { name: /^降智测试/ }).click()
    await textMatches(qualityRegion(dialog), new RegExp(label))
    await tabs().getByRole("tab", { name: /^缓存测试/ }).click()
  }
  console.log("PASS: cache/quality completed, failed, skipped and cancelled terminal statuses render and clear automatic spinners without fabricated results")

  // Visibility is a DOM-platform fixture, not a product polling override.
  await settle()
  await page.evaluate(() => window.__setTestVisibility("hidden"))
  await settle()
  const readsWhileHidden = requests.length
  setTask("cache", "running")
  setTask("degradation", "running")
  await tick(20000)
  assert.equal(requests.length, readsWhileHidden, "hidden page pauses summary, history and latest-map reads")
  const beforeVisible = count(statusPath())
  await page.evaluate(() => window.__setTestVisibility("visible"))
  await textMatches(cacheRegion(dialog), /自动缓存测试[：:].*(执行中|运行中|检测中)/)
  assert.equal(count(statusPath()), beforeVisible + 1, "foreground transition immediately calibrates one shared summary without advancing 5 seconds")
  assert.equal(mutations().length, 0)
  setTask("cache", "completed", { result: cacheResult("前台校准完成") })
  setTask("degradation", "completed", { result: scheduled })
  await tick()
  await cacheRegion(dialog).getByText("MOCK-ONLY 前台校准完成", { exact: true }).waitFor()
  await closeDialog(dialog)
  console.log("PASS: hidden pauses polling and visible immediately calibrates, with zero automatic POST/PUT/DELETE")

  // Configuration entry remains compatible; metadata must not reset its unsaved draft or local mobile scroll.
  await page.setViewportSize({ width: 390, height: 844 })
  await page.getByRole("button", { name: `配置${accountName(11)}降智与缓存测试`, exact: true }).click()
  await tick(250)
  dialog = page.getByRole("dialog", { name: "账号降智与缓存测试配置", exact: true })
  await dialog.getByRole("button", { name: "保存配置", exact: true }).waitFor()
  await dialog.getByRole("combobox", { name: "调用模型", exact: true }).first().click()
  await page.getByRole("option", { name: "手动输入模型", exact: true }).click()
  await dialog.getByRole("textbox", { name: "调用模型", exact: true }).first().fill("mobile-config-unsaved-draft")
  const localBody = dialog.locator('[data-slot="dialog-body"]')
  const mobileMetrics = await localBody.evaluate((element) => { element.scrollTop = Math.min(350, element.scrollHeight - element.clientHeight); return { scrollTop: element.scrollTop, scrollHeight: element.scrollHeight, clientHeight: element.clientHeight } })
  assert.ok(mobileMetrics.scrollHeight > mobileMetrics.clientHeight && mobileMetrics.scrollTop > 0, "mobile configuration has real local scrolling")
  setHistory(1, 11, [qualityResult(105, "candy", "mobile-background-history"), scheduled, candy, pelican])
  await tick(10000)
  await until(async () => await dialog.getByRole("region", { name: "账号降智测试历史", exact: true }).locator("article").count() === 4, "configuration nested form refreshes its history")
  assert.equal(await dialog.getByRole("textbox", { name: "调用模型", exact: true }).first().inputValue(), "mobile-config-unsaved-draft")
  assert.ok(Math.abs(await localBody.evaluate((element) => element.scrollTop) - mobileMetrics.scrollTop) <= 2, "metadata refresh preserves mobile local scroll")
  const box = await dialog.boundingBox()
  assert.ok(box && box.x >= 0 && box.width <= 390 && box.height <= 844)
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1))
  await shot("04-mobile-config-preserved-draft-scroll.png", dialog)
  await closeDialog(dialog)
  await page.setViewportSize({ width: 1840, height: 1080 })
  console.log("PASS: configuration entry/tab integration, unsaved mobile draft and local scroll survive read-only background history updates")

  // Change the station summary fingerprint so the page starts a latest-map read, then keep that old-station response pending while switching.
  setTask("degradation", "completed", { stationID: 1, accountID: 11, model: "STALE-PREVIOUS-STATION", result: qualityResult(198, "candy", "STALE-PREVIOUS-STATION") })
  const staleMap = holdNext(mapPath(1))
  await tick(10000)
  await waitForGate(staleMap, "previous station latest map")
  await page.getByTestId("real-page").getByRole("button", { name: /自动刷新验收乙站/ }).click()
  await row().waitFor()
  await until(() => count(statusPath(2)) > 0, "second station must subscribe to its own summary")
  staleMap.release()
  await settle()
  await textMatches(row(), /暂无测试/)
  assert.doesNotMatch(await row().innerText(), /mobile-background-history|periodic-quality-result/)
  await shot("05-station-isolation.png")
  console.log("PASS: real-page station switch ignores a slow previous-station latest-map response")
  await contexts[0].close()

  // Two independent consumers plus 16 real rows must still use one shared station-summary loop.
  const beforeShared = count(statusPath())
  ;({ page } = await openContext("shared"))
  await page.getByTestId("independent-form").getByRole("region", { name: "账号降智测试历史", exact: true }).waitFor()
  await row().waitFor()
  await settle()
  assert.equal(count(statusPath()), beforeShared + 1, "independent Form/Cache + real page reuse the initial summary")
  const beforeSharedTick = count(statusPath())
  await tick(5000)
  await settle()
  assert.equal(count(statusPath()), beforeSharedTick + 1, "subscriber count does not multiply the 5-second summary cadence")
  assert.equal(requests.filter(({ path }) => /accounts\/(1[3-9]|2[0-6])\/(cache-test|degradation-test)\/latest$/.test(path)).length, 0)
  const inFlightSummary = holdNext(statusPath())
  await tick(5000)
  await inFlightSummary.entered
  const readsDuringHeldSummary = count(statusPath())
  await tick(10000)
  assert.equal(count(statusPath()), readsDuringHeldSummary, "slow in-flight summary must not overlap/repeat when multiple consumers' intervals pass")
  inFlightSummary.release()
  await settle()
  console.log("PASS: standalone form/cache and page's 16 rows share one summary per station per 5s, with no per-row GETs or overlapping slow reads")
  await contexts.at(-1).close()

  // Account identity changes must abort/isolate slow detail and history reads in the same mounted components.
  summaries.set(1, {})
  latestCache.clear(); latestQuality.clear(); histories.clear(); latestMaps.set(1, {})
  setTask("cache", "completed", { model: "STALE-ACCOUNT-11", result: cacheResult("STALE-ACCOUNT-11") })
  setTask("degradation", "completed", { model: "STALE-ACCOUNT-11", result: qualityResult(201, "candy", "STALE-ACCOUNT-11") })
  setHistory(1, 11, [qualityResult(201, "candy", "STALE-ACCOUNT-11")])
  setTask("cache", "completed", { accountID: 12, model: "ACCOUNT-12-CURRENT", result: cacheResult("ACCOUNT-12-CURRENT", 12) })
  setTask("degradation", "completed", { accountID: 12, model: "ACCOUNT-12-CURRENT", result: qualityResult(202, "candy", "ACCOUNT-12-CURRENT") })
  setHistory(1, 12, [qualityResult(202, "candy", "ACCOUNT-12-CURRENT")])
  const oldCache = holdNext(cachePath()), oldQuality = holdNext(qualityPath()), oldHistory = holdNext(historyPath())
  ;({ page } = await openContext("components"))
  await Promise.all([oldCache.entered, oldHistory.entered])
  await page.getByRole("button", { name: "独立切账号12", exact: true }).click()
  const independentCache = page.getByTestId("independent-cache")
  const independentForm = page.getByTestId("independent-form")
  await independentCache.getByText("MOCK-ONLY ACCOUNT-12-CURRENT", { exact: true }).waitFor()
  await textMatches(historyRegion(independentForm), /ACCOUNT-12-CURRENT/)
  oldCache.release(); oldQuality.release(); oldHistory.release()
  await settle()
  assert.doesNotMatch(await independentCache.innerText(), /STALE-ACCOUNT-11/)
  assert.doesNotMatch(await independentForm.innerText(), /STALE-ACCOUNT-11/)
  assert.equal(await independentCache.locator("tbody tr").count(), 3)
  console.log("PASS: same-mounted form/cache account switch ignores stale cache/latest/history responses and renders only the current account")

  // A manually confirmed mock result has priority over subsequent automatic metadata.
  manualReply = cacheResult("MANUAL-PRIORITY-RESULT", 12)
  const beforeManual = mutations().length
  await independentCache.getByRole("button", { name: "开始缓存测试", exact: true }).click()
  const confirmation = page.getByRole("alertdialog", { name: "确认发送真实缓存测试？", exact: true })
  await confirmation.getByRole("button", { name: "确认并发送", exact: true }).click()
  await independentCache.getByText("MOCK-ONLY MANUAL-PRIORITY-RESULT", { exact: true }).waitFor()
  assert.equal(mutations().length, beforeManual + 1)
  assert.deepEqual(mutations().at(-1).body, { model: "candidate", protocol: "auto", mode: "direct_upstream", confirm: true, rounds: 3 })
  setTask("cache", "completed", { accountID: 12, result: cacheResult("AUTO-MUST-NOT-REPLACE-MANUAL", 12) })
  await tick()
  await independentCache.getByText("MOCK-ONLY MANUAL-PRIORITY-RESULT", { exact: true }).waitFor()
  assert.equal(await independentCache.getByText("MOCK-ONLY AUTO-MUST-NOT-REPLACE-MANUAL", { exact: true }).count(), 0)
  await page.evaluate(() => window.__setTestVisibility("hidden"))
  await tick(10000)
  await page.evaluate(() => window.__setTestVisibility("visible"))
  await settle()
  assert.equal(mutations().length, beforeManual + 1, "foreground calibration never replays paid POST")
  await shot("06-independent-manual-priority.png", independentCache)
  console.log("PASS: one explicit mock manual POST only; later auto completion and foreground calibration preserve manual-result priority without resubmission")
  await contexts.at(-1).close()

  // An old station's slow summary/detail must not overwrite a new identity's active state.
  summaries.set(1, {})
  summaries.set(2, {})
  setTask("cache", "running", { stationID: 1, model: "STALE-STATION-1" })
  setTask("degradation", "running", { stationID: 1, model: "STALE-STATION-1" })
  setTask("cache", "completed", { stationID: 2, model: "STATION-2-CURRENT", result: cacheResult("STATION-2-CURRENT") })
  setTask("degradation", "completed", { stationID: 2, model: "STATION-2-CURRENT", result: qualityResult(203, "candy", "STATION-2-CURRENT") })
  setHistory(2, 11, [qualityResult(203, "candy", "STATION-2-CURRENT")])
  const staleSummary = holdNext(statusPath(1)), staleDetail = holdNext(cachePath(1, 11))
  ;({ page } = await openContext("components"))
  await Promise.all([waitForGate(staleSummary, "station summary"), waitForGate(staleDetail, "station cache detail")])
  await page.getByRole("button", { name: "独立切站2", exact: true }).click()
  await page.getByTestId("independent-cache").getByText("MOCK-ONLY STATION-2-CURRENT", { exact: true }).waitFor()
  staleSummary.release(); staleDetail.release()
  await settle()
  const currentComponents = page.getByTestId("independent-components")
  assert.doesNotMatch(await currentComponents.innerText(), /STALE-STATION-1/)
  await textMatches(qualityRegion(page.getByTestId("independent-form")), /STATION-2-CURRENT/)
  assert.equal(await currentComponents.locator('svg[aria-label="缓存测试运行中"]').count(), 0)
  await shot("07-independent-station-isolation.png", currentComponents)
  console.log("PASS: same-mounted station switch isolates/aborts old summary and detail response, leaving only current-station results")

  assert.deepEqual(pageErrors, [], `browser exceptions: ${pageErrors.join(" | ")}`)
  assert.deepEqual(unexpected, [], `unexpected endpoints: ${unexpected.join(" | ")}`)
  assert.equal(mutations().length, 1, "all automatic synchronization is read-only; exactly one explicitly authorized mock manual cache POST")
  await writeFile(resolve(artifacts, "request-ledger.json"), JSON.stringify({ mockOnly: true, screenshots, requests, unexpected, pageErrors }, null, 2))
  console.log(`ARTIFACTS: ${artifacts}`)
  console.log("PASS: all automatic-refresh browser acceptance checks are MOCK-ONLY; no production data, deployments or upstream calls")
} catch (error) {
  console.error("Browser exceptions:", pageErrors, "Unexpected requests:", unexpected)
  if (page && !page.isClosed()) {
    const failure = resolve(artifacts, "failure.png")
    await page.screenshot({ path: failure, fullPage: true, animations: "disabled" }).catch(() => undefined)
    console.error(`FAILURE SCREENSHOT: ${failure}`)
    await writeFile(resolve(artifacts, "failure-dom.txt"), await page.locator("body").innerText().catch(() => "page unavailable")).catch(() => undefined)
  }
  await writeFile(resolve(artifacts, "request-ledger.json"), JSON.stringify({ mockOnly: true, screenshots, requests, unexpected, pageErrors }, null, 2)).catch(() => undefined)
  throw error
} finally {
  for (const gate of gates) gate.release()
  for (const context of contexts) await context.close().catch(() => undefined)
  if (browser) await browser.close()
  await server.close()
}
