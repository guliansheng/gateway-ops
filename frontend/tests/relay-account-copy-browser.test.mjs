// MOCK-ONLY: all business APIs are intercepted; external requests and backend proxies are disabled.
import assert from "node:assert/strict"
import { createRequire } from "node:module"
import { dirname, resolve } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..")
const requireProject = createRequire(`${root}/package.json`)
const { createServer, transformWithEsbuild } = await import(pathToFileURL(requireProject.resolve("vite")).href)
const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE_PATH || requireProject.resolve("playwright")).href)
const port = Number(process.env.RELAY_ACCOUNT_COPY_TEST_PORT || 3065)
const entryID = "\0relay-account-copy-entry.tsx"
const html = '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><div id="root"></div><script type="module" src="/__relay-copy-entry.tsx"></script></body></html>'
const entry = `import {StrictMode,useState} from 'react';import {createRoot} from 'react-dom/client';import RelayStationsPage from '/app/relay-stations-page.tsx';import {AccountCopyDialog} from '/components/relay/account-copy-dialog.tsx';import '/app/globals.css';const source={id:1,name:'源站',base_url:'https://source.invalid',api_key_configured:true};function Harness(){const [open,setOpen]=useState(true);const mode=new URLSearchParams(location.search).get('mode');const count=mode==='limit'?101:mode==='account-boundary'?100:mode==='operation-limit'?31:mode==='operation-boundary'?30:1;const targets=mode==='target-limit'?11:mode==='operation-limit'||mode==='operation-boundary'?10:mode==='account-boundary'?3:mode==='result-mixed'||mode==='result-fail'?2:1;const stations=[source,...Array.from({length:targets},(_,i)=>({...source,id:i+2,name:targets===1||mode==='result-mixed'&&i===0||mode==='result-fail'&&i===0?'目标甲站':mode==='result-mixed'&&i===1?'目标乙站':'目标'+(i+1)+'站'}))];return <main style={{padding:16,minWidth:0}}>{mode ? open && <AccountCopyDialog open={open} source={source} accounts={Array.from({length:count},(_,i)=>({external_id:i+11,name:'限制验收账号'+i,platform:'openai'}))} stations={mode==='empty'?[source]:stations} onClose={()=>setOpen(false)}/> : <RelayStationsPage/>}</main>}createRoot(document.getElementById('root')).render(<StrictMode><Harness/></StrictMode>);`
const server = await createServer({
  root, configFile: `${root}/vite.config.ts`,
  server: { host: "127.0.0.1", port, strictPort: true, proxy: {} },
  plugins: [{
    name: "relay-account-copy-acceptance", enforce: "pre",
    configResolved(config) { config.server.proxy = {} },
    resolveId(id) { if (id === "/__relay-copy-entry.tsx") return entryID },
    async load(id) { if (id === entryID) return (await transformWithEsbuild(entry, "relay-account-copy-entry.tsx", { loader: "tsx", jsx: "automatic" })).code },
    configureServer(instance) { instance.middlewares.use(async (req, res, next) => {
      if (req.url?.startsWith("/__relay-copy__")) { res.setHeader("Content-Type", "text/html"); res.end(await instance.transformIndexHtml(req.url, html)); return }
      next()
    }) },
  }],
})
const station = (id) => ({ id, name: ["", "源站", "目标甲站", "目标乙站", "未配置密钥站"][id], base_url: `https://station-${id}.invalid`, api_key_configured: id !== 4, auto_adjust_enabled: false, auto_adjust_no_profit_enabled: false, auto_priority_enabled: false, auto_priority_recall_enabled: false, auto_priority_recall_minutes: 180, new_account_model_type_match_mode: "keyword", new_account_model_type_match_pattern: "", last_synced_at: "2026-01-01T12:00:00Z" })
const accounts = [11, 12].map((id) => ({ external_id: id, name: `渠道账号${id}`, platform: "openai", type: "apikey", status: "active", schedulable: true, concurrency: 10, current_concurrency: 0, priority: 2, pool_mode: false, pool_mode_retry_count: 0, model_type: "gpt", user_charge_excluded: false, latency_samples: [], current_groups: [{ external_id: 91, name: "源分组", rate_multiplier: 1 }], unsafe_groups: [], no_profit_groups: [], downgrade_groups: [], suggested_group_ids: [], risk_state: "unassigned", can_apply: false, cache_hit_rate: null, success_rate: null }))
const overview = (id) => ({ station: station(id), accounts, groups: [], summary: { account_count: 2, risk_account_count: 0, no_profit_account_count: 0, no_safe_candidate_count: 0, unknown_cost_count: 0, auto_adjusted_count: 0 }, adjustments: [], monitor_channels: [], sync_available: true, range: "today", usage_complete: true, usage_failed_accounts: 0, dynamic_monitor: { enabled: false, groups: [], min_accounts_per_group: 0, allow_auto_open: false, auto_open_minutes: 0 }, dynamic_monitor_state: { closed_accounts: [] } })
const posts = []
const unexpected = []
const pageErrors = []
let failCopy = false
let transportFailCopy = false
let copyResultMode = "mixed"
let holdCopy = null
let releaseCopy = null
let browser
try {
  await server.listen()
  browser = await chromium.launch({ headless: true })
  const context = await browser.newContext({ viewport: { width: 1440, height: 1100 }, serviceWorkers: "block" })
  const base = `http://127.0.0.1:${port}`
  await context.route("**/*", async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    if (url.origin !== base) { unexpected.push(`external ${request.method()} ${url.origin}${url.pathname}`); return route.abort("blockedbyclient") }
    if (!url.pathname.startsWith("/api/")) return route.continue()
    const path = url.pathname
    const respond = (data) => route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data }) })
    const fail = (error) => route.fulfill({ status: 503, contentType: "application/json", body: JSON.stringify({ error }) })
    const copy = path.match(/^\/api\/relay-stations\/(\d+)\/accounts\/copy$/)
    if (copy && request.method() === "POST") {
      const body = request.postDataJSON()
      posts.push({ stationID: Number(copy[1]), body })
      if (holdCopy) await holdCopy
      if (transportFailCopy) { transportFailCopy = false; return route.abort("failed") }
      if (failCopy) { failCopy = false; return fail("模拟复制中断") }
      const results = body.target_station_ids.flatMap((target) => body.account_ids.map((id) => {
        const success = copyResultMode === "all-fail" ? false : copyResultMode === "mixed" ? target !== 3 : true
        return { source_account_external_id: id, source_account_name: `渠道账号${id}`, target_station_id: target, target_station_name: station(target).name, success, ...(success ? {} : { error: "模拟目标站拒绝导入" }) }
      }))
      return respond({ requested: results.length, succeeded: results.filter((item) => item.success).length, failed: results.filter((item) => !item.success).length, results, sync_errors: copyResultMode === "mixed" && body.target_station_ids.includes(3) ? ["目标乙站快照同步失败，请手动刷新"] : [] })
    }
    const selected = path.match(/^\/api\/relay-stations\/(\d+)$/)
    if (selected && request.method() === "GET") return respond(overview(Number(selected[1])))
    if (path === "/api/relay-stations" && request.method() === "GET") return respond([1, 2, 3, 4].map(station))
    if (path === "/api/sync-settings" && request.method() === "GET") return respond({ relay_rate_enabled: false, relay_rate_interval_seconds: 10, relay_snapshot_enabled: false, relay_snapshot_interval_seconds: 3600 })
    if (/^\/api\/relay-stations\/\d+\/usage$/.test(path) && request.method() === "GET") return respond({ accounts: [], range: "today", complete: true, failed_accounts: 0 })
    if (/^\/api\/relay-stations\/\d+\/usage\/recent$/.test(path) && request.method() === "GET") return respond([])
    if (/^\/api\/relay-stations\/\d+\/(account-degradation\/latest|new-account-tests\/status)$/.test(path) && request.method() === "GET") return respond({})
    unexpected.push(`${request.method()} ${path}`)
    return fail("未预期的模拟接口")
  })
  const page = await context.newPage()
  page.on("pageerror", (error) => pageErrors.push(error.message))
  await page.goto(`${base}/__relay-copy__`)
  await page.getByRole("tab", { name: "账号列表" }).click()
  const copyButton = page.getByRole("button", { name: "复制账号 渠道账号11 到其他中转站", exact: true })
  await copyButton.waitFor()
  assert.equal(await page.getByRole("button", { name: /^复制选中账号/ }).isDisabled(), true)
  await copyButton.click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("heading", { name: "复制账号到其他中转站" }).waitFor()
  assert.equal(await dialog.getByRole("checkbox", { name: "复制到 源站", exact: true }).count(), 0)
  assert.equal(await dialog.getByRole("checkbox", { name: "复制到 未配置密钥站", exact: true }).isDisabled(), true)
  assert.match(await dialog.innerText(), /不迁移分组绑定/)
  assert.equal(await dialog.getByRole("button", { name: /^确认复制/ }).isDisabled(), true)
  await dialog.getByRole("checkbox", { name: "复制到 目标甲站", exact: true }).check()
  await dialog.getByRole("checkbox", { name: "复制到 目标乙站", exact: true }).check()
  holdCopy = new Promise((resolve) => { releaseCopy = resolve })
  await dialog.getByRole("button", { name: "确认复制 2 个账号" }).click()
  await page.waitForFunction(() => document.querySelector('[role=dialog]')?.textContent.includes("正在复制"))
  assert.equal(await dialog.getByRole("button", { name: "取消", exact: true }).isDisabled(), true)
  await page.keyboard.press("Escape")
  assert.equal(await dialog.isVisible(), true)
  releaseCopy(); holdCopy = null
  await dialog.getByRole("status").filter({ hasText: "复制完成" }).waitFor()
  assert.match(await dialog.innerText(), /成功 1 个，失败 1 个/)
  assert.match(await dialog.innerText(), /模拟目标站拒绝导入/)
  assert.match(await dialog.innerText(), /未绑定分组/)
  assert.match(await dialog.innerText(), /快照同步失败/)
  assert.deepEqual(posts, [{ stationID: 1, body: { account_ids: [11], target_station_ids: [2, 3] } }])
  assert.equal(await dialog.getByRole("button", { name: /^确认复制/ }).count(), 0)
  await dialog.getByRole("button", { name: "完成", exact: true }).click()
  await dialog.waitFor({ state: "hidden" })
  await page.locator('[data-slot="dialog-overlay"]').waitFor({ state: "hidden" })
  console.log("PASS: 真实行级复制、多目标选择、分组不迁移提示、部分失败及提交期间关闭保护")
  await copyButton.waitFor()
  await page.locator("[data-relay-account-scroll]").evaluate((element) => { element.scrollLeft = 0 })
  await page.getByRole("checkbox", { name: "选择账号 渠道账号11", exact: true }).check()
  await page.getByRole("checkbox", { name: "选择账号 渠道账号12", exact: true }).check()
  await page.getByRole("button", { name: "复制选中账号 (2)", exact: true }).click()
  assert.match(await dialog.innerText(), /的 2 个渠道账号/)
  await dialog.getByRole("checkbox", { name: "复制到 目标甲站", exact: true }).check()
  failCopy = true
  await dialog.getByRole("button", { name: "确认复制 2 个账号" }).click()
  await dialog.getByRole("alert").filter({ hasText: "模拟复制中断" }).waitFor()
  assert.equal(await dialog.getByRole("button", { name: /^确认复制/ }).isDisabled(), true)
  assert.deepEqual(posts[1], { stationID: 1, body: { account_ids: [11, 12], target_station_ids: [2] } })
  assert.equal(posts.length, 2)
  await dialog.getByRole("button", { name: "取消", exact: true }).click()
  await dialog.waitFor({ state: "hidden" })
  await page.locator('[data-slot="dialog-overlay"]').waitFor({ state: "hidden" })
  console.log("PASS: 勾选批量复制与 HTTP 失败后防重复提交提醒")

  await page.goto(`${base}/__relay-copy__?mode=result-mixed`)
  const mixedDialog = page.getByRole("dialog")
  await mixedDialog.getByRole("checkbox", { name: "复制到 目标甲站", exact: true }).check()
  await mixedDialog.getByRole("checkbox", { name: "复制到 目标乙站", exact: true }).check()
  copyResultMode = "mixed"
  await mixedDialog.getByRole("button", { name: /^确认复制/ }).click()
  await mixedDialog.getByRole("status").filter({ hasText: "复制完成" }).waitFor()
  assert.match(await mixedDialog.innerText(), /成功 1 个，失败 1 个/)
  assert.match(await mixedDialog.innerText(), /模拟目标站拒绝导入/)
  assert.match(await mixedDialog.innerText(), /快照同步失败/)
  await mixedDialog.getByRole("button", { name: "完成", exact: true }).click()
  await page.locator('[data-slot="dialog-overlay"]').waitFor({ state: "hidden" })

  await page.goto(`${base}/__relay-copy__?mode=result-fail`)
  const failedDialog = page.getByRole("dialog")
  await failedDialog.getByRole("checkbox", { name: "复制到 目标甲站", exact: true }).check()
  copyResultMode = "all-fail"
  await failedDialog.getByRole("button", { name: /^确认复制/ }).click()
  await failedDialog.getByRole("status").filter({ hasText: "复制完成" }).waitFor()
  assert.match(await failedDialog.innerText(), /成功 0 个，失败 1 个/)
  assert.match(await failedDialog.innerText(), /模拟目标站拒绝导入/)
  assert.equal(await failedDialog.getByRole("button", { name: /^确认复制/ }).count(), 0)
  await failedDialog.getByRole("button", { name: "完成", exact: true }).click()
  await page.locator('[data-slot="dialog-overlay"]').waitFor({ state: "hidden" })
  console.log("PASS: 混合结果和全失败结果均保留逐目标错误且禁止结果后重试")

  await page.goto(`${base}/__relay-copy__?mode=result-fail`)
  const transportDialog = page.getByRole("dialog")
  await transportDialog.getByRole("checkbox", { name: "复制到 目标甲站", exact: true }).check()
  transportFailCopy = true
  const beforeTransportFailure = posts.length
  await transportDialog.getByRole("button", { name: /^确认复制/ }).click()
  await transportDialog.getByRole("alert").filter({ hasText: "避免重复复制" }).waitFor()
  assert.equal(posts.length, beforeTransportFailure + 1, "传输失败后只发起一次 POST")
  assert.equal(await transportDialog.getByRole("button", { name: /^确认复制/ }).isDisabled(), true)
  await transportDialog.getByRole("button", { name: "取消", exact: true }).click()
  await page.locator('[data-slot="dialog-overlay"]').waitFor({ state: "hidden" })
  console.log("PASS: transport failure 后仅发一次请求并提示检查目标站点")

  await page.goto(`${base}/__relay-copy__`)
  await page.locator('[role="tablist"][aria-label="中转站详情模块"] button').filter({ hasText: "分组管理" }).click()
  await page.getByText("当前筛选没有分组", { exact: true }).waitFor()
  const removedSetting = page.getByRole("switch", { name: "新增分组自动创建管理员 API 密钥", exact: true })
  assert.equal(await removedSetting.count(), 0)
  assert.doesNotMatch(await page.locator("main").innerText(), /自动创建.*密钥|待处理兼容任务/)
  await page.getByRole("button", { name: "目标甲站", exact: true }).click()
  await page.getByText("当前筛选没有分组", { exact: true }).waitFor()
  assert.equal(await removedSetting.count(), 0)
  await page.getByRole("button", { name: "源站", exact: true }).click()
  await page.getByText("当前筛选没有分组", { exact: true }).waitFor()
  assert.equal(await removedSetting.count(), 0)
  console.log("PASS: 分组管理正常显示、自动建钥设置及兼容告警已移除，切站无残留")

  await page.setViewportSize({ width: 390, height: 844 })
  const fits = async () => page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)
  assert.equal(await fits(), true, "分组配置不应撑宽手机根页面")
  await page.getByRole("tab", { name: "账号列表", exact: true }).click()
  await copyButton.click()
  await dialog.waitFor()
  const box = await dialog.boundingBox()
  assert.ok(box && box.x >= 0 && box.x + box.width <= 391, "复制弹窗应适配手机宽度")
  assert.equal(await fits(), true, "复制弹窗不应撑宽手机根页面")
  if (process.env.RELAY_ACCOUNT_COPY_SCREENSHOT) await page.screenshot({ path: process.env.RELAY_ACCOUNT_COPY_SCREENSHOT, fullPage: true })
  await dialog.getByRole("button", { name: "取消", exact: true }).click()
  console.log("PASS: 手机宽度下分组管理与账号复制弹窗布局")

  await page.goto(`${base}/__relay-copy__?mode=empty`)
  await page.getByText("暂无其他已管理的中转站，请先添加目标中转站。").waitFor()
  assert.equal(await page.getByRole("button", { name: /^确认复制/ }).isDisabled(), true)
  await page.goto(`${base}/__relay-copy__?mode=limit`)
  await page.getByRole("checkbox", { name: "复制到 目标甲站", exact: true }).check()
  assert.match(await page.getByRole("alert").filter({ hasText: "一次最多选择" }).innerText(), /最多选择 100 个账号/)
  assert.equal(await page.getByRole("button", { name: /^确认复制/ }).isDisabled(), true)
  assert.equal(posts.length, 5)

  await page.goto(`${base}/__relay-copy__?mode=target-limit`)
  for (let i = 1; i <= 11; i++) await page.getByRole("checkbox", { name: `复制到 目标${i}站`, exact: true }).check()
  assert.match(await page.getByRole("alert").filter({ hasText: "一次最多选择" }).innerText(), /100 个账号、10 个目标站点/)
  assert.equal(await page.getByRole("button", { name: /^确认复制/ }).isDisabled(), true)

  await page.goto(`${base}/__relay-copy__?mode=operation-limit`)
  for (let i = 1; i <= 10; i++) await page.getByRole("checkbox", { name: `复制到 目标${i}站`, exact: true }).check()
  assert.match(await page.getByRole("alert").filter({ hasText: "一次最多选择" }).innerText(), /不能超过 300/)
  assert.equal(await page.getByRole("button", { name: /^确认复制/ }).isDisabled(), true)

  await page.goto(`${base}/__relay-copy__?mode=operation-boundary`)
  for (let i = 1; i <= 10; i++) await page.getByRole("checkbox", { name: `复制到 目标${i}站`, exact: true }).check()
  assert.doesNotMatch(await page.locator('[role="dialog"]').innerText(), /一次最多选择/)
  assert.equal(await page.getByRole("button", { name: /^确认复制/ }).isDisabled(), false, "300 个复制操作应允许提交")
  assert.equal(posts.length, 5)

  await page.goto(`${base}/__relay-copy__?mode=account-boundary`)
  for (let i = 1; i <= 3; i++) await page.getByRole("checkbox", { name: `复制到 目标${i}站`, exact: true }).check()
  assert.doesNotMatch(await page.locator('[role="dialog"]').innerText(), /一次最多选择/)
  assert.equal(await page.getByRole("button", { name: /^确认复制/ }).isDisabled(), false, "100 accounts 应允许选择")
  assert.equal(posts.length, 5)
  assert.deepEqual(unexpected, [])
  assert.deepEqual(pageErrors, [])
  console.log("PASS: 空目标列表、账号/目标/操作数上限及允许边界、无未预期接口及外部请求")
} finally {
  releaseCopy?.()
  await browser?.close()
  await server.close()
}
