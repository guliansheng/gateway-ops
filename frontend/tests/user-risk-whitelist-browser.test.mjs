// User-risk whitelist acceptance: isolated Vite page, mock-only API, no real station calls.
import assert from "node:assert/strict"
import { createRequire } from "node:module"
import { dirname, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH || requireProject.resolve("playwright")).href)
const port = Number(process.env.USER_RISK_WHITELIST_TEST_PORT || 3047)
const origin = `http://127.0.0.1:${port}`
const entryID = "\0user-risk-whitelist-test-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><div id="root"></div><script type="module" src="/__user-risk-whitelist-test-entry.tsx"></script></body></html>'
const entry = `
import { createRoot } from 'react-dom/client'
import { UserRiskConfigDialog } from '/components/relay/user-risk-config-dialog.tsx'
import '/app/globals.css'
function App() { return <UserRiskConfigDialog open stationID={1} onOpenChange={() => {}} onSaved={() => {}} /> }
createRoot(document.getElementById('root')).render(<App />)
`
const server = await createServer({
  root,
  configFile: `${root}/vite.config.ts`,
  server: { host: "127.0.0.1", port, strictPort: true },
  plugins: [{
    name: "user-risk-whitelist-acceptance",
    enforce: "pre",
    resolveId(id) { if (id === "/__user-risk-whitelist-test-entry.tsx") return entryID },
    async load(id) {
      if (id === entryID) return (await transformWithEsbuild(entry, "user-risk-whitelist-test-entry.tsx", { loader: "tsx", jsx: "automatic" })).code
    },
    configureServer(vite) {
      vite.middlewares.use(async (req, res, next) => {
        if (req.url !== "/__user-risk-whitelist__") return next()
        res.setHeader("Content-Type", "text/html")
        res.end(await vite.transformIndexHtml(req.url, html))
      })
    },
  }],
})

const config = {
  enabled: true,
  lookback_minutes: 15,
  concurrency_window_seconds: 60,
  registration_ip_weight: 25,
  registration_ip_increment_weight: 20,
  same_ip_concurrent_weight: 25,
  same_ip_concurrent_increment_weight: 20,
  same_user_multi_ip_weight: 25,
  same_user_multi_ip_increment_weight: 20,
  suspicious_email_weight: 15,
  new_account_no_usage_weight: 5,
  registration_ip_min_accounts: 2,
  same_ip_concurrent_min_users: 2,
  same_user_multi_ip_min_ips: 2,
  auto_disable_enabled: false,
  auto_disable_threshold: 80,
}
let savedConfig = structuredClone(config)
let omitWhitelistOnFirstRead = true
let failNextSave = false
const attempts = []
const successfulSaves = []
const unexpected = []
const pageErrors = []

async function waitUntil(predicate, timeout = 5000) {
  const deadline = Date.now() + timeout
  while (!predicate()) {
    if (Date.now() >= deadline) throw new Error("Timed out waiting for mocked request")
    await new Promise((resolve) => setTimeout(resolve, 20))
  }
}

