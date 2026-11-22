import assert from "node:assert/strict"
import { test } from "node:test"
// Node's native TS runner requires the extension; the app tsconfig forbids it.
// @ts-expect-error -- executed directly without emitting JavaScript.
import { defaultNewAccountTestSettings, newAccountTestProtocols, newAccountTestSettingsPayload, newAccountTestTypes, normalizeNewAccountTestSettings, validNewAccountTestSettings } from "./new-account-tests.ts"

test("new-account defaults have independent disabled features/types and no implicit model", () => {
  const defaults = defaultNewAccountTestSettings()
  assert.equal(defaults.degradation_enabled, false)
  assert.equal(defaults.cache_enabled, false)
  for (const type of newAccountTestTypes) {
    const profile = defaults.profiles[type]
    assert.equal(profile.degradation_enabled, false)
    assert.equal(profile.cache_enabled, false)
    assert.equal(profile.degradation.enabled, false)
    assert.equal(profile.degradation.model, "")
    assert.equal(profile.degradation.judge_model, "")
    assert.equal(profile.degradation.disable_on_degraded, false)
    assert.deepEqual(profile.cache, { model: "", protocol: "auto", rounds: 3 })
  }
  assert.equal(validNewAccountTestSettings(defaults), true)
  defaults.profiles.openai.cache.model = "private-cache"
  defaults.profiles.anthropic.degradation.model = "private-quality"
  assert.equal(defaultNewAccountTestSettings().profiles.openai.cache.model, "")
  assert.equal(defaultNewAccountTestSettings().profiles.anthropic.degradation.model, "")
  assert.equal(defaults.profiles.openai.degradation.model, "")
})

test("all main-feature/type combinations gate only independently selected profiles", () => {
  for (const qualityMain of [false, true]) for (const cacheMain of [false, true]) {
    for (let qualityMask = 0; qualityMask < 4; qualityMask++) for (let cacheMask = 0; cacheMask < 4; cacheMask++) {
      const value = defaultNewAccountTestSettings()
      value.degradation_enabled = qualityMain
      value.cache_enabled = cacheMain
      newAccountTestTypes.forEach((type, index) => {
        const profile = value.profiles[type]
        profile.degradation_enabled = Boolean(qualityMask & (1 << index))
        profile.cache_enabled = Boolean(cacheMask & (1 << index))
        profile.degradation.model = `${type}-quality`
        profile.cache.model = `${type}-cache`
      })
      assert.equal(validNewAccountTestSettings(value), (!qualityMain || qualityMask > 0) && (!cacheMain || cacheMask > 0), JSON.stringify({ qualityMain, cacheMain, qualityMask, cacheMask }))
    }
  }
})

test("GPT quality and Claude cache are independent, with no fallback from another model", () => {
  const value = defaultNewAccountTestSettings()
  value.degradation_enabled = true
  value.cache_enabled = true
  value.profiles.openai.degradation_enabled = true
  value.profiles.openai.degradation.model = "gpt-quality"
  value.profiles.anthropic.cache_enabled = true
  value.profiles.anthropic.cache.model = "claude-cache"
  assert.equal(validNewAccountTestSettings(value), true)
  value.profiles.openai.cache.model = "gpt-cache-not-selected"
  value.profiles.anthropic.degradation.model = "claude-quality-not-selected"
  value.profiles.anthropic.cache.model = " "
  assert.equal(validNewAccountTestSettings(value), false)
  value.cache_enabled = false
  assert.equal(validNewAccountTestSettings(value), true)
  value.profiles.anthropic.degradation_enabled = true
  value.profiles.anthropic.degradation.model = ""
  assert.equal(validNewAccountTestSettings(value), false)
  value.profiles.anthropic.degradation_enabled = false
  assert.equal(validNewAccountTestSettings(value), true)
  assert.equal(value.profiles.openai.degradation.model, "gpt-quality")
})

test("enabled models and optional judge use strict strings/UTF-8 length/control validation", () => {
  for (const type of newAccountTestTypes) {
    const value = defaultNewAccountTestSettings()
    value.degradation_enabled = true
    value.cache_enabled = true
    const profile = value.profiles[type]
    profile.degradation_enabled = true
    profile.cache_enabled = true
    profile.degradation.model = "quality"
    profile.cache.model = "cache"
    for (const invalid of ["", "   ", "m".repeat(257), "模型".repeat(50), "model\u0001name", "model\u0085name", "\nmodel", "model\t", "\rmodel\n", ` ${"m".repeat(256)}`]) {
      profile.cache.model = invalid
      assert.equal(validNewAccountTestSettings(value), false, JSON.stringify(invalid))
      profile.cache.model = "cache"
      profile.degradation.model = invalid
      assert.equal(validNewAccountTestSettings(value), false, JSON.stringify(invalid))
      profile.degradation.model = "quality"
    }
    for (const invalid of ["m".repeat(257), "judge\u0001model", "judge\u0085model", "\njudge", "judge\t"]) {
      profile.degradation.judge_model = invalid
      assert.equal(validNewAccountTestSettings(value), false)
    }
    for (const valid of ["", " ", "m".repeat(256), "缓存模型", " fixture-model "]) {
      profile.degradation.judge_model = valid
      assert.equal(validNewAccountTestSettings(value), true, JSON.stringify(valid))
    }
    for (const invalid of [null, 123, {}, undefined]) {
      Object.assign(profile.degradation, { judge_model: invalid })
      assert.equal(validNewAccountTestSettings(value), false)
    }
  }
})

