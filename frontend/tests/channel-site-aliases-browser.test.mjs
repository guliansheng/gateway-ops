// MOCK-ONLY acceptance for channel site aliases: real components, mocked API, no credentials or upstream requests.
import assert from "node:assert/strict"
import { createRequire } from "node:module"
import { tmpdir } from "node:os"
import { dirname, join, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const playwrightModule = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH || requireProject.resolve("playwright")).href)
const chromium = playwrightModule.chromium ?? playwrightModule.default?.chromium
assert.ok(chromium, "PLAYWRIGHT_MODULE_PATH must expose Playwright Chromium")
const port = Number(process.env.CHANNEL_SITE_ALIASES_TEST_PORT || 3057)
const origin = `http://127.0.0.1:${port}`
const entryID = "\0channel-site-aliases-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>MOCK-ONLY 渠道副域名</title></head><body><div id="root"></div><script type="module" src="/__channel-site-aliases-entry.tsx"></script></body></html>'
const entry = `
import { useState } from 'react'
import { createRoot } from 'react-dom/client'
import { ChannelFormDialog } from '/components/monitor/channel-form-dialog.tsx'
import { ChannelCards } from '/components/monitor/channel-cards.tsx'
import { RefreshProvider } from '/lib/refresh-context.tsx'
import '/app/globals.css'
const editable = {
  id: 7, name: 'MOCK-ONLY 渠道', type: 'newapi', site_url: 'https://primary.example.com',
  site_aliases: ['old-api.example.com', 'shop.example.com'], username: 'mock-user@example.invalid',
  credential_mode: 'password', login_headers: [{key:'Content-Type',value:'application/json'}],
  login_params: [{key:'username',value:'{{username}}'},{key:'password',value:'{{password}}'}],
  balance_mode: 'auto', manual_balance: 0, recharge_multiplier: 1, turnstile_enabled: false,
  captcha_config_id: null, balance_threshold: 0, monitor_enabled: true, last_balance: 10,
  last_error: '', created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-01T00:00:00Z',
  group_names: [], accounts: [],
}
function FormHarness() {
  const [open, setOpen] = useState(false)
  const [channel, setChannel] = useState(null)
  function show(next) { setChannel(next); setOpen(true) }
  return <main style={{padding:16}}><p>MOCK-ONLY · 没有真实凭据或上游请求</p>
    <button onClick={() => show(null)}>打开新建</button>
    <button onClick={() => show(editable)}>打开自动编辑</button>
    <ChannelFormDialog open={open} onOpenChange={setOpen} channel={channel}/>
  </main>
}
function CardsHarness() { return <main style={{padding:12}}><p>MOCK-ONLY · 手机副域名 Tooltip 验收</p><ChannelCards usageRange="today"/></main> }
const mode = new URLSearchParams(location.search).get('mode')
createRoot(document.getElementById('root')).render(<RefreshProvider>{mode === 'cards' ? <CardsHarness/> : <FormHarness/>}</RefreshProvider>)
`
const server = await createServer({
  root, configFile: `${root}/vite.config.ts`, cacheDir: join(tmpdir(), `gatewayops-channel-alias-vite-${process.pid}`),
  server: { host: "127.0.0.1", port, strictPort: true, watch: null },
  plugins: [{
    name: "isolated-channel-site-alias-acceptance", enforce: "pre",
    config(config) { config.server ??= {}; config.server.proxy = {} },
    resolveId(id) { if (id === "/__channel-site-aliases-entry.tsx") return entryID },
    async load(id) { if (id === entryID) return (await transformWithEsbuild(entry, "channel-site-aliases-entry.tsx", { loader: "tsx", jsx: "automatic" })).code },
    configureServer(vite) { vite.middlewares.use(async (req, res, next) => {
      if (/^\/(?:api(?:\/|$)|healthz(?:[?\/]|$))/.test(req.url ?? "")) {
        res.statusCode = 501; res.setHeader("Content-Type", "application/json"); res.end(JSON.stringify({error:"MOCK-ONLY: server API access is disabled"})); return
      }
      if (!req.url?.startsWith("/__channel-site-aliases__")) return next()
      res.setHeader("Content-Type", "text/html"); res.end(await vite.transformIndexHtml(req.url, html))
    }) },
  }],
})
assert.deepEqual(server.config.server.proxy, {}, "the isolated Vite server must have no API/health proxy")

