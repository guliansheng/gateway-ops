// Account list acceptance with mocked APIs only: no real stations or model calls.
import assert from "node:assert/strict"
import { createRequire } from "node:module"
import { dirname, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH || requireProject.resolve("playwright")).href)
const port = Number(process.env.ACCOUNT_DEGRADATION_TEST_PORT || 3059)
const entryID = "\0account-degradation-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><div id="root"></div><script type="module" src="/__account-degradation-entry.tsx"></script></body></html>'
const entry = `import { StrictMode } from 'react';import {createRoot} from 'react-dom/client';import RelayStationsPage from '/app/relay-stations-page.tsx';import '/app/globals.css';createRoot(document.getElementById('root')).render(<StrictMode><main style={{padding:16,minWidth:0}}><RelayStationsPage /></main></StrictMode>);`
const server = await createServer({ root, configFile: `${root}/vite.config.ts`, server: { host: "127.0.0.1", port, strictPort: true }, plugins: [{
  name: "account-degradation-acceptance", enforce: "pre",
  resolveId(id) { if (id === "/__account-degradation-entry.tsx") return entryID },
  async load(id) { if (id === entryID) return (await transformWithEsbuild(entry, "account-degradation-entry.tsx", { loader: "tsx", jsx: "automatic" })).code },
  configureServer(server) { server.middlewares.use(async (req, res, next) => { if (req.url === "/__account-degradation__") { res.setHeader("Content-Type", "text/html"); res.end(await server.transformIndexHtml(req.url, html)); return } next() }) },
}] })
const station = (id) => ({ id, name: id === 1 ? "验收甲站" : "验收乙站", base_url: "https://station.invalid", api_key_configured: true, auto_adjust_enabled:false, auto_adjust_no_profit_enabled:false, auto_priority_enabled:false, auto_priority_recall_enabled:false, auto_priority_recall_minutes:180, new_account_model_type_match_mode:"keyword",new_account_model_type_match_pattern:"",last_synced_at:"2026-01-01T12:00:00Z" })
const names = ["正常账号", "降智账号", "失败账号", "待确认账号", "未测试账号"]
const accounts = names.map((name,index) => ({ external_id:11+index,name,platform:"openai",type:"apikey",status:"active",schedulable:true,concurrency:10,current_concurrency:0,priority:index+2,pool_mode:false,pool_mode_retry_count:0,model_type:"gpt",user_charge_excluded:false,created_at:"2026-01-01T12:00:00Z",cost_multiplier:1,latency_samples:[],current_groups:[],unsafe_groups:[],no_profit_groups:[],downgrade_groups:[],suggested_group_ids:[],risk_state:"unassigned",can_apply:false,cache_hit_rate:0.5,success_rate:1 }))
const pelicanHTML = '<!doctype html><html><body style="margin:0;background:#fafafa"><svg width="800" height="448" viewBox="0 0 800 448"><rect width="800" height="448" fill="#fafafa"/><circle cx="400" cy="224" r="90" fill="#10b981"/><text x="320" y="400">鹈鹕预览验收</text></svg></body></html>'
const result = (id, method, status, extra = {}) => ({ id, method, model:"candidate",judge_model:"candidate",effort:"none",status,reason:"验收记录",created_at:"2026-01-01T12:00:00Z",...(method === "candy" ? { answer:"糖果最终结论：21 颗" } : { html:pelicanHTML }),...extra })
const histories = new Map([[11,[result(1,"candy","normal"),result(6,"pelican","normal")]], [12,[result(2,"pelican","degraded")]], [13,[result(3,"candy","error",{answer:""})]], [14,[result(4,"candy","inconclusive")]]])
const latest = () => Object.fromEntries([...histories].map(([id,records]) => [id,records[0]]))
const writes = []
const cacheWrites = []
const cacheReplies = []
const apiRequests = []
const modelRequests = []
const errors = []
const unexpected = []
const screenshots = []
const accountConfigs = new Map()
const cacheReasons = { hit:"模拟重复请求返回缓存读取用量", miss:"模拟请求均返回明确的零缓存读取", inconclusive:"模拟上游没有返回可判定的缓存 usage", error:"模拟上游限流，已停止后续请求" }
const cacheResult = (verdict, accountID, body) => ({
  verdict, requested_model:body.model, ...(verdict === "inconclusive" ? {} : {actual_model:`${body.model}-resolved`}),
  protocol:body.protocol === "auto" ? "chat" : body.protocol, account_id:accountID, direct_upstream:true, estimated_tokens:1600,
  started_at:"2026-01-01T12:00:00Z", finished_at:"2026-01-01T12:00:02Z", reason:cacheReasons[verdict],
  calls:Array.from({length:verdict === "hit" || verdict === "miss" ? 3 : 1}, (_, index) => ({
    index:index + 1, status_code:verdict === "error" ? 429 : 200, duration_ms:40 + index,
    ...(verdict === "inconclusive" ? {} : {request_id:`mock-cache-${accountID}-${index + 1}`,actual_model:`${body.model}-resolved`}),
    input_tokens:verdict === "inconclusive" || verdict === "error" ? null : 1600,
    cached_tokens:verdict === "inconclusive" || verdict === "error" ? null : verdict === "hit" && index > 0 ? 1536 : 0,
    output_tokens:verdict === "inconclusive" || verdict === "error" ? null : 8,
    usage_available:verdict === "hit" || verdict === "miss",
    ...(verdict === "error" ? {error:"模拟上游 HTTP 429"} : {}),
  })),
})
let failModels = false
let emptyModels = false
let runGate = null
let releaseRuns = null
let cacheGate = null
let releaseCacheRuns = null
let failNextRun = false
let nextID = 100
let browser
let page
try {
  await server.listen()
  browser = await chromium.launch({ headless:true })
  const base = `http://127.0.0.1:${port}`
  const context = await browser.newContext({ viewport:{width:1840,height:1080}, serviceWorkers:"block" })
  // Fail closed: only local Vite assets may pass through; every API is fulfilled
  // here, and external HTTP requests can never reach a paid upstream or station.
  await context.route("**/*", async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    if (url.origin !== base) {
      unexpected.push(`external request: ${request.method()} ${url.origin}${path}`)
      return route.abort("blockedbyclient")
    }
    if (!path.startsWith("/api/")) return route.continue()
    apiRequests.push({method:request.method(),path})
    const respond = (data) => route.fulfill({json:{data}})
    if (/^\/api\/relay-stations\/\d+\/new-account-tests\/status$/.test(path) && request.method() === "GET") return respond({})
    const qualityLatestMatch = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/(\d+)\/degradation-test\/latest$/)
    if (qualityLatestMatch && request.method() === "GET") return respond(null)
    const cacheLatestMatch = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/(\d+)\/cache-test\/latest$/)
    if (cacheLatestMatch && request.method() === "GET") return respond(null)
    const cacheMatch = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/(\d+)\/cache-test$/)
    if (cacheMatch && request.method() === "POST") {
      const accountID = Number(cacheMatch[2])
      const body = request.postDataJSON()
      cacheWrites.push({stationID:Number(cacheMatch[1]),accountID,body})
      const reply = cacheReplies.shift()
      if (!reply) {
        unexpected.push(`unplanned cache request: ${path}`)
        return route.fulfill({status:500,json:{error:"unplanned mock cache request"}})
      }
      if (cacheGate) await cacheGate
      if (reply.error) return route.fulfill({status:503,json:{error:reply.error}})
      return respond(cacheResult(reply.verdict,accountID,body))
    }
    if (path === "/api/relay-stations") return respond([station(1),station(2)])
    if (path === "/api/sync-settings") return respond({relay_rate_enabled:false,relay_rate_interval_seconds:10,relay_snapshot_enabled:false,relay_snapshot_interval_seconds:3600})
    const overviewMatch = path.match(/^\/api\/relay-stations\/(\d+)$/)
    if (overviewMatch) return respond({station:station(Number(overviewMatch[1])),accounts,groups:[],summary:{account_count:5,risk_account_count:0,no_profit_account_count:0,no_safe_candidate_count:0,unknown_cost_count:0,auto_adjusted_count:0},adjustments:[],monitor_channels:[],sync_available:true,range:"today",usage_complete:true,usage_failed_accounts:0})
    if (/\/usage$/.test(path)) return respond({accounts:[],range:"today",complete:true,failed_accounts:0})
    if (path === "/api/relay-stations/1/account-degradation/latest") return respond(latest())
    if (path === "/api/relay-stations/2/account-degradation/latest") return respond({})
	const configMatch = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/(\d+)\/degradation\/config$/)
	if (configMatch) {
		const key = `${configMatch[1]}:${configMatch[2]}`
		if (request.method() === "PUT") { const body = request.postDataJSON(); accountConfigs.set(key, body); return respond(body) }
		return respond(accountConfigs.get(key) || {enabled:false,method:"pelican",model:"candidate",judge_model:"",effort:"none",pelican_interval_minutes:60,candy_interval_minutes:10,history_limit:100,disable_on_degraded:false,protocol:""})
	}
    const match = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/(\d+)\/(models|degradation)(?:\/(run|history)(?:\/(\d+))?)?$/)
    if (match) {
      const accountID = Number(match[2])
      if (match[3] === "models") {
        modelRequests.push({stationID:Number(match[1]),accountID,method:request.method()})
        if (failModels) return route.fulfill({status:503,json:{error:"模拟模型列表不可用"}})
        return respond(emptyModels ? [] : accountID === 12 ? ["backup"] : ["candidate","backup"])
      }
      if (match[4] === "run") {
        const body = request.postDataJSON()
        writes.push({stationID:Number(match[1]),accountID,body})
        const fail = failNextRun
        failNextRun = false
        if (runGate) await runGate
        if (fail) return route.fulfill({status:503,json:{error:"模拟检测请求失败"}})
        const actualModel = accountID === 12 && body.fallback_model ? body.fallback_model : body.model
        const saved = result(nextID++,body.method,"normal",{model:actualModel,judge_model:body.judge_model || actualModel})
        histories.set(accountID,[saved,...(histories.get(accountID) || [])])
        return respond(saved)
      }
      if (match[4] === "history") {
        const remaining = match[5] ? (histories.get(accountID) || []).filter((item) => String(item.id) !== match[5]) : []
        histories.set(accountID, remaining)
        return respond({ results: remaining })
      }
      return respond({results:histories.get(accountID) || []})
    }
    unexpected.push(`${request.method()} ${path}`)
    return route.fulfill({status:500,json:{error:"unexpected mock endpoint"}})
  })
  page = await context.newPage()
  page.on("pageerror",(error) => errors.push(error.message))
  async function assertControlHeight(control, label) {
    await control.waitFor()
    const height = await control.evaluate(async (element) => {
      // Bounding boxes include dialog entrance transforms; measure final layout,
      // not a transient 95%-scale animation frame.
      for (let ancestor = element; ancestor; ancestor = ancestor.parentElement) {
        await Promise.allSettled(ancestor.getAnimations().filter((animation) => animation.effect?.getTiming().iterations !== Infinity).map((animation) => animation.finished))
      }
      return element.getBoundingClientRect().height
    })
    assert.equal(height,40,`${label} must measure 40px, got ${height}px`)
  }
  async function assertUnifiedTabs(dialog) {
    const tabs = dialog.getByRole("tablist",{name:"账号测试类型",exact:true})
    await tabs.waitFor()
    assert.equal(await tabs.getByRole("tab").count(),2)
    assert.equal(await tabs.getByRole("tab",{name:"降智测试",exact:true}).getAttribute("aria-selected"),"true")
    assert.equal(await tabs.getByRole("tab",{name:/^缓存测试/}).getAttribute("aria-selected"),"false")
    assert.equal(await dialog.getByRole("tabpanel",{name:"降智测试",exact:true}).isVisible(),true)
  }
  async function waitForAccountModels(dialog) {
    for (const label of ["调用模型","备选模型","评审模型","测试模型"]) {
      await dialog.locator(`button[role="combobox"][aria-label="${label}"]:not([disabled])`).first().waitFor()
    }
  }
  async function selectRadix(control, option) {
    await control.click()
    await page.getByRole("option",{name:option,exact:true}).click()
  }
  async function openCache(accountName, settings = false) {
    await page.getByRole("button",{name:settings ? `配置${accountName}降智与缓存测试` : `查看${accountName}降智测试历史`,exact:true}).click()
    const dialog = page.getByRole("dialog",{name:settings ? "账号降智与缓存测试配置" : "账号降智与缓存测试",exact:true})
    await assertUnifiedTabs(dialog)
    await dialog.getByRole("tab",{name:/^缓存测试/}).click()
    const cache = dialog.getByRole("region",{name:"账号缓存测试",exact:true})
    await cache.waitFor()
    assert.equal(await dialog.getByRole("tabpanel",{name:"降智测试",exact:true}).count(),0,"inactive quality panel is hidden from accessibility queries")
    return {dialog,cache}
  }
  async function waitForCacheReady(cache) {
    await cache.locator("button:not([disabled])").filter({hasText:"开始缓存测试"}).waitFor()
  }
  async function finishCacheProbe(cache, accountID, body, reply, label) {
    const before = cacheWrites.length
    cacheReplies.push(reply)
    await cache.getByRole("button",{name:"开始缓存测试",exact:true}).click()
    const confirmation = page.getByRole("alertdialog",{name:"确认发送真实缓存测试？",exact:true})
    await Promise.all([
      page.waitForResponse((response) => response.url() === `${base}/api/relay-stations/1/accounts/${accountID}/cache-test` && response.request().method() === "POST"),
      confirmation.getByRole("button",{name:"确认并发送",exact:true}).click(),
    ])
    if (reply.error) await cache.getByRole("alert").filter({hasText:reply.error}).waitFor()
    else await cache.getByRole("heading",{name:label,exact:true}).waitFor()
    await waitForCacheReady(cache)
    assert.equal(cacheWrites.length,before + 1,"one confirmation must submit exactly one cache request")
    assert.deepEqual(cacheWrites.at(-1),{stationID:1,accountID,body})
  }
  async function assertMobileBounds(dialog) {
    await page.waitForFunction(() => {
      const dialog = document.querySelector('[role="dialog"]')
      if (!dialog) return false
      const bounds = dialog.getBoundingClientRect()
      return bounds.x >= 0 && bounds.width <= innerWidth && bounds.height <= innerHeight
    })
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),"mobile cache form must not overflow the root page")
    const bounds = await dialog.boundingBox()
    assert.ok(bounds && bounds.x >= 0 && bounds.width <= 390 && bounds.height <= 844)
  }
  async function screenshot(name) {
    if (!process.env.ACCOUNT_DEGRADATION_SCREENSHOT_DIR) return
    const path = resolve(process.env.ACCOUNT_DEGRADATION_SCREENSHOT_DIR,name)
    await page.getByRole("dialog").screenshot({path,style:'[role="dialog"]::after { content: "MOCK-ONLY 验收"; position: absolute; top: 1rem; right: 3rem; padding: 2px 5px; color: #475569; background: #f1f5f9; font-size: 10px; pointer-events: none; }'})
    screenshots.push(path)
  }
  await page.goto(`${base}/__account-degradation__`)
  const rows = page.locator("div.relay-account-grid").filter({has:page.getByRole("checkbox",{name:/选择账号 /})})
  await page.getByRole("button",{name:"查看正常账号降智测试历史",exact:true}).waitFor()
  assert.equal(await rows.count(),5)
  const header = page.locator(".relay-account-grid.sticky")
  const headings = await header.locator(":scope > *").allTextContents()
  assert.equal(headings.indexOf("最近降智测试")+1,headings.indexOf("缓存命中"))
  const normalRow = rows.filter({has:page.getByRole("checkbox",{name:"选择账号 正常账号",exact:true})})
  assert.match(await normalRow.textContent(),/糖果最终结论：21 颗/)
  const degradedRow = rows.filter({has:page.getByRole("checkbox",{name:"选择账号 降智账号",exact:true})})
  assert.equal(await degradedRow.locator("iframe").count(),1)
  assert.equal(await degradedRow.locator("iframe").getAttribute("sandbox"),"allow-scripts")
  console.log("PASS: latest result before cache column, candy answer and sandboxed pelican preview")

  const filter = page.getByRole("combobox",{name:"按账号状态筛选",exact:true})
  async function selectFilter(name) { await filter.click(); await page.getByRole("option",{name,exact:true}).click() }
  await selectFilter("不降智")
  assert.equal(await rows.count(),1)
  assert.equal(await rows.getByRole("checkbox").getAttribute("aria-label"),"选择账号 正常账号")
  await selectFilter("降智")
  assert.equal(await rows.count(),1)
  assert.equal(await rows.getByRole("checkbox").getAttribute("aria-label"),"选择账号 降智账号")
  await selectFilter("全部账号")
  console.log("PASS: definitive normal/degraded filters exclude failed, inconclusive and untested accounts")

  async function assertRunningBadge(cell) {
    const badge = cell.getByRole("status")
    await badge.waitFor({timeout:3000})
    assert.equal(await badge.innerText(),"正在检测")
    assert.equal(await badge.getAttribute("data-slot"),"badge")
    assert.equal(await badge.locator("svg.animate-spin").count(),1)
    assert.equal(await badge.locator("svg").getAttribute("aria-hidden"),"true")
  }

  // 已有历史时保留上一条结果；关闭弹窗、并行检测其他账号都不丢运行标签。
  runGate = new Promise((done) => { releaseRuns = done })
  const runningCell = page.getByRole("button",{name:"查看降智账号降智测试历史",exact:true}).locator("xpath=..")
  assert.match(await runningCell.innerText(),/鹈鹕 · candidate/)
  await page.getByRole("button",{name:"查看降智账号降智测试历史",exact:true}).click()
  let runningDialog = page.getByRole("dialog",{name:"账号降智与缓存测试",exact:true})
  await runningDialog.getByLabel("测试题目").selectOption("candy")
  await runningDialog.getByRole("button",{name:"立即测试",exact:true}).click()
  await runningDialog.getByRole("button",{name:"Close",exact:true}).click()
  await assertRunningBadge(runningCell)
  assert.match(await runningCell.innerText(),/鹈鹕 · candidate/)
  assert.match(await runningCell.innerText(),/疑似降智/)
  const otherCell = page.getByRole("button",{name:"查看失败账号降智测试历史",exact:true}).locator("xpath=..")
  await page.getByRole("button",{name:"查看失败账号降智测试历史",exact:true}).click()
  runningDialog = page.getByRole("dialog",{name:"账号降智与缓存测试",exact:true})
  await runningDialog.getByRole("button",{name:"立即测试",exact:true}).click()
  await runningDialog.getByRole("button",{name:"Close",exact:true}).click()
  await assertRunningBadge(runningCell)
  await assertRunningBadge(otherCell)
  releaseRuns()
  runGate = null
  releaseRuns = null
  await runningCell.getByText("糖果 · backup",{exact:true}).waitFor({timeout:8000})
  assert.equal(await runningCell.getByRole("status").count(),0)
  assert.match(await runningCell.innerText(),/正常/)
  await otherCell.getByText("鹈鹕 · candidate",{exact:true}).waitFor({timeout:8000})
  console.log("PASS: running badges keep previous results across dialog close and concurrent account tests")

  // 首次检测从配置弹窗触发，同样在表格显示标签，而不是“暂无测试”。
  const firstCell = page.getByRole("button",{name:"查看未测试账号降智测试历史",exact:true}).locator("xpath=..")
  await firstCell.getByText("暂无测试",{exact:true}).waitFor()
  runGate = new Promise((done) => { releaseRuns = done })
  await page.getByRole("button",{name:"配置未测试账号降智与缓存测试",exact:true}).click()
  runningDialog = page.getByRole("dialog",{name:"账号降智与缓存测试配置",exact:true})
  await runningDialog.getByRole("button",{name:"立即测试",exact:true}).click()
  await runningDialog.getByRole("button",{name:"Close",exact:true}).click()
  await assertRunningBadge(firstCell)
  assert.equal(await firstCell.getByText("暂无测试",{exact:true}).count(),0)
  releaseRuns()
  runGate = null
  releaseRuns = null
  await firstCell.getByText("鹈鹕 · candidate",{exact:true}).waitFor({timeout:8000})
  assert.equal(await firstCell.getByRole("status").count(),0)
  assert.match(await firstCell.innerText(),/正常/)
  console.log("PASS: first account detection shows a loading badge and publishes its result with the config dialog closed")

  // 请求失败后退出运行状态，上一条检测结果不被清空。
  const previousResult = await otherCell.innerText()
  failNextRun = true
  runGate = new Promise((done) => { releaseRuns = done })
  await page.getByRole("button",{name:"查看失败账号降智测试历史",exact:true}).click()
  runningDialog = page.getByRole("dialog",{name:"账号降智与缓存测试",exact:true})
  await runningDialog.getByRole("button",{name:"立即测试",exact:true}).click()
  await runningDialog.getByRole("button",{name:"Close",exact:true}).click()
  await assertRunningBadge(otherCell)
  releaseRuns()
  runGate = null
  releaseRuns = null
  await otherCell.getByRole("status").waitFor({state:"detached",timeout:8000})
  assert.equal(await otherCell.innerText(),previousResult)
  console.log("PASS: failed account requests remove loading without discarding the previous result")

	const modelReadsBeforeSettings = modelRequests.filter(({stationID,accountID}) => stationID === 1 && accountID === 11).length
	await page.getByRole("button",{name:"配置正常账号降智与缓存测试",exact:true}).click()
	let dialog = page.getByRole("dialog",{name:"账号降智与缓存测试配置",exact:true})
	await dialog.getByRole("combobox",{name:"调用模型",exact:true}).first().waitFor()
	assert.equal(modelRequests.filter(({stationID,accountID}) => stationID === 1 && accountID === 11).length - modelReadsBeforeSettings,1,"settings, quality and force-mounted cache form must share one in-flight model GET")
	const methodPelican = dialog.getByRole("checkbox",{name:"启用鹈鹕测试",exact:true})
	const methodCandy = dialog.getByRole("checkbox",{name:"启用糖果测试",exact:true})
	if (!(await methodPelican.isChecked())) await methodPelican.check()
	if (!(await methodCandy.isChecked())) await methodCandy.check()
	assert.equal(await methodPelican.isChecked(),true)
	assert.equal(await methodCandy.isChecked(),true)
	await dialog.getByRole("combobox",{name:"调用模型",exact:true}).first().click()
	await page.getByRole("option",{name:"candidate",exact:true}).click()
	await dialog.getByLabel("鹈鹕检测间隔（分钟）").fill("45")
	await dialog.getByLabel("糖果检测间隔（分钟）").fill("20")
	await dialog.getByLabel("历史最多保留（条）").fill("25")
	await assertControlHeight(dialog.getByLabel("鹈鹕检测间隔（分钟）"),"numeric interval Input")
	await assertControlHeight(dialog.getByLabel("糖果检测间隔（分钟）"),"numeric candy interval Input")
	await assertControlHeight(dialog.getByLabel("历史最多保留（条）"),"numeric history Input")
	await assertControlHeight(dialog.getByRole("combobox",{name:"调用模型",exact:true}).first(),"configuration Radix SelectTrigger")
	await screenshot("account-config-controls-desktop.png")
	await dialog.getByRole("switch",{name:"发现降智后关闭账号",exact:true}).click()
	await dialog.getByRole("button",{name:"保存配置",exact:true}).click()
	await dialog.getByText("配置已保存",{exact:true}).waitFor()
	assert.equal(accountConfigs.get("1:11").method,"both")
	assert.equal(accountConfigs.get("1:11").history_limit,25)
	assert.equal(accountConfigs.get("1:11").disable_on_degraded,true)
	await dialog.getByRole("button",{name:"立即测试",exact:true}).click()
	await dialog.getByText("测试完成，记录已保存",{exact:true}).waitFor()
	await dialog.getByRole("region",{name:"账号降智测试历史"}).waitFor()
	assert.equal(writes.filter((write)=>write.accountID===11).length,1)
	// 账号历史行提供“加入分组历史”入口；分组选择与导入结果在分组设置验收用例中覆盖
	assert.ok(await dialog.getByRole("region",{name:"账号降智测试历史"}).getByRole("button",{name:/加入分组历史/}).count() >= 1)
	// 单条历史可删除，删除后列表同步
	const historyRegion = dialog.getByRole("region",{name:"账号降智测试历史"})
	const historyCount = histories.get(11).length
	assert.ok(historyCount >= 1)
	await historyRegion.getByRole("button",{name:/删除 .* 的测试记录/}).first().click()
	const singleDelete = page.getByRole("alertdialog")
	await singleDelete.getByRole("button",{name:"确认删除",exact:true}).click()
	await dialog.getByText("测试记录已删除",{exact:true}).waitFor()
	assert.equal(histories.get(11).length, historyCount - 1)
	assert.equal(await historyRegion.getByRole("button",{name:/删除 .* 的测试记录/}).count(), historyCount - 1)
	console.log("PASS: single account history record can be deleted")
	await page.setViewportSize({width:390,height:844})
	await page.waitForFunction(()=>{const d=document.querySelector('[role="dialog"]');if(!d)return false;const b=d.getBoundingClientRect();return b.x>=0&&b.width<=innerWidth&&b.height<=innerHeight})
	assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth),"mobile overflow")
	await dialog.getByRole("button",{name:"Close",exact:true}).click()
	await page.setViewportSize({width:1840,height:1080})

  // Cache probes are deliberately separate from the original quality-test
  // assertions above. Snapshot every quality history/config and all mutations.
  const qualityHistoryBeforeCache = JSON.stringify([...histories])
  const qualityWritesBeforeCache = writes.length
  const qualityConfigBeforeCache = JSON.stringify([...accountConfigs])
  const nonCacheMutations = () => apiRequests.filter(({method,path}) => method !== "GET" && !path.endsWith("/cache-test"))
  const mutationsBeforeCache = nonCacheMutations()
  const latestBeforeCache = await normalRow.innerText()
  await page.getByRole("button",{name:"查看正常账号降智测试历史",exact:true}).click()
  dialog = page.getByRole("dialog",{name:"账号降智与缓存测试",exact:true})
  await assertUnifiedTabs(dialog)
  const qualityPanel = dialog.getByRole("tabpanel",{name:"降智测试",exact:true})
  const nativeMethod = qualityPanel.getByLabel("测试题目",{exact:true})
  await assertControlHeight(nativeMethod,"native method select")
  assert.equal(await nativeMethod.evaluate((element) => element.tagName),"SELECT")
  const radixModel = qualityPanel.getByRole("combobox",{name:"调用模型",exact:true})
  await assertControlHeight(radixModel,"quality Radix SelectTrigger with default data-size")
  assert.equal(await radixModel.getAttribute("data-size"),"default")
  await selectRadix(radixModel,"手动输入模型")
  const manualModel = qualityPanel.getByRole("textbox",{name:"调用模型",exact:true})
  await manualModel.fill("manual-cache-acceptance-model")
  await assertControlHeight(manualModel,"manual model Input")
  await assertControlHeight(qualityPanel.getByRole("combobox",{name:"调用模型选择方式",exact:true}),"manual model Radix SelectTrigger")
  await screenshot("account-test-controls-desktop.png")
  await selectRadix(qualityPanel.getByRole("combobox",{name:"调用模型选择方式",exact:true}),"candidate")
  await dialog.getByRole("tab",{name:"缓存测试",exact:true}).click()
  let cache = dialog.getByRole("region",{name:"账号缓存测试",exact:true})
  await waitForCacheReady(cache)
  await assertControlHeight(cache.getByRole("combobox",{name:"测试模型",exact:true}),"cache model Radix SelectTrigger")
  await assertControlHeight(cache.getByRole("combobox",{name:"请求协议",exact:true}),"cache protocol Radix SelectTrigger")
  await assertControlHeight(cache.getByRole("combobox",{name:"连续对话轮数",exact:true}),"cache rounds Radix SelectTrigger")
  await cache.getByRole("combobox",{name:"测试模型",exact:true}).click()
  assert.equal(await page.getByRole("option",{name:"手动输入模型",exact:true}).count(),0,"cache probes only allow account-provided models")
  await page.getByRole("option",{name:"backup",exact:true}).click()
  await selectRadix(cache.getByRole("combobox",{name:"请求协议",exact:true}),"Responses")
  const cacheBeforeCancel = cacheWrites.length
  await cache.getByRole("button",{name:"开始缓存测试",exact:true}).click()
  let confirmation = page.getByRole("alertdialog",{name:"确认发送真实缓存测试？",exact:true})
  assert.match(await confirmation.innerText(),/最多 3 轮连续对话/)
  assert.match(await confirmation.innerText(),/最多按所选 3 轮产生费用/)
  assert.match(await confirmation.innerText(),/backup/)
  assert.equal(cacheWrites.length,cacheBeforeCancel,"opening confirmation must not send a cache request")
  await confirmation.getByRole("button",{name:"取消",exact:true}).click()
  await confirmation.waitFor({state:"hidden"})
  assert.equal(cacheWrites.length,cacheBeforeCancel,"cancelling confirmation must not send a cache request")

  cacheGate = new Promise((done) => { releaseCacheRuns = done })
  cacheReplies.push({verdict:"hit"})
  await cache.getByRole("button",{name:"开始缓存测试",exact:true}).click()
  confirmation = page.getByRole("alertdialog",{name:"确认发送真实缓存测试？",exact:true})
  await confirmation.getByRole("button",{name:"确认并发送",exact:true}).click()
  const pendingCacheButton = cache.getByRole("button",{name:"缓存测试中",exact:true})
  await pendingCacheButton.waitFor()
  assert.equal(await pendingCacheButton.isDisabled(),true)
  assert.equal(await cache.getByRole("combobox",{name:"测试模型",exact:true}).isDisabled(),true)
  assert.equal(await cache.getByRole("combobox",{name:"请求协议",exact:true}).isDisabled(),true)
  assert.equal(await cache.getByRole("combobox",{name:"连续对话轮数",exact:true}).isDisabled(),true)
  await pendingCacheButton.evaluate((button) => { button.click(); button.click() })
  assert.equal(cacheWrites.length,cacheBeforeCancel + 1,"disabled repeat submissions must not issue another request")
  assert.deepEqual(cacheWrites.at(-1),{stationID:1,accountID:11,body:{model:"backup",protocol:"responses",mode:"direct_upstream",confirm:true,rounds:3}})
  await dialog.getByRole("tab",{name:"降智测试",exact:true}).click()
  await qualityPanel.getByRole("region",{name:"账号降智测试历史",exact:true}).waitFor()
  assert.equal(await qualityPanel.getByRole("button",{name:"立即测试",exact:true}).isEnabled(),true,"cache runKey must not mark quality tests as running")
  assert.equal(await dialog.getByLabel("缓存测试运行中",{exact:true}).count(),1)
  await dialog.getByRole("button",{name:"Close",exact:true}).click()
  assert.equal(await normalRow.innerText(),latestBeforeCache,"cache probes must not replace the latest quality result or its badge")

  // The configuration entry adopts the same in-flight cache run, despite its
  // legacy title/aria-label and a fresh mount of the shared test form.
  ;({dialog,cache} = await openCache("正常账号",true))
  await cache.getByRole("button",{name:"缓存测试中",exact:true}).waitFor()
  assert.equal(await cache.getByRole("button",{name:"缓存测试中",exact:true}).isDisabled(),true)
  assert.equal(cacheWrites.length,cacheBeforeCancel + 1)
  await dialog.getByRole("button",{name:"Close",exact:true}).click()
  const hitResponse = page.waitForResponse((response) => response.url() === `${base}/api/relay-stations/1/accounts/11/cache-test`)
  releaseCacheRuns()
  cacheGate = null
  releaseCacheRuns = null
  assert.equal((await hitResponse).status(),200)
  ;({dialog,cache} = await openCache("正常账号"))
  let cacheView = cache.getByRole("region",{name:"缓存测试结果",exact:true})
  await cacheView.getByRole("heading",{name:"观测到缓存命中",exact:true}).waitFor()
  assert.equal(cacheWrites.length,cacheBeforeCancel + 1,"reopening must not repeat the completed request")
  assert.match(await cacheView.innerText(),/请求模型：backup/)
  assert.match(await cacheView.innerText(),/实际模型：backup-resolved/)
  assert.match(await cacheView.innerText(),/协议：responses/)
  assert.equal(await cacheView.locator("tbody tr").count(),3)
  assert.equal(await cacheView.locator("tbody tr").first().getByRole("cell",{name:/^0 \/ 0\.0%/}).count(),1)
  assert.equal(await cacheView.getByRole("cell",{name:/^1,536 \/ 96\.0%/}).count(),2)
  assert.equal(await cacheView.locator("tbody").getByRole("cell",{name:"backup-resolved",exact:true}).count(),3,"actual model must be visible for every request, not just the summary")
  assert.equal(await cacheView.getByRole("cell",{name:"mock-cache-11-3",exact:true}).count(),1)
  await screenshot("account-cache-hit-desktop.png")
  console.log("PASS: shared account-test tabs preserve legacy entry titles; confirmation cancel sends nothing and confirmed cache body is exact once")
  console.log("PASS: independent cache run survives tab switches and closing both entry dialogs; reopening shows hit evidence without quality-history pollution")
  console.log("PASS: native selects, default-size Radix triggers, manual model Input and numeric Inputs all measure exactly 40px")

  await page.setViewportSize({width:390,height:844})
  await assertMobileBounds(dialog)
  const tableBounds = await cacheView.locator("table").evaluate((table) => ({width:table.getBoundingClientRect().width,containerWidth:table.parentElement.clientWidth,scrollWidth:table.parentElement.scrollWidth}))
  assert.ok(tableBounds.width >= 800 && tableBounds.scrollWidth > tableBounds.containerWidth,"wide cache evidence table must scroll inside its own container")
  await screenshot("account-cache-hit-mobile.png")
  await dialog.getByRole("tab",{name:"降智测试",exact:true}).click()
  await assertMobileBounds(dialog)
  await dialog.getByRole("tab",{name:"缓存测试",exact:true}).click()
  await cacheView.getByRole("heading",{name:"观测到缓存命中",exact:true}).waitFor()
  await assertMobileBounds(dialog)
  await dialog.getByRole("button",{name:"Close",exact:true}).click()
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),"mobile account list must not overflow after closing cache dialog")
  await page.setViewportSize({width:1840,height:1080})
  console.log("PASS: mobile quality/cache tabs and account list have no page overflow; the 800px evidence table scrolls locally")

  ;({dialog,cache} = await openCache("降智账号"))
  await waitForCacheReady(cache)
  assert.equal(await cache.getByRole("region",{name:"缓存测试结果",exact:true}).count(),0,"cache result must be isolated by account")
  await selectRadix(cache.getByRole("combobox",{name:"请求协议",exact:true}),"Chat Completions")
  await finishCacheProbe(cache,12,{model:"backup",protocol:"chat",mode:"direct_upstream",confirm:true,rounds:3},{verdict:"miss"},"本次未观察到缓存命中")
  cacheView = cache.getByRole("region",{name:"缓存测试结果",exact:true})
  assert.equal(await cacheView.getByRole("cell",{name:/^0 \/ 0\.0%/}).count(),3,"explicit zero cache usage is a miss, not unknown")
  await dialog.getByRole("button",{name:"Close",exact:true}).click()

  ;({dialog,cache} = await openCache("失败账号"))
  await waitForCacheReady(cache)
  await finishCacheProbe(cache,13,{model:"candidate",protocol:"auto",mode:"direct_upstream",confirm:true,rounds:3},{verdict:"inconclusive"},"证据不足，无法判定")
  cacheView = cache.getByRole("region",{name:"缓存测试结果",exact:true})
  assert.match(await cacheView.innerText(),/实际模型：未确认/)
  assert.equal(await cacheView.locator("tbody tr").count(),1)
  assert.equal(await cacheView.getByRole("cell",{name:"未知 / 未知",exact:true}).count(),1)
  assert.ok(await cacheView.getByRole("cell",{name:"未返回",exact:true}).count() >= 1)
  assert.equal(await cacheView.getByRole("cell",{name:"未确认",exact:true}).count(),1)
  assert.ok(await cacheView.getByRole("cell",{name:"未知",exact:true}).count() >= 4)
  assert.equal(await cacheView.getByRole("cell",{name:/0\.0%/}).count(),0,"missing usage must never render as a zero cache hit rate")
  await dialog.getByRole("button",{name:"Close",exact:true}).click()

  ;({dialog,cache} = await openCache("待确认账号"))
  await waitForCacheReady(cache)
  await selectRadix(cache.getByRole("combobox",{name:"请求协议",exact:true}),"Responses")
  await finishCacheProbe(cache,14,{model:"candidate",protocol:"responses",mode:"direct_upstream",confirm:true,rounds:3},{verdict:"error"},"请求失败")
  cacheView = cache.getByRole("region",{name:"缓存测试结果",exact:true})
  assert.match(await cacheView.innerText(),/模拟上游限流，已停止后续请求/)
  assert.match(await cacheView.locator("tbody").innerText(),/HTTP 429/)
  assert.match(await cacheView.locator("tbody").innerText(),/模拟上游 HTTP 429/)
  assert.equal(await cacheView.getByRole("cell",{name:"未知 / 未知",exact:true}).count(),1)
  await finishCacheProbe(cache,14,{model:"candidate",protocol:"responses",mode:"direct_upstream",confirm:true,rounds:3},{error:"模拟缓存测试请求失败"})
  assert.equal(await cache.getByRole("region",{name:"缓存测试结果",exact:true}).count(),0,"transport errors must not leave a stale success verdict")
  assert.equal(await cache.getByRole("button",{name:"开始缓存测试",exact:true}).isEnabled(),true)
  await dialog.getByRole("button",{name:"Close",exact:true}).click()
  console.log("PASS: mock-only cache hit/miss/inconclusive/upstream-error/HTTP-error states show actual models, request IDs and unknown usage honestly")

  failModels = true
  const cacheBeforeModelFailure = cacheWrites.length
  ;({dialog,cache} = await openCache("未测试账号"))
  await cache.getByRole("alert").filter({hasText:"模拟模型列表不可用"}).waitFor()
  assert.equal(await cache.getByRole("button",{name:"开始缓存测试",exact:true}).isDisabled(),true)
  assert.equal(await cache.getByRole("textbox",{name:"测试模型",exact:true}).count(),0,"failed model discovery must not enable a manual cache model")
  failModels = false
  emptyModels = true
  await cache.getByRole("button",{name:"重试读取模型",exact:true}).click()
  await cache.getByRole("alert").filter({hasText:"该账号没有可用模型，未发送测试请求"}).waitFor()
  assert.equal(await cache.getByRole("button",{name:"开始缓存测试",exact:true}).isDisabled(),true)
  emptyModels = false
  await cache.getByRole("button",{name:"重试读取模型",exact:true}).click()
  await waitForCacheReady(cache)
  assert.equal(await cache.getByRole("alert").count(),0)
  assert.equal(cacheWrites.length,cacheBeforeModelFailure,"model loading errors, empty lists and retries must never submit cache probes")
  await dialog.getByRole("button",{name:"Close",exact:true}).click()
  assert.equal(JSON.stringify([...histories]),qualityHistoryBeforeCache)
  assert.equal(writes.length,qualityWritesBeforeCache)
  assert.equal(JSON.stringify([...accountConfigs]),qualityConfigBeforeCache)
  assert.deepEqual(nonCacheMutations(),mutationsBeforeCache,"cache testing must never mutate quality histories, account configuration or any other API")
  assert.equal(cacheReplies.length,0)
  console.log("PASS: failed/empty model lists disable cache submission; read-only retries recover without sending paid requests or mutating quality data")

	await page.getByRole("button",{name:"验收乙站",exact:true}).click()
	await page.waitForFunction(()=>Array.from(document.querySelectorAll('button[aria-label*="降智测试历史"]')).filter(b=>b.textContent.includes('暂无测试')).length===5)
  ;({dialog,cache} = await openCache("正常账号"))
  await waitForCacheReady(cache)
  assert.equal(await cache.getByRole("region",{name:"缓存测试结果",exact:true}).count(),0,"the same account ID in another station must not inherit a cached result")
  assert.equal(await cache.getByRole("button",{name:"缓存测试中",exact:true}).count(),0)
  await dialog.getByRole("button",{name:"Close",exact:true}).click()
	assert.deepEqual(errors,[])
	assert.deepEqual(unexpected,[])
	console.log("PASS: account method selection, intervals, retention, auto-disable, manual run, mobile bounds and station isolation")
  console.log("PASS: cache results are isolated by station/account and all API/external-network requests remain mocked or blocked")
  for (const path of screenshots) console.log(`SCREENSHOT: ${path}`)
} catch (error) {
  console.error("Browser runtime errors:",errors,"Unexpected endpoints:",unexpected)
  if (page && process.env.ACCOUNT_DEGRADATION_SCREENSHOT_DIR) {
    const path = resolve(process.env.ACCOUNT_DEGRADATION_SCREENSHOT_DIR,"account-acceptance-failure.png")
    await page.screenshot({path,fullPage:true}).catch(() => undefined)
    console.error(`FAILURE SCREENSHOT: ${path}`)
  }
  throw error
} finally {
  releaseRuns?.()
  releaseCacheRuns?.()
  if (browser) await browser.close()
  await server.close()
}