test("quality validates method/effort/history but has no recurring interval requirement", () => {
  const value = defaultNewAccountTestSettings()
  value.degradation_enabled = true
  const profile = value.profiles.openai
  profile.degradation_enabled = true
  profile.degradation.model = "gpt-fixture"
  profile.degradation.pelican_interval_minutes = NaN
  profile.degradation.candy_interval_minutes = 0
  assert.equal(validNewAccountTestSettings(value), true)
  for (const history of [0, 1001, 20.5, NaN, Infinity]) {
    profile.degradation.history_limit = history
    assert.equal(validNewAccountTestSettings(value), false)
  }
  profile.degradation.history_limit = 1000
  for (const method of ["pelican", "candy", "both"] as const) {
    profile.degradation.method = method
    for (const effort of ["none", "low", "medium", "high"] as const) {
      profile.degradation.effort = effort
      assert.equal(validNewAccountTestSettings(value), true)
    }
  }
  Object.assign(profile.degradation, { method: "recurring" })
  assert.equal(validNewAccountTestSettings(value), false)
  profile.degradation.method = "pelican"
  Object.assign(profile.degradation, { effort: "max" })
  assert.equal(validNewAccountTestSettings(value), false)
})

test("GPT/Claude protocols are type-specific for each feature; cache strictly budgets 3/4/5", () => {
  for (const type of newAccountTestTypes) {
    const value = defaultNewAccountTestSettings()
    value.degradation_enabled = true
    value.cache_enabled = true
    const profile = value.profiles[type]
    profile.degradation_enabled = true
    profile.cache_enabled = true
    profile.degradation.model = `${type}-quality`
    profile.cache.model = `${type}-cache`
    const allowed = newAccountTestProtocols(type)
    for (const protocol of ["auto", "chat", "responses", "anthropic", "gemini", ""]) {
      profile.degradation.protocol = protocol
      Object.assign(profile.cache, { protocol })
      assert.equal(validNewAccountTestSettings(value), allowed.includes(protocol as typeof allowed[number]), `${type}: ${protocol}`)
    }
    profile.degradation.protocol = "auto"
    profile.cache.protocol = "auto"
    for (const rounds of [3, 4, 5]) {
      profile.cache.rounds = rounds
      assert.equal(validNewAccountTestSettings(value), true)
    }
    for (const rounds of [0, 2, 6, 3.5, NaN, Infinity]) {
      profile.cache.rounds = rounds
      assert.equal(validNewAccountTestSettings(value), false)
    }
  }
})

test("explicit profiles win over all global legacy templates; missing types stay disabled", () => {
  const value = normalizeNewAccountTestSettings({
    degradation_enabled: true, cache_enabled: true,
    degradation: { model: "claude-legacy", enabled: true }, cache: { model: "gpt-legacy", protocol: "chat" },
    profiles: { openai: { degradation_enabled: true, degradation: { model: "gpt-new", enabled: true }, cache: { model: "gpt-retained" } } },
  })
  assert.equal(value.profiles.openai.degradation.model, "gpt-new")
  assert.equal(value.profiles.openai.degradation.enabled, false)
  assert.equal(value.profiles.openai.cache_enabled, false)
  assert.equal(value.profiles.anthropic.degradation_enabled, false)
  assert.equal(value.profiles.anthropic.cache_enabled, false)
  assert.equal(value.profiles.anthropic.degradation.model, "")
  assert.equal(validNewAccountTestSettings(value), false, "global cache flag without selected cache type is invalid")
  assert.deepEqual(normalizeNewAccountTestSettings({ degradation_enabled: true, degradation: { model: "gpt-old" }, profiles: {} }).profiles, defaultNewAccountTestSettings().profiles)
})

