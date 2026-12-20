// Mocked public-page checks; install Playwright separately and set PLAYWRIGHT_MODULE_PATH.
import assert from "node:assert/strict"
import { createRequire } from "node:module"
import { dirname, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const { chromium } = await import(process.env.PLAYWRIGHT_MODULE_PATH
  ? pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH).href
  : pathToFileURL(requireProject.resolve("playwright")).href)
const port = Number(process.env.PUBLIC_PAGES_TEST_PORT || 3039)
const server = await createServer({ root, configFile: `${root}/vite.config.ts`, server: { host: "127.0.0.1", port, strictPort: true, proxy: {}, watch: null }, plugins: [{ name: "mock-only-pricing-test", configResolved(config) { config.server.proxy = {}; config.server.watch = null } }] })
const base = `http://127.0.0.1:${port}`
const item = (model, company, overrides = {}) => ({ model, company, channel_id: 1, channel_name: "设置价格的渠道", station_id: 1, station_name: "测试站", billing_mode: "token", price_source: "channel_override", groups: ["Z-优先分组", "A-后置分组"], input_price: 1.5e-6, output_price: 4.5e-6, official_pricing: { input_price: 1.5e-6, output_price: 4.5e-6 }, official_pricing_source: "channel_pricing", ...overrides })
const longGroup = "这是一个需要换行显示且不能挤歪价格列的很长公开分组名称"
const pricing = {
  station_id: 1, station_name: "测试站", currency: "USD", updated_at: new Date().toISOString(), warnings: ["分组「失败分组」模型读取失败，价格列表可能不完整。"],
  public_groups: [{ name: "Z-优先分组", rate_multiplier: 2 }, { name: "A-后置分组", rate_multiplier: 1 }, { name: "生图分组", rate_multiplier: 10 }, { name: longGroup, rate_multiplier: 1.25 }],
  items: [
    item("deepseek-v4.1-flash", "DeepSeek", { cache_read_price: 0, official_pricing: { input_price: 1.5e-6, output_price: 4.5e-6, cache_read_price: 0 } }),
    item("step-3.5-flash", "阶跃星辰", { channel_name: "long-channel-".repeat(10), groups: ["Z-优先分组", longGroup], input_price: 2.75e-6, output_price: null, official_pricing: { input_price: 2.75e-6 } }),
    item("mimo-v2-flash", "小米", { input_price: 1234.56789e-6, output_price: 1.23456789e-6 }),
    item("vision-token", "Google", { image_input_price: 2e-6, official_pricing: { input_price: 1.5e-6, output_price: 4.5e-6, image_input_price: 2e-6, image_output_price: 8e-6 } }),
    item("prices-pending", "其他", { price_source: "unavailable", input_price: null, output_price: null, official_pricing: null }),
    item("paint-alias", "Google", { billing_mode: "per_request", price_source: "group_image_pricing", groups: ["生图分组"], image_price_1k: 0.03, image_price_2k: 0.04, image_price_4k: 0.06 }),
    item("paint-1k-only", "Google", { billing_mode: "per_request", price_source: "group_image_pricing", groups: ["生图分组"], image_price_1k: 0, image_price_2k: null, image_price_4k: null }),
    item("deepseek-channel-match", "DeepSeek", { channel_id: 11, channel_name: "国模", groups: ["Z-优先分组"], input_price: 2e-6, output_price: 6e-6, official_pricing: { input_price: 2e-6, output_price: 6e-6 }, official_pricing_source: "channel_pricing", intervals: [{ min_tokens: 0, max_tokens: null, input_price: 2e-6, output_price: 6e-6 }] }),
    item("deepseek-channel-match", "DeepSeek", { channel_id: 12, channel_name: "其他渠道", groups: ["A-后置分组"], input_price: 3e-6, output_price: 9e-6, official_pricing: { input_price: 3e-6, output_price: 9e-6 }, official_pricing_source: "channel_pricing", intervals: [{ min_tokens: 0, max_tokens: null, input_price: 3e-6, output_price: 9e-6 }] }),
    item("hidden-request-price", "其他", { billing_mode: "per_request", per_request_price: 10 }),
  ],
  summary: { models: 10, companies: 5, channels: 1, companies_list: [], platforms: [], billing_modes: ["token", "per_request"] },
}
const errors = []
let browser
try {
  await server.listen()
  browser = await chromium.launch({ headless: true })
  const context = await browser.newContext({ viewport: { width: 1700, height: 1000 }, serviceWorkers: "block" })
  await context.route("**/*", (route) => new URL(route.request().url()).origin === base ? route.continue() : route.abort("blockedbyclient"))
  await context.grantPermissions(["clipboard-read", "clipboard-write"], { origin: base })
  const mockApi = async (route) => {
    const url = new URL(route.request().url())
    if (url.pathname === "/api/public/relay-stations/1/model-pricing") return route.fulfill({ json: { data: pricing } })
    return route.fulfill({ status: 501, json: { error: `Unexpected mocked endpoint: ${url.pathname}` } })
  }
  await context.route("**/api/**", mockApi)
  const page = await context.newPage()
  page.on("pageerror", (error) => errors.push(error.message))
  await page.goto(`${base}/public/model-pricing/1`)
  await page.getByRole("heading", { name: "deepseek-v4.1-flash", exact: true }).waitFor()
  // 复制按钮：安全上下文走 clipboard API，并给出可见反馈
  const copyStatus = page.locator("article").filter({ has: page.getByRole("heading", { name: "deepseek-v4.1-flash", exact: true }) }).getByRole("status")
  await page.getByRole("button", { name: "复制模型 deepseek-v4.1-flash", exact: true }).click()
  await copyStatus.filter({ hasText: "已复制" }).waitFor()
  assert.equal(await page.evaluate(() => navigator.clipboard.readText()), "deepseek-v4.1-flash")
  assert.equal(await page.getByRole("heading", { name: "hidden-request-price", exact: true }).count(), 0)
  const deepseek = page.getByRole("table", { name: "deepseek-v4.1-flash公开分组价格", exact: true })
  const rows = await deepseek.getByRole("row").allTextContents()
  assert.match(rows[1], /渠道设置原价/)
  assert.match(rows[1], /\$1\.5/)
  assert.match(rows[1], /\$4\.5/)
  assert.match(rows[2], /Z-优先分组/)
  assert.match(rows[3], /A-后置分组/)
  assert.match(rows[2], /\$3/)
  assert.match(rows[2], /\$9/)
  const tokenHeaders = ["分组 / 价格来源", "输入", "输出", "缓存读", "缓存写", "图片输入", "图片输出"]
  const tokenModels = ["deepseek-v4.1-flash", "step-3.5-flash", "mimo-v2-flash", "vision-token", "prices-pending"]
  const modelTable = (model) => page.getByRole("table", { name: `${model}公开分组价格`, exact: true })
  const columnGeometry = (table) => table.locator("thead th").evaluateAll((cells) => cells.map((cell) => {
    const { x, width } = cell.getBoundingClientRect()
    return { label: cell.textContent.trim(), x, width }
  }))
  const assertTokenColumnsAligned = async () => {
    const baseline = await columnGeometry(deepseek)
    for (const model of tokenModels) {
      const geometry = await columnGeometry(modelTable(model))
      assert.deepEqual(geometry.map((column) => column.label), tokenHeaders, `${model}: missing prices must not remove columns`)
      geometry.forEach((column, index) => {
        assert.ok(Math.abs(column.x - baseline[index].x) <= 1, `${model}: ${column.label} position must align across models`)
        assert.ok(Math.abs(column.width - baseline[index].width) <= 1, `${model}: ${column.label} width must align across models`)
      })
    }
    return baseline
  }
  const desktopColumns = await assertTokenColumnsAligned()
  assert.ok(desktopColumns[0].width >= 192 && desktopColumns[0].width <= 200, "group / price source column is reduced to about 12rem")
  assert.deepEqual(await deepseek.locator("tbody tr").first().locator("td").allTextContents(), ["$1.5", "$4.5", "$0", "", "", ""], "absent prices stay blank, zero stays visible")
  assert.deepEqual(await deepseek.locator("tbody tr").nth(1).locator("td").allTextContents(), ["$3", "$9", "$0", "", "", ""])
  for (const row of await modelTable("step-3.5-flash").locator("tbody tr").all()) assert.equal(await row.locator("td").nth(1).innerText(), "", "missing output stays in its empty column")
  const vision = modelTable("vision-token")
  assert.equal(await vision.locator("tbody tr").first().locator("td").nth(5).innerText(), "$8", "reference-only image prices retain their column")
  assert.equal(await vision.locator("tbody tr").nth(1).locator("td").nth(5).innerText(), "", "missing group price must not reuse the reference price")
  assert.ok((await modelTable("prices-pending").locator("tbody td").allTextContents()).every((value) => value === ""), "unavailable models keep every empty price cell")
  assert.ok(await page.getByText("空白为未提供，0 为免费", { exact: true }).isVisible())
  const image = page.getByRole("table", { name: "paint-alias公开分组价格", exact: true })
  assert.equal(await image.getByRole("row").count(), 2)
  assert.match(await image.innerText(), /1K \(\$\)/)
  assert.match(await image.innerText(), /2K \(\$\)/)
  assert.match(await image.innerText(), /4K \(\$\)/)
  for (const price of ["$0.03", "$0.04", "$0.06"]) assert.ok((await image.innerText()).includes(price))
  assert.doesNotMatch(await image.innerText(), /原价|\$0\.3|\$0\.4|\$0\.6/)
  const partialImage = modelTable("paint-1k-only")
  assert.deepEqual(await partialImage.locator("tbody td").allTextContents(), ["$0", "", ""], "missing resolution prices keep their blank slots")
  assert.deepEqual(await partialImage.getByRole("columnheader").allTextContents(), await image.getByRole("columnheader").allTextContents())
  console.log("PASS: aligned shared price columns, long labels / differing price lengths, empty missing values, visible zero and reference-only image prices")
  const groupButtons = await page.getByRole("complementary", { name: "价格筛选" }).getByRole("button").allTextContents()
  assert.ok(groupButtons.findIndex((text) => text.includes("Z-优先分组")) < groupButtons.findIndex((text) => text.includes("A-后置分组")))
  for (const company of ["阶跃星辰", "小米"]) {
    const header = page.locator("section > header").filter({ has: page.getByRole("heading", { name: company, exact: true }) })
    assert.ok(await header.locator("img").evaluate((el) => el.complete && el.naturalWidth > 0), `${company} icon loads`)
  }
  await page.getByRole("button", { name: /按次付费/ }).click()
  assert.equal(await page.getByRole("heading", { name: "deepseek-v4.1-flash", exact: true }).count(), 0)
  assert.equal(await page.getByRole("heading", { name: "paint-alias", exact: true }).count(), 1)
  await page.getByRole("button", { name: "重置", exact: true }).click()
  await page.getByLabel("模型搜索", { exact: true }).fill("deepseek-v4.1")
  assert.equal(await page.getByRole("heading", { name: "paint-alias", exact: true }).count(), 0)
  assert.equal(await page.getByRole("heading", { name: "deepseek-v4.1-flash", exact: true }).count(), 1)
  const filteredColumns = await columnGeometry(deepseek)
  assert.deepEqual(filteredColumns.map((column) => column.label), tokenHeaders, "search must not remove columns provided by other models")
  filteredColumns.forEach((column, index) => assert.ok(Math.abs(column.width - desktopColumns[index].width) <= 1, "search keeps the shared column widths"))
  await page.getByRole("button", { name: "重置", exact: true }).click()
  const groupFilter = page.getByRole("complementary", { name: "价格筛选" }).getByRole("button", { name: /生图分组/ })
  await groupFilter.click()
  assert.equal(await page.getByRole("heading", { name: "paint-alias", exact: true }).count(), 1)
  assert.equal(await page.getByRole("heading", { name: "deepseek-v4.1-flash", exact: true }).count(), 0)
  assert.doesNotMatch(await image.innerText(), /原价|×10/)
  for (const price of ["$0.03", "$0.04", "$0.06"]) assert.ok((await image.innerText()).includes(price))
  assert.equal(await page.getByText("部分分组价格暂未读取完整", { exact: true }).count(), 0, "background collection must not add a warning strip")
  assert.equal(await page.getByText(pricing.warnings[0], { exact: true }).count(), 0)
  await page.getByRole("button", { name: "重置", exact: true }).click()
  const channelTable = modelTable("deepseek-channel-match")
  const channelArticle = page.locator("article").filter({ has: page.getByRole("heading", { name: "deepseek-channel-match", exact: true }) })
  const pickGroup = (name) => page.getByRole("complementary", { name: "价格筛选" }).getByRole("button", { name: new RegExp(name) }).click()
  const openChannelRules = async () => {
    const details = channelArticle.locator("details")
    if (!(await details.evaluate((el) => el.open))) await details.locator("summary").click()
  }
  await pickGroup("Z-优先分组")
  assert.equal(await page.getByRole("heading", { name: "deepseek-channel-match", exact: true }).count(), 1)
  let channelRows = await channelTable.getByRole("row").allTextContents()
  assert.ok(channelRows.some((text) => text.includes("国模")), "selected group keeps its own channel reference price")
  assert.ok(channelRows.every((text) => !text.includes("其他渠道")), "selected group hides channels that only price other groups")
  await openChannelRules()
  assert.equal(await channelArticle.getByRole("region", { name: "国模定价规则" }).count(), 1)
  assert.equal(await channelArticle.getByRole("region", { name: "其他渠道定价规则" }).count(), 0)
  await page.getByRole("button", { name: "重置", exact: true }).click()
  await pickGroup("A-后置分组")
  channelRows = await channelTable.getByRole("row").allTextContents()
  assert.ok(channelRows.some((text) => text.includes("其他渠道")), "selected group keeps its own channel reference price")
  assert.ok(channelRows.every((text) => !text.includes("国模")), "selected group hides channels that only price other groups")
  await openChannelRules()
  assert.equal(await channelArticle.getByRole("region", { name: "其他渠道定价规则" }).count(), 1)
  assert.equal(await channelArticle.getByRole("region", { name: "国模定价规则" }).count(), 0)
  await page.getByRole("button", { name: "重置", exact: true }).click()
  channelRows = await channelTable.getByRole("row").allTextContents()
  assert.ok(channelRows.some((text) => text.includes("国模")) && channelRows.some((text) => text.includes("其他渠道")), "all groups show every channel reference price")
  console.log("PASS: channel reference prices and rules follow the selected public group")
  if (process.env.BROWSER_ARTIFACT_DIR) await page.screenshot({ path: `${process.env.BROWSER_ARTIFACT_DIR}/model-pricing-desktop.png`, fullPage: true })
  for (const width of [1280, 390, 320]) {
    await page.setViewportSize({ width, height: 844 })
    await assertTokenColumnsAligned()
    const overflowingTables = await page.locator("article .overflow-x-auto").evaluateAll((containers) => containers.filter((container) => container.scrollWidth > container.clientWidth + 1).map((container) => ({ clientWidth: container.clientWidth, scrollWidth: container.scrollWidth })))
    assert.deepEqual(overflowingTables, [], `${width}px model price tables should fit without horizontal scrolling`)
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), `${width}px pricing page must not overflow`)
  }
  console.log("PASS: shared columns survive search and align at 1700px / 1280px / 390px / 320px without page or table overflow")
  await page.setViewportSize({ width: 390, height: 844 })
  const billing = page.getByRole("combobox", { name: "筛选计费方式", exact: true })
  assert.deepEqual(await billing.locator("option").evaluateAll((options) => options.map((option) => option.value)), ["all", "token", "request"])
  await billing.selectOption("request")
  assert.equal(await page.getByRole("heading", { name: "paint-alias", exact: true }).count(), 1)
  assert.equal(await page.getByRole("heading", { name: "deepseek-v4.1-flash", exact: true }).count(), 0)
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), "pricing mobile overflow")
  if (process.env.BROWSER_ARTIFACT_DIR) await page.screenshot({ path: `${process.env.BROWSER_ARTIFACT_DIR}/model-pricing-mobile.png`, fullPage: true })
  // 非安全上下文（无 navigator.clipboard）退回 textarea + execCommand
  const fallbackContext = await browser.newContext({ viewport: { width: 1200, height: 800 } })
  await fallbackContext.addInitScript(() => {
    Object.defineProperty(navigator, "clipboard", { value: undefined, configurable: true })
    Object.defineProperty(document, "execCommand", {
      configurable: true,
      value(command) {
        if (command !== "copy") return false
        window.__copiedText = Array.from(document.querySelectorAll("textarea")).map((area) => area.value).join("")
        return true
      },
    })
  })
  await fallbackContext.route("**/api/**", mockApi)
  const fallbackPage = await fallbackContext.newPage()
  await fallbackPage.goto(`${base}/public/model-pricing/1`)
  await fallbackPage.getByRole("button", { name: "复制模型 deepseek-v4.1-flash", exact: true }).click()
  await fallbackPage.getByRole("status").filter({ hasText: "已复制" }).first().waitFor()
  assert.equal(await fallbackPage.evaluate(() => window.__copiedText), "deepseek-v4.1-flash")
  await fallbackContext.close()

  // 两条复制路径都失败时给出可见提示，而不是静默无反应
  const failingContext = await browser.newContext({ viewport: { width: 1200, height: 800 } })
  await failingContext.addInitScript(() => {
    Object.defineProperty(navigator, "clipboard", { value: undefined, configurable: true })
    Object.defineProperty(document, "execCommand", { configurable: true, value: () => false })
  })
  await failingContext.route("**/api/**", mockApi)
  const failingPage = await failingContext.newPage()
  await failingPage.goto(`${base}/public/model-pricing/1`)
  await failingPage.getByRole("button", { name: "复制模型 deepseek-v4.1-flash", exact: true }).click()
  await failingPage.getByRole("status").filter({ hasText: "复制失败，请手动选择" }).first().waitFor()
  await failingContext.close()
  console.log("PASS: clipboard falls back to execCommand and reports failures")
  assert.deepEqual(errors, [])
  console.log("PASS: saved $1.5/$4.5 channel prices, group ordering/multiplier, original-free $0.03/$0.04/$0.06 image prices, two billing kinds, search/filter, brand icons, mobile layout, no runtime errors")
} finally {
  if (browser) await browser.close()
  await server.close()
}
