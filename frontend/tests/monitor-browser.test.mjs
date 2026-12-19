// Run with a separately installed Playwright module via PLAYWRIGHT_MODULE_PATH.
// All API calls (including writes) are mocked; the backend proxy is disabled and
// external requests are blocked. No real station data, configuration or model calls are used.
import { createRequire } from "node:module"
import { tmpdir } from "node:os"
import { dirname, join, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"
import assert from "node:assert/strict"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const { chromium } = await import(process.env.PLAYWRIGHT_MODULE_PATH
  ? pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH).href
  : pathToFileURL(requireProject.resolve("playwright")).href)
const entryID = "\0monitor-test-entry.tsx"
const tableHTML = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><div id="root"></div><script type="module" src="/__monitor-test-entry.tsx"></script></body></html>'
const tableEntry = `
import { StrictMode, useState } from 'react'
import { createRoot } from 'react-dom/client'
import { GroupManagementTest } from '/app/relay-stations-page.tsx'
import '/app/globals.css'
const groups = ['甲组', '乙组', '丙组'].map((name, index) => ({ id:index+1, external_id:101+index, name, description:'', platform:'openai', status:'active', is_exclusive:false, account_types:[], model_types:['gpt'], rate_multiplier:1, monitor_enabled:true, account_count:0, priced_account_count:0, channels:[] }))
function Harness() {
  const [stationID,setStationID]=useState(1)
  return <div style={{padding:24}}><button onClick={()=>setStationID(2)}>切换测试中转站</button><GroupManagementTest overview={{ station:{id:stationID,name:'测试站'},groups,accounts:[] }} busy={false} refreshing={false} testingGroupID={null} deletingGroupID={null} onUpdate={async()=>{}} onOrderChange={async()=>{}} onTest={()=>{}} onDelete={()=>{}} onRefresh={()=>{}} /></div>
}
createRoot(document.getElementById('root')).render(<StrictMode><Harness /></StrictMode>)
`
const publicEntryID = "\0monitor-public-test-entry.tsx"
const publicHTML = tableHTML.replace("/__monitor-test-entry.tsx", "/__monitor-public-test-entry.tsx")
const publicEntry = `
import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { BrowserRouter, Link, Route, Routes } from 'react-router-dom'
import PublicRelayMonitorPage from '/app/public-relay-monitor-page.tsx'
import '/app/globals.css'
createRoot(document.getElementById('root')).render(<StrictMode><BrowserRouter><nav><Link to="/__monitor-public-test__/1">监控测试站一</Link><Link to="/__monitor-public-test__/2">监控测试站二</Link></nav><Routes><Route path="/__monitor-public-test__/:stationID" element={<PublicRelayMonitorPage />} /></Routes></BrowserRouter></StrictMode>)
`
const port = Number(process.env.MONITOR_TEST_PORT || 3011)
const unexpectedRequests = []
const server = await createServer({
  root, configFile: `${root}/vite.config.ts`, cacheDir: join(tmpdir(), `gatewayops-monitor-vite-${process.pid}`, "node_modules", ".vite"),
  server: { host: "127.0.0.1", port, strictPort: true, watch: { ignored: ["**/*"] } },
  plugins: [{
    name: "isolated-monitor-test", enforce: "pre",
    config(config) {
      config.server ??= {}
      config.server.proxy = {}
    },
    resolveId(id) {
      if (id === "/__monitor-test-entry.tsx") return entryID
      if (id === "/__monitor-public-test-entry.tsx") return publicEntryID
    },
    async load(id) {
      if (id === entryID) return (await transformWithEsbuild(tableEntry, "monitor-test-entry.tsx", { loader: "tsx", jsx: "automatic" })).code
      if (id === publicEntryID) return (await transformWithEsbuild(publicEntry, "monitor-public-test-entry.tsx", { loader: "tsx", jsx: "automatic" })).code
    },
    transform(code, id) {
      if (id.split("?")[0] === `${root}/app/relay-stations-page.tsx`) return `${code}\nexport { GroupManagement as GroupManagementTest };`
    },
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        if (/^\/api\/public\/relay-stations\/(\d+)\/group-monitor(?:\?|$)/.test(req.url ?? "") && req.method === "GET") {
          // Defensive local mock: a rare Vite middleware race must not let a test
          // request reach the backend or make station-switch tests nondeterministic.
          const parsed = new URL(req.url ?? "/", base)
          const stationID = Number(parsed.pathname.match(/\/relay-stations\/(\d+)\//)?.[1])
          const range = parsed.searchParams.get("range") ?? "90m"
          monitorRequests.push(range)
          monitorRequestDetails.push({ stationID, range, fallback: true })
          const reply = monitorReplies.get(`${stationID}:${range}`)
          try {
            if (monitorFailures.has(range)) {
              res.statusCode = 503
              res.setHeader("Content-Type", "application/json")
              res.end(JSON.stringify({ error: "模拟监控刷新失败" }))
              return
            }
            const data = reply ? (typeof reply === "function" ? await reply() : reply) : monitorView(range, stationID)
            res.setHeader("Content-Type", "application/json")
            res.end(JSON.stringify({ data }))
          } catch (error) {
            res.statusCode = 500
            res.setHeader("Content-Type", "application/json")
            res.end(JSON.stringify({ error: error instanceof Error ? error.message : "模拟监控请求失败" }))
          }
          return
        }
        if (/^\/(?:api(?:\/|$)|healthz(?:[?\/]|$))/.test(req.url ?? "")) {
          unexpectedRequests.push(`unmocked server request: ${req.method} ${req.url}`)
          res.statusCode = 501
          res.setHeader("Content-Type", "application/json")
          res.end(JSON.stringify({ error: "MOCK-ONLY: backend access is disabled" }))
          return
        }
        if (req.url === "/__monitor-test__" || req.url?.startsWith("/__monitor-public-test__/")) {
          res.setHeader("Content-Type", "text/html")
          res.end(await server.transformIndexHtml(req.url, req.url === "/__monitor-test__" ? tableHTML : publicHTML))
          return
        }
        next()
      })
    },
  }],
})
assert.deepEqual(server.config.server.proxy, {}, "isolated Vite has no API or health proxy")
const base = `http://127.0.0.1:${port}`
const defaultConfig = { enabled: false, method: "pelican", model: "", judge_model: "", effort: "medium", interval_minutes: 15, preview_mode: "hover", result_visibility: "show" }
const configs = new Map([
  ["1:101", { ...defaultConfig, model: "model-a" }],
  ["1:102", { ...defaultConfig }],
  ["1:103", { ...defaultConfig, model: "model-c" }],
  ["2:101", { ...defaultConfig, model: "station-two-a" }],
  ["2:102", { ...defaultConfig, model: "station-two-b" }],
  ["2:103", { ...defaultConfig, model: "station-two-c" }],
])
const failures = new Set(["1:103"])
const writes = []
const errors = []
const monitorRequests = []
const monitorFailures = new Set()
const monitorReplies = new Map()
const monitorRequestDetails = []
const monitorGates = []
function monitorGate() {
  let release
  const promise = new Promise((resolve) => { release = resolve })
  const gate = { promise, release }
  monitorGates.push(gate)
  return gate
}
const artifacts = process.env.BROWSER_ARTIFACT_DIR
function monitorView(range, stationID = 1, { configurationKey = `station-${stationID}-config-a` } = {}) {
  const now = new Date().toISOString()
  const groups = [90, 70, 50, 49].map((score, index) => ({ external_id: 101 + index, name: `可用率${score}%`, description: index === 1 ? "测试分组说明，用于验证不同内容长度的卡片保持同行等高，指标按自然顺序排列。" : "", platform: "openai", rate_multiplier: index === 0 ? 1.23456 : 1, enabled: true, group_status: "active", status: "available", data_complete: true, updated_at: now, success_count: score, failure_count: 100 - score, consecutive_failures: 0, calls: [], cache_rate: index === 0 ? 0.75 : 0.5, cache_sample_count: 51, cache_prompt_tokens: index === 0 ? 12000000 : 10200000, cache_read_tokens: index === 0 ? 9000000 : 5100000, cache_rate_prompt_tokens: index === 0 ? 4000000 : 10200000, cache_rate_read_tokens: index === 0 ? 3000000 : 5100000, cache_sample_status: "ready", first_token_ms: 120, buckets: [{ start_at: now, end_at: now, total: 100, success_count: score, failure_count: 100 - score, availability: score / 100, first_token_ms: 120, data_complete: true }] }))
  groups.push({ ...groups[0], external_id: 105, name: "无请求", success_count: 0, failure_count: 0, first_token_ms: null, cache_rate: null, cache_sample_count: 0, cache_prompt_tokens: 0, cache_read_tokens: 0, cache_rate_prompt_tokens: 0, cache_rate_read_tokens: 0, cache_sample_status: "insufficient", buckets: [{ start_at: now, end_at: now, total: 0, success_count: 0, failure_count: 0, data_complete: true }] })
  for (const [index, [name, issue]] of [["分页上限组", "pagination_limit"], ["超时组", "timeout"], ["日志异常组", "upstream_error"], ["响应异常组", "invalid_response"], ["后台采集组", "collecting"], ["旧版不完整组", undefined]].entries()) {
    const ready = issue === "upstream_error"
    const buckets = name === "分页上限组"
      ? [
          { start_at: new Date(Date.parse(now) - 120000).toISOString(), end_at: new Date(Date.parse(now) - 60000).toISOString(), total: 10, success_count: 9, failure_count: 1, availability: 0.9, first_token_ms: 240, data_complete: true },
          { start_at: new Date(Date.parse(now) - 60000).toISOString(), end_at: now, total: 1000000, success_count: 1000000, failure_count: 0, availability: 1, first_token_ms: 1, data_complete: false },
          { start_at: now, end_at: new Date(Date.parse(now) + 60000).toISOString(), total: 1000000, success_count: 1000000, failure_count: 0, availability: 1, first_token_ms: 1, data_complete: false },
        ]
      : [{ start_at: now, end_at: now, total: 1000000, success_count: 1000000, failure_count: 0, availability: 1, first_token_ms: 1, data_complete: false }]
    groups.push({ ...groups[0], external_id: 106 + index, name, description: "", platform: "openai", rate_multiplier: 1, enabled: true, group_status: "active", status: "available", data_complete: false, collection_issue: issue, success_count: 1000000, failure_count: 0, first_token_ms: 1, cache_rate: ready ? 0.25 : 1, cache_sample_count: 1000000, cache_prompt_tokens: 1000000000000, cache_read_tokens: 1000000000000, cache_rate_prompt_tokens: ready ? 4000000 : 1000000000000, cache_rate_read_tokens: ready ? 1000000 : 1000000000000, cache_sample_status: ready ? "ready" : "incomplete", buckets })
  }
  if (range === "24h") {
    for (const group of groups) {
      group.data_complete = false
      group.cache_sample_status = "incomplete"
      group.buckets = group.buckets.map((bucket) => ({ ...bucket, data_complete: false }))
    }
  }
  return { station_id: stationID, station_name: "测试站", range, configuration_key: configurationKey, summary_complete: groups.every((group) => group.data_complete === true), updated_at: now, groups, summary: { total: groups.length, available: range === "24h" ? 0 : 4, idle: range === "24h" ? 0 : 1, degraded: 0, unavailable: 0, disabled: 0, unknown: range === "24h" ? groups.length : 6 } }
}
function singleMonitorView(stationID, range, name, { stale = false, refreshing = false, cold = false, score = 90, cacheRate = 0.75, latency = 120, configurationKey = `station-${stationID}-config-a`, updatedAt } = {}) {
  const data = monitorView(range, stationID, { configurationKey })
  const at = cold ? "0001-01-01T00:00:00Z" : updatedAt ?? (stale ? new Date(Date.now() - 90000).toISOString() : data.updated_at)
  data.updated_at = at
  data.stale = stale
  data.refreshing = refreshing
  const group = { ...data.groups[0], name, updated_at: at, success_count: score, failure_count: 100 - score, cache_rate: cacheRate, cache_rate_prompt_tokens: 4000000, cache_rate_read_tokens: Math.round(4000000 * cacheRate), first_token_ms: latency, buckets: [{ ...data.groups[0].buckets[0], start_at: at, end_at: at, success_count: score, failure_count: 100 - score, availability: score / 100, first_token_ms: latency }] }
  if (cold) {
    group.status = "unknown"
    group.data_complete = false
    group.collection_issue = "collecting"
    group.cache_sample_status = "incomplete"
    group.buckets = []
    group.success_count = 0
    group.failure_count = 0
    group.cache_rate = null
    group.cache_sample_count = 0
    group.cache_rate_prompt_tokens = 0
    group.cache_rate_read_tokens = 0
    group.first_token_ms = null
  }
  data.groups = [group]
  data.summary_complete = !cold
  data.summary = { total: 1, available: cold ? 0 : 1, degraded: 0, unavailable: 0, idle: 0, disabled: 0, unknown: cold ? 1 : 0 }
  return data
}
function partialMonitorView(stationID, range, name, options = {}) {
  const data = singleMonitorView(stationID, range, name, options)
  const lastComplete = completeSummary(data)
  data.stale = false
  data.refreshing = options.refreshing ?? false
  data.summary_complete = false
  data.groups = data.groups.map((group) => ({ ...group, status: "unknown", data_complete: false, collection_issue: "collecting", cache_sample_status: "incomplete", buckets: group.buckets.map((bucket) => ({ ...bucket, data_complete: false })) }))
  data.summary = { total: 1, available: 0, degraded: 0, unavailable: 0, idle: 0, disabled: 0, unknown: 1 }
  data.last_complete_summary = options.lastCompleteSummary ?? lastComplete
  return data
}
function staleProjection(data, updatedAt = new Date(Date.now() - 90000).toISOString()) {
  return { ...structuredClone(data), stale: true, refreshing: true, updated_at: updatedAt }
}
function completeSummary(data) {
  const groups = data.groups
  const buckets = groups.flatMap((group) => group.buckets ?? [])
  const total = buckets.reduce((sum, bucket) => sum + (bucket.total ?? 0), 0)
  const success = buckets.reduce((sum, bucket) => sum + (bucket.success_count ?? 0), 0)
  const cacheGroups = groups.filter((group) => group.cache_sample_status === "ready")
  const promptTokens = cacheGroups.reduce((sum, group) => sum + (group.cache_rate_prompt_tokens ?? 0), 0)
  const readTokens = cacheGroups.reduce((sum, group) => sum + (group.cache_rate_read_tokens ?? 0), 0)
  const summary = { ...data.summary, total: groups.length }
  return { station_id: data.station_id, range: data.range, configuration_key: data.configuration_key, group_ids: groups.map((group) => group.external_id), updated_at: data.updated_at, group_count: groups.length, summary, availability: total ? success / total : null, cache_rate: promptTokens ? readTokens / promptTokens : null, cache_group_count: cacheGroups.length }
}
function twoGroupMonitorView(stationID, range, {
  configurationKey = `station-${stationID}-config-a`,
  names = ["旧甲组", "旧乙组"],
  scores = [90, 60],
  cacheRates = [0.75, 0.4],
  latencies = [120, 350],
  updatedAt = new Date().toISOString(),
} = {}) {
  const data = singleMonitorView(stationID, range, names[0], { configurationKey, score: scores[0], cacheRate: cacheRates[0], latency: latencies[0], updatedAt })
  data.groups = names.map((name, index) => {
    const group = structuredClone(data.groups[0])
    const score = scores[index]
    group.external_id = 101 + index
    group.name = name
    group.updated_at = updatedAt
    group.success_count = score
    group.failure_count = 100 - score
    group.cache_rate = cacheRates[index]
    group.cache_rate_read_tokens = Math.round(4000000 * cacheRates[index])
    group.first_token_ms = latencies[index]
    group.buckets = group.buckets.map((bucket) => ({ ...bucket, start_at: updatedAt, end_at: updatedAt, success_count: score, failure_count: 100 - score, availability: score / 100, first_token_ms: latencies[index] }))
    return group
  })
  data.updated_at = updatedAt
  data.summary_complete = true
  data.summary = { total: 2, available: 2, degraded: 0, unavailable: 0, idle: 0, disabled: 0, unknown: 0 }
  return data
}
async function expectNoMonitorStatusUi(page) {
  assert.equal(await page.locator("[data-public-monitor-snapshot]").count(), 0, "no monitor loading, collecting, refreshing or failure banner is rendered")
  assert.equal(await page.getByRole("alert").count(), 0, "monitor errors do not create alert banners")
  assert.doesNotMatch(await page.locator("[data-public-page-header]").innerText(), /后台正在采集|后台正在静默采集|更新失败|读取失败|正在刷新|加载中/)
}
let browser
try {
  await server.listen()
  browser = await chromium.launch({ headless: true })
  const context = await browser.newContext({ viewport: { width: 1760, height: 1080 }, serviceWorkers: "block" })
  await context.routeWebSocket("**/*", (socket) => {
    const url = new URL(socket.url())
    if (url.protocol === "ws:" && url.host === new URL(base).host) return socket.connectToServer()
    unexpectedRequests.push(`blocked external websocket: ${socket.url()}`)
    socket.close()
  })
  await context.route("**/*", async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    if (url.origin !== base) {
      unexpectedRequests.push(`blocked external request: ${request.method()} ${request.url()}`)
      return route.abort("blockedbyclient")
    }
    if (!url.pathname.startsWith("/api/") && url.pathname !== "/healthz") {
      if (request.method() === "GET") return route.continue()
      unexpectedRequests.push(`blocked non-API write: ${request.method()} ${request.url()}`)
      return route.abort("blockedbyclient")
    }
    if (url.pathname === "/api/public/access-events" && request.method() === "POST") {
      return route.fulfill({ status: 204, body: "" })
    }
    const match = url.pathname.match(/^\/api\/relay-stations\/(\d+)\/groups\/(\d+)\/(degradation|models)$/)
    if (match) {
      const key = `${match[1]}:${match[2]}`
      if (match[3] === "models") return route.fulfill({ json: { data: ["model-a", "model-b", "model-c"] } })
      if (request.method() === "GET") {
        if (failures.has(key)) return route.fulfill({ status: 503, json: { error: "模拟配置读取失败" } })
        return route.fulfill({ json: { data: { config: configs.get(key) ?? defaultConfig, results: [] } } })
      }
      if (request.method() === "PUT") {
        const body = request.postDataJSON()
        writes.push({ key, body }); configs.set(key, body)
        await new Promise((resolve) => setTimeout(resolve, 80))
		return route.fulfill({ json: { data: { config: body, results: [] } } })
      }
    }
    const monitorMatch = url.pathname.match(/^\/api\/public\/relay-stations\/(\d+)\/group-monitor$/)
    if (monitorMatch && request.method() === "GET") {
      const range = url.searchParams.get("range") ?? "90m"
      const stationID = Number(monitorMatch[1])
      monitorRequests.push(range)
      monitorRequestDetails.push({ stationID, range })
      const reply = monitorReplies.get(`${stationID}:${range}`)
      if (monitorFailures.has(range)) return route.fulfill({ status: 503, json: { error: "模拟监控刷新失败" } })
      if (reply) {
        const data = typeof reply === "function" ? await reply() : reply
        return route.fulfill({ json: { data } })
      }
      return route.fulfill({ json: { data: monitorView(range, stationID) } })
    }
    if (/^\/api\/public\/relay-stations\/\d+\/groups\/\d+\/degradation$/.test(url.pathname)) {
      const groupID = Number(url.pathname.match(/\/groups\/(\d+)\//)?.[1])
      const candy = {id:1,method:"candy",model:"candy-model",judge_model:"judge",effort:"none",status:"normal",reason:"必须隐藏的评审理由",answer:"糖果答案 42",created_at:"2026-01-01T12:34:00Z"}
      const pelican = {id:2,method:"pelican",model:"pelican-model",judge_model:"judge",effort:"none",status:"degraded",reason:"必须隐藏的评审理由",html:"<!doctype html><html><body><p>鹈鹕 HTML 内容</p></body></html>",created_at:"2026-01-01T12:35:00Z"}
      return route.fulfill({json:{data:{config:{...defaultConfig,enabled:groupID>=101&&groupID<=103,method:"both",model:"gpt-6-astra",effort:"none",interval_minutes:30,result_visibility:groupID===103?"hide":"show"},results:groupID===101?[candy]:groupID===102?[pelican]:groupID===103?[candy]:[]}}})
    }
    unexpectedRequests.push(`unmocked API: ${request.method()} ${url.pathname}`)
    return route.fulfill({ status: 501, json: { error: `Unexpected mocked endpoint: ${request.method()} ${url.pathname}` } })
  })
  const page = await context.newPage()
  page.on("pageerror", (error) => errors.push(error.message))
  await page.goto(`${base}/__monitor-test__`)
  const a = page.getByRole("switch", { name: "甲组开启降智监控" })
  const b = page.getByRole("switch", { name: "乙组开启降智监控" })
  await a.waitFor()
  await page.waitForFunction(() => !document.querySelector('[aria-label="甲组开启降智监控"]').disabled)
  assert.equal(await b.isDisabled(), true)
  const labels = await page.locator("div.sticky.top-0").first().innerText()
  assert.match(labels, /监控\s*降智监控\s*模型价格\s*状态/)
  await a.click()
  await page.getByRole("switch", { name: "甲组关闭降智监控" }).waitFor()
  assert.equal(writes.length, 1)
  assert.equal(writes[0].key, "1:101")
  assert.equal(writes[0].body.model, "model-a")
  assert.equal(configs.get("1:102").enabled, false)
  assert.equal(await b.isDisabled(), true)
  await page.getByRole("button", { name: "配置乙组降智监控", exact: true }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("调用模型",{exact:true}).fill("model-b")
  await dialog.getByLabel("鹈鹕检测间隔（分钟）").fill("60")
  await dialog.getByLabel("糖果检测间隔（分钟）").fill("30")
  await dialog.getByRole("switch").click()
  await dialog.getByRole("button", { name: "保存配置", exact: true }).click()
  await dialog.getByText("配置已保存", { exact: true }).waitFor()
  await dialog.getByRole("button", { name: "Close", exact: true }).click()
  const enabledB = page.getByRole("switch", { name: "乙组关闭降智监控" })
  await enabledB.waitFor()
  assert.equal(await enabledB.isChecked(), true)
  assert.equal(configs.get("1:102").model, "model-b")
  assert.equal(configs.get("1:102").pelican_interval_minutes, 60)
  assert.equal(configs.get("1:102").candy_interval_minutes, 30)
  assert.equal(configs.get("1:101").model, "model-a")
  await enabledB.click()
  await page.getByRole("switch", { name: "乙组开启降智监控" }).waitFor()
  assert.equal(configs.get("1:102").enabled, false)
  assert.equal(configs.get("1:101").enabled, true)
  await page.getByRole("button", { name: "配置丙组降智监控", exact: true }).click()
  await dialog.getByRole("button", { name: "重新读取配置", exact: true }).waitFor()
  assert.equal(await dialog.getByRole("button", { name: "保存配置", exact: true }).count(), 0)
  failures.delete("1:103")
  await dialog.getByRole("button", { name: "重新读取配置", exact: true }).click()
  await dialog.getByLabel("调用模型", { exact: true }).waitFor()
  assert.equal(await dialog.getByLabel("调用模型", { exact: true }).inputValue(), "model-c")
  await dialog.getByRole("button", { name: "Close", exact: true }).click()
  await page.getByRole("button", { name: "切换测试中转站", exact: true }).click()
  await page.waitForFunction(() => !document.querySelector('[aria-label="甲组开启降智监控"]').disabled)
  await page.getByRole("switch", { name: "甲组开启降智监控" }).click()
  await page.getByRole("switch", { name: "甲组关闭降智监控" }).waitFor()
  assert.equal(writes.at(-1).key, "2:101")
  assert.equal(writes.at(-1).body.model, "station-two-a")
  if (artifacts) await page.screenshot({ path: `${artifacts}/group-management.png`, fullPage: true })
  console.log("PASS: column order, per-group toggle, config-save sync, independent methods/models, failed load retry, station scope")
  const oldCache = monitorView("90m")
  oldCache.groups = [{ ...oldCache.groups[0], name: "旧版缓存不应展示" }]
  await page.evaluate((data) => localStorage.setItem("gatewayops:group-monitor:v6:1:90m", JSON.stringify(data)), oldCache)
  monitorFailures.add("90m")
  await page.goto(`${base}/public/relay-monitor/1`)
  await page.getByRole("heading", { name: "渠道状态", exact: true }).waitFor()
  assert.equal(await page.getByRole("heading", { name: "旧版缓存不应展示", exact: true }).count(), 0)
  assert.equal(await page.locator("article").count(), 0, "obsolete partial cache is ignored; a failed first read leaves the body empty")
  assert.equal(await page.getByRole("alert").count(), 0, "read errors do not add a status banner")
  assert.doesNotMatch(await page.locator("body").innerText(), /监控读取失败|更新失败|正在采集|加载中/)
  monitorFailures.delete("90m")
  await page.getByRole("button", { name: "刷新监控", exact: true }).click()
  await page.getByRole("heading", { name: "可用率90%", exact: true }).waitFor()
  assert.equal(await page.locator("article").count(), 11, "fresh response displays current group cards")
  console.log("PASS: obsolete cache is ignored; first-read errors show no banner and fresh data renders after manual retry")
  await page.getByRole("heading", { name: "降智检测", exact: true }).first().waitFor()
  assert.equal(await page.locator("article").filter({ has: page.getByRole("heading", { name: "可用率90%", exact: true }) }).getByText("倍率 1.235x", { exact: true }).count(), 1)
  assert.equal(await page.locator("article").filter({ has: page.getByRole("heading", { name: "无请求", exact: true }) }).getByText("样本不足", { exact: true }).count(), 1)
  assert.equal(await page.locator("article").filter({ has: page.getByRole("heading", { name: "可用率90%", exact: true }) }).getByText("75.0%", { exact: true }).count(), 1)
  const monitorHeader = page.locator("[data-public-header-details]").last()
  const summaryText = await monitorHeader.innerText()
  assert.match(summaryText, /11 组 · 汇总 —/)
  assert.match(summaryText, /可用率 —/)
  assert.match(summaryText, /缓存率 — · 有效组 —\/11（按有效样本 Token 加权）/)
  assert.doesNotMatch(summaryText, /64\.8%|50\.0%|99\.\d%|100\.0%/, "mixed-time groups must not be added into a seemingly coherent headline summary")
  assert.equal(await page.locator("[data-public-monitor-snapshot]").count(), 0, "mixed completeness has no loading/collecting banner")
  assert.equal(await page.getByRole("alert").count(), 0, "mixed completeness has no warning banner")
  assert.doesNotMatch((await page.locator("article").allInnerTexts()).join("\n"), /条流式请求|prompt tokens|缓存样本：/)
  for (const [score, colorClass] of [[90, "bg-emerald-600"], [70, "bg-emerald-300"], [50, "bg-yellow-400"], [49, "bg-red-500"]]) {
    const card = page.locator("article").filter({ has: page.getByRole("heading", { name: `可用率${score}%`, exact: true }) })
    const bar = card.locator('button[role="listitem"]').first()
    assert.match(await bar.getAttribute("class"), new RegExp(colorClass))
    const style = await card.evaluate((el) => ({ shadow: getComputedStyle(el).boxShadow, radius: getComputedStyle(el).borderRadius }))
    assert.notEqual(style.shadow, "none")
    assert.ok(parseFloat(style.radius) > 12, style.radius)
    assert.doesNotMatch(await card.innerText(), /糖果题|gpt-6-astra|none|每 30 分钟|仅显示通过情况/)
  }
  for (const name of ["分页上限组", "超时组", "日志异常组", "响应异常组", "后台采集组", "旧版不完整组"]) {
    const card = page.locator("article").filter({ has: page.getByRole("heading", { name, exact: true }) })
    assert.equal(await card.getByText("未知", { exact: true }).count(), 1, "an incomplete group is visibly unknown rather than healthy")
    assert.equal(await card.getByText("正常", { exact: true }).count(), 0, "an incomplete group must not claim a healthy status")
    assert.deepEqual(await card.locator("[data-public-monitor-metrics]").evaluate((el) => [...el.children].map((metric) => metric.lastElementChild.textContent)), ["—", "—", "—"], "group-level KPI gates keep incomplete measurements unknown")
    const bars = card.locator('button[role="listitem"]')
    if (name === "分页上限组") {
      assert.equal(await bars.count(), 3, "one incomplete group has one explicitly complete bucket and two incomplete buckets")
      const completeBucket = bars.nth(0)
      assert.match(await completeBucket.getAttribute("class"), /bg-emerald-600/, "a complete bucket is colored from its own availability despite the incomplete group")
      assert.match(await completeBucket.getAttribute("aria-label"), /可用率 ≥90%，10 次请求/)
      for (const index of [1, 2]) {
        assert.match(await bars.nth(index).getAttribute("class"), /bg-zinc-300/)
        assert.doesNotMatch(await bars.nth(index).getAttribute("class"), /bg-emerald|bg-yellow|bg-red/)
        assert.match(await bars.nth(index).getAttribute("aria-label"), /未知，—$/)
      }
    } else {
      const bar = bars.first()
      assert.match(await bar.getAttribute("class"), /bg-zinc-300/)
      assert.doesNotMatch(await bar.getAttribute("class"), /bg-emerald|bg-yellow|bg-red/)
      assert.match(await bar.getAttribute("aria-label"), /未知，—$/)
    }
    assert.doesNotMatch(await card.innerText(), /日志量超出|本次采集超时|日志源暂时异常|历史日志等待更新|数据不完整/)
  }
  const partialCard = page.locator("article").filter({ has: page.getByRole("heading", { name: "分页上限组", exact: true }) })
  await partialCard.locator('button[role="listitem"]').first().hover()
  await page.getByRole("tooltip").waitFor()
  const completeTooltip = await page.getByRole("tooltip").innerText()
  assert.match(completeTooltip, /可用率/)
  assert.match(completeTooltip, /首 Token 240ms/)
  await page.getByRole("heading", { name: "渠道状态", exact: true }).hover()
  await partialCard.locator('button[role="listitem"]').nth(1).hover()
  await page.waitForFunction(() => [...document.querySelectorAll('[role="tooltip"]')].some((tooltip) => tooltip.textContent?.includes("· 未知")))
  const partialTooltip = await page.getByRole("tooltip").last().innerText()
  assert.doesNotMatch(partialTooltip, /可用率|首 Token|已采集|数据不完整|100\.0%|1ms/)
  await page.getByRole("heading", { name: "渠道状态", exact: true }).hover()
  console.log("PASS: bucket completeness reveals one complete bucket inside a partial group, while group summary/KPIs and remaining huge incomplete buckets stay neutral")
  const candyCard = page.locator("article").filter({has:page.getByRole("heading",{name:"可用率90%",exact:true})})
  const candyLabel = /2026\/1\/1 12:34.*candy-model/
  const candyBar = candyCard.getByLabel("降智检测", { exact: true }).getByLabel(candyLabel)
  await candyBar.hover()
  const candyPreview = page.locator("[data-radix-popper-content-wrapper]").last()
  await candyPreview.getByTitle("candy-model").waitFor()
  assert.match(await candyPreview.innerText(), /糖果答案 42/)
  assert.doesNotMatch(await candyPreview.innerText(), /必须隐藏的评审理由|通过检测/)
  const hint = "悬浮预览，点击查看详情"
  assert.equal(await candyCard.getByText(hint, { exact: true }).count(), 1)
  await candyBar.click()
  await page.getByRole("dialog").getByText("糖果答案 42",{exact:true}).waitFor()
  await page.getByRole("button",{name:"Close",exact:true}).click()
  const pelicanCard = page.locator("article").filter({has:page.getByRole("heading",{name:"可用率70%",exact:true})})
  const pelicanLabel = /2026\/1\/1 12:35.*pelican-model/
  const pelicanBar = pelicanCard.getByLabel("降智检测", { exact: true }).getByLabel(pelicanLabel)
  await pelicanBar.hover()
  const pelicanPreview = page.locator("[data-radix-popper-content-wrapper]").last()
  await pelicanPreview.getByTitle("pelican-model").waitFor()
  assert.equal(await pelicanPreview.locator("iframe").count(),1)
  assert.doesNotMatch(await pelicanPreview.innerText(),/必须隐藏的评审理由|未通过检测/)
  const pelicanCentering = await pelicanPreview.frameLocator("iframe").locator("html").evaluate(() => {
    const box = document.body.querySelector("p").getBoundingClientRect()
    return { dx: Math.abs(box.left + box.width / 2 - window.innerWidth / 2), dy: Math.abs(box.top + box.height / 2 - window.innerHeight / 2) }
  })
  assert.ok(pelicanCentering.dx < 2 && pelicanCentering.dy < 2, `preview content is centered on both axes: ${JSON.stringify(pelicanCentering)}`)
  console.log("PASS: pelican preview content is centered on both axes")
  const hiddenCard = page.locator("article").filter({has:page.getByRole("heading",{name:"可用率50%",exact:true})})
  assert.doesNotMatch(await hiddenCard.getByLabel("降智检测", { exact: true }).innerText(),/糖果答案 42|candy-model/)
  assert.equal(await hiddenCard.getByText(hint, { exact: true }).count(), 0)
  console.log("PASS: degradation hint only appears when public results are shown")
  const cardLayout = await page.locator("article").evaluateAll((cards) => cards.slice(0, 4).map((card) => {
    const bounds = card.getBoundingClientRect()
    const header = card.querySelector("header").getBoundingClientRect()
    const metricGrid = card.querySelector("[data-public-monitor-metrics]")
    const metrics = metricGrid.parentElement
    const labels = [...metricGrid.querySelectorAll("div > p:first-child")].map((node) => node.textContent)
    const last = card.lastElementChild.getBoundingClientRect()
    return { y: bounds.y, height: bounds.height, metricsY: metrics.getBoundingClientRect().y, headerBottom: header.bottom, marginTop: getComputedStyle(metrics).marginTop, trailingSpace: bounds.bottom - last.bottom, labels }
  }))
  const rowHeights = new Map()
  for (const card of cardLayout) {
    if (rowHeights.has(card.y)) assert.equal(card.height, rowHeights.get(card.y), "cards in the same responsive grid row have equal height")
    else rowHeights.set(card.y, card.height)
  }
  assert.ok(cardLayout.every((card) => card.marginTop === "0px"), "metrics are not pushed down with auto margins")
  for (const card of cardLayout) assert.deepEqual(card.labels, ["可用率", "缓存率", "首 Token"], "cache rate includes sample quality on the card")
  assert.ok(cardLayout[1].metricsY > cardLayout[1].headerBottom, "longer description stays above its metrics in natural flow")
  assert.equal(cardLayout[2].metricsY, cardLayout[2].headerBottom, "short description keeps metrics immediately after header")
  assert.ok(cardLayout[0].trailingSpace > 30, "short card in a row leaves unused space at the bottom")
  const monitorSection = page.locator('[aria-label="openai分组"]').first()
  for (const [width, expectedColumns] of [[320, 1], [383, 1], [384, 2], [1099, 2], [1100, 3], [1200, 3], [1650, 3], [1651, 4]]) {
    await monitorSection.evaluate((section, containerWidth) => { section.style.width = `${containerWidth}px`; section.style.maxWidth = "none" }, width)
    await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
    const actualWidth = await monitorSection.evaluate((section) => section.getBoundingClientRect().width)
    const columns = await monitorSection.locator("[data-public-monitor-grid]").evaluate((grid) => getComputedStyle(grid).gridTemplateColumns.trim().split(/\s+/).length)
    assert.equal(actualWidth, width, `monitor section reaches ${width}px for the container-query check`)
    assert.equal(columns, expectedColumns, `${width}px monitor container uses ${expectedColumns} columns`)
  }
  await monitorSection.evaluate((section) => { section.style.width = "" })
  console.log("PASS: monitor container is three columns at 1650px and four columns above 1650px")
  const firstTrendBar = page.locator("article").first().locator('button[role="listitem"]').first()
  await firstTrendBar.hover()
  const trendTooltip = page.getByRole("tooltip")
  await trendTooltip.waitFor()
  const trendTooltipText = await trendTooltip.innerText()
  assert.doesNotMatch(trendTooltipText, /次请求/)
  assert.match(trendTooltipText, /可用率/)
  assert.match(trendTooltipText, /首 Token/)
  assert.doesNotMatch(trendTooltipText, /缓存率|条流式请求|prompt tokens|缓存样本：/)
  await page.getByRole("heading", { name: "渠道状态", exact: true }).hover()
  console.log("PASS: three metric cards with cache sample quality, bucket tooltip without cache details, natural top-to-bottom content, same-row card heights, bottom whitespace and no degradation configuration summary")
  const writesBeforePublicRefresh = writes.length
  const mixedSnapshotTime = await page.locator('[data-public-page-header] time[datetime]').getAttribute("datetime")
  const mixedSnapshotMetrics = await page.locator("[data-public-monitor-metrics]").first().evaluate((el) => [...el.children].map((metric) => metric.lastElementChild.textContent))
  assert.match(await monitorHeader.innerText(), /11 组 · 汇总 —/)
  assert.match(await monitorHeader.innerText(), /可用率 —/)
  assert.match(await monitorHeader.innerText(), /缓存率 — · 有效组 —\/11（按有效样本 Token 加权）/)
  assert.doesNotMatch(await monitorHeader.innerText(), /64\.8%|50\.0%|99\.\d%|100\.0%/)
  monitorFailures.add("90m")
  await page.getByRole("button", { name: "刷新监控", exact: true }).click()
  await page.waitForFunction(() => !document.querySelector('button[aria-label="刷新监控"]')?.disabled)
  assert.equal(await page.locator("article").count(), 11, "a failed refresh retains the existing mixed-completeness cards")
  await expectNoMonitorStatusUi(page)
  assert.equal(await page.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), mixedSnapshotTime)
  assert.deepEqual(await page.locator("[data-public-monitor-metrics]").first().evaluate((el) => [...el.children].map((metric) => metric.lastElementChild.textContent)), mixedSnapshotMetrics)
  assert.match(await page.locator("article").first().innerText(), /可用率/, "completed individual groups retain their own old measurements")
  monitorFailures.delete("90m")
  const response24h = page.waitForResponse((response) => new URL(response.url()).pathname.endsWith("/group-monitor") && new URL(response.url()).searchParams.get("range") === "24h")
  await page.getByRole("tab", { name: "24小时", exact: true }).click()
  await response24h
  await page.waitForFunction(() => document.querySelector('[role="tab"][aria-selected="true"]')?.textContent === "24小时")
  await page.getByRole("heading", { name: "可用率90%", exact: true }).waitFor()
  const allIncompleteSummary = await monitorHeader.innerText()
  assert.match(allIncompleteSummary, /11 组 · 汇总 —/)
  assert.match(allIncompleteSummary, /可用率 —/)
  assert.match(allIncompleteSummary, /缓存率 — · 有效组 —\/11（按有效样本 Token 加权）/)
  assert.doesNotMatch(allIncompleteSummary, /64\.8%|50\.0%|99\.\d%|100\.0%/)
  const yesterdayResponse = page.waitForResponse((response) => new URL(response.url()).pathname.endsWith("/group-monitor") && new URL(response.url()).searchParams.get("range") === "yesterday")
  await page.getByRole("tab", { name: "昨天", exact: true }).click()
  await yesterdayResponse
  await page.waitForFunction(() => document.querySelector('[role="tab"][aria-selected="true"]')?.textContent === "昨天")
  await page.getByRole("heading", { name: "可用率90%", exact: true }).waitFor()
  assert.match(await page.locator("article").first().innerText(), /昨天 · 每格 1 小时/)
  const response90m = page.waitForResponse((response) => new URL(response.url()).pathname.endsWith("/group-monitor") && new URL(response.url()).searchParams.get("range") === "90m")
  await page.getByRole("tab", { name: "90m", exact: true }).click()
  await response90m
  await page.getByRole("heading", { name: "可用率90%", exact: true }).waitFor()
  assert.match(await monitorHeader.innerText(), /11 组 · 汇总 —/)
  assert.equal(await page.getByRole("tab").count(), 3, "public monitor exposes only the supported three ranges")
  assert.equal(await page.getByRole("tab", { name: "7d", exact: true }).count(), 0)
  assert.equal(await page.getByRole("tab", { name: "30d", exact: true }).count(), 0)
  assert.ok(monitorRequests.filter((range) => range === "90m").length >= 4)
  assert.ok(monitorRequests.includes("24h") && monitorRequests.includes("yesterday"), "supported range switches request their own window")
  assert.ok(!monitorRequests.includes("7d") && !monitorRequests.includes("30d"), "removed ranges are never requested")
  assert.equal(writes.length, writesBeforePublicRefresh, "public monitor refreshes and range switches never send writes")
  console.log("PASS: failed refresh retains completed stats; all-incomplete summary stays unknown; range switches fetch and render their own window")
  if (artifacts) await page.screenshot({ path: `${artifacts}/group-monitor-desktop.png`, fullPage: true })
  await page.setViewportSize({ width: 390, height: 844 })
  if (artifacts) await page.screenshot({ path: `${artifacts}/group-monitor-mobile.png`, fullPage: true })
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), "monitor mobile overflow")

  await page.evaluate(() => localStorage.clear())
  await page.close()

  // The remaining public-monitor scenarios use a tiny router harness so station
  // switches are client-side and keep StrictMode/abort races observable.
  const statePage = await context.newPage()
  await statePage.clock.install()
  statePage.on("pageerror", (error) => errors.push(error.message))
  const stateSummary = statePage.locator("[data-public-header-details]").last()
  const stateMetrics = statePage.locator("[data-public-monitor-metrics]")
  const clickRefresh = async () => {
    await statePage.waitForFunction(() => !document.querySelector('button[aria-label="刷新监控"]')?.disabled)
    await statePage.getByRole("button", { name: "刷新监控", exact: true }).click()
  }
  const refreshAndWait = async (stationID = 1, range = "90m", status = 200) => {
    const response = statePage.waitForResponse((item) => new URL(item.url()).pathname === `/api/public/relay-stations/${stationID}/group-monitor` && new URL(item.url()).searchParams.get("range") === range && item.status() === status)
    await clickRefresh()
    await response
    await statePage.waitForFunction(() => !document.querySelector('button[aria-label="刷新监控"]')?.disabled)
  }
  const expectMetrics = async (values) => {
    await statePage.waitForFunction((expected) => {
      const element = document.querySelector("[data-public-monitor-metrics]")
      return element && [...element.children].map((metric) => metric.lastElementChild.textContent).join("\n") === expected.join("\n")
    }, values)
    assert.deepEqual(await stateMetrics.first().evaluate((el) => [...el.children].map((metric) => metric.lastElementChild.textContent)), values)
  }
  const expectMetricLabels = async (values) => assert.deepEqual(await stateMetrics.first().evaluate((el) => [...el.children].map((metric) => metric.firstElementChild.textContent)), values)
  const expectUnknownSummary = async () => {
    const text = await stateSummary.innerText()
    assert.match(text, /汇总 —/)
    assert.match(text, /可用率 —/)
    assert.match(text, /缓存率 — · 有效组 —\/1（按有效样本 Token 加权）/)
    assert.doesNotMatch(text, /90\.0%|75\.0%|64\.8%|50\.0%/)
  }
  const expectEmptySummary = async () => {
    const text = await stateSummary.innerText()
    assert.match(text, /0 组 · 完整分组 0\/0/)
    assert.match(text, /可用率 —/)
    assert.match(text, /有效组 0\/0/)
  }
  const expectMobile = async (state) => {
    for (const width of [360, 390]) {
      await statePage.setViewportSize({ width, height: 844 })
      assert.ok(await statePage.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), `${state} mobile overflow at ${width}px`)
      await expectNoMonitorStatusUi(statePage)
    }
  }
  const coldView = singleMonitorView(1, "90m", "冷启动元数据分组", { cold: true, refreshing: true })
  const reopenedHistorical = singleMonitorView(1, "90m", "冷启动元数据分组", { stale: true, score: 80, cacheRate: 0.4, latency: 250, updatedAt: new Date(Date.now() - 90000).toISOString() })
  coldView.last_complete_summary = completeSummary(reopenedHistorical)
  monitorReplies.set("1:90m", coldView)
  const coldResponse = statePage.waitForResponse((response) => new URL(response.url()).pathname === "/api/public/relay-stations/1/group-monitor" && response.status() === 200)
  await statePage.goto(`${base}/__monitor-public-test__/1`)
  const coldTiming = (await (await coldResponse).finished(), (await coldResponse).request().timing())
  assert.ok(coldTiming.responseEnd - coldTiming.requestStart < 2000, `mock cold response is quick: ${JSON.stringify(coldTiming)}`)
  assert.equal(await statePage.getByRole("heading", { name: "冷启动元数据分组", exact: true }).count(), 1, "available cold metadata is rendered even though no metrics are known")
  assert.equal(await statePage.locator('[data-public-page-header] time[datetime="0001-01-01T00:00:00Z"]').count(), 0)
  await expectMetrics(["—", "—", "—"])
  const coldHistoricalText = await stateSummary.innerText()
  assert.match(coldHistoricalText, /可用率 80\.0%/)
  assert.match(coldHistoricalText, /缓存率 40\.0%/)
  assert.match(coldHistoricalText, /上次完整分组 1\/1/)
  assert.match(coldHistoricalText, /有效组 1\/1/)
  assert.doesNotMatch(coldHistoricalText, /汇总 —|可用率 —|缓存率 —/)
  assert.equal(await statePage.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), reopenedHistorical.updated_at, "the reopened summary displays its actual old coherent-frame timestamp")
  await expectNoMonitorStatusUi(statePage)
  const coldCard = statePage.locator("article").filter({ has: statePage.getByRole("heading", { name: "冷启动元数据分组", exact: true }) })
  assert.equal(await coldCard.getByText("未知", { exact: true }).count(), 1, "cold incomplete metrics are never styled as normal or represented as zeros")
  assert.notEqual(await coldCard.getAttribute("data-monitor-group-stale"), "true")
  await expectMobile("cold")
  await statePage.setViewportSize({ width: 1760, height: 1080 })
  const baselineView = singleMonitorView(1, "90m", "冷启动完成分组")
  monitorReplies.set("1:90m", baselineView)
  await refreshAndWait()
  await statePage.getByRole("heading", { name: "冷启动完成分组", exact: true }).waitFor()
  await expectMetrics(["90.0%", "75.0%", "120ms"])
  await expectNoMonitorStatusUi(statePage)
  assert.match(await stateSummary.innerText(), /完整分组 1\/1/)
  assert.doesNotMatch(await statePage.locator("[data-public-header-metadata]").innerText(), /秒后刷新|正在刷新/, "background cadence does not add changing text to the header")
  const cadenceCount = monitorRequests.length
  await statePage.clock.runFor(29900)
  assert.equal(monitorRequests.length, cadenceCount, "no polling before the quiet 30-second interval")
  const cadenceRequest = statePage.waitForResponse((response) => new URL(response.url()).pathname === "/api/public/relay-stations/1/group-monitor" && response.status() === 200)
  await statePage.clock.runFor(200)
  await cadenceRequest
  await statePage.waitForFunction(() => !document.querySelector('button[aria-label="刷新监控"]')?.disabled)
  assert.equal(monitorRequests.length, cadenceCount + 1, "one serial read after 30 seconds")
  await expectMetrics(["90.0%", "75.0%", "120ms"])
  await expectNoMonitorStatusUi(statePage)
  console.log("PASS: cold metadata is unknown; completed values render with silent serial 30-second polling")

  const persistedPage = await context.newPage()
  await persistedPage.clock.install()
  persistedPage.on("pageerror", (error) => errors.push(error.message))
  monitorReplies.set("1:90m", staleProjection(baselineView, baselineView.updated_at))
  const persistedResponse = persistedPage.waitForResponse((response) => new URL(response.url()).pathname === "/api/public/relay-stations/1/group-monitor" && response.status() === 200)
  await persistedPage.goto(`${base}/__monitor-public-test__/1`)
  await persistedResponse
  await persistedPage.getByRole("heading", { name: "冷启动完成分组", exact: true }).waitFor()
  assert.equal(await persistedPage.locator("article").count(), 1, "a persisted complete stale projection is visible on first entry")
  assert.equal(await persistedPage.locator('[data-slot="skeleton"]').count(), 0, "first-entry stale projection skips the cold skeleton")
  await expectNoMonitorStatusUi(persistedPage)
  assert.match(await persistedPage.locator("article").first().innerText(), /可用率/)
  assert.deepEqual(await persistedPage.locator("[data-public-monitor-metrics]").first().evaluate((el) => [...el.children].map((metric) => metric.lastElementChild.textContent)), ["90.0%", "75.0%", "120ms"])
  assert.equal(await persistedPage.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), baselineView.updated_at, "historical headline uses the exact complete-frame time")
  await persistedPage.close()
  console.log("PASS: persisted stale complete projection renders immediately on first entry without skeleton")

  const baselineTimestamp = baselineView.updated_at
  const baselineGroups = baselineView.groups
  assert.equal(baselineGroups.length, 1)
  const staleReply = staleProjection(baselineView, baselineTimestamp)
  monitorReplies.set("1:90m", staleReply)
  await clickRefresh()
  await statePage.waitForFunction(() => !document.querySelector('button[aria-label="刷新监控"]')?.disabled)
  await expectNoMonitorStatusUi(statePage)
  assert.equal(await statePage.getByRole("heading", { name: "冷启动完成分组", exact: true }).count(), 1, "same-configuration stale reply keeps the completed group identity")
  assert.equal(await statePage.locator("article").count(), 1, "a DB stale projection must not replace completed cards with skeletons")
  assert.equal(await statePage.locator('[data-slot="skeleton"]').count(), 0, "persisted stale projections never show loading skeletons")
  assert.equal(await statePage.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), baselineTimestamp, "stale refresh never advances the last-complete timestamp")
  await expectMetrics(["90.0%", "75.0%", "120ms"])
  const staleSummaryText = await stateSummary.innerText()
  assert.match(staleSummaryText, /上次完整分组 1\/1/)
  assert.match(staleSummaryText, /可用率 90\.0%/, "a complete historical frame keeps its own coherent historical summary")
  assert.match(staleSummaryText, /缓存率 75\.0% · 有效组 1\/1/)
  assert.doesNotMatch(staleSummaryText, /汇总 —|可用率 —|缓存率 —/)

  await expectMetricLabels(["可用率", "缓存率", "首 Token"])
  assert.equal(await statePage.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), baselineTimestamp)
  await expectMobile("silent refresh")

  const partialOne = partialMonitorView(1, "90m", "冷启动完成分组", { score: 10, cacheRate: 0.1, latency: 2, configurationKey: baselineView.configuration_key, updatedAt: new Date(Date.parse(baselineTimestamp) + 10000).toISOString() })
  monitorReplies.set("1:90m", partialOne)
  await refreshAndWait()
  await expectMetrics(["90.0%", "75.0%", "120ms"])
  assert.equal(await statePage.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), baselineTimestamp, "partial reply does not advance the complete snapshot time")
  const partialSummaryText = await stateSummary.innerText()
  assert.match(partialSummaryText, /上次完整分组 1\/1/)
  assert.match(partialSummaryText, /可用率 90\.0%/)
  assert.match(partialSummaryText, /缓存率 75\.0% · 有效组 1\/1/)
  assert.doesNotMatch(partialSummaryText, /汇总 —|可用率 —|缓存率 —/)
  await expectMobile("partial update")
  await statePage.setViewportSize({ width: 1760, height: 1080 })

  const partialTwo = partialMonitorView(1, "90m", "冷启动完成分组", { score: 1, cacheRate: 0.01, latency: 1, configurationKey: baselineView.configuration_key, updatedAt: new Date(Date.parse(baselineTimestamp) + 20000).toISOString() })
  monitorReplies.set("1:90m", partialTwo)
  await refreshAndWait()
  await expectMetrics(["90.0%", "75.0%", "120ms"])
  assert.equal(await statePage.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), baselineTimestamp, "repeated partial replies still preserve original completion time")
  assert.match(await stateSummary.innerText(), /可用率 90\.0%/)

  monitorFailures.add("90m")
  await refreshAndWait(1, "90m", 503)
  await expectMetrics(["90.0%", "75.0%", "120ms"])
  assert.equal(await statePage.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), baselineTimestamp, "failed GET after repeated partial responses leaves the same frame timestamp")
  assert.match(await stateSummary.innerText(), /上次完整分组 1\/1/)
  assert.match(await stateSummary.innerText(), /可用率 90\.0%/)
  assert.match(await stateSummary.innerText(), /缓存率 75\.0% · 有效组 1\/1/)
  await expectMobile("partial then failed GET")
  monitorFailures.delete("90m")
  await statePage.setViewportSize({ width: 1760, height: 1080 })
  console.log("PASS: DB/cold historical summaries, repeated partial and failed GET keep last complete metrics and original frame time")

  const newerTimestamp = new Date(Date.parse(baselineTimestamp) + 60000).toISOString()
  const newerComplete = singleMonitorView(1, "90m", "冷启动完成分组", { score: 80, cacheRate: 0.4, latency: 250, configurationKey: baselineView.configuration_key, updatedAt: newerTimestamp, refreshing: true })
  monitorReplies.set("1:90m", newerComplete)
  await refreshAndWait()
  await expectMetrics(["80.0%", "40.0%", "250ms"])
  assert.equal(await statePage.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), newerTimestamp, "a newer complete response advances the snapshot atomically even while refreshing")
  assert.equal(await statePage.locator("[data-public-monitor-metrics]").innerText().then((text) => text.includes("上次")), false, "the new complete snapshot is no longer labeled historical")
  assert.match(await stateSummary.innerText(), /完整分组 1\/1/)
  console.log("PASS: newer complete snapshot atomically replaces every metric and timestamp even with refreshing=true")

  monitorFailures.add("90m")
  await refreshAndWait(1, "90m", 503)
  await expectNoMonitorStatusUi(statePage)
  await expectMetrics(["80.0%", "40.0%", "250ms"])
  assert.equal(await statePage.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), newerTimestamp, "failed refresh retains the last complete timestamp")
  monitorFailures.delete("90m")
  console.log("PASS: failed manual refresh leaves the newest complete cards, metrics and timestamp visible")

  const changedConfiguration = singleMonitorView(1, "90m", "冷启动完成分组", { configurationKey: "station-1-config-b", score: 60, cacheRate: 0.2, latency: 400, updatedAt: new Date(Date.parse(newerTimestamp) - 30000).toISOString(), refreshing: true })
  monitorReplies.set("1:90m", staleProjection(changedConfiguration))
  await refreshAndWait()
  assert.equal(await statePage.getByRole("heading", { name: "冷启动完成分组", exact: true }).count(), 1)
  assert.equal(await statePage.locator("article").count(), 1, "configuration-key change invalidates prior metrics despite matching station/range/group metadata")
  assert.equal(await statePage.locator("article").count(), 1, "new configuration metadata is displayed immediately without skeleton")
  await expectMetrics(["60.0%", "20.0%", "400ms"])
  assert.notEqual(await statePage.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), newerTimestamp, "changed key is not mistaken for same-config timestamp continuity")
  console.log("PASS: configuration-key-only change prevents prior configuration metrics from leaking into new scope")

  for (const [configuration, groupIDs] of [["AC", [101, 103]], ["ABC", [101, 102, 103]]]) {
    const historyTimestamp = new Date(Date.parse(baselineTimestamp) - 180000).toISOString()
    const originalAB = twoGroupMonitorView(1, "90m", { configurationKey: `mock-only-AB-before-${configuration}`, names: [`${configuration}保留甲组`, `${configuration}原乙组`], updatedAt: historyTimestamp })
    monitorReplies.set("1:90m", originalAB)
    await refreshAndWait()
    await statePage.getByRole("heading", { name: `${configuration}原乙组`, exact: true }).waitFor()
    await expectMetrics(["90.0%", "75.0%", "120ms"])
    assert.match(await stateSummary.innerText(), /完整分组 2\/2/)
    assert.match(await stateSummary.innerText(), /可用率 75\.0%/)
    const groupCard = (id) => statePage.locator(`[data-monitor-group-id="${id}"]`)
    const originalATitle = await groupCard(101).locator("header > span[title]").getAttribute("title")
    const coldC = { ...singleMonitorView(1, "90m", `${configuration}新增丙组`, { cold: true }).groups[0], external_id: 103 }
    const newScope = {
      ...originalAB, configuration_key: `mock-only-${configuration}-after`, stale: true, refreshing: true, summary_complete: false,
      groups: groupIDs.map((id) => id === 103 ? coldC : { ...structuredClone(originalAB.groups.find((group) => group.external_id === id)), stale: true }),
      summary: { total: groupIDs.length, available: 0, degraded: 0, unavailable: 0, idle: 0, disabled: 0, unknown: groupIDs.length },
    }
    assert.equal(newScope.last_complete_summary, undefined, "the API does not relabel the former AB summary for a changed group set")
    monitorReplies.set("1:90m", newScope)
    await refreshAndWait()
    await statePage.getByRole("heading", { name: `${configuration}新增丙组`, exact: true }).waitFor()
    assert.equal(await statePage.locator("article").count(), groupIDs.length)
    assert.deepEqual(await statePage.locator("[data-monitor-group-id]").evaluateAll((cards) => cards.map((card) => Number(card.dataset.monitorGroupId))), groupIDs)
    await expectMetrics(["90.0%", "75.0%", "120ms"])
    await expectMetricLabels(["可用率", "缓存率", "首 Token"])
    assert.equal(await groupCard(101).getAttribute("data-monitor-group-stale"), "true")
    assert.equal(await groupCard(101).locator("header > span[title]").getAttribute("title"), originalATitle, "API-validated A keeps its original per-group collection time")
    assert.equal(await statePage.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), historyTimestamp)
    if (configuration === "AC") {
      assert.equal(await groupCard(102).count(), 0, "removed B is not restored from the previous client state")
    } else {
      assert.equal(await groupCard(102).getAttribute("data-monitor-group-stale"), "true")
      assert.deepEqual(await groupCard(102).locator("[data-public-monitor-metrics]").evaluate((el) => [...el.children].map((metric) => metric.lastElementChild.textContent)), ["60.0%", "40.0%", "350ms"])
    }
    assert.deepEqual(await groupCard(103).locator("[data-public-monitor-metrics]").evaluate((el) => [...el.children].map((metric) => metric.lastElementChild.textContent)), ["—", "—", "—"])
    assert.equal(await groupCard(103).getByText("未知", { exact: true }).count(), 1)
    assert.notEqual(await groupCard(103).getAttribute("data-monitor-group-stale"), "true", "cold C is not represented as a completed historical sample")
    const expectChangedScopeUnknownSummary = async () => {
      const text = await stateSummary.innerText()
      assert.match(text, new RegExp(`${groupIDs.length} 组 · 汇总 —`))
      assert.match(text, /可用率 —/)
      assert.match(text, new RegExp(`缓存率 — · 有效组 —/${groupIDs.length}`))
      assert.doesNotMatch(text, /上次完整分组|上次可用率|上次缓存率|上次有效组|75\.0%/)
    }
    await expectChangedScopeUnknownSummary()
    await expectNoMonitorStatusUi(statePage)
    await expectMobile(`${configuration} configuration history`)
    await statePage.setViewportSize({ width: 1760, height: 1080 })

    const independentlyCompletedAt = new Date(Date.parse(historyTimestamp) + 30000).toISOString()
    const independentC = { ...singleMonitorView(1, "90m", `${configuration}新增丙组`, { score: 20, cacheRate: 0.2, latency: 450, updatedAt: independentlyCompletedAt }).groups[0], external_id: 103 }
    const independentlyCompleted = { ...newScope, updated_at: independentlyCompletedAt, groups: newScope.groups.map((group) => group.external_id === 103 ? independentC : group) }
    assert.ok(independentlyCompleted.groups.every((group) => group.data_complete))
    monitorReplies.set("1:90m", independentlyCompleted)
    await refreshAndWait()
    await statePage.waitForFunction(() => document.querySelector('[data-monitor-group-id="103"] [data-public-monitor-metrics]')?.textContent.includes("20.0%"))
    assert.deepEqual(await groupCard(103).locator("[data-public-monitor-metrics]").evaluate((el) => [...el.children].map((metric) => metric.lastElementChild.textContent)), ["20.0%", "20.0%", "450ms"])
    await expectMetrics(["90.0%", "75.0%", "120ms"])
    assert.equal(await groupCard(101).locator("header > span[title]").getAttribute("title"), originalATitle)
    await expectChangedScopeUnknownSummary()

    const completedAt = new Date(Date.parse(historyTimestamp) + 60000).toISOString()
    const scores = { 101: 80, 102: 40, 103: 100 }
    const cacheRates = { 101: 0.4, 102: 0.25, 103: 0.8 }
    const latencies = { 101: 250, 102: 350, 103: 500 }
    const completed = {
      ...newScope, updated_at: completedAt, stale: false, refreshing: false, summary_complete: true,
      groups: groupIDs.map((id) => ({ ...singleMonitorView(1, "90m", newScope.groups.find((group) => group.external_id === id).name, { score: scores[id], cacheRate: cacheRates[id], latency: latencies[id], updatedAt: completedAt }).groups[0], external_id: id })),
      summary: { total: groupIDs.length, available: groupIDs.length, degraded: 0, unavailable: 0, idle: 0, disabled: 0, unknown: 0 },
    }
    monitorReplies.set("1:90m", completed)
    await refreshAndWait()
    await expectMetrics(["80.0%", "40.0%", "250ms"])
    assert.deepEqual(await groupCard(103).locator("[data-public-monitor-metrics]").evaluate((el) => [...el.children].map((metric) => metric.lastElementChild.textContent)), ["100.0%", "80.0%", "500ms"])
    const completedSummary = await stateSummary.innerText()
    assert.match(completedSummary, new RegExp(`完整分组 ${groupIDs.length}/${groupIDs.length}`))
    assert.ok(completedSummary.includes(`可用率 ${(groupIDs.reduce((sum, id) => sum + scores[id], 0) / groupIDs.length).toFixed(1)}%`))
    assert.ok(completedSummary.includes(`缓存率 ${(groupIDs.reduce((sum, id) => sum + cacheRates[id], 0) / groupIDs.length * 100).toFixed(1)}%`))
    assert.doesNotMatch(completedSummary, /汇总 —|上次完整分组|上次可用率|上次缓存率|上次有效组/)
    assert.equal(await statePage.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), completedAt)
    assert.equal(await statePage.locator('[data-monitor-group-stale="true"]').count(), 0)
    await expectMetricLabels(["可用率", "缓存率", "首 Token"])
    await expectNoMonitorStatusUi(statePage)
    console.log(`PASS: AB to ${configuration} accepts API-validated unchanged-group history, keeps cold groups unknown, removes absent groups and waits for a coherent new summary`)
  }

  const authoritativeEmpty = { ...singleMonitorView(1, "90m", "unused", { configurationKey: "station-1-config-c", updatedAt: new Date(Date.parse(newerTimestamp) + 30000).toISOString() }), groups: [], summary: { total: 0, available: 0, degraded: 0, unavailable: 0, idle: 0, disabled: 0, unknown: 0 }, stale: false, refreshing: false }
  monitorReplies.set("1:90m", authoritativeEmpty)
  await clickRefresh()
  await statePage.getByText("当前没有开启监控的分组", { exact: true }).waitFor()
  assert.equal(await statePage.locator("article").count(), 0, "authoritative complete empty monitor set clears old cards")
  assert.equal(await statePage.locator('[data-slot="skeleton"]').count(), 0, "authoritative empty state is not treated as loading")
  await expectEmptySummary()
  console.log("PASS: fresh complete empty configuration clears the former snapshot and displays the empty state")

  monitorReplies.set("1:90m", singleMonitorView(1, "90m", "切回前台后立即更新分组"))
  const requestsBeforeHidden = monitorRequests.length
  await statePage.evaluate(() => {
    Object.defineProperty(document, "hidden", { configurable: true, value: true })
    document.dispatchEvent(new Event("visibilitychange"))
  })
  await statePage.clock.runFor(60000)
  assert.equal(monitorRequests.length, requestsBeforeHidden, "hidden tabs do not poll in the background")
  const resumedFetch = statePage.waitForRequest((request) => new URL(request.url()).pathname === "/api/public/relay-stations/1/group-monitor" && new URL(request.url()).searchParams.get("range") === "90m")
  await statePage.evaluate(() => {
    Object.defineProperty(document, "hidden", { configurable: true, value: false })
    document.dispatchEvent(new Event("visibilitychange"))
  })
  await resumedFetch
  await statePage.getByRole("heading", { name: "切回前台后立即更新分组", exact: true }).waitFor()
  console.log("PASS: hidden tabs pause polling and visibility return immediately fetches current monitor data")

  // Ignore AbortSignal in the browser fixture on purpose. Correctness must also
  // come from response identity checks, not only transport cancellation.
  await statePage.evaluate(() => {
    const originalFetch = window.fetch.bind(window)
    window.fetch = (input, init) => String(input).includes("/group-monitor") ? originalFetch(input, { ...init, signal: undefined }) : originalFetch(input, init)
  })
  monitorReplies.set("1:90m", staleProjection(baselineView, baselineTimestamp))
  monitorReplies.set("2:90m", singleMonitorView(2, "90m", "隔离站二分组"))
  await statePage.getByRole("link", { name: "监控测试站二", exact: true }).click()
  await statePage.getByRole("heading", { name: "隔离站二分组", exact: true }).waitFor()
  const stationReturnResponse = statePage.waitForResponse((response) => new URL(response.url()).pathname === "/api/public/relay-stations/1/group-monitor" && new URL(response.url()).searchParams.get("range") === "90m")
  await statePage.getByRole("link", { name: "监控测试站一", exact: true }).click()
  await stationReturnResponse
  await statePage.getByRole("heading", { name: "冷启动完成分组", exact: true }).waitFor()
  assert.equal(await statePage.locator("article").count(), 1, "a persisted stale projection is visible immediately when returning to its station")
  assert.equal(await statePage.locator('[data-slot="skeleton"]').count(), 0)
  await expectNoMonitorStatusUi(statePage)
  assert.equal(await statePage.locator('[data-public-page-header] time[datetime]').getAttribute("datetime"), baselineTimestamp)
  await expectMetrics(["90.0%", "75.0%", "120ms"])
  for (const width of [360, 390]) {
    await statePage.setViewportSize({ width, height: 844 })
    assert.ok(await statePage.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), `return refresh mobile overflow at ${width}px`)
  }
  console.log("PASS: station switch isolates stats and returning station immediately shows its persisted stale complete snapshot")

  const rangeGate = monitorGate()
  monitorReplies.set("1:24h", async () => { await rangeGate.promise; return singleMonitorView(1, "24h", "迟到24h响应不得展示") })
  const rangeRequest = statePage.waitForRequest((request) => new URL(request.url()).pathname === "/api/public/relay-stations/1/group-monitor" && new URL(request.url()).searchParams.get("range") === "24h")
  const delayedRangeResponse = statePage.waitForResponse((response) => new URL(response.url()).pathname === "/api/public/relay-stations/1/group-monitor" && new URL(response.url()).searchParams.get("range") === "24h")
  await statePage.getByRole("tab", { name: "24小时", exact: true }).click()
  await rangeRequest
  assert.equal(await statePage.getByRole("heading", { name: "冷启动完成分组", exact: true }).count(), 0, "old range never flashes under new tab")
  monitorReplies.set("1:90m", singleMonitorView(1, "90m", "90分钟独立分组"))
  await statePage.getByRole("tab", { name: "90m", exact: true }).click()
  await statePage.getByRole("heading", { name: "90分钟独立分组", exact: true }).waitFor()
  rangeGate.release()
  await delayedRangeResponse
  await statePage.clock.runFor(50)
  assert.equal(await statePage.getByRole("heading", { name: "迟到24h响应不得展示", exact: true }).count(), 0, "completed late old-range response never replaces selected-range result")

  const stationGate = monitorGate()
  monitorReplies.set("1:90m", async () => { await stationGate.promise; return singleMonitorView(1, "90m", "迟到站一响应不得展示") })
  const stationRequest = statePage.waitForRequest((request) => new URL(request.url()).pathname === "/api/public/relay-stations/1/group-monitor" && new URL(request.url()).searchParams.get("range") === "90m")
  const lateStationResponse = statePage.waitForResponse((response) => new URL(response.url()).pathname === "/api/public/relay-stations/1/group-monitor" && new URL(response.url()).searchParams.get("range") === "90m")
  await clickRefresh()
  await stationRequest
  await statePage.getByRole("link", { name: "监控测试站二", exact: true }).click()
  await statePage.getByRole("heading", { name: "隔离站二分组", exact: true }).waitFor()
  stationGate.release()
  await lateStationResponse
  await statePage.clock.runFor(50)
  assert.equal(await statePage.getByRole("heading", { name: "迟到站一响应不得展示", exact: true }).count(), 0)
  assert.equal(await statePage.getByRole("heading", { name: "90分钟独立分组", exact: true }).count(), 0, "late station response never replaces the new station")
  assert.equal(await statePage.getByRole("heading", { name: "隔离站二分组", exact: true }).count(), 1)
  console.log("PASS: rapid range/station switches ignore late responses even when the transport ignores abort")
  monitorReplies.set("2:90m", singleMonitorView(1, "90m", "错误站点响应不得展示"))
  await refreshAndWait(2, "90m")
  await expectNoMonitorStatusUi(statePage)
  assert.equal(await statePage.getByRole("heading", { name: "隔离站二分组", exact: true }).count(), 1, "wrong-station reply cannot replace the current station's retained group")
  assert.equal(await statePage.locator("article").count(), 1, "wrong-station reply preserves same-station complete data")
  await expectMetrics(["90.0%", "75.0%", "120ms"])
  assert.equal(await statePage.getByRole("heading", { name: "错误站点响应不得展示", exact: true }).count(), 0)
  monitorReplies.set("2:90m", singleMonitorView(2, "24h", "错误区间响应不得展示"))
  await refreshAndWait(2, "90m")
  await expectNoMonitorStatusUi(statePage)
  assert.equal(await statePage.getByRole("heading", { name: "隔离站二分组", exact: true }).count(), 1, "wrong-range reply preserves same-range complete data")
  assert.equal(await statePage.getByRole("heading", { name: "错误区间响应不得展示", exact: true }).count(), 0)
  monitorReplies.delete("2:90m")
  monitorFailures.add("90m")
  await refreshAndWait(2, "90m", 503)
  await expectNoMonitorStatusUi(statePage)
  assert.equal(await statePage.locator("article").count(), 1, "failed same-scope refresh retains the last complete monitor card")
  await expectMetrics(["90.0%", "75.0%", "120ms"])
  await expectMobile("failed refresh")
  monitorFailures.delete("90m")
  monitorReplies.set("2:90m", singleMonitorView(2, "90m", "失败恢复新分组"))
  await refreshAndWait(2, "90m")
  await statePage.getByRole("heading", { name: "失败恢复新分组", exact: true }).waitFor()
  await expectNoMonitorStatusUi(statePage)
  await expectMetrics(["90.0%", "75.0%", "120ms"])
  assert.equal(writes.length, writesBeforePublicRefresh, "public cold/stale/race scenarios never write business configuration")
  console.log("PASS: station/range mismatches are rejected while same-scope complete stats survive failures and mobile notices")
  await statePage.close()
  assert.deepEqual(errors, [])
  assert.deepEqual(unexpectedRequests, [], "no external request, backend proxy access or unmocked API/write is allowed")
  console.log("PASS: four colors, larger card radius, shadows, time-range switch, mobile overflow, no browser runtime errors or external/backend access")
} catch (error) {
  if (errors.length) console.error("Browser runtime errors:", errors)
  if (unexpectedRequests.length) console.error("Unexpected mocked requests:", unexpectedRequests)
  console.error("Monitor request details:", monitorRequestDetails)
  console.error("Monitor ranges requested:", monitorRequests)
  const activePage = browser?.contexts()[0]?.pages()[0]
  if (activePage) console.error("Monitor failure page:", await activePage.locator("body").innerText())
  throw error
} finally {
  for (const gate of monitorGates) gate.release()
  if (browser) await browser.close()
  await server.close()
}
