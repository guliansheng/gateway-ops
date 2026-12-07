import assert from "node:assert/strict"
import { test } from "node:test"
// @ts-expect-error -- Node's native TS runner needs a source extension.
import { modelVendors, resolveModelVendor } from "./model-vendors.ts"

test("vendor aliases normalize case, whitespace, separators and full-width characters", () => {
  const cases = [
    ["  Mini-Max  ", "minimax"], ["ＭｉｎｉＭａｘ", "minimax"], ["海螺 AI", "minimax"],
    ["GLM", "glm"], ["chat_glm", "glm"], ["智谱 AI", "zhipu"], ["Z.AI", "zai"],
    ["QWEN", "qwen"], ["通义千问", "qwen"], ["tongyi", "qwen"], ["DashScope", "alibabacloud"],
    ["KIMI", "kimi"], ["Kimi AI", "kimi"], ["moonshot-ai", "moonshot"], ["月之暗面", "moonshot"],
  ] as const
  for (const [value, expected] of cases) assert.equal(resolveModelVendor(value)?.id, expected, value)
})

test("every company emitted by model pricing has a known vendor", () => {
  const companies = [
    "OpenAI", "Anthropic", "Google", "xAI", "DeepSeek", "阿里云", "智谱 AI", "月之暗面", "MiniMax", "小米",
    "字节跳动", "腾讯", "百度", "华为", "百川智能", "阶跃星辰", "零一万物", "科大讯飞", "商汤",
    "Mistral AI", "Meta", "Cohere", "Amazon", "Microsoft", "NVIDIA",
  ]
  for (const company of companies) assert.ok(resolveModelVendor(company), company)
})

test("brands and parent companies remain distinct display identities", () => {
  for (const [brand, company] of [
    ["Qwen", "阿里云"], ["GLM", "智谱 AI"], ["Kimi", "月之暗面"],
    ["Azure", "Microsoft"], ["AWS", "Amazon"], ["Claude", "Anthropic"],
  ]) assert.notEqual(resolveModelVendor(brand)?.id, resolveModelVendor(company)?.id)
  assert.equal(resolveModelVendor("openai")?.id, "openai", "protocol platform does not imply another model vendor")
})

test("aliases never silently collide across vendors", () => {
  const owners = new Map<string, string>()
  for (const vendor of modelVendors) {
    for (const alias of [vendor.id, vendor.label, ...vendor.aliases]) {
      const key = alias.normalize("NFKC").trim().toLowerCase().replace(/[\s._-]+/g, "")
      assert.ok(!owners.has(key) || owners.get(key) === vendor.id, `${alias} belongs to both ${owners.get(key)} and ${vendor.id}`)
      owners.set(key, vendor.id)
      assert.equal(resolveModelVendor(alias)?.id, vendor.id, alias)
    }
  }
})

test("unknown platforms, routes, model names and URLs keep the neutral fallback", () => {
  for (const value of [null, undefined, "", "   ", "其他", "unknown", "composite", "opencode_go", "typesafe", "command_code", "cline", "New Vendor", "glm-4", "qwen3-32b", "gpt-4o", "kimi-k2", "openai-compatible", "https://openai.com", "__proto__", "constructor", '<img src=x onerror="alert(1)">']) {
    assert.equal(resolveModelVendor(value), undefined, String(value))
  }
})
