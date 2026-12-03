export const MAX_CHANNEL_SITE_ALIASES = 32

/** Canonicalize a host or root HTTP(S) URL without performing network requests. */
export function normalizeChannelSiteAlias(value: string): string {
  const raw = value.trim()
  if (!raw || raw.includes("*") || /[\s,]/.test(raw)) {
    throw new Error("副域名必须是完整主机名")
  }

  const withScheme = /^[a-z][a-z\d+.-]*:\/\//i.test(raw) ? raw : `https://${raw}`
  let url: URL
  try {
    url = new URL(withScheme)
  } catch {
    throw new Error("副域名格式无效，请填写完整主机名")
  }
  if ((url.protocol !== "http:" && url.protocol !== "https:") || url.username || url.password) {
    throw new Error("副域名仅支持 HTTP(S) 主机名，不可包含用户信息")
  }
  if ((url.pathname !== "" && url.pathname !== "/") || url.search || url.hash) {
    throw new Error("副域名请勿包含路径、参数或片段")
  }

  let hostname = url.hostname.toLowerCase().replace(/\.$/, "")
  if (!hostname || hostname.length > 253) throw new Error("副域名格式无效")
  const isIPv6 = hostname.startsWith("[") && hostname.endsWith("]")
  if (!isIPv6) {
    const labels = hostname.split(".")
    if (labels.some((label) => !label || label.length > 63 || !/^[a-z\d](?:[a-z\d-]*[a-z\d])?$/.test(label))) {
      throw new Error("副域名格式无效，请检查主机名")
    }
  }
  // URL drops default ports, but a saved bare host:port must remain stable.
  const barePort = !raw.includes("://") ? raw.match(/(?:\]|[^:]):(\d+)\/?$/)?.[1] : undefined
  const port = barePort ? String(Number(barePort)) : url.port
  if (port) hostname += `:${port}`
  return hostname
}

export function parseChannelSiteAliasList(value: string): string[] {
  const entries = value.split(/[\n,，]+/).map((entry) => entry.trim()).filter(Boolean)
  if (entries.length > MAX_CHANNEL_SITE_ALIASES) {
    throw new Error(`副域名最多填写 ${MAX_CHANNEL_SITE_ALIASES} 个`)
  }
  const aliases = entries.map(normalizeChannelSiteAlias)
  return [...new Set(aliases)].slice(0, MAX_CHANNEL_SITE_ALIASES)
}
