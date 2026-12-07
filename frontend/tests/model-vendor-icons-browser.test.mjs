// MOCK-ONLY vendor icons and real public/admin pages. No backend, accounts or model calls.
// Run with PLAYWRIGHT_MODULE_PATH pointing at a separately installed Playwright ESM entry/shim.
// MODEL_VENDOR_TEST_PORT changes the isolated Vite port; MODEL_VENDOR_SCREENSHOT_DIR is optional.
import assert from "node:assert/strict"
import { mkdirSync, mkdtempSync } from "node:fs"
import { createRequire } from "node:module"
import { tmpdir } from "node:os"
import { dirname, join, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH || requireProject.resolve("playwright")).href)
const port = Number(process.env.MODEL_VENDOR_TEST_PORT || 3079)
const origin = `http://127.0.0.1:${port}`
const prefix = "/__model-vendors__"
const cache = mkdtempSync(join(tmpdir(), "gatewayops-model-vendors-"))
const screenshotDir = process.env.MODEL_VENDOR_SCREENSHOT_DIR
const unexpected = [], errors = [], writes = [], reads = []
const entryID = "\0model-vendor-icons-entry.tsx"
const unknownVendor = "MOCK-ONLY 未收录厂商"
const focus = [
  { platform: "MiniMax", id: "minimax", label: "MiniMax" },
  { platform: "GLM", id: "glm", label: "GLM" },
  { platform: "Qwen", id: "qwen", label: "Qwen" },
  { platform: "Kimi", id: "kimi", label: "Kimi" },
  { platform: unknownVendor, id: "unknown", label: unknownVendor },
]
const aliasCases = [
  { value: "Mini Max", id: "minimax", label: "MiniMax" },
  { value: "稀宇科技", id: "minimax", label: "MiniMax" },
  { value: "ChatGLM", id: "glm", label: "GLM" },
  { value: "智谱 AI", id: "zhipu", label: "智谱 AI" },
  { value: "Qwen", id: "qwen", label: "Qwen" },
  { value: "通义千问", id: "qwen", label: "Qwen" },
  { value: "Kimi AI", id: "kimi", label: "Kimi" },
  { value: "月之暗面", id: "moonshot", label: "月之暗面" },
  { value: "Open AI", id: "openai", label: "OpenAI" },
  { value: "Anthropic", id: "anthropic", label: "Anthropic" },
  { value: "谷歌", id: "google", label: "Google" },
  { value: "Deep Seek", id: "deepseek", label: "DeepSeek" },
]
const entry = `
import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { BrowserRouter, Routes, Route } from 'react-router-dom'
import { ModelVendorIcon } from '/components/model-vendor-icon.tsx'
import { PlatformBadge } from '/components/relay/platform-badge.tsx'
import { modelVendors, resolveModelVendor } from '/lib/model-vendors.ts'
import PublicRelayMonitorPage from '/app/public-relay-monitor-page.tsx'
import PublicModelPricingPage from '/app/public-model-pricing-page.tsx'
import RelayStationsPage from '/app/relay-stations-page.tsx'
import '/app/globals.css'
const aliases = ${JSON.stringify(aliasCases)}
const unknowns = [${JSON.stringify(unknownVendor)}, '', null, undefined]
window.__modelVendorCatalog = modelVendors.map(vendor => ({ id: vendor.id, label: vendor.label, matches: [vendor.id, vendor.label, ...vendor.aliases].map(value => ({ value, id: resolveModelVendor(value)?.id })) }))
function Catalog() {
  return <main data-vendor-catalog className="min-w-0 p-4 text-foreground">
    <h1 className="mb-3 text-lg font-semibold">MOCK-ONLY 厂商图标目录</h1>
    <div className="grid min-w-0 grid-cols-1 gap-2 sm:grid-cols-3 lg:grid-cols-6">
      {modelVendors.map(vendor => <article key={vendor.id} data-vendor-sample={vendor.id} className="min-w-0 rounded-lg border border-border bg-card p-3">
        <div className="mb-2 flex min-w-0 items-center gap-2"><span data-catalog-icon className="shrink-0"><ModelVendorIcon vendor={vendor.id} className="size-6" /></span><span className="min-w-0 break-words text-sm">{vendor.label}</span></div>
        <div data-catalog-badge><PlatformBadge platform={vendor.id} /></div>
      </article>)}
    </div>
    <h2 className="mb-2 mt-5 font-semibold">英文别名与中文名称</h2>
    <div className="grid min-w-0 grid-cols-1 gap-2 sm:grid-cols-3">{aliases.map((item, index) => <div key={item.value} data-alias-sample={index} className="min-w-0 rounded border border-border bg-card p-3"><p className="mb-1 break-words text-xs">{item.value}</p><PlatformBadge platform={item.value} /></div>)}</div>
    <h2 className="mb-2 mt-5 font-semibold">未知厂商保留文本</h2>
    <div className="grid min-w-0 grid-cols-1 gap-2 sm:grid-cols-3">{unknowns.map((value, index) => <div key={index} data-unknown-sample={index} className="min-w-0 rounded border border-border bg-card p-3"><PlatformBadge platform={value} /></div>)}</div>
    <div data-theme-probe className="mt-4 flex flex-wrap gap-3 rounded border border-border bg-card p-3">
      <span data-auto-monochrome><ModelVendorIcon vendor="Kimi" /></span><span data-auto-color><ModelVendorIcon vendor="MiniMax" /></span>
      <span data-light-surface className="inline-flex rounded bg-white p-2"><ModelVendorIcon vendor="Kimi" theme="light" /></span>
    </div>
    <div data-light-badge-probe className="mt-4 rounded-lg bg-white p-3 text-slate-800">
      <p className="mb-2 text-xs font-medium">MOCK-ONLY · 固定白底 PlatformBadge</p>
      <div className="flex flex-wrap gap-2">{['Kimi', 'MiniMax', 'Qwen', 'Yi', 'AWS', 'Amazon', ${JSON.stringify(unknownVendor)}].map((platform, index) => <span data-light-badge={index} key={platform}><PlatformBadge platform={platform} theme="light" /></span>)}</div>
    </div>
  </main>
}
function FixturePage({children}) { return <><p data-mock-only className="px-4 pt-2 text-xs text-muted-foreground">MOCK-ONLY · 无真实账号与上游请求</p><main style={{padding:16,minWidth:0}}>{children}</main></> }
createRoot(document.getElementById('root')).render(<StrictMode><BrowserRouter><Routes>
  <Route path="${prefix}/catalog" element={<Catalog />} />
  <Route path="${prefix}/monitor/:stationID" element={<FixturePage><PublicRelayMonitorPage /></FixturePage>} />
  <Route path="${prefix}/pricing/:stationID" element={<FixturePage><PublicModelPricingPage /></FixturePage>} />
  <Route path="${prefix}/relay" element={<FixturePage><RelayStationsPage /></FixturePage>} />
</Routes></BrowserRouter></StrictMode>)
`
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><div id="root"></div><script type="module" src="/__model-vendor-icons-entry.tsx"></script></body></html>'
const server = await createServer({
  root, configFile: `${root}/vite.config.ts`, cacheDir: join(cache, "node_modules/.vite"),
  server: { host: "127.0.0.1", port, strictPort: true, proxy: {}, watch: null },
  plugins: [{
    name: "mock-only-model-vendor-icons", enforce: "pre",
    configResolved(config) { config.server.proxy = {}; config.server.watch = null },
    resolveId(id) { if (id === "/__model-vendor-icons-entry.tsx") return entryID },
    async load(id) { if (id === entryID) return (await transformWithEsbuild(entry, "model-vendor-icons-entry.tsx", { loader: "tsx", jsx: "automatic" })).code },
    configureServer(vite) {
      vite.middlewares.use(async (req, res, next) => {
        if (/^\/(?:api(?:\/|$)|healthz(?:[?\/]|$))/.test(req.url || "")) {
          unexpected.push(`unmocked server request: ${req.method} ${req.url}`)
          res.statusCode = 501
          res.setHeader("Content-Type", "application/json")
          res.end(JSON.stringify({ error: "MOCK-ONLY: backend access is disabled" }))
          return
        }
        if (req.url?.startsWith(`${prefix}/`)) {
          res.setHeader("Content-Type", "text/html")
          res.end(await vite.transformIndexHtml(req.url, html))
          return
        }
        next()
      })
    },
  }],
})
assert.deepEqual(server.config.server.proxy, {}, "isolated Vite must disable every backend proxy")