test("legacy known models/protocols select only the inferred old type and retain independent drafts", () => {
  const value = normalizeNewAccountTestSettings({ degradation_enabled: true, cache_enabled: true, degradation: { model: "gpt-quality", judge_model: "gpt-judge", enabled: true }, cache: { model: "claude-cache", protocol: "anthropic", rounds: 5 } })
  assert.equal(value.profiles.openai.degradation_enabled, true)
  assert.equal(value.profiles.openai.cache_enabled, false)
  assert.equal(value.profiles.anthropic.degradation_enabled, false)
  assert.equal(value.profiles.anthropic.cache_enabled, true)
  assert.equal(value.profiles.openai.degradation.model, "gpt-quality")
  assert.equal(value.profiles.openai.degradation.judge_model, "gpt-judge")
  assert.equal(value.profiles.openai.degradation.enabled, false)
  assert.equal(value.profiles.anthropic.cache.model, "claude-cache")
  assert.equal(value.profiles.anthropic.cache.rounds, 5)
  assert.equal(validNewAccountTestSettings(value), true)
  for (const [protocol, type] of [["chat", "openai"], ["responses", "openai"], ["anthropic", "anthropic"]] as const) {
    const protocolOnly = normalizeNewAccountTestSettings({ degradation_enabled: true, degradation: { model: "custom-model", protocol } })
    assert.equal(protocolOnly.profiles[type].degradation_enabled, true)
    assert.equal(protocolOnly.profiles[type === "openai" ? "anthropic" : "openai"].degradation_enabled, false)
  }
  for (const model of ["gpt-5", "chatgpt-4o", "o1", "o3-mini", "o4-mini"]) {
    assert.equal(normalizeNewAccountTestSettings({ cache_enabled: true, cache: { model } }).profiles.anthropic.cache_enabled, false)
  }
  const disabled = normalizeNewAccountTestSettings({ degradation: { model: "claude-saved" }, cache: { model: "gpt-saved" } })
  assert.equal(disabled.profiles.anthropic.degradation.model, "claude-saved")
  assert.equal(disabled.profiles.openai.cache.model, "gpt-saved")
  assert.equal(disabled.profiles.anthropic.degradation_enabled, false)
  assert.equal(disabled.profiles.openai.cache_enabled, false)
})

test("ambiguous legacy model preserves supported scopes; absent model never selects any model/type", () => {
  const value = normalizeNewAccountTestSettings({ degradation_enabled: true, cache_enabled: true, degradation: { model: "custom-quality" }, cache: { model: "custom-cache" } })
  for (const type of newAccountTestTypes) {
    assert.equal(value.profiles[type].degradation_enabled, true)
    assert.equal(value.profiles[type].degradation.model, "custom-quality")
    assert.equal(value.profiles[type].cache_enabled, true)
    assert.equal(value.profiles[type].cache.model, "custom-cache")
    assert.equal(value.profiles[type].cache.rounds, 3)
  }
  const empty = normalizeNewAccountTestSettings({ degradation_enabled: true, cache_enabled: true, degradation: { protocol: "chat", model: " " }, cache: { protocol: "anthropic" } })
  for (const type of newAccountTestTypes) {
    assert.equal(empty.profiles[type].degradation_enabled, false)
    assert.equal(empty.profiles[type].cache_enabled, false)
    assert.equal(empty.profiles[type].degradation.model, "")
    assert.equal(empty.profiles[type].cache.model, "")
  }
  assert.equal(validNewAccountTestSettings(empty), false)
  assert.deepEqual(normalizeNewAccountTestSettings(null), defaultNewAccountTestSettings())
})

test("PUT payload trims each model separately, never sends global templates or enables schedules", () => {
  const value = defaultNewAccountTestSettings()
  value.degradation_enabled = true
  value.cache_enabled = true
  for (const type of newAccountTestTypes) {
    const profile = value.profiles[type]
    profile.degradation_enabled = true
    profile.cache_enabled = true
    profile.degradation.enabled = true
    profile.degradation.model = ` ${type}-quality `
    profile.degradation.judge_model = ` ${type}-judge `
    profile.cache.model = ` ${type}-cache `
    profile.cache.rounds = type === "openai" ? 3 : 5
  }
  const before = structuredClone(value)
  const payload = newAccountTestSettingsPayload(value)
  assert.deepEqual(Object.keys(payload).sort(), ["cache_enabled", "degradation_enabled", "profiles"])
  for (const type of newAccountTestTypes) {
    assert.equal(payload.profiles[type].degradation.enabled, false)
    assert.equal(payload.profiles[type].degradation.model, `${type}-quality`)
    assert.equal(payload.profiles[type].degradation.judge_model, `${type}-judge`)
    assert.equal(payload.profiles[type].cache.model, `${type}-cache`)
  }
  assert.deepEqual(value, before, "serializing must not mutate drafts")
  value.degradation_enabled = false
  value.cache_enabled = false
  const offPayload = newAccountTestSettingsPayload(value)
  assert.equal(offPayload.profiles.openai.degradation_enabled, true, "main off retains type selection for later editing")
  assert.equal(offPayload.profiles.anthropic.cache.model, "anthropic-cache")
})
