// New-account automatic tests browser acceptance: every API and external request is mocked or blocked.
import assert from "node:assert/strict"
import { createRequire } from "node:module"
import { dirname, resolve } from "node:path"
import { mkdir } from "node:fs/promises"
import { fileURLToPath, pathToFileURL } from "node:url"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH || requireProject.resolve("playwright")).href)
const port = Number(process.env.NEW_ACCOUNT_TESTS_PORT || 3062)
const screenshotDir = resolve(process.env.NEW_ACCOUNT_TESTS_SCREENSHOT_DIR || "/tmp")
const entryID = "\0new-account-tests-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><div id="root"></div><script type="module" src="/__new-account-tests-entry.tsx"></script></body></html>'
const entry = `import { useState } from 'react';import { createRoot } from 'react-dom/client';import RelayStationsPage from '/app/relay-stations-page.tsx';import { NewAccountTestSettingsButton } from '/components/monitor/new-account-test-settings.tsx';import { AccountCacheTest } from '/components/monitor/account-cache-test.tsx';import '/app/globals.css';function Harness(){const [stationID,setStationID]=useState(1);return <main style={{padding:16,minWidth:0}}><section aria-label="自动测试独立组件验收" data-testid="settings-harness"><div style={{display:'flex',gap:8,flexWrap:'wrap',marginBottom:16}}><button type="button" onClick={()=>setStationID(1)}>切换到测试站1</button><button type="button" onClick={()=>setStationID(2)}>切换到测试站2</button><span data-testid="selected-station">当前站点：{stationID}</span></div><div data-testid="active-settings"><NewAccountTestSettingsButton stationID={stationID}/></div><div data-testid="disabled-settings"><NewAccountTestSettingsButton stationID={99} disabled/></div></section><section style={{marginTop:24}} data-testid="cache-harness"><div data-testid="active-cache"><AccountCacheTest stationID={1} accountID={11} accountName="自动缓存验收账号" initialModel="cache-model-a"/></div><div data-testid="disabled-cache" style={{marginTop:24}}><AccountCacheTest stationID={1} accountID={12} accountName="禁用缓存验收账号" initialModel="cache-model-a" disabled/></div></section><section style={{marginTop:32}} data-testid="real-page" aria-label="真实页面接入冒烟"><RelayStationsPage/></section></main>}createRoot(document.getElementById('root')).render(<Harness/>);`
const server = await createServer({
  root,
  configFile: `${root}/vite.config.ts`,
  server: { host: "127.0.0.1", port, strictPort: true },
  plugins: [{
    name: "new-account-tests-acceptance",
    enforce: "pre",
    resolveId(id) { if (id === "/__new-account-tests-entry.tsx") return entryID },
    async load(id) { if (id === entryID) return (await transformWithEsbuild(entry, "new-account-tests-entry.tsx", { loader: "tsx", jsx: "automatic" })).code },
    configureServer(serverInstance) {
      serverInstance.middlewares.use(async (req, res, next) => {
        if (req.url === "/__new-account-tests__") {
          res.setHeader("Content-Type", "text/html")
          res.end(await serverInstance.transformIndexHtml(req.url, html))
          return
        }
        next()
      })
    },
  }],
})

const station = (id) => ({
  id,
  name: id === 1 ? "验收甲站" : "验收乙站",
  base_url: "https://station.invalid",
  api_key_configured: true,
  auto_adjust_enabled: false,
  auto_adjust_no_profit_enabled: false,
  auto_priority_enabled: false,
  auto_priority_recall_enabled: false,
  auto_priority_recall_minutes: 180,
  new_account_model_type_match_mode: "keyword",
  new_account_model_type_match_pattern: "",
  last_synced_at: "2026-01-01T12:00:00Z",
})
const accounts = [{
  external_id: 11,
  name: "自动缓存验收账号",
  platform: "openai",
  type: "apikey",
  status: "active",
  schedulable: true,
  concurrency: 10,
  current_concurrency: 0,
  priority: 2,
  pool_mode: false,
  pool_mode_retry_count: 0,
  model_type: "gpt",
  user_charge_excluded: false,
  created_at: "2026-01-01T12:00:00Z",
  cost_multiplier: 1,
  latency_samples: [],
  current_groups: [],
  unsafe_groups: [],
  no_profit_groups: [],
  downgrade_groups: [],
  suggested_group_ids: [],
  risk_state: "unassigned",
  can_apply: false,
  cache_hit_rate: 0.5,
  success_rate: 1,
}]
const overview = (id) => ({
  station: station(id),
  accounts,
  groups: [],
  summary: { account_count: 1, risk_account_count: 0, no_profit_account_count: 0, no_safe_candidate_count: 0, unknown_cost_count: 0, auto_adjusted_count: 0 },
  adjustments: [],
  monitor_channels: [],
  sync_available: true,
  range: "today",
  usage_complete: true,
  usage_failed_accounts: 0,
  dynamic_monitor: { enabled: false, groups: [], min_accounts_per_group: 0, allow_auto_open: false, auto_open_minutes: 0 },
  dynamic_monitor_state: { closed_accounts: [] },
})
const defaultProfile = () => ({
  degradation_enabled: false, cache_enabled: false,
  degradation: {
    enabled: false, method: "pelican", model: "", judge_model: "", effort: "none", protocol: "auto",
    pelican_interval_minutes: 60, candy_interval_minutes: 10, history_limit: 20, disable_on_degraded: false,
  },
  cache: { model: "", protocol: "auto", rounds: 3 },
})
const defaultConfig = () => ({ degradation_enabled: false, cache_enabled: false, profiles: { openai: defaultProfile(), anthropic: defaultProfile() } })
const stationTwoConfig = () => {
  const config = defaultConfig()
  config.degradation_enabled = true
  config.cache_enabled = true
  config.profiles.anthropic.degradation_enabled = true
  Object.assign(config.profiles.anthropic.degradation, { method: "both", model: "station-two-degradation", judge_model: "station-two-judge", effort: "medium", protocol: "anthropic", history_limit: 30, disable_on_degraded: true })
  config.profiles.openai.cache_enabled = true
  config.profiles.openai.cache = { model: "station-two-cache", protocol: "responses", rounds: 4 }
  return config
}
const configs = new Map([[1, defaultConfig()], [2, stationTwoConfig()]])
const latestRecords = new Map([["1:11", null], ["1:12", null]])
const latestQualityRecords = new Map([["1:11", null]])
const latestQualityReads = []
const putBodies = []
const manualCachePosts = []
const manualCacheReplies = []
const latestReads = []
const apiRequests = []
const unexpected = []
const errors = []
let failGetStation = null
let failNextPut = false
let heldConfigStation = null
let releaseConfigRead = null
let configReadGate = null
let browser
let page

