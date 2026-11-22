export const MAX_USER_RISK_WHITELIST_IDS = 1000

const USER_ID_SEPARATOR = /[\s,，]+/

export function parseUserRiskWhitelist(value: string): number[] {
  const trimmed = value.trim()
  if (!trimmed) return []

  const tokens = trimmed.split(USER_ID_SEPARATOR).filter(Boolean)
  const ids = new Set<number>()
  for (const token of tokens) {
    if (!/^\+?\d+$/.test(token)) {
      throw new Error(`用户白名单 ID 无效：${token}`)
    }

    const id = Number(token)
    if (!Number.isSafeInteger(id) || id <= 0) {
      throw new Error(`用户白名单 ID 必须是正的 JS 安全整数：${token}`)
    }

    ids.add(id)
    if (ids.size > MAX_USER_RISK_WHITELIST_IDS) {
      throw new Error(`用户白名单最多支持 ${MAX_USER_RISK_WHITELIST_IDS} 个不同用户 ID`)
    }
  }

  return [...ids].sort((left, right) => left - right)
}

export function formatUserRiskWhitelist(value: unknown): string {
  if (!Array.isArray(value)) return ""
  return value.map((id) => String(id)).join(", ")
}