const now = new Date().toISOString()
const station = { id: 1, name: "MOCK-ONLY 图标验收站", base_url: "https://mock-only.invalid", api_key_configured: true, auto_adjust_enabled: false, auto_adjust_no_profit_enabled: false, auto_priority_enabled: false, auto_priority_recall_enabled: false, auto_priority_recall_minutes: 180, new_account_model_type_match_mode: "keyword", new_account_model_type_match_pattern: "", last_synced_at: now }
const groups = focus.map((vendor, index) => ({ id: index + 1, external_id: 101 + index, name: `MOCK-${vendor.platform}分组`, description: "MOCK-ONLY 图标展示", platform: vendor.platform, status: "active", is_exclusive: false, account_types: ["apikey"], model_types: ["gpt"], rate_multiplier: 2, monitor_enabled: true, model_pricing_enabled: true, account_count: 1, priced_account_count: 1, channels: [] }))
const accounts = focus.map((vendor, index) => ({ external_id: 11 + index, name: `MOCK-${vendor.platform}账号`, platform: vendor.platform, type: "apikey", status: "active", schedulable: true, concurrency: 10, current_concurrency: 0, priority: index + 2, pool_mode: false, pool_mode_retry_count: 0, model_type: "gpt", user_charge_excluded: false, created_at: now, cost_multiplier: 0.5, current_min_multiplier: 2, margin: 1.5, latency_samples: [], current_groups: [groups[index]], unsafe_groups: [], no_profit_groups: [], downgrade_groups: [], suggested_group_ids: [], risk_state: "protected", can_apply: false, cache_hit_rate: 0.5, success_rate: 1 }))
const degradationConfig = { enabled: false, method: "pelican", model: "mock-candidate", judge_model: "", effort: "none", interval_minutes: 60, pelican_interval_minutes: 60, candy_interval_minutes: 10, history_limit: 100, disable_on_degraded: false, protocol: "", preview_mode: "hover", result_visibility: "show" }
const monitorGroups = groups.map((group) => ({ external_id: group.external_id, name: group.name, description: group.description, platform: group.platform, rate_multiplier: group.rate_multiplier, enabled: true, group_status: "active", status: "available", data_complete: true, updated_at: now, success_count: 90, failure_count: 10, consecutive_failures: 0, calls: [], cache_rate: 0.75, cache_sample_count: 60, cache_prompt_tokens: 4000000, cache_read_tokens: 3000000, cache_rate_prompt_tokens: 4000000, cache_rate_read_tokens: 3000000, cache_sample_status: "ready", first_token_ms: 120, buckets: [{ start_at: now, end_at: now, total: 100, success_count: 90, failure_count: 10, availability: 0.9, first_token_ms: 120, data_complete: true }] }))
const pricingCases = [...aliasCases, { value: unknownVendor, id: "unknown", label: unknownVendor }].map((vendor, index) => ({ ...vendor, model: `mock-vendor-model-${index + 1}` }))
const pricing = {
  station_id: 1, station_name: station.name, currency: "USD", updated_at: now,
  public_groups_authoritative: true, public_groups: [{ name: "MOCK-公开分组", rate_multiplier: 2 }],
  items: pricingCases.map((vendor) => ({ model: vendor.model, company: vendor.value, provider: vendor.value, platform: vendor.value, channel_id: 1, channel_name: "MOCK-ONLY 价格渠道", station_id: 1, station_name: station.name, billing_mode: "token", price_source: "channel_override", groups: ["MOCK-公开分组"], input_price: 1.5e-6, output_price: 4.5e-6, cache_read_price: 0, official_pricing: { input_price: 1.5e-6, output_price: 4.5e-6, cache_read_price: 0 }, official_pricing_source: "channel_pricing" })),
  summary: { models: pricingCases.length, companies: pricingCases.length, channels: 1, companies_list: pricingCases.map((vendor) => vendor.value), platforms: [], billing_modes: ["token"] },
}
let browser
async function openPage(path, initialModule = "accounts") {
  const context = await browser.newContext({ viewport: { width: 1700, height: 1000 }, serviceWorkers: "block", reducedMotion: "reduce" })
  await context.addInitScript((module) => {
    localStorage.setItem("uh_relay_detail_module", module)
    localStorage.setItem("uh_relay_account_risk_open", "true")
    localStorage.setItem("uh_relay_group_management_open", "true")
  }, initialModule)
  await context.route("**/*", async (route) => {
    const request = route.request(), url = new URL(request.url()), path = url.pathname, method = request.method()
    if (url.origin !== origin) {
      unexpected.push(`external ${method} ${url.href}`)
      return route.abort("blockedbyclient")
    }
    if (!path.startsWith("/api/") && path !== "/healthz") {
      if (method === "GET") return route.continue()
      unexpected.push(`non-API mutation ${method} ${path}`)
      return route.abort("blockedbyclient")
    }
    const respond = (data) => route.fulfill({ json: { data } })
    // The real pages may report public visits. This single telemetry POST is swallowed locally.
    if (method === "POST" && path === "/api/public/access-events") return route.fulfill({ status: 204, body: "" })
    if (method !== "GET") {
      writes.push(`${method} ${path}`)
      return route.fulfill({ status: 405, json: { error: "MOCK-ONLY: writes are forbidden" } })
    }
    reads.push(path)
    if (path === "/api/public/relay-stations/1/group-monitor") return respond({ station_id: 1, station_name: station.name, range: url.searchParams.get("range") || "90m", configuration_key: "mock-only-vendors", summary_complete: true, updated_at: now, groups: monitorGroups, summary: { total: focus.length, available: focus.length, idle: 0, degraded: 0, unavailable: 0, disabled: 0, unknown: 0 } })
    if (path === "/api/public/relay-stations/1/model-pricing") return respond(pricing)
    if (/^\/api\/public\/relay-stations\/1\/groups\/\d+\/degradation$/.test(path)) return respond({ config: degradationConfig, results: [] })
    if (path === "/api/relay-stations") return respond([station])
    if (path === "/api/sync-settings") return respond({ relay_rate_enabled: false, relay_rate_interval_seconds: 10, relay_snapshot_enabled: false, relay_snapshot_interval_seconds: 3600 })
    if (path === "/api/relay-stations/1") return respond({ station, accounts, groups, summary: { account_count: accounts.length, risk_account_count: 0, no_profit_account_count: 0, no_safe_candidate_count: 0, unknown_cost_count: 0, auto_adjusted_count: 0 }, adjustments: [], monitor_channels: [], sync_available: true, range: url.searchParams.get("range") || "today", usage_complete: true, usage_failed_accounts: 0 })
    if (path === "/api/relay-stations/1/usage") return respond({ accounts: [], range: url.searchParams.get("range") || "today", complete: true, failed_accounts: 0 })
    if (path === "/api/relay-stations/1/account-degradation/latest" || path === "/api/relay-stations/1/new-account-tests/status") return respond({})
    if (/^\/api\/relay-stations\/1\/groups\/\d+\/degradation$/.test(path)) return respond({ config: degradationConfig, results: [] })
    if (/^\/api\/relay-stations\/1\/accounts\/\d+\/degradation\/config$/.test(path)) return respond(degradationConfig)
    if (/^\/api\/relay-stations\/1\/accounts\/\d+\/degradation$/.test(path)) return respond({ results: [] })
    if (/^\/api\/relay-stations\/1\/accounts\/\d+\/(cache-test|degradation-test)\/latest$/.test(path)) return respond(null)
    if (/^\/api\/relay-stations\/1\/(groups|accounts)\/\d+\/models$/.test(path)) return respond(["mock-candidate"])
    unexpected.push(`unmocked API ${method} ${path}`)
    return route.fulfill({ status: 501, json: { error: "MOCK-ONLY: unexpected endpoint" } })
  })
  await context.routeWebSocket("**/*", (socket) => {
    if (new URL(socket.url()).host === new URL(origin).host) return socket.connectToServer()
    unexpected.push(`external websocket ${socket.url()}`)
    socket.close()
  })
  const page = await context.newPage()
  page.setDefaultTimeout(15000)
  page.on("pageerror", (error) => errors.push(error.message))
  page.on("console", (message) => { if (message.type() === "error") errors.push(`console: ${message.text()}`) })
  await page.goto(`${origin}${prefix}/${path}`)
  return { page, context }
}
async function theme(page, dark) {
  await page.evaluate((value) => document.documentElement.classList.toggle("dark", value), dark)
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
}
async function assertNoOverflow(page, label) {
  const size = await page.evaluate(() => ({ width: document.documentElement.scrollWidth, viewport: innerWidth }))
  assert.ok(size.width <= size.viewport + 1, `${label}: root overflows ${size.width}/${size.viewport}`)
}
async function assertIcons(scope, label) {
  const images = scope.locator("img[data-model-vendor]")
  assert.ok(await images.count() > 0, `${label}: real vendor images must exist`)
  await images.evaluateAll((nodes) => Promise.all(nodes.map((image) => image.decode())))
  const invalid = await images.evaluateAll((nodes) => nodes.filter((image) => {
    const rect = image.getBoundingClientRect()
    // Desktop-only pricing filters are deliberately hidden on phones, but their assets still decode.
    return !image.complete || image.naturalWidth <= 0 || image.naturalHeight <= 0 || (image.getClientRects().length > 0 && (rect.width <= 0 || rect.height <= 0))
  }).map((image) => image.dataset.modelVendor))
  assert.deepEqual(invalid, [], `${label}: every asset decodes and rendered images have nonzero dimensions`)
}
async function assertIcon(scope, id, label) {
  const icon = scope.locator(`[data-model-vendor="${id}"]`)
  assert.equal(await icon.count(), 1, `${label}: expected canonical ${id} icon`)
  if (id === "unknown") {
    assert.equal(await icon.evaluate((node) => node.tagName.toLowerCase()), "svg", `${label}: unknown vendor uses SVG fallback`)
  } else {
    assert.equal(await icon.evaluate((node) => node.tagName.toLowerCase()), "img", `${label}: known vendor uses local image`)
    await assertIcons(scope, label)
  }
}
async function shot(page, name) {
  if (!screenshotDir) return
  mkdirSync(screenshotDir, { recursive: true })
  await page.screenshot({ path: join(screenshotDir, `MOCK-ONLY-${name}.png`), fullPage: true })
}
async function catalogChecks() {
  const { page, context } = await openPage("catalog")
  try {
    await page.locator("[data-vendor-sample]").first().waitFor()
    const catalog = await page.evaluate(() => window.__modelVendorCatalog)
    assert.ok(catalog.length >= 40, "catalog covers routine vendors in addition to the requested four")
    for (const vendor of catalog) {
      assert.ok(vendor.matches.every((match) => match.id === vendor.id), `${vendor.id}: declared IDs, labels and aliases resolve consistently`)
      const sample = page.locator(`[data-vendor-sample="${vendor.id}"]`)
      await assertIcon(sample.locator("[data-catalog-icon]"), vendor.id, `${vendor.id} catalog`)
      await assertIcon(sample.locator("[data-catalog-badge]"), vendor.id, `${vendor.id} badge`)
      assert.equal((await sample.locator("[data-catalog-badge]").innerText()).trim(), vendor.label)
    }
    for (const [index, alias] of aliasCases.entries()) {
      const sample = page.locator(`[data-alias-sample="${index}"]`)
      await assertIcon(sample, alias.id, `alias ${alias.value}`)
      assert.equal((await sample.locator("span[title]").innerText()).trim(), alias.label)
      assert.equal(await sample.locator("span[title]").getAttribute("title"), alias.value, "original platform value remains in the badge title")
    }
    for (let index = 0; index < 4; index++) {
      const sample = page.locator(`[data-unknown-sample="${index}"]`)
      await assertIcon(sample, "unknown", `unknown sample ${index}`)
      assert.equal((await sample.innerText()).trim(), index === 0 ? unknownVendor : "未知", "unknown vendor text is retained; empty values have a useful label")
    }
    let lightBadgeStyles
    for (const dark of [false, true]) {
      await theme(page, dark)
      const filters = await page.locator("[data-theme-probe]").evaluate((node) => Object.fromEntries([...node.children].map((child) => [child.getAttributeNames().find((name) => name.startsWith("data-")), getComputedStyle(child.querySelector("img")).filter])))
      assert.equal(filters["data-auto-monochrome"].includes("invert(1)"), dark, "monochrome auto icon follows the root theme")
      assert.equal(filters["data-auto-color"], "none", "color logo must not invert")
      assert.equal(filters["data-light-surface"], "none", "fixed light surfaces retain a dark monochrome glyph")
      for (const id of ["yi", "aws", "amazon"]) {
        const monochrome = page.locator(`[data-vendor-sample="${id}"] [data-catalog-icon] img`)
        assert.equal((await monochrome.evaluate((image) => getComputedStyle(image).filter)).includes("invert(1)"), dark, `${id}: black logo glyphs must invert on a dark page`)
      }
      const fixedStyles = await page.locator("[data-light-badge]").evaluateAll((nodes) => nodes.map((node) => {
        const badge = node.querySelector("span[title]"), icon = badge.querySelector("[data-model-vendor]"), style = getComputedStyle(badge)
        return { color: style.color, background: style.backgroundColor, border: style.borderColor, iconFilter: getComputedStyle(icon).filter }
      }))
      assert.ok(fixedStyles.every((style) => style.iconFilter === "none"), "white-surface badges never invert known or fallback icons")
      if (!dark) lightBadgeStyles = fixedStyles
      else assert.deepEqual(fixedStyles, lightBadgeStyles, "fixed white badges retain the same text/background/border colors when the root turns dark")
      for (const width of [1440, 390, 320]) {
        await page.setViewportSize({ width, height: 1000 })
        await assertIcons(page.locator("[data-vendor-catalog]"), `catalog ${width}px ${dark ? "dark" : "light"}`)
        await assertNoOverflow(page, `catalog ${width}px ${dark ? "dark" : "light"}`)
        if (width !== 320) await shot(page, `catalog-${width}-${dark ? "dark" : "light"}`)
      }
    }
    console.log(`PASS: ${catalog.length} directory icons decode, aliases and unknown text survive, themed glyphs and 320/390px layout`)
  } finally { await context.close() }
}
async function monitorChecks() {
  const { page, context } = await openPage("monitor/1")
  try {
    await page.locator("[data-monitor-group-id]").first().waitFor()
    assert.equal(await page.locator("[data-monitor-group-id]").count(), groups.length)
    for (const [index, vendor] of focus.entries()) {
      const section = page.getByRole("region", { name: `${vendor.platform}分组`, exact: true })
      const headingBadge = section.locator(":scope > div").first()
      await assertIcon(headingBadge, vendor.id, `${vendor.platform} monitor heading`)
      assert.equal((await headingBadge.locator("span[title]").innerText()).trim(), vendor.label)
      const card = page.locator(`[data-monitor-group-id="${groups[index].external_id}"]`)
      await assertIcon(card, vendor.id, `${vendor.platform} monitor card`)
      assert.equal(await card.getByRole("heading", { name: groups[index].name, exact: true }).count(), 1)
      assert.ok((await card.innerText()).includes("90.0%"), "monitor values remain visible alongside the vendor icon")
    }
    for (const dark of [false, true]) {
      await theme(page, dark)
      for (const width of [1440, 390, 320]) {
        await page.setViewportSize({ width, height: 1000 })
        await assertIcons(page.locator("[data-public-page]"), `monitor ${width}px`)
        await assertNoOverflow(page, `monitor ${width}px ${dark ? "dark" : "light"}`)
        if (width === 390) await shot(page, `monitor-${width}-${dark ? "dark" : "light"}`)
      }
    }
    console.log("PASS: real PublicRelayMonitorPage MiniMax/GLM/Qwen/Kimi headings and cards, unknown fallback, themes and phone layout")
  } finally { await context.close() }
}
async function pricingChecks() {
  const { page, context } = await openPage("pricing/1")
  try {
    await page.getByRole("heading", { name: pricingCases[0].model, exact: true }).waitFor()
    const companyHeaders = () => page.locator("section > header").filter({ has: page.locator("h2") })
    assert.equal(await companyHeaders().count(), pricingCases.length, "raw company aliases stay in independent sections")
    for (const vendor of pricingCases) {
      const header = companyHeaders().filter({ has: page.getByRole("heading", { name: vendor.value, exact: true }) })
      await assertIcon(header, vendor.id, `pricing ${vendor.value}`)
      const table = page.getByRole("table", { name: `${vendor.model}公开分组价格`, exact: true })
      assert.deepEqual(await table.locator("tbody tr").first().locator("td").allTextContents(), ["$1.5", "$4.5", "$0", ""], `${vendor.value}: base prices, zero and missing cache-write price remain unchanged`)
      assert.deepEqual(await table.locator("tbody tr").nth(1).locator("td").allTextContents(), ["$3", "$9", "$0", ""], `${vendor.value}: group multiplier and missing cache-write price remain unchanged`)
    }
    const sidebar = page.getByRole("complementary", { name: "价格筛选", exact: true })
    for (const value of ["Mini Max", "通义千问", "月之暗面"]) {
      const vendor = pricingCases.find((item) => item.value === value)
      const button = sidebar.getByRole("button").filter({ hasText: value })
      await assertIcon(button, vendor.id, `pricing sidebar ${value}`)
      await button.click()
      assert.equal(await companyHeaders().count(), 1, "company filter uses the original company value")
      assert.equal(await page.getByRole("heading", { name: vendor.model, exact: true }).count(), 1)
    }
    await sidebar.getByRole("button", { name: "重置", exact: true }).click()
    for (const dark of [false, true]) {
      await theme(page, dark)
      for (const width of [1700, 390, 320]) {
        await page.setViewportSize({ width, height: 1000 })
        await assertIcons(page.locator("[data-public-page]"), `pricing ${width}px`)
        const kimi = companyHeaders().filter({ has: page.getByRole("heading", { name: "Kimi AI", exact: true }) }).locator("img")
        assert.equal(await kimi.evaluate((image) => getComputedStyle(image).filter), "none", "pricing's fixed light company header must not invert in a dark root")
        await assertNoOverflow(page, `pricing ${width}px ${dark ? "dark" : "light"}`)
        assert.deepEqual(await page.locator("article .overflow-x-auto").evaluateAll((nodes) => nodes.filter((node) => node.scrollWidth > node.clientWidth + 1).map((node) => ({ width: node.clientWidth, scrollWidth: node.scrollWidth }))), [], `${width}px prices fit their table containers`)
        if (width === 390) await shot(page, `pricing-${width}-${dark ? "dark" : "light"}`)
      }
    }
    const select = page.getByRole("combobox", { name: "筛选模型厂商", exact: true })
    assert.deepEqual((await select.locator("option").evaluateAll((nodes) => nodes.map((node) => node.value))).sort(), ["all", ...pricingCases.map((item) => item.value)].sort(), "mobile filter options retain exact company names")
    await select.selectOption("ChatGLM")
    assert.equal(await companyHeaders().count(), 1)
    assert.equal(await companyHeaders().getByRole("heading", { name: "ChatGLM", exact: true }).count(), 1)
    await page.getByRole("button", { name: "清除筛选", exact: true }).click()
    const search = page.getByRole("textbox", { name: "搜索模型", exact: true })
    await search.fill("通义千问")
    assert.equal(await companyHeaders().count(), 1)
    assert.equal(await companyHeaders().getByRole("heading", { name: "通义千问", exact: true }).count(), 1)
    await search.fill("not-a-mock-model")
    await page.getByRole("heading", { name: "没有匹配的模型", exact: true }).waitFor()
    await page.getByRole("button", { name: "清除筛选", exact: true }).first().click()
    assert.equal(await companyHeaders().count(), pricingCases.length)
    console.log("PASS: real PublicModelPricingPage English/Chinese aliases, unchanged company grouping/filter values and prices, dark/light and 320/390px")
  } finally { await context.close() }
}
async function relayChecks() {
  const { page, context } = await openPage("relay")
  try {
    const rows = page.locator("[data-relay-account-scroll] .relay-account-grid").filter({ has: page.getByRole("checkbox", { name: /选择账号 / }) })
    await rows.first().waitFor()
    assert.equal(await rows.count(), accounts.length)
    for (const [index, vendor] of focus.entries()) {
      const row = rows.filter({ has: page.getByRole("checkbox", { name: `选择账号 ${accounts[index].name}`, exact: true }) })
      const platformCell = row.locator(":scope > div").nth(2)
      await assertIcon(platformCell, vendor.id, `${vendor.platform} account platform column`)
      assert.equal((await platformCell.innerText()).trim(), vendor.label)
      assert.equal(await platformCell.locator("span[title]").getAttribute("title"), vendor.platform)
    }
    for (const dark of [false, true]) {
      await theme(page, dark)
      for (const width of [1440, 390, 320]) {
        await page.setViewportSize({ width, height: 1000 })
        await page.getByRole("tab", { name: "账号列表", exact: true }).click()
        await assertIcons(page.locator("[data-relay-account-scroll]"), `relay account platforms ${width}px`)
        await assertNoOverflow(page, `relay accounts ${width}px ${dark ? "dark" : "light"}`)
        await page.getByRole("tab", { name: "分组管理", exact: true }).click()
        const groupRows = page.locator("[data-group-management-row]")
        await groupRows.first().waitFor()
        assert.equal(await groupRows.count(), groups.length)
        for (const [index, vendor] of focus.entries()) {
          const row = groupRows.filter({ has: page.getByRole("textbox", { name: `${groups[index].name}分组名称`, exact: true }) })
          const platformCell = row.locator(":scope > div").nth(2)
          await assertIcon(platformCell, vendor.id, `${vendor.platform} group platform column`)
          assert.equal((await platformCell.innerText()).trim(), vendor.label)
          assert.equal(await platformCell.locator("span[title]").getAttribute("title"), vendor.platform)
        }
        await assertNoOverflow(page, `relay groups ${width}px ${dark ? "dark" : "light"}`)
        if (width === 390) await shot(page, `relay-groups-${width}-${dark ? "dark" : "light"}`)
      }
    }
    console.log("PASS: real RelayStationsPage MiniMax/GLM/Qwen/Kimi group and account platform columns, raw platform titles, themes and phone layout")
  } finally { await context.close() }
}
try {
  await server.listen()
  browser = await chromium.launch({ headless: true })
  await catalogChecks()
  await monitorChecks()
  await pricingChecks()
  await relayChecks()
  for (const path of ["/api/public/relay-stations/1/group-monitor", "/api/public/relay-stations/1/model-pricing", "/api/relay-stations/1"]) assert.ok(reads.includes(path), `real page read the mocked endpoint ${path}`)
  assert.deepEqual(writes, [], "no model tests, synchronizations, account changes or backend writes")
  assert.deepEqual(unexpected, [], "all API and external requests must be explicitly mocked or blocked")
  assert.deepEqual(errors, [], "no browser script, console or resource errors")
  console.log("PASS: strict local GET mocks, swallowed telemetry only, no real backend/external requests or business writes")
  if (screenshotDir) console.log(`MOCK-ONLY screenshots: ${resolve(screenshotDir)}`)
} catch (error) {
  console.error("Mock-only browser errors:", errors)
  console.error("Unexpected requests:", unexpected)
  console.error("Forbidden writes:", writes)
  throw error
} finally {
  await browser?.close()
  await server.close()
}