function clone(value) {
  return value == null ? value : JSON.parse(JSON.stringify(value))
}
function automaticRecord(status = "completed", result = null) {
  return {
    account_id: 11,
    model: "cache-model-a",
    protocol: "chat",
    status,
    reason: status === "completed" ? "模拟自动缓存结果" : "模拟任务已跳过",
    created_at: "2026-01-01T12:00:00Z",
    started_at: "2026-01-01T12:00:01Z",
    finished_at: "2026-01-01T12:00:02Z",
    result,
  }
}
const autoProbe = {
  verdict: "hit",
  requested_model: "cache-model-a",
  actual_model: "cache-model-a-resolved",
  protocol: "chat",
  account_id: 11,
  direct_upstream: true,
  estimated_tokens: 1600,
  started_at: "2026-01-01T12:00:01Z",
  finished_at: "2026-01-01T12:00:02Z",
  reason: "模拟自动结果命中",
  calls: [
    { index: 1, status_code: 200, duration_ms: 40, request_id: "mock-auto-1", actual_model: "cache-model-a-resolved", input_tokens: 1600, cached_tokens: 0, output_tokens: 8, usage_available: true },
    { index: 2, status_code: 200, duration_ms: 41, request_id: "mock-auto-2", actual_model: "cache-model-a-resolved", input_tokens: 1600, cached_tokens: 1536, output_tokens: 8, usage_available: true },
  ],
}

function manualProbe(kind, rounds) {
  const usage = kind === "near" ? { input_tokens: 22118, uncached_input_tokens: 3, cache_creation_tokens: 0, cached_tokens: 22115, output_tokens: 2, usage_available: true } : { input_tokens: 1000, uncached_input_tokens: 100, cache_creation_tokens: 100, cached_tokens: 800, output_tokens: 8, usage_available: true }
  const calls = Array.from({ length: rounds }, (_, index) => ({ index: index + 1, status_code: 200, duration_ms: 40 + index, request_id: `mock-manual-${index + 1}`, actual_model: "cache-model-a-resolved", ...usage }))
  if (kind === "unknown") calls.splice(1, rounds - 1, { ...calls[0], index: 2, request_id: "mock-partial", input_tokens: null, uncached_input_tokens: 100, cache_creation_tokens: null, cached_tokens: 800, output_tokens: 8, usage_available: false })
  return { ...autoProbe, verdict: kind === "unknown" ? "inconclusive" : "hit", protocol: "anthropic", rounds, conversation: true, usage_accounting: "sub2api", reason: `模拟手动 ${kind} 结果`, calls }
}

