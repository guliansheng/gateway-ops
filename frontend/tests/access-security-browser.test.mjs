// Run with a separately installed Playwright module via PLAYWRIGHT_MODULE_PATH.
// This test uses an isolated Vite entry and mocks every API request.
import { createRequire } from "node:module"
import { dirname, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"
import assert from "node:assert/strict"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const { chromium } = await import(process.env.PLAYWRIGHT_MODULE_PATH
  ? pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH).href
  : pathToFileURL(requireProject.resolve("playwright")).href)
const entryID = "\0access-security-test-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><div id="root"></div><script type="module" src="/__access-security-test-entry.tsx"></script></body></html>'
const entry = `
import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { BrowserRouter, Link, Navigate, Route, Routes } from 'react-router-dom'
import SettingsPage from '/app/settings-page.tsx'
import { AccessPageReporter, PublicAccessReporter } from '/components/access-page-reporter.tsx'
import { AuthProvider } from '/lib/auth-context.tsx'
import { AuthGate } from '/components/auth/auth-gate.tsx'
import '/app/globals.css'
function Admin({ pageType = 'admin' }) { return <><AccessPageReporter pageType={pageType} /><h1>{pageType === 'login' ? '登录页' : '管理页'}</h1><Link to="/settings">进入访问记录</Link><Link to="/public/help/1">打开公开帮助</Link></> }
function Public() { return <><PublicAccessReporter /><h1>公开帮助</h1><Link to="/settings">回到管理页</Link></> }
function Settings() { return <AuthProvider><AccessPageReporter pageType="admin" /><SettingsPage /><Link to="/public/help/1">打开公开帮助</Link></AuthProvider> }
function App() { return <BrowserRouter><Routes><Route path="/login" element={<Admin pageType="login" />} /><Route path="/settings" element={<Settings />} /><Route path="/settings/access" element={<Navigate to="/settings" replace />} /><Route path="/public/help/1" element={<Public />} /><Route path="/__access-blocked-test__" element={<AuthProvider><AuthGate><h1>不应显示的业务页</h1></AuthGate></AuthProvider>} /></Routes></BrowserRouter> }
createRoot(document.getElementById('root')).render(<StrictMode><App /></StrictMode>)
`
const port = Number(process.env.ACCESS_SECURITY_TEST_PORT || 3014)
const server = await createServer({
  root,
  configFile: `${root}/vite.config.ts`,
  server: { host: "127.0.0.1", port, strictPort: true },
  plugins: [{
    name: "isolated-access-security-test",
    enforce: "pre",
    resolveId(id) { if (id === "/__access-security-test-entry.tsx") return entryID },
    async load(id) {
      if (id === entryID) return (await transformWithEsbuild(entry, "access-security-test-entry.tsx", { loader: "tsx", jsx: "automatic" })).code
    },
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        if (["/__access-blocked-test__", "/login", "/settings", "/settings/access", "/public/help/1"].includes(req.url)) {
          res.setHeader("Content-Type", "text/html")
          res.end(await server.transformIndexHtml(req.url, html))
          return
        }
        next()
      })
    },
  }],
})
const base = `http://127.0.0.1:${port}`
const events = []
const errors = []
const unexpected = []
const logQueries = []
const warningQueries = []
const saves = []
const securityPolicySaves = []
const policyKeys = ["logging_enabled", "record_public", "retention_days", "max_records", "blocking_enabled", "whitelist_scope", "ip_allowlist", "ip_blocklist", "domain_allowlist", "domain_blocklist"].sort()
let policy = { logging_enabled: true, record_public: false, retention_days: 30, max_records: 100000, blocking_enabled: true, whitelist_scope: "admin", ip_allowlist: [], ip_blocklist: [], domain_allowlist: [], domain_blocklist: [] }
const settingsView = () => ({ ...policy, current_ip: "203.0.113.10", current_domain: "admin.example.com", writer: { pending: 0, dropped: 0, write_errors: 0, suppressed: 3 } })
const sampleRecord = { id: 1, occurred_at: new Date().toISOString(), scope: "admin", kind: "login_attempt", source: "http", client_ip: "198.51.100.20", peer_ip: "127.0.0.1", domain: "admin.example.com", method: "POST", path: "/api/auth/login", status_code: 401, outcome: "login_failed", auth_status: "anonymous", attempt_username: "admin", fingerprint: "a".repeat(64), fingerprint_source: "browser", user_agent: "<script>window.auditInjected=true</script>", browser: "Chrome", os: "Linux", device: "desktop", accept_language: "zh-CN", timezone: "Asia/Shanghai", screen: "1280x800@1", origin_domain: "admin.example.com", referer_domain: "admin.example.com", duration_ms: 2 }
const sampleWarning = { client_ip: "198.51.100.20", total_requests: 135, page_requests: 35, api_requests: 100, unique_paths: 12, first_seen: new Date(Date.now() - 240000).toISOString(), last_seen: new Date().toISOString(), top_paths: [{ path: "/api/channels", requests: 70 }, { path: "/api/monitor", requests: 20 }, { path: "/settings", requests: 8 }] }
let denyAuthProbe = false
let browser
try {
  await server.listen()
  browser = await chromium.launch({ headless: true })
  const context = await browser.newContext({ viewport: { width: 1280, height: 800 }, locale: "zh-CN", timezoneId: "Asia/Shanghai" })
  await context.route("**/api/**", async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    if (request.method() === "GET" && url.pathname === "/api/auth/me") {
      if (denyAuthProbe) return route.fulfill({ status: 403, json: { error: "访问已被安全策略拒绝", code: "access_denied" } })
      return route.fulfill({ json: { username: "admin", auth_disabled: true } })
    }
    if (request.method() === "GET" && url.pathname === "/api/access-settings") return route.fulfill({ json: { data: settingsView() } })
    if (request.method() === "GET" && url.pathname === "/api/security-settings") return route.fulfill({ json: { data: { public_frame_origins: [] } } })
    if (request.method() === "PUT" && url.pathname === "/api/security-settings") {
      const origins = request.postDataJSON().public_frame_origins
      securityPolicySaves.push(origins)
      return route.fulfill({ json: { data: { public_frame_origins: origins } } })
    }
    if (request.method() === "GET" && url.pathname === "/api/access-warnings") {
      warningQueries.push(url.searchParams)
      return route.fulfill({ json: { data: { warnings: [sampleWarning], threshold: 120, window_seconds: 300, generated_at: new Date().toISOString() } } })
    }
    if (request.method() === "PUT" && url.pathname === "/api/access-settings") {
      const payload = request.postDataJSON()
      assert.deepEqual(Object.keys(payload).sort(), policyKeys)
      if (payload.ip_blocklist.includes("203.0.113.10")) return route.fulfill({ status: 400, json: { error: "新策略会封锁当前来源，请保留当前 IP" } })
      policy = structuredClone(payload)
      saves.push(structuredClone(payload))
      return route.fulfill({ json: { data: settingsView() } })
    }
    if (request.method() === "GET" && url.pathname === "/api/access-logs") {
      logQueries.push(url.searchParams)
      return route.fulfill({ json: { data: { items: [sampleRecord], total: 1, page: 1, page_size: 20, stats: { total: 1, blocked: 0, unauthorized: 1, unique_ips: 1, unique_fingerprints: 1 } } } })
    }
    if (request.method() === "POST" && ["/api/access-events", "/api/public/access-events"].includes(url.pathname)) {
      events.push({ path: url.pathname, body: request.postDataJSON(), headers: request.headers() })
      return route.fulfill({ status: 204, body: "" })
    }
    unexpected.push(`${request.method()} ${url.pathname}`)
    return route.fulfill({ status: 501, json: { error: "Unexpected mocked endpoint" } })
  })
  const page = await context.newPage()
  page.on("pageerror", (error) => errors.push(error.message))
  await page.goto(`${base}/login`)
  await page.getByRole("heading", { name: "登录页", exact: true }).waitFor()
  await page.getByRole("link", { name: "进入访问记录", exact: true }).click()
  await page.getByRole("heading", { name: "安全与运行设置", exact: true }).waitFor()
  await page.getByRole("link", { name: "打开公开帮助", exact: true }).click()
  await page.getByRole("heading", { name: "公开帮助", exact: true }).waitFor()
  await new Promise((resolve) => setTimeout(resolve, 250))

  assert.deepEqual(events.map((event) => [event.path, event.body.path, event.body.page_type]), [
    ["/api/access-events", "/login", "login"],
    ["/api/access-events", "/settings", "admin"],
    ["/api/public/access-events", "/public/help/1", "public"],
  ])
  for (const event of events) {
    assert.match(event.headers["x-gatewayops-fingerprint"] ?? "", /^[a-f0-9]{64}$/)
    assert.match(event.headers["x-gatewayops-timezone"] ?? "", /^[A-Za-z0-9_+/-]{1,64}$/)
    assert.match(event.headers["x-gatewayops-screen"] ?? "", /^[0-9]{1,5}x[0-9]{1,5}@[0-9]{1,2}(?:\.[0-9]{1,3})?$/)
    assert.equal(Object.keys(event.body).sort().join(","), "page_type,path")
    assert.equal(event.body.path.includes("?"), false)
  }
  console.log("PASS: login/admin/public SPA reporters send one bounded same-origin event each with non-persistent browser metadata and no query data")

  await page.goto(`${base}/settings/access`)
  await page.waitForURL(`${base}/settings`)
  await page.getByRole("heading", { name: "安全与运行设置", exact: true }).waitFor()
  assert.equal(await page.getByTestId("access-security").count(), 1)
  assert.equal(await page.getByText("公开页面 iframe 放行策略", { exact: true }).count(), 0)
  await page.getByRole("button", { name: "详情", exact: true }).waitFor()
  assert.equal(await page.getByLabel("访问范围", { exact: true }).inputValue(), "admin")
  assert.equal(logQueries.at(-1).get("scope"), "admin")
  assert.equal(logQueries.at(-1).get("page_size"), "20")
  const filterForm = page.getByTestId("access-log-filters")
  const filterBar = page.getByTestId("access-log-filter-bar")
  const queryButton = filterForm.getByRole("button", { name: "查询", exact: true })
  assert.deepEqual(await page.getByLabel("时间范围", { exact: true }).locator("option").evaluateAll((options) => options.map((option) => [option.value, option.textContent])), [
    ["yesterday", "昨天"], ["24", "24小时"], ["168", "最近 7 天"], ["720", "最近 30 天"], ["all", "全部"],
  ])
  const moreFilters = filterForm.getByRole("button", { name: /更多筛选/ })
  assert.equal(await filterForm.locator('button[type="submit"]').count(), 1)
  assert.equal(await filterForm.getByRole("button", { name: /^(搜索|应用筛选|刷新)$/ }).count(), 0)
  assert.equal(await page.getByLabel("请求类型", { exact: true }).count(), 0)
  assert.equal(await page.getByLabel("精确 IP 筛选").count(), 0)
  assert.equal(await moreFilters.getAttribute("aria-expanded"), "false")
  assert.ok((await page.getByLabel("访问范围", { exact: true }).boundingBox()).width <= 145)
  assert.ok((await page.getByLabel("搜索访问记录").boundingBox()).width <= 321)
  const desktopBar = await filterBar.evaluate((bar) => Array.from(bar.children, (child) => {
    const rect = child.getBoundingClientRect()
    return rect.y + rect.height / 2
  }))
  assert.ok(Math.max(...desktopBar) - Math.min(...desktopBar) <= 2, "common filters and the single query action must share one row on desktop")
  await page.getByText("135 次请求", { exact: true }).waitFor()
  await page.getByText("/api/channels", { exact: true }).waitFor()
  await queryButton.waitFor({ state: "visible" })
  await page.waitForLoadState("networkidle")
  const beforeDraft = logQueries.length
  await page.getByLabel("访问范围", { exact: true }).selectOption("all")
  await page.getByLabel("访问结果", { exact: true }).selectOption("blocked")
  await page.getByLabel("时间范围", { exact: true }).selectOption("168")
  await page.getByLabel("搜索访问记录").fill(" login ")
  await moreFilters.click()
  assert.equal(await moreFilters.getAttribute("aria-expanded"), "true")
  await page.getByLabel("请求类型", { exact: true }).selectOption("api")
  await page.getByLabel("记录来源", { exact: true }).selectOption("http")
  await page.getByLabel("精确 IP 筛选").fill(" 198.51.100.55 ")
  await page.getByLabel("指纹筛选").fill(` ${sampleRecord.fingerprint} `)
  assert.ok((await page.getByLabel("精确 IP 筛选").boundingBox()).width <= 177)
  assert.ok((await page.getByLabel("指纹筛选").boundingBox()).width <= 257)
  await filterForm.getByRole("status").filter({ hasText: "筛选条件已修改" }).waitFor()
  await page.waitForLoadState("networkidle")
  assert.equal(logQueries.length, beforeDraft, "editing any basic or advanced condition must not issue a query")
  const combinedResponse = page.waitForResponse((response) => response.url().includes("/api/access-logs?") && new URL(response.url()).searchParams.get("q") === "login")
  await queryButton.click()
  await combinedResponse
  await page.waitForLoadState("networkidle")
  assert.equal(logQueries.length, beforeDraft + 1, "one query click must send one request containing every filter")
  for (const [key, value] of Object.entries({ scope: "all", outcome: "blocked", kind: "api", source: "http", ip: "198.51.100.55", fingerprint: sampleRecord.fingerprint, q: "login", page: "1" })) {
    assert.equal(logQueries.at(-1).get(key), value)
  }
  const fromAge = Date.now() - Date.parse(logQueries.at(-1).get("from"))
  assert.ok(fromAge >= 167.9 * 3600000 && fromAge <= 168.1 * 3600000)
  const beforeYesterday = logQueries.length
  await page.getByLabel("时间范围", { exact: true }).selectOption("yesterday")
  await page.waitForLoadState("networkidle")
  assert.equal(logQueries.length, beforeYesterday, "drafting yesterday does not fetch until query is applied")
  const yesterdayResponse = page.waitForResponse((response) => response.url().includes("/api/access-logs?") && new URL(response.url()).searchParams.get("range") === "yesterday")
  await queryButton.click()
  await yesterdayResponse
  assert.equal(logQueries.at(-1).get("range"), "yesterday")
  assert.equal(logQueries.at(-1).has("from"), false, "the backend resolves the exact prior calendar day")
  assert.equal(logQueries.at(-1).has("to"), false)
  assert.equal(logQueries.at(-1).get("q"), "login")
  assert.equal(await page.getByLabel("精确 IP 筛选").inputValue(), "198.51.100.55")
  assert.equal(await filterForm.getByRole("status").count(), 0)
  await page.getByLabel("精确 IP 筛选").fill("198.51.100.56")
  const enterResponse = page.waitForResponse((response) => response.url().includes("/api/access-logs?") && new URL(response.url()).searchParams.get("ip") === "198.51.100.56")
  await page.getByLabel("精确 IP 筛选").press("Enter")
  await enterResponse
  await moreFilters.click()
  assert.equal(await moreFilters.getAttribute("aria-expanded"), "false")
  assert.match(await moreFilters.innerText(), /（4）/)
  const warningFilter = page.waitForResponse((response) => response.url().includes("/api/access-logs?") && new URL(response.url()).searchParams.get("ip") === sampleWarning.client_ip)
  await page.getByRole("button", { name: "按 IP 查看记录", exact: true }).click()
  await warningFilter
  for (const [key, value] of Object.entries({ scope: "admin", kind: "all", outcome: "all", source: "all", ip: sampleWarning.client_ip, page: "1" })) {
    assert.equal(logQueries.at(-1).get(key), value)
  }
  assert.equal(logQueries.at(-1).has("fingerprint"), false)
  assert.equal(logQueries.at(-1).has("q"), false)
  assert.equal(await page.getByLabel("访问范围", { exact: true }).inputValue(), "admin")
  assert.equal(await page.getByLabel("搜索访问记录").inputValue(), "")
  assert.match(await moreFilters.innerText(), /（1）/)
  const resetResponse = page.waitForResponse((response) => response.url().includes("/api/access-logs?") && !new URL(response.url()).searchParams.has("ip"))
  await filterForm.getByRole("button", { name: "重置", exact: true }).click()
  await resetResponse
  assert.equal(logQueries.at(-1).get("scope"), "admin")
  assert.equal(await moreFilters.getAttribute("aria-expanded"), "false")
  assert.equal(await filterForm.getByRole("status").count(), 0)
  console.log("PASS: one compact filter form applies all drafted conditions once, supports Enter, hides advanced fields and resets warning drill-down consistently")
  await page.getByRole("button", { name: "详情", exact: true }).click()
  await page.getByRole("dialog", { name: "访问详情" }).waitFor()
  await page.getByText(sampleRecord.user_agent, { exact: true }).waitFor()
  assert.equal(await page.evaluate(() => window.auditInjected), undefined)
  await page.keyboard.press("Escape")

  await page.getByRole("tab", { name: /^访问控制/ }).click()
  await page.getByText("公开页面 iframe 放行策略", { exact: true }).waitFor()
  const iframeOrigins = page.getByLabel(/允许嵌入的来源/)
  await iframeOrigins.fill("https://embed.example.com")
  const iframeSave = page.waitForResponse((response) => response.url().includes("/api/security-settings") && response.request().method() === "PUT")
  await page.getByRole("button", { name: "保存放行策略", exact: true }).click()
  await iframeSave
  assert.deepEqual(securityPolicySaves, [["https://embed.example.com"]])
  assert.equal(saves.length, 0, "iframe policy must save independently of access-control policy")
  await page.getByRole("tab", { name: "访问记录", exact: true }).click()
  assert.equal(await page.getByText("公开页面 iframe 放行策略", { exact: true }).count(), 0)
  console.log("PASS: iframe allowlist is only available under Access Control and saves through its dedicated policy endpoint")
  console.log("PASS: records default to admin scope, filters are compact, and untrusted metadata renders as text")

  const confirmSave = async () => {
    await page.getByRole("alertdialog", { name: "确认保存安全设置" }).waitFor()
    await page.getByRole("button", { name: "确认保存", exact: true }).click()
    await page.getByRole("alertdialog").waitFor({ state: "hidden" })
  }
  await page.getByRole("button", { name: "拉黑 198.51.100.20", exact: true }).click()
  assert.equal(saves.length, 0)
  await confirmSave()
  assert.deepEqual(saves[0].ip_blocklist, ["198.51.100.20"])
  assert.equal(saves[0].record_public, false)

  await page.getByRole("tab", { name: /^记录设置/ }).click()
  await page.getByLabel("保留天数", { exact: true }).fill("7")
  await page.getByRole("switch", { name: "同时记录公开页面与接口", exact: true }).click()
  await page.getByRole("tab", { name: /^访问控制/ }).click()
  await page.getByLabel("IP 白名单", { exact: true }).fill("203.0.113.10\n2001:db8::/48")
  await page.getByLabel("IP 黑名单", { exact: true }).fill("198.51.100.20\n198.51.100.55\n198.51.100.55")
  await page.getByLabel("域名白名单", { exact: true }).fill("admin.example.com")
  await page.getByLabel("域名黑名单", { exact: true }).fill("*.bad.example")
  await page.getByRole("button", { name: "保存访问控制", exact: true }).click()
  await page.getByRole("button", { name: "取消", exact: true }).click()
  assert.equal(saves.length, 1)
  await page.getByRole("button", { name: "保存访问控制", exact: true }).click()
  await confirmSave()
  assert.deepEqual(saves[1].ip_blocklist, ["198.51.100.20", "198.51.100.55"])
  assert.deepEqual(saves[1].domain_allowlist, ["admin.example.com"])
  assert.deepEqual(saves[1].domain_blocklist, ["*.bad.example"])
  assert.equal(saves[1].retention_days, 30)
  assert.equal(saves[1].record_public, false)

  await page.getByRole("tab", { name: /^记录设置/ }).click()
  assert.equal(await page.getByLabel("保留天数", { exact: true }).inputValue(), "7")
  assert.equal(await page.getByRole("switch", { name: "同时记录公开页面与接口", exact: true }).getAttribute("aria-checked"), "true")
  await page.getByLabel("记录条数上限", { exact: true }).fill("2000")
  await page.getByRole("button", { name: "保存记录设置", exact: true }).click()
  await confirmSave()
  assert.equal(saves[2].retention_days, 7)
  assert.equal(saves[2].max_records, 2000)
  assert.equal(saves[2].record_public, true)
  assert.deepEqual(saves[2].ip_blocklist, saves[1].ip_blocklist)
  console.log("PASS: quick block and policy forms require confirmation, send exactly ten fields, and preserve independent unsaved drafts")

  await page.getByRole("tab", { name: /^访问控制/ }).click()
  await page.getByLabel("IP 黑名单", { exact: true }).fill("203.0.113.10")
  await page.getByRole("button", { name: "保存访问控制", exact: true }).click()
  await confirmSave()
  await page.getByRole("alert").filter({ hasText: "新策略会封锁当前来源" }).waitFor()
  assert.equal(saves.length, 3)
  console.log("PASS: rejected self-lock policy is shown without overwriting the active policy")

  await page.locator('[data-slot="alert-dialog-content"], [data-slot="dialog-content"]').waitFor({ state: "detached" })
  await page.setViewportSize({ width: 390, height: 844 })
  await page.getByRole("tab", { name: "访问记录", exact: true }).click()
  await page.getByRole("button", { name: "详情", exact: true }).waitFor()
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
  const layout = await page.evaluate(() => {
    const table = document.querySelector('table')
    const chain = []
    for (let el = table; el; el = el.parentElement) {
      const css = getComputedStyle(el), rect = el.getBoundingClientRect()
      chain.push({ tag: el.tagName, cls: el.className, width: rect.width, right: rect.right, scroll: el.scrollWidth, overflowX: css.overflowX, minWidth: css.minWidth, maxWidth: css.maxWidth, display: css.display })
    }
    return { width: window.innerWidth, scroll: document.documentElement.scrollWidth, chain }
  })
  assert.equal(layout.scroll <= layout.width + 1, true, JSON.stringify(layout))
  await moreFilters.click()
  await page.getByLabel("指纹筛选").waitFor()
  assert.equal(await moreFilters.getAttribute("aria-expanded"), "true")
  assert.equal(await filterForm.locator('button[type="submit"]').count(), 1)
  const expandedMobile = await page.evaluate(() => ({ width: window.innerWidth, scroll: document.documentElement.scrollWidth }))
  assert.ok(expandedMobile.scroll <= expandedMobile.width + 1, `advanced filters must remain inside the mobile viewport: ${JSON.stringify(expandedMobile)}`)
  await moreFilters.click()
  denyAuthProbe = true
  await page.goto(`${base}/__access-blocked-test__`)
  await page.getByRole("heading", { name: "访问已被安全策略拒绝", exact: true }).waitFor()
  assert.equal(await page.locator('input[type="password"]').count(), 0)
  assert.equal(await page.getByRole("heading", { name: "不应显示的业务页" }).count(), 0)
  assert.deepEqual(errors, [])
  assert.deepEqual(unexpected, [])
  console.log("PASS: mobile layout contains its table overflow and policy-denied AuthGate never mounts login or management content")
} finally {
  if (browser) await browser.close()
  await server.close()
}