let browser
try {
  await server.listen()
  browser = await chromium.launch({ headless: true })
  const context = await browser.newContext({ viewport: { width: 1280, height: 900 }, locale: "zh-CN", serviceWorkers: "block" })
  await context.route("**/*", async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    if (url.origin !== origin) {
      unexpected.push(`external ${request.method()} ${url.href}`)
      return route.abort("blockedbyclient")
    }
    if (!url.pathname.startsWith("/api/")) return route.continue()
    if (url.pathname !== "/api/relay-stations/1/user-risk-config") {
      unexpected.push(`${request.method()} ${url.pathname}`)
      return route.fulfill({ status: 501, json: { error: "Unexpected mocked endpoint" } })
    }
    if (request.method() === "GET") {
      const responseConfig = omitWhitelistOnFirstRead ? { ...savedConfig } : savedConfig
      omitWhitelistOnFirstRead = false
      return route.fulfill({ json: { data: { config: responseConfig, examples: [] } } })
    }
    if (request.method() !== "PUT") {
      unexpected.push(`${request.method()} ${url.pathname}`)
      return route.fulfill({ status: 405, json: { error: "Unexpected method" } })
    }
    const body = request.postDataJSON()
    attempts.push(structuredClone(body))
    if (failNextSave) {
      failNextSave = false
      return route.fulfill({ status: 500, json: { error: "mock save failed" } })
    }
    savedConfig = structuredClone(body)
    successfulSaves.push(structuredClone(body))
    return route.fulfill({ json: { data: { config: savedConfig, examples: [] } } })
  })

  const page = await context.newPage()
  page.on("pageerror", (error) => pageErrors.push(error.message))
  await page.goto(`${origin}/__user-risk-whitelist__`)
  await page.getByRole("heading", { name: "风险评估配置", exact: true }).waitFor()
  const whitelist = page.getByRole("textbox", { name: "自动禁用白名单用户 ID", exact: true })
  const save = page.getByRole("button", { name: "保存配置", exact: true })
  await whitelist.waitFor()
  await page.getByText("自动禁用只依据已核验规则的动作分", { exact: true }).waitFor()
  await page.getByText("当前仅支持同站当前用户 ID 的邮箱格式规则；处置前按 ID 重新读取账号。注册身份、并发 IP 与时间语义、零使用证据未核验，相关分数仅供观察，不补足自动禁用阈值。成功历史保存实际动作分与原因；邮箱格式命中不证明机器注册或账号关联。", { exact: true }).waitFor()
  const autoDisable = page.getByRole("switch", { name: "启用自动禁用", exact: true })
  await autoDisable.click()
  await page.getByText("自动禁用只依据已核验规则的动作分", { exact: true }).waitFor()
  await autoDisable.click()

  assert.equal(await whitelist.inputValue(), "", "old responses without the field default to an empty draft")
  assert.equal(await whitelist.isDisabled(), false, "the whitelist remains editable while auto-disable is off")
  await page.getByText("自动禁用关闭时仍可编辑。", { exact: false }).waitFor()

  await whitelist.fill(" 42, 17，42\n9\t17 ")
  await save.click()
  await waitUntil(() => attempts.length === 1)
  assert.deepEqual(attempts[0].auto_disable_whitelist_user_ids, [9, 17, 42], "supported separators are normalized, deduplicated, and sorted")
  assert.deepEqual(successfulSaves[0].auto_disable_whitelist_user_ids, [9, 17, 42])

  await whitelist.fill("42, nope")
  await save.click()
  await page.getByText("用户白名单 ID 无效：nope", { exact: true }).waitFor()
  assert.equal(attempts.length, 1, "an illegal token is rejected before PUT")
  assert.equal(await whitelist.inputValue(), "42, nope", "validation preserves the draft")

  await whitelist.fill("900")
  failNextSave = true
  await save.click()
  await page.getByText("mock save failed", { exact: true }).waitFor()
  assert.equal(attempts.length, 2)
  assert.equal(await whitelist.inputValue(), "900", "a failed PUT preserves the draft")

  await save.click()
  await waitUntil(() => attempts.length === 3)
  assert.deepEqual(successfulSaves.at(-1).auto_disable_whitelist_user_ids, [900])

  await whitelist.fill(" \n， ")
  await save.click()
  await waitUntil(() => attempts.length === 4)
  assert.deepEqual(successfulSaves.at(-1).auto_disable_whitelist_user_ids, [], "an empty value clears the whitelist")

  assert.deepEqual(unexpected, [], "the dialog only uses the mocked risk-config endpoint")
  assert.deepEqual(pageErrors, [], "the dialog has no uncaught browser errors")
  console.log("PASS: user-risk whitelist UI defaults, separator parsing, validation, save failure retention, clear, and auto-disable-off editing")
  await context.close()
} finally {
  await browser?.close()
  await server.close()
}