try {
  await mkdir(screenshotDir, { recursive: true })
  await server.listen()
  browser = await chromium.launch({ headless: true })
  const base = `http://127.0.0.1:${port}`
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, serviceWorkers: "block" })
  await context.route("**/*", async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    if (url.origin !== base) {
      unexpected.push(`external request: ${request.method()} ${url.origin}${path}`)
      return route.abort("blockedbyclient")
    }
    if (!path.startsWith("/api/")) return route.continue()
    apiRequests.push({ method: request.method(), path })
    const respond = (data, status = 200) => route.fulfill({ status, contentType: "application/json", body: JSON.stringify({ data }) })
    const fail = (message, status = 503) => route.fulfill({ status, contentType: "application/json", body: JSON.stringify({ error: message }) })

    if (/^\/api\/relay-stations\/\d+\/new-account-tests\/status$/.test(path) && request.method() === "GET") return respond({})
    const configMatch = path.match(/^\/api\/relay-stations\/(\d+)\/new-account-tests$/)
    if (configMatch) {
      const id = Number(configMatch[1])
      if (request.method() === "GET") {
        if (failGetStation === id) {
          failGetStation = null
          return fail("模拟读取自动测试设置失败")
        }
        const snapshot = clone(configs.get(id) || defaultConfig())
        if (heldConfigStation === id && configReadGate) await configReadGate
        return respond(snapshot)
      }
      if (request.method() === "PUT") {
        const body = request.postDataJSON()
        putBodies.push({ stationID: id, body: clone(body) })
        if (failNextPut) {
          failNextPut = false
          return fail("模拟保存自动测试设置失败")
        }
        configs.set(id, clone(body))
        return respond(clone(body))
      }
      return fail("unexpected config method", 405)
    }

    const manualMatch = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/(\d+)\/cache-test$/)
    if (manualMatch && request.method() === "POST") {
      manualCachePosts.push(clone(request.postDataJSON()))
      const reply = manualCacheReplies.shift()
      return reply ? respond(reply) : fail("unexpected manual cache request", 500)
    }
    const latestMatch = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/(\d+)\/cache-test\/latest$/)
    if (latestMatch && request.method() === "GET") {
      const key = `${latestMatch[1]}:${latestMatch[2]}`
      latestReads.push(key)
      return respond(clone(latestRecords.get(key) ?? null))
    }
    const qualityLatestMatch = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/(\d+)\/degradation-test\/latest$/)
    if (qualityLatestMatch && request.method() === "GET") {
      const key = `${qualityLatestMatch[1]}:${qualityLatestMatch[2]}`
      latestQualityReads.push(key)
      return respond(clone(latestQualityRecords.get(key) ?? null))
    }
    if (/^\/api\/relay-stations\/\d+\/accounts\/\d+\/degradation$/.test(path) && request.method() === "GET") return respond({ results: [] })
    const modelsMatch = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/(\d+)\/models$/)
    if (modelsMatch && request.method() === "GET") return respond(["cache-model-a", "cache-model-b"])

    // Read-only fixtures needed by the real RelayStationsPage smoke mount.
    if (path === "/api/relay-stations" && request.method() === "GET") return respond([station(1), station(2)])
    if (path === "/api/sync-settings" && request.method() === "GET") return respond({ relay_rate_enabled: false, relay_rate_interval_seconds: 10, relay_snapshot_enabled: false, relay_snapshot_interval_seconds: 3600 })
    const stationMatch = path.match(/^\/api\/relay-stations\/(\d+)$/)
    if (stationMatch && request.method() === "GET") return respond(overview(Number(stationMatch[1])))
    if (/^\/api\/relay-stations\/\d+\/usage$/.test(path) && request.method() === "GET") return respond({ accounts: [], range: "today", complete: true, failed_accounts: 0 })
    if (/^\/api\/relay-stations\/\d+\/usage\/recent$/.test(path) && request.method() === "GET") return respond([])
    if (/^\/api\/relay-stations\/\d+\/account-degradation\/latest$/.test(path) && request.method() === "GET") return respond({})

    unexpected.push(`${request.method()} ${path}`)
    return fail("unexpected mock endpoint", 500)
  })
  page = await context.newPage()
  page.on("pageerror", (error) => errors.push(error.message))
  await page.goto(`${base}/__new-account-tests__`)

  async function waitForApi(path, method, action) {
    const response = page.waitForResponse((candidate) => {
      const url = new URL(candidate.url())
      return url.origin === base && url.pathname === path && candidate.request().method() === method
    })
    await action()
    return response
  }
  async function assertControlHeight(control, label) {
    await control.waitFor()
    const height = await control.evaluate(async (element) => {
      for (let ancestor = element; ancestor; ancestor = ancestor.parentElement) {
        await Promise.allSettled(ancestor.getAnimations().filter((animation) => animation.effect?.getTiming().iterations !== Infinity).map((animation) => animation.finished))
      }
      return element.getBoundingClientRect().height
    })
    assert.equal(height, 40, `${label} must measure 40px, got ${height}px`)
  }
  async function assertMobileDialog(dialog) {
    await page.waitForFunction(() => {
      const node = document.querySelector('[role="dialog"]')
      if (!node) return false
      const bounds = node.getBoundingClientRect()
      return bounds.x >= 0 && bounds.width <= innerWidth && bounds.height <= innerHeight
    })
    const bounds = await dialog.boundingBox()
    assert.ok(bounds && bounds.x >= 0 && bounds.width <= 390 && bounds.height <= 844, `dialog must fit 390px viewport: ${JSON.stringify(bounds)}`)
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "mobile dialog must not overflow the page")
  }
  async function screenshot(name, locator = page.getByRole("dialog").last()) {
    const path = resolve(screenshotDir, name)
    await locator.screenshot({
      path,
      style: '[aria-label="账号缓存测试"] { position: relative; } [role="dialog"]::after,[aria-label="账号缓存测试"]::after { content: "MOCK-ONLY 验收"; position: absolute; top: 0.5rem; right: 0.75rem; z-index: 100; padding: 2px 5px; color: #475569; background: #f1f5f9; font-size: 10px; pointer-events: none; }',
    })
    return path
  }
  async function openSettings(stationID) {
    const active = page.getByTestId("active-settings")
    if (stationID === 1) await page.getByRole("button", { name: "切换到测试站1", exact: true }).click()
    if (stationID === 2) await page.getByRole("button", { name: "切换到测试站2", exact: true }).click()
    await active.getByRole("button", { name: "新增账号自动测试", exact: true }).click()
    const dialog = page.getByRole("dialog", { name: "新增账号自动测试", exact: true })
    await dialog.getByRole("status", { name: "", exact: true }).waitFor({ timeout: 1000 }).catch(() => undefined)
    await dialog.getByRole("switch", { name: "新增账号自动执行一次降智检测", exact: true }).waitFor()
    return dialog
  }
  async function confirmSave(dialog) {
    await dialog.getByRole("button", { name: "保存自动测试设置", exact: true }).click()
    const confirmation = page.getByRole("alertdialog", { name: "确认自动调用授权？", exact: true })
    await confirmation.getByRole("button", { name: "确认并保存", exact: true }).waitFor()
    await waitForApi(`/api/relay-stations/${await page.getByTestId("selected-station").textContent().then((text) => text?.includes("2") ? 2 : 1)}/new-account-tests`, "PUT", () => confirmation.getByRole("button", { name: "确认并保存", exact: true }).click())
    await dialog.getByRole("status").filter({ hasText: "自动测试设置已保存" }).waitFor()
  }
  async function closeDialog(dialog) {
    const close = dialog.getByRole("button", { name: "Close", exact: true })
    if (await close.count()) await close.click()
    else await page.keyboard.press("Escape")
    await dialog.waitFor({ state: "hidden" }).catch(() => undefined)
  }

  // Disabled controls never open a dialog or issue a read request.
  const disabledSettings = page.getByTestId("disabled-settings").getByRole("button", { name: "新增账号自动测试", exact: true })
  assert.equal(await disabledSettings.isDisabled(), true)
  const disabledCache = page.getByTestId("disabled-cache").getByRole("region", { name: "账号缓存测试", exact: true })
  await disabledCache.getByRole("button", { name: "开始缓存测试", exact: true }).waitFor()
  assert.equal(await disabledCache.getByRole("button", { name: "开始缓存测试", exact: true }).isDisabled(), true)
  console.log("PASS: disabled settings/cache controls stay unavailable and issue no write")

  let dialog = await openSettings(1)
  const qualitySwitch = () => dialog.getByRole("switch", { name: "新增账号自动执行一次降智检测", exact: true })
  const cacheSwitch = () => dialog.getByRole("switch", { name: "新增账号自动执行缓存测试", exact: true })
  const typeSwitch = (type, feature) => dialog.getByRole("switch", { name: `${type === "openai" ? "GPT / OpenAI" : "Claude / Anthropic"} ${feature === "quality" ? "降智检测" : "缓存测试"}`, exact: true })
  const saveButton = () => dialog.getByRole("button", { name: "保存自动测试设置", exact: true })
  const model = (label) => dialog.getByLabel(label, { exact: true })
  assert.equal(await saveButton().isDisabled(), true)
  assert.doesNotMatch(await dialog.innerText(), /开启监控|持续计划|周期计划|定时间隔|鹈鹕间隔|糖果间隔/)
  assert.equal(await dialog.locator('input[type="number"]').count(), 0)
  await qualitySwitch().click()
  await qualitySwitch().click()
  const writesBeforeAllFalse = putBodies.length
  await waitForApi("/api/relay-stations/1/new-account-tests", "PUT", () => saveButton().click())
  await dialog.getByRole("status").filter({ hasText: "自动测试设置已保存" }).waitFor()
  assert.equal(await page.getByRole("alertdialog", { name: "确认自动调用授权？", exact: true }).count(), 0)
  assert.equal(putBodies.length, writesBeforeAllFalse + 1)
  assert.deepEqual(putBodies.at(-1), { stationID: 1, body: defaultConfig() })
  console.log("PASS: all-off defaults have no implicit models/types and save profiles-only without authorization")

  // Quality-only: the main switch is not a type selection, and each selected type needs its own model.
  await qualitySwitch().click()
  assert.equal(await saveButton().isDisabled(), true)
  await dialog.getByText("请为一次性降智检测至少选择一种账号类型。", { exact: true }).waitFor()
  await typeSwitch("openai", "quality").click()
  assert.equal(await saveButton().isDisabled(), true)
  await model("GPT 降智调用模型").fill("quality-only-model")
  await model("GPT 降智评审模型").fill("quality-only-judge")
  await model("GPT 降智测试方式").selectOption("both")
  await model("GPT 降智思考强度").selectOption("high")
  await model("GPT 降智请求协议").selectOption("responses")
  await model("GPT 降智历史保留条数").fill("41")
  assert.deepEqual(await model("GPT 降智请求协议").locator("option").evaluateAll((options) => options.map((option) => option.value)), ["auto", "chat", "responses"])
  await typeSwitch("anthropic", "quality").click()
  assert.equal(await saveButton().isDisabled(), true, "a missing Claude model cannot borrow GPT's model")
  await typeSwitch("anthropic", "quality").click()
  assert.equal(await model("Claude 降智调用模型").count(), 0)
  assert.equal(await saveButton().isDisabled(), false)
  const writesBeforeCancel = putBodies.length
  await saveButton().click()
  let confirmation = page.getByRole("alertdialog", { name: "确认自动调用授权？", exact: true })
  assert.match(await confirmation.innerText(), /GPT \/ OpenAI 降智：模型 quality-only-model；评审 quality-only-judge；一次性鹈鹕和糖果检测/)
  assert.doesNotMatch(await confirmation.innerText(), /Claude \/ Anthropic 降智：/)
  await confirmation.getByRole("button", { name: "取消", exact: true }).click()
  assert.equal(putBodies.length, writesBeforeCancel, "cancelled authorization must not PUT")
  assert.equal(await model("GPT 降智调用模型").inputValue(), "quality-only-model")
  await confirmSave(dialog)
  const qualityExpected = defaultConfig()
  qualityExpected.degradation_enabled = true
  qualityExpected.profiles.openai.degradation_enabled = true
  Object.assign(qualityExpected.profiles.openai.degradation, { model: "quality-only-model", judge_model: "quality-only-judge", method: "both", effort: "high", protocol: "responses", history_limit: 41 })
  assert.deepEqual(putBodies.at(-1), { stationID: 1, body: qualityExpected })
  console.log("PASS: quality-only one-off type/model gating, optional judge, confirmation summary, cancel zero PUT and exact profiles body")

  // Cache-only uses an independently selected Claude profile while hidden GPT quality remains saved.
  await qualitySwitch().click()
  assert.equal(await model("GPT 降智调用模型").count(), 0)
  await cacheSwitch().click()
  assert.equal(await saveButton().isDisabled(), true)
  await dialog.getByText("请为缓存测试至少选择一种账号类型。", { exact: true }).waitFor()
  await typeSwitch("anthropic", "cache").click()
  assert.equal(await saveButton().isDisabled(), true)
  await model("Claude 缓存测试模型").fill("cache-only-model")
  await model("Claude 缓存请求协议").selectOption("anthropic")
  assert.deepEqual(await model("Claude 缓存请求协议").locator("option").evaluateAll((options) => options.map((option) => option.value)), ["auto", "anthropic"])
  assert.equal(await model("Claude 缓存连续对话轮数").inputValue(), "3")
  assert.deepEqual(await model("Claude 缓存连续对话轮数").locator("option").evaluateAll((options) => options.map((option) => option.value)), ["3", "4", "5"])
  await model("Claude 缓存连续对话轮数").selectOption("5")
  await confirmSave(dialog)
  const cacheExpected = clone(qualityExpected)
  cacheExpected.degradation_enabled = false
  cacheExpected.cache_enabled = true
  cacheExpected.profiles.anthropic.cache_enabled = true
  cacheExpected.profiles.anthropic.cache = { model: "cache-only-model", protocol: "anthropic", rounds: 5 }
  assert.deepEqual(putBodies.at(-1), { stationID: 1, body: cacheExpected })
  console.log("PASS: cache-only Claude choice/model/protocol/3..5 rounds is independent of retained GPT quality")

  // Both main features and both types: all four independent model values, judge/method/effort and protocol.
  await qualitySwitch().click()
  assert.equal(await model("GPT 降智调用模型").inputValue(), "quality-only-model")
  await model("GPT 降智调用模型").fill("gpt-quality-model")
  await model("GPT 降智评审模型").fill("gpt-judge-model")
  await model("GPT 降智请求协议").selectOption("chat")
  await typeSwitch("anthropic", "quality").click()
  await model("Claude 降智调用模型").fill("claude-quality-model")
  await model("Claude 降智评审模型").fill("claude-judge-model")
  await model("Claude 降智测试方式").selectOption("candy")
  await model("Claude 降智思考强度").selectOption("medium")
  await model("Claude 降智请求协议").selectOption("anthropic")
  await model("Claude 降智历史保留条数").fill("17")
  await dialog.getByRole("switch", { name: "Claude 自动降智后关闭账号", exact: true }).click()
  await typeSwitch("openai", "cache").click()
  assert.equal(await saveButton().isDisabled(), true)
  await model("GPT 缓存测试模型").fill("gpt-cache-model")
  await model("GPT 缓存请求协议").selectOption("responses")
  await model("GPT 缓存连续对话轮数").selectOption("3")
  await model("Claude 缓存测试模型").fill("claude-cache-model")
  for (const [type, feature, label, value] of [["openai", "quality", "GPT 降智调用模型", "gpt-quality-model"], ["anthropic", "quality", "Claude 降智调用模型", "claude-quality-model"], ["openai", "cache", "GPT 缓存测试模型", "gpt-cache-model"], ["anthropic", "cache", "Claude 缓存测试模型", "claude-cache-model"]]) {
    await typeSwitch(type, feature).click()
    assert.equal(await model(label).count(), 0, `${label} fields hide when that feature's type is off`)
    await typeSwitch(type, feature).click()
    assert.equal(await model(label).inputValue(), value, `${label} draft survives its type switch`)
  }
  await model("Claude 缓存测试模型").fill("")
  assert.equal(await saveButton().isDisabled(), true, "one missing selected model invalidates the whole save")
  await model("Claude 缓存测试模型").fill("claude-cache-model")
  assert.equal(await saveButton().isDisabled(), false)
  assert.equal(await dialog.locator('input[type="number"]').count(), 2, "only quality history counts, never recurring intervals")
  assert.doesNotMatch(await dialog.innerText(), /开启监控|持续计划|周期计划|定时间隔|鹈鹕间隔|糖果间隔/)
  await saveButton().click()
  confirmation = page.getByRole("alertdialog", { name: "确认自动调用授权？", exact: true })
  const summary = await confirmation.getByLabel("自动调用授权摘要").innerText()
  for (const expected of [/GPT \/ OpenAI 降智：模型 gpt-quality-model/, /Claude \/ Anthropic 降智：模型 claude-quality-model/, /GPT \/ OpenAI 缓存：模型 gpt-cache-model；每个该类型账号最多 3 轮/, /Claude \/ Anthropic 缓存：模型 claude-cache-model；每个该类型账号最多 5 轮/]) assert.match(summary, expected)
  await waitForApi("/api/relay-stations/1/new-account-tests", "PUT", () => confirmation.getByRole("button", { name: "确认并保存", exact: true }).click())
  await dialog.getByRole("status").filter({ hasText: "自动测试设置已保存" }).waitFor()
  const bothExpected = clone(cacheExpected)
  bothExpected.degradation_enabled = true
  Object.assign(bothExpected.profiles.openai.degradation, { model: "gpt-quality-model", judge_model: "gpt-judge-model", protocol: "chat" })
  bothExpected.profiles.anthropic.degradation_enabled = true
  Object.assign(bothExpected.profiles.anthropic.degradation, { model: "claude-quality-model", judge_model: "claude-judge-model", method: "candy", effort: "medium", protocol: "anthropic", history_limit: 17, disable_on_degraded: true })
  bothExpected.profiles.openai.cache_enabled = true
  bothExpected.profiles.openai.cache = { model: "gpt-cache-model", protocol: "responses", rounds: 3 }
  bothExpected.profiles.anthropic.cache.model = "claude-cache-model"
  assert.deepEqual(putBodies.at(-1), { stationID: 1, body: bothExpected })
  console.log("PASS: both features × GPT/Claude preserve four models and independent type drafts; confirmation budgets and exact profiles-only body")

  // PUT failure preserves the exact typed draft and requires a new explicit confirmation to retry.
  await model("Claude 缓存测试模型").fill("retry-claude-cache")
  failNextPut = true
  await saveButton().click()
  confirmation = page.getByRole("alertdialog", { name: "确认自动调用授权？", exact: true })
  await waitForApi("/api/relay-stations/1/new-account-tests", "PUT", () => confirmation.getByRole("button", { name: "确认并保存", exact: true }).click())
  await dialog.getByRole("alert").filter({ hasText: "模拟保存自动测试设置失败" }).waitFor()
  assert.equal(await model("Claude 缓存测试模型").inputValue(), "retry-claude-cache")
  assert.equal(await model("GPT 缓存测试模型").inputValue(), "gpt-cache-model")
  assert.equal(await cacheSwitch().isChecked(), true)
  await confirmSave(dialog)
  bothExpected.profiles.anthropic.cache.model = "retry-claude-cache"
  assert.deepEqual(putBodies.at(-1), { stationID: 1, body: bothExpected })
  console.log("PASS: failed PUT preserves all independent models/type choices and explicit retry saves the same draft")
  await closeDialog(dialog)

  // GET failure never displays/saves false defaults; retry respects station-specific selected type/model.
  await page.getByRole("button", { name: "切换到测试站2", exact: true }).click()
  failGetStation = 2
  await page.getByTestId("active-settings").getByRole("button", { name: "新增账号自动测试", exact: true }).click()
  dialog = page.getByRole("dialog", { name: "新增账号自动测试", exact: true })
  await dialog.getByRole("alert").filter({ hasText: "模拟读取自动测试设置失败" }).waitFor()
  assert.equal(await qualitySwitch().count(), 0, "GET failure must not render defaults")
  assert.equal(await saveButton().count(), 0, "GET failure must not offer save")
  assert.equal(putBodies.filter((item) => item.stationID === 2).length, 0)
  await waitForApi("/api/relay-stations/2/new-account-tests", "GET", () => dialog.getByRole("button", { name: "重试读取设置", exact: true }).click())
  await qualitySwitch().waitFor()
  assert.equal(await model("Claude 降智调用模型").inputValue(), "station-two-degradation")
  assert.equal(await model("GPT 缓存测试模型").inputValue(), "station-two-cache")
  assert.equal(await model("GPT 缓存请求协议").inputValue(), "responses")
  assert.equal(await model("GPT 缓存连续对话轮数").inputValue(), "4")
  assert.equal(await typeSwitch("openai", "quality").isChecked(), false)
  assert.equal(await typeSwitch("anthropic", "cache").isChecked(), false)
  await screenshot("new-account-tests-station-two.png")
  await closeDialog(dialog)
  console.log("PASS: failed GET has no save/default overwrite; retry retains station-two quality/cache type isolation")

  // A delayed station-one GET is aborted when the same open component moves to station two.
  heldConfigStation = 1
  configReadGate = new Promise((resolve) => { releaseConfigRead = resolve })
  await page.getByRole("button", { name: "切换到测试站1", exact: true }).click()
  const heldRequest = page.waitForRequest((request) => new URL(request.url()).pathname === "/api/relay-stations/1/new-account-tests")
  await page.getByTestId("active-settings").getByRole("button", { name: "新增账号自动测试", exact: true }).click()
  await heldRequest
  const inPlaceSwitch = page.getByRole("button", { name: "切换到测试站2", exact: true, includeHidden: true })
  await inPlaceSwitch.evaluate((button) => button.click())
  dialog = page.getByRole("dialog", { name: "新增账号自动测试", exact: true })
  await model("Claude 降智调用模型").waitFor()
  releaseConfigRead()
  heldConfigStation = null
  configReadGate = null
  assert.equal(await model("Claude 降智调用模型").inputValue(), "station-two-degradation")
  assert.equal(await model("GPT 缓存测试模型").inputValue(), "station-two-cache")
  assert.equal(await saveButton().isDisabled(), true)
  await closeDialog(dialog)
  console.log("PASS: same-component station change ignores aborted stale GET and cannot save another station's draft")

  // Return to station one: both type drafts persist; dialog local scrolling and all selects/inputs use 40px at 390px.
  dialog = await openSettings(1)
  assert.equal(await model("GPT 降智调用模型").inputValue(), "gpt-quality-model")
  assert.equal(await model("Claude 降智调用模型").inputValue(), "claude-quality-model")
  assert.equal(await model("GPT 缓存测试模型").inputValue(), "gpt-cache-model")
  assert.equal(await model("Claude 缓存测试模型").inputValue(), "retry-claude-cache")
  await page.setViewportSize({ width: 390, height: 844 })
  await assertMobileDialog(dialog)
  for (const label of ["GPT 降智调用模型", "GPT 降智测试方式", "GPT 降智评审模型", "Claude 降智请求协议", "Claude 降智历史保留条数", "GPT 缓存测试模型", "Claude 缓存请求协议", "Claude 缓存连续对话轮数"]) await assertControlHeight(model(label), label)
  assert.ok(await dialog.evaluate((node) => [...node.querySelectorAll("*")].some((element) => getComputedStyle(element).overflowY === "auto" && element.scrollHeight > element.clientHeight)), "settings has a local scrolling body")
  await model("Claude 缓存连续对话轮数").scrollIntoViewIfNeeded()
  const settingsScreenshot = await screenshot("new-account-tests-settings-mobile.png")
  await model("GPT 降智调用模型").fill("gpt-quality-model-mobile")
  await saveButton().click()
  confirmation = page.getByRole("alertdialog", { name: "确认自动调用授权？", exact: true })
  const mobileConfirm = await confirmation.boundingBox()
  assert.ok(mobileConfirm && mobileConfirm.x >= 0 && mobileConfirm.width <= 390 && mobileConfirm.height <= 844)
  await confirmation.getByRole("button", { name: "取消", exact: true }).click()
  await confirmation.waitFor({ state: "hidden" })
  await closeDialog(dialog)
  await page.setViewportSize({ width: 1440, height: 1000 })
  console.log("PASS: persisted typed settings fit mobile390 with local scrolling/40px controls, no recurring interval and bounded fee dialog")

  // Automatic cache record reload uses wrapped terminal data.result, never POSTs a manual probe.
  const cache = page.getByTestId("active-cache").getByRole("region", { name: "账号缓存测试", exact: true })
  await cache.getByRole("button", { name: "刷新自动缓存结果", exact: true }).waitFor()
  const cachePostsBefore = apiRequests.filter(({ method, path }) => method === "POST" && path.endsWith("/cache-test")).length
  latestRecords.set("1:11", automaticRecord("completed", autoProbe))
  await cache.getByRole("button", { name: "刷新自动缓存结果", exact: true }).click()
  await cache.getByRole("status").filter({ hasText: "自动缓存测试：已完成" }).waitFor()
  assert.match(await cache.getByRole("status").innerText(), /模型：cache-model-a/)
  const autoResult = cache.getByRole("region", { name: "缓存测试结果", exact: true })
  await autoResult.getByRole("heading", { name: "观测到缓存命中", exact: true }).waitFor()
  assert.match(await autoResult.innerText(), /请求模型：cache-model-a/)
  assert.equal(apiRequests.filter(({ method, path }) => method === "POST" && path.endsWith("/cache-test")).length, cachePostsBefore)
  const cacheScreenshot = await screenshot("new-account-tests-cache-auto.png", cache)
  // A terminal skipped wrapper with result:null must render status/reason without crashing or inventing a result table.
  latestRecords.set("1:11", automaticRecord("skipped", null))
  await cache.getByRole("button", { name: "刷新自动缓存结果", exact: true }).click()
  await cache.getByRole("status").filter({ hasText: "自动缓存测试：已跳过" }).waitFor()
  assert.equal(await cache.getByRole("region", { name: "缓存测试结果", exact: true }).count(), 0)
  assert.equal(apiRequests.filter(({ method, path }) => method === "POST" && path.endsWith("/cache-test")).length, cachePostsBefore)
  console.log("PASS: wrapped automatic cache result reload displays terminal completed/skipped states without POSTing")

  // Manual Claude flow has independent rounds, exact paid-call authorization, and real usage buckets.
  const roundsControl = cache.getByRole("combobox", { name: "连续对话轮数", exact: true })
  assert.match(await roundsControl.innerText(), /3 轮/)
  await assertControlHeight(roundsControl, "manual rounds select")
  await cache.getByRole("combobox", { name: "请求协议", exact: true }).click()
  await page.getByRole("option", { name: "Anthropic Messages", exact: true }).click()
  await roundsControl.click()
  await page.getByRole("option", { name: "5 轮", exact: true }).click()
  const beforeManualCancel = manualCachePosts.length
  await cache.getByRole("button", { name: "开始缓存测试", exact: true }).click()
  let manualConfirmation = page.getByRole("alertdialog", { name: "确认发送真实缓存测试？", exact: true })
  assert.match(await manualConfirmation.innerText(), /最多 5 轮连续对话/)
  assert.match(await manualConfirmation.innerText(), /真实回复历史/)
  await manualConfirmation.getByRole("button", { name: "取消", exact: true }).click()
  assert.equal(manualCachePosts.length, beforeManualCancel)
  assert.match(await roundsControl.innerText(), /5 轮/)
  async function runManual(kind, rounds) {
    manualCacheReplies.push(manualProbe(kind, rounds))
    await cache.getByRole("button", { name: "开始缓存测试", exact: true }).click()
    manualConfirmation = page.getByRole("alertdialog", { name: "确认发送真实缓存测试？", exact: true })
    await waitForApi("/api/relay-stations/1/accounts/11/cache-test", "POST", () => manualConfirmation.getByRole("button", { name: "确认并发送", exact: true }).click())
    await cache.getByRole("region", { name: "缓存测试结果", exact: true }).getByText(`模拟手动 ${kind} 结果`, { exact: true }).waitFor()
    assert.deepEqual(manualCachePosts.at(-1), { model: "cache-model-a", protocol: "anthropic", mode: "direct_upstream", confirm: true, rounds })
  }
  await runManual("split", 5)
  const manualResult = cache.getByRole("region", { name: "缓存测试结果", exact: true })
  assert.equal(await manualResult.locator("tbody tr").count(), 5)
  const splitCells = await manualResult.locator("tbody tr").first().locator("td").allTextContents()
  assert.deepEqual(splitCells.slice(2, 4), ["100", "100"])
  assert.match(splitCells[4], /800 \/ 80\.0%/)
  assert.equal(splitCells[5], "1,000")
  assert.equal(splitCells[6], "8")
  assert.match(await manualResult.getByRole("group", { name: "总体缓存用量", exact: true }).innerText(), /总体缓存比例\s*80\.0%/)
  console.log(`SCREENSHOT: ${await screenshot("new-account-tests-cache-anthropic.png", cache)}`)
  console.log("PASS: Claude Anthropic 5-round selection, cancel/no POST, exact payload and 100+100+800=1000 / 80% buckets")

  await roundsControl.click()
  await page.getByRole("option", { name: "3 轮", exact: true }).click()
  await runManual("near", 3)
  assert.match(await manualResult.innerText(), /99\.9864%/)
  assert.match(await manualResult.innerText(), /仍 3 tokens 未读取缓存/)
  assert.doesNotMatch(await manualResult.locator("tbody").innerText(), /100\.0%/)
  console.log(`SCREENSHOT: ${await screenshot("new-account-tests-cache-near100.png", cache)}`)
  await runManual("unknown", 3)
  const partialCells = await manualResult.locator("tbody tr").last().locator("td").allTextContents()
  assert.equal(partialCells[2], "100")
  assert.equal(partialCells[3], "未知")
  assert.match(partialCells[4], /800 \/ 未知/)
  assert.equal(partialCells[5], "未知")
  const partialTotals = await manualResult.getByRole("group", { name: "总体缓存用量", exact: true }).innerText()
  assert.match(partialTotals, /总体缓存读取\s*未知/)
  assert.match(partialTotals, /总体缓存比例\s*未知/)
  assert.match(partialTotals, /总体总输入\s*未知/)
  console.log("PASS: 3-round near-100 shows 99.9864% with 3 non-read tokens; partial usage retains known buckets and no fake total")

  latestRecords.set("1:11", automaticRecord("completed", autoProbe))
  await cache.getByRole("button", { name: "刷新自动缓存结果", exact: true }).click()
  await cache.getByRole("status").filter({ hasText: "自动缓存测试：已完成" }).waitFor()
  await manualResult.getByText("模拟自动结果命中", { exact: true }).waitFor()
  assert.match(await manualResult.locator("tbody").innerText(), /96\.0%/)
  assert.match(await manualResult.getByRole("group", { name: "总体缓存用量", exact: true }).innerText(), /总体缓存比例\s*48\.0%/)
  await cache.getByRole("button", { name: "查看本次手动结果", exact: true }).click()
  await manualResult.getByText("模拟手动 unknown 结果", { exact: true }).waitFor()
  await page.setViewportSize({ width: 390, height: 844 })
  await assertControlHeight(roundsControl, "manual mobile rounds select")
  await assertControlHeight(cache.getByRole("combobox", { name: "请求协议", exact: true }), "manual mobile protocol select")
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "manual cache result must fit 390px without page overflow")
  console.log(`SCREENSHOT: ${await screenshot("new-account-tests-cache-mobile.png", cache)}`)
  await page.setViewportSize({ width: 1440, height: 1000 })
  console.log("PASS: legacy total/read stays 96% (weighted overall 48%); manual/automatic switching and 390px/40px controls remain intact")

  // Real page smoke: the toolbar integration renders this same settings button and opens its GET endpoint.
  const realPage = page.getByTestId("real-page")
  await realPage.getByRole("button", { name: "验收甲站", exact: true }).waitFor().catch(async () => {
    await realPage.getByRole("button", { name: /验收甲站/ }).waitFor()
  })
  const expand = realPage.getByRole("button", { name: "展开账号列表", exact: true })
  if (await expand.count()) await expand.click()
  const realSettings = realPage.getByRole("button", { name: "新增账号自动测试", exact: true })
  await realSettings.waitFor()
  assert.equal(await realSettings.isDisabled(), false)
  const realReadBefore = apiRequests.filter(({ method, path }) => method === "GET" && path === "/api/relay-stations/1/new-account-tests").length
  await realSettings.click()
  const realDialog = page.getByRole("dialog", { name: "新增账号自动测试", exact: true })
  await realDialog.getByRole("switch", { name: "新增账号自动执行一次降智检测", exact: true }).waitFor()
  assert.equal(apiRequests.filter(({ method, path }) => method === "GET" && path === "/api/relay-stations/1/new-account-tests").length, realReadBefore + 1)
  await closeDialog(realDialog)
  console.log("PASS: real RelayStationsPage account toolbar renders and opens the new-account settings dialog")

  // The one-off quality wrapper is read-only and a durable skip is not a paid/manual result.
  latestQualityRecords.set("1:11", {
    account_id: 11, account_type: "openai", model: "gpt-missing-configured-model", protocol: "responses",
    status: "skipped", reason: "该账号未配置指定模型 gpt-missing-configured-model，未发送上游请求",
    created_at: "2026-01-01T12:00:00Z", finished_at: "2026-01-01T12:00:02Z", result: null,
  })
  const mutationsBeforeQuality = apiRequests.filter(({ method }) => method !== "GET").length
  await realPage.getByRole("button", { name: "查看自动缓存验收账号降智测试历史", exact: true }).click()
  const qualityDialog = page.getByRole("dialog", { name: "账号降智与缓存测试", exact: true })
  const qualityStatus = qualityDialog.getByRole("region", { name: "新增账号一次性降智检测状态", exact: true })
  await qualityStatus.getByText("自动一次性降智检测：已跳过", { exact: true }).waitFor()
  assert.match(await qualityStatus.innerText(), /GPT \/ OpenAI · 模型：gpt-missing-configured-model/)
  assert.match(await qualityStatus.innerText(), /未配置指定模型.*未发送上游请求/)
  assert.match(await qualityStatus.innerText(), /不等同于检测失败或降智/)
  assert.equal(await qualityDialog.getByRole("region", { name: "账号降智测试历史", exact: true }).locator("article").count(), 0)
  const readsBeforeQualityRefresh = latestQualityReads.length
  await waitForApi("/api/relay-stations/1/accounts/11/degradation-test/latest", "GET", () => qualityStatus.getByRole("button", { name: "刷新自动降智状态", exact: true }).click())
  await qualityStatus.getByText("自动一次性降智检测：已跳过", { exact: true }).waitFor()
  assert.equal(latestQualityReads.length, readsBeforeQualityRefresh + 1)
  assert.equal(apiRequests.filter(({ method }) => method !== "GET").length, mutationsBeforeQuality)
  await page.setViewportSize({ width: 390, height: 844 })
  await assertMobileDialog(qualityDialog)
  console.log(`SCREENSHOT: ${await screenshot("new-account-tests-quality-skipped-mobile.png", qualityDialog)}`)
  await closeDialog(qualityDialog)
  await page.setViewportSize({ width: 1440, height: 1000 })
  console.log("PASS: real account form reads latest one-off quality skipped/model-missing wrapper; refresh GET only, no result/fallback/paid request")

  assert.deepEqual(errors, [], `browser page errors: ${errors.join(" | ")}`)
  assert.deepEqual(unexpected, [], `unexpected API/external requests: ${unexpected.join(" | ")}`)
  assert.ok(latestReads.includes("1:11"), "latest cache endpoint must be read")
  console.log(`SCREENSHOT: ${settingsScreenshot}`)
  console.log(`SCREENSHOT: ${cacheScreenshot}`)
  console.log("PASS: all new-account settings/cache acceptance checks are MOCK-ONLY")
} catch (error) {
  console.error("Browser runtime errors:", errors, "Unexpected endpoints:", unexpected)
  if (page) {
    const path = resolve(screenshotDir, "new-account-tests-browser-failure.png")
    await page.screenshot({ path, fullPage: true }).catch(() => undefined)
    console.error(`FAILURE SCREENSHOT: ${path}`)
  }
  throw error
} finally {
  if (browser) await browser.close()
  await server.close()
}