const timestamp = "2026-01-01T00:00:00Z"
const cardChannel = {
  id: 1, name: "MOCK-ONLY 手机别名渠道", type: "newapi", site_url: "https://primary.example.invalid",
  site_aliases: ["api." + "long-subdomain-".repeat(3) + "example.invalid", "shop.example.invalid", "region.example.invalid"],
  username: "mock-user@example.invalid", credential_mode: "password", login_headers: [], login_params: [],
  balance_mode: "auto", manual_balance: 25, recharge_multiplier: 1, turnstile_enabled: false,
  captcha_config_id: null, balance_threshold: 0, monitor_enabled: true, last_balance: 25, last_error: "",
  created_at: timestamp, updated_at: timestamp, group_names: [], accounts: [
    { id: 1, is_primary: true, username: "mock-first@example.invalid", credential_mode: "password", last_balance: 15, last_error: "", created_at: timestamp, updated_at: timestamp },
    { id: 2, is_primary: false, username: "mock-second@example.invalid", credential_mode: "password", last_balance: 10, last_error: "", created_at: timestamp, updated_at: timestamp },
  ],
}
const cardChannels = [
  cardChannel,
  { ...cardChannel, id: 2, name: "MOCK-ONLY 单副域名渠道", site_aliases: ["single.example.invalid"], balance_mode: "manual", accounts: [] },
  { ...cardChannel, id: 3, name: "MOCK-ONLY 无副域名渠道", site_aliases: [], balance_mode: "manual", accounts: [] },
]
const writes = []
const unexpectedRequests = []
const runtimeErrors = []
const contexts = []
let browser
let failNextSave = false

