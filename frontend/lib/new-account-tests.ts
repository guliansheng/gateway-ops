import type { AccountDegradationConfig } from "@/components/monitor/account-degradation-config"

export const newAccountTestTypes = ["openai", "anthropic"] as const
export type NewAccountTestType = typeof newAccountTestTypes[number]
export type NewAccountTestProtocol = "auto" | "chat" | "responses" | "anthropic"
export type NewAccountCacheConfig = { model: string; protocol: NewAccountTestProtocol; rounds: number }
export type NewAccountTestProfile = {
  degradation_enabled: boolean
  cache_enabled: boolean
  degradation: AccountDegradationConfig
  cache: NewAccountCacheConfig
}
export type NewAccountTestSettings = {
  degradation_enabled: boolean
  cache_enabled: boolean
  profiles: Record<NewAccountTestType, NewAccountTestProfile>
}

type ProfileInput = Partial<Omit<NewAccountTestProfile, "degradation" | "cache">> & {
  degradation?: Partial<AccountDegradationConfig>
  cache?: Partial<NewAccountCacheConfig>
}
export type NewAccountTestSettingsInput = Partial<Pick<NewAccountTestSettings, "degradation_enabled" | "cache_enabled">> & {
  profiles?: Partial<Record<NewAccountTestType, ProfileInput>>
  // Read-only compatibility with saved settings before typed profiles existed.
  degradation?: Partial<AccountDegradationConfig>
  cache?: Partial<NewAccountCacheConfig>
}

export const newAccountTestTypeLabels: Record<NewAccountTestType, { short: string; full: string }> = {
  openai: { short: "GPT", full: "GPT / OpenAI" },
  anthropic: { short: "Claude", full: "Claude / Anthropic" },
}

export function newAccountTestProtocols(type: NewAccountTestType): readonly NewAccountTestProtocol[] {
  return type === "openai" ? ["auto", "chat", "responses"] : ["auto", "anthropic"]
}

function defaultProfile(): NewAccountTestProfile {
  return {
    degradation_enabled: false,
    cache_enabled: false,
    degradation: {
      enabled: false, method: "pelican", model: "", judge_model: "", effort: "none", protocol: "auto",
      // Compatibility fields only: automatic quality is one-off, never scheduled.
      pelican_interval_minutes: 60, candy_interval_minutes: 10, history_limit: 20, disable_on_degraded: false,
    },
    cache: { model: "", protocol: "auto", rounds: 3 },
  }
}

export function defaultNewAccountTestSettings(): NewAccountTestSettings {
  return { degradation_enabled: false, cache_enabled: false, profiles: { openai: defaultProfile(), anthropic: defaultProfile() } }
}

function normalizeProfile(value: ProfileInput = {}): NewAccountTestProfile {
  const defaults = defaultProfile()
  return {
    degradation_enabled: value.degradation_enabled === true,
    cache_enabled: value.cache_enabled === true,
    degradation: { ...defaults.degradation, ...value.degradation, enabled: false, protocol: value.degradation?.protocol || "auto" },
    cache: { ...defaults.cache, ...value.cache },
  }
}

function legacyTypes(model: string | undefined, protocol: string | undefined): readonly NewAccountTestType[] {
  // A missing model must never become permission to choose any account model.
  if (!model?.trim()) return []
  if (protocol === "anthropic") return ["anthropic"]
  if (protocol === "chat" || protocol === "responses") return ["openai"]
  const name = model.trim().toLowerCase()
  if (name.includes("claude")) return ["anthropic"]
  if (/^(gpt[-_.]|chatgpt[-_.]|o[134](?:[-_.]|$))/.test(name)) return ["openai"]
  // Custom names with automatic protocol previously covered both supported API-key
  // platforms. Preserve that saved scope; do not introduce a new model or fallback.
  return newAccountTestTypes
}

export function normalizeNewAccountTestSettings(value: NewAccountTestSettingsInput | null | undefined): NewAccountTestSettings {
  const result = defaultNewAccountTestSettings()
  if (!value) return result
  result.degradation_enabled = value.degradation_enabled === true
  result.cache_enabled = value.cache_enabled === true
  if (Object.prototype.hasOwnProperty.call(value, "profiles")) {
    // Explicit profiles are authoritative, including empty/missing type entries.
    for (const type of newAccountTestTypes) result.profiles[type] = normalizeProfile(value.profiles?.[type])
    return result
  }
  for (const type of legacyTypes(value.degradation?.model, value.degradation?.protocol)) {
    const profile = result.profiles[type]
    profile.degradation = normalizeProfile({ degradation: value.degradation }).degradation
    profile.degradation_enabled = result.degradation_enabled
  }
  for (const type of legacyTypes(value.cache?.model, value.cache?.protocol)) {
    const profile = result.profiles[type]
    profile.cache = normalizeProfile({ cache: value.cache }).cache
    profile.cache_enabled = result.cache_enabled
  }
  return result
}

export function validNewAccountTestSettings(value: NewAccountTestSettings): boolean {
  const validModel = (model: string, required = true) => {
    if (typeof model !== "string") return false
    const trimmed = model.trim()
    return (!required || trimmed.length > 0) && new TextEncoder().encode(model).length <= 256 && !/[\u0000-\u001f\u007f-\u009f]/u.test(model)
  }
  const selected = (feature: "degradation_enabled" | "cache_enabled") => newAccountTestTypes.filter((type) => value.profiles[type][feature])
  if (value.degradation_enabled && !selected("degradation_enabled").length) return false
  if (value.cache_enabled && !selected("cache_enabled").length) return false
  return newAccountTestTypes.every((type) => {
    const profile = value.profiles[type]
    const quality = profile.degradation
    const protocols: readonly string[] = newAccountTestProtocols(type)
    return (!value.degradation_enabled || !profile.degradation_enabled || (
      validModel(quality.model) && validModel(quality.judge_model, false) &&
      ["pelican", "candy", "both"].includes(quality.method) && ["none", "low", "medium", "high"].includes(quality.effort) &&
      protocols.includes(quality.protocol) && Number.isInteger(quality.history_limit) && quality.history_limit >= 1 && quality.history_limit <= 1000
    )) && (!value.cache_enabled || !profile.cache_enabled || (
      validModel(profile.cache.model) && protocols.includes(profile.cache.protocol) && [3, 4, 5].includes(profile.cache.rounds)
    ))
  })
}

// Deliberately emit only typed profiles, never the former global template. A main
// switch gates execution without rewriting the independently saved type choices.
export function newAccountTestSettingsPayload(value: NewAccountTestSettings): NewAccountTestSettings {
  const profilePayload = (profile: NewAccountTestProfile): NewAccountTestProfile => ({
    ...profile,
    degradation: { ...profile.degradation, enabled: false, model: profile.degradation.model.trim(), judge_model: profile.degradation.judge_model.trim() },
    cache: { ...profile.cache, model: profile.cache.model.trim() },
  })
  return {
    degradation_enabled: value.degradation_enabled,
    cache_enabled: value.cache_enabled,
    profiles: { openai: profilePayload(value.profiles.openai), anthropic: profilePayload(value.profiles.anthropic) },
  }
}