async function mockAPI(route) {
  const request = route.request()
  const url = new URL(request.url())
  const path = url.pathname
  const method = request.method()
  const respond = (data, status = 200) => route.fulfill({ status, json: { data } })
  if (method === "GET" && path === "/api/captcha-configs") return respond([])
  if (method === "GET" && path === "/api/channels") return respond(structuredClone(cardChannels))
  if (method === "GET" && path === "/api/channels/latency-trends") return respond([])
  if (method === "GET" && /^\/api\/channels\/[123]\/rates$/.test(path)) return respond([])
  if (method === "GET" && path === "/api/channels/statistics") {
    const now = new Date().toISOString()
    return respond({ range: "today", configuration_key: "mock-only", range_start: now, range_end: now, updated_at: now, collection_started_at: now, interval_kind: "calendar", complete: true, stale: false, refreshing: false, metrics: [], summary: { consumption_amount: 0, cumulative_recharge_amount: 0, user_charge_amount: 0, excluded_user_charge_amount: 0, matched_account_count: 0, user_charge_complete: true, user_charge_breakdown: { channel_amount: 0, channel_complete: true, unlinked_amount: 0 } } })
  }
  if (method === "POST" && path === "/api/channels" || method === "PUT" && path === "/api/channels/7") {
    let body
    try { body = request.postDataJSON() } catch { body = null }
    if (!body || !Array.isArray(body.site_aliases)) {
      unexpectedRequests.push(`missing canonical aliases: ${method} ${path} ${request.postData()}`)
      return route.fulfill({ status: 400, json: { error: "MOCK-ONLY: expected site_aliases array" } })
    }
    writes.push({ method, path, body: structuredClone(body) })
    if (failNextSave) {
      failNextSave = false
      return route.fulfill({ status: 409, json: { error: "副域名已被其他渠道占用" } })
    }
    return respond({ id: 7, ...body })
  }
  unexpectedRequests.push(`unexpected API request: ${method} ${path}${url.search}`)
  return route.fulfill({ status: 501, json: { error: "MOCK-ONLY: unexpected endpoint" } })
}
async function openPage(width = 1280, mode = "form") {
  const context = await browser.newContext({ viewport: { width, height: 900 }, locale: "zh-CN", serviceWorkers: "block" })
  contexts.push(context)
  await context.route("**/*", async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    if (url.origin !== origin) {
      unexpectedRequests.push(`blocked external request: ${request.method()} ${url.href}`)
      return route.abort("blockedbyclient")
    }
    if (url.pathname.startsWith("/api/") || url.pathname === "/healthz") return mockAPI(route)
    if (request.method() !== "GET") {
      unexpectedRequests.push(`blocked non-API write: ${request.method()} ${url.href}`)
      return route.abort("blockedbyclient")
    }
    return route.continue()
  })
  const page = await context.newPage()
  page.on("pageerror", (error) => runtimeErrors.push(error.message))
  await page.goto(`${origin}/__channel-site-aliases__?mode=${mode}`)
  try {
    await page.getByRole("button", { name: mode === "cards" ? "MOCK-ONLY 手机别名渠道的副域名，共 3 个" : "打开新建" }).waitFor({ timeout: 10000 })
  } catch (error) {
    throw new Error(`MOCK-ONLY page did not mount; runtime errors: ${runtimeErrors.join(" | ")}; root text: ${await page.locator("#root").innerText().catch(() => "<unavailable>")}`, { cause: error })
  }
  return { context, page }
}
async function closeContext(context) {
  await context.close()
  contexts.splice(contexts.indexOf(context), 1)
}
async function fillNewAutomatic(page, aliasText) {
  await page.getByRole("button", { name: "打开新建" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("渠道名").fill("MOCK-ONLY 自动渠道")
  await dialog.getByLabel("站点地址").fill("https://primary.example.com")
  await dialog.getByLabel("副域名（可选）").fill(aliasText)
  await dialog.getByLabel("账号 / 邮箱").fill("mock-only-user@example.invalid")
  await dialog.getByLabel("密码").fill("MOCK-ONLY-not-a-real-secret")
  return dialog
}

try {
  await server.listen()
  browser = await chromium.launch({ headless: true })

  const { context: formContext, page: formPage } = await openPage()
  let dialog = await fillNewAutomatic(formPage, "HTTPS://API.Example.COM./\nprimary.example.com\nshop.example.com, api.example.com")
  await dialog.getByRole("button", { name: "保存", exact: true }).click()
  await formPage.waitForFunction(() => document.querySelector('[role="dialog"]') === null)
  assert.equal(writes.length, 1)
  assert.equal(writes[0].method, "POST")
  assert.deepEqual(writes[0].body.site_aliases, ["api.example.com", "shop.example.com"], "new automatic create canonicalizes, deduplicates, and removes the primary host")
  assert.equal(writes[0].body.password, "MOCK-ONLY-not-a-real-secret", "form validation used only a reserved mock credential")
  assert.match(await formPage.getByText("MOCK-ONLY").first().innerText(), /MOCK-ONLY/)
  console.log("PASS: new automatic channel saves canonical aliases without primary-host duplicates; only mock credentials are used")

  await formPage.getByRole("button", { name: "打开新建" }).click()
  dialog = formPage.getByRole("dialog")
  await dialog.getByLabel("渠道名").fill("MOCK-ONLY 手动渠道")
  await dialog.getByLabel("站点地址").fill("https://manual.example.invalid")
  await dialog.getByLabel("副域名（可选）").fill("manual-api.example.invalid")
  await dialog.getByRole("button", { name: "手动管理", exact: true }).click()
  await dialog.getByRole("button", { name: "保存", exact: true }).click()
  await formPage.waitForFunction(() => document.querySelector('[role="dialog"]') === null)
  assert.equal(writes.length, 2)
  assert.equal(writes[1].method, "POST")
  assert.deepEqual(writes[1].body.site_aliases, ["manual-api.example.invalid"])
  assert.equal(writes[1].body.balance_mode, "manual")
  assert.equal("password" in writes[1].body, false, "manual mode must not submit any credential")
  assert.equal("username" in writes[1].body, false, "manual mode must not submit any account")
  console.log("PASS: manual channel saves aliases without username/password credentials")

  await formPage.getByRole("button", { name: "打开自动编辑" }).click()
  dialog = formPage.getByRole("dialog")
  const aliasField = dialog.getByLabel("副域名（可选）")
  await assert.doesNotReject(async () => assert.equal(await aliasField.inputValue(), "old-api.example.com\nshop.example.com"))
  await aliasField.fill("")
  await dialog.getByRole("button", { name: "保存", exact: true }).click()
  await formPage.waitForFunction(() => document.querySelector('[role="dialog"]') === null)
  assert.equal(writes.length, 3)
  assert.equal(writes[2].method, "PUT")
  assert.deepEqual(writes[2].body.site_aliases, [], "clearing the edit field explicitly removes aliases")
  console.log("PASS: automatic edit preloads existing aliases and clearing saves an empty alias array")

  await formPage.getByRole("button", { name: "打开自动编辑" }).click()
  dialog = formPage.getByRole("dialog")
  const validationField = dialog.getByLabel("副域名（可选）")
  const beforeInvalid = writes.length
  await validationField.fill("bad.example.invalid/path")
  await dialog.getByRole("button", { name: "保存", exact: true }).click()
  await dialog.getByRole("alert").filter({ hasText: "副域名请勿包含路径、参数或片段" }).waitFor()
  assert.equal(writes.length, beforeInvalid, "invalid alias input must be rejected before any API request")
  await validationField.fill("conflict.example.invalid")
  failNextSave = true
  await dialog.getByRole("button", { name: "保存", exact: true }).click()
  await dialog.getByRole("alert").filter({ hasText: "副域名已被其他渠道占用" }).waitFor()
  assert.equal(await validationField.inputValue(), "conflict.example.invalid", "409 conflict leaves the unsaved alias draft intact")
  assert.equal(writes.length, beforeInvalid + 1)
  assert.ok(unexpectedRequests.length === 0, unexpectedRequests.join("\n"))
  await closeContext(formContext)
  console.log("PASS: invalid aliases do not submit; conflict errors preserve the edited alias draft")

  for (const width of [1280, 390, 360]) {
    const { context: cardContext, page: cardPage } = await openPage(width, "cards")
    const more = cardPage.getByRole("button", { name: "MOCK-ONLY 手机别名渠道的副域名，共 3 个" })
    const accountMore = cardPage.getByRole("button", { name: "查看其余 1 个账号" })
    assert.equal((await more.innerText()).trim(), "+3 更多", "the alias tag displays the actual alias count")
    assert.equal((await cardPage.getByRole("button", { name: "MOCK-ONLY 单副域名渠道的副域名，共 1 个" }).innerText()).trim(), "+1 更多")
    assert.equal(await cardPage.getByRole("button", { name: /MOCK-ONLY 无副域名渠道的副域名/ }).count(), 0, "channels without aliases have no empty tag")
    const tagStyles = (element) => {
      const style = getComputedStyle(element)
      return Object.fromEntries(["fontSize", "fontWeight", "lineHeight", "borderRadius", "borderWidth", "borderStyle", "borderColor", "backgroundColor", "paddingTop", "paddingRight", "paddingBottom", "paddingLeft", "textDecorationLine"].map((property) => [property, style[property]]))
    }
    const aliasStyle = await more.evaluate(tagStyles)
    assert.deepEqual(aliasStyle, await accountMore.evaluate(tagStyles), "alias and account tags share the exact computed style")
    assert.equal(aliasStyle.textDecorationLine, "none", "the alias entry is a tag, not an underlined link")
    const layoutBefore = await more.evaluate((element) => ({ width: element.getBoundingClientRect().width, height: element.getBoundingClientRect().height, pageHeight: document.documentElement.scrollHeight }))
    if (width === 1280) {
      await more.hover()
      await cardPage.getByRole("tooltip").getByText("副域名 · 3 个").waitFor()
      await cardPage.mouse.move(1, 1)
    }
    await more.click()
    const tooltip = cardPage.getByRole("tooltip")
    await tooltip.getByText("副域名 · 3 个").waitFor()
    assert.equal(await more.evaluate((button) => document.activeElement === button), true, "the tooltip trigger keeps keyboard focus after opening")
    await cardPage.mouse.move(1, 1)
    for (const alias of cardChannel.site_aliases) await tooltip.getByText(alias, { exact: true }).waitFor()
    const geometry = await tooltip.evaluate((element) => ({ left: element.getBoundingClientRect().left, right: element.getBoundingClientRect().right, width: element.getBoundingClientRect().width, viewport: innerWidth }))
    assert.ok(geometry.left >= -1 && geometry.right <= geometry.viewport + 1, `tooltip must fit ${width}px viewport: ${JSON.stringify(geometry)}`)
    assert.ok(geometry.width <= Math.min(352, width - 32) + 1, `tooltip must honor viewport max width: ${JSON.stringify(geometry)}`)
    const layoutAfter = await more.evaluate((element) => ({ width: element.getBoundingClientRect().width, height: element.getBoundingClientRect().height, pageHeight: document.documentElement.scrollHeight }))
    assert.deepEqual(layoutAfter, layoutBefore, "opening the alias tooltip cannot change tag size or page layout")
    assert.ok(await cardPage.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1), "long primary names and alias tags do not overflow the page")
    await cardPage.keyboard.press("Escape")
    await tooltip.waitFor({ state: "hidden" })
    assert.equal(writes.length, 4, "alias tags are read-only; the fourth form request is the intentional conflict response")
    await closeContext(cardContext)
    console.log(`PASS: ${width}px alias count tags match account tags, preserve hover/click/focus and full aliases, close with Escape, and never shift or overflow the layout`)
  }
  assert.deepEqual(runtimeErrors, [], "the real components have no browser exceptions")
  assert.deepEqual(unexpectedRequests, [], "all non-mocked external/API traffic is rejected")
} finally {
  for (const context of [...contexts]) await context.close()
  await browser?.close()
  await server.close()
}
