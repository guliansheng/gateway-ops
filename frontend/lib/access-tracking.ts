// Browser metadata is a best-effort correlation clue, not proof of a person or
// authorization. No passwords, tokens, URLs with queries, canvas or raw device
// identifiers are included in the fingerprint input.
let headerPromise: Promise<Record<string, string>> | null = null

export function isSameOriginRequest(url: string): boolean {
  if (typeof window === "undefined") return false
  try {
    return new URL(url, window.location.origin).origin === window.location.origin
  } catch {
    return false
  }
}

export function isPublicAccessPath(path: string): boolean {
  return /^\/public\/(service-status|(?:relay-monitor|model-pricing|help)\/[1-9][0-9]*)\/?$/.test(path)
}

async function collectAccessHeaders(): Promise<Record<string, string>> {
  if (typeof window === "undefined") return {}
  try {
    const timezone = Intl.DateTimeFormat().resolvedOptions().timeZone ?? ""
    const scale = Math.min(10, Math.max(0.1, window.devicePixelRatio || 1))
    const screen = `${window.screen.width}x${window.screen.height}@${Number(scale.toFixed(3))}`
    const headers: Record<string, string> = {}
    if (/^[A-Za-z0-9_+/-]{1,64}$/.test(timezone)) headers["X-GatewayOps-Timezone"] = timezone
    if (/^\d{1,5}x\d{1,5}@\d{1,2}(?:\.\d{1,3})?$/.test(screen)) headers["X-GatewayOps-Screen"] = screen
    if (window.crypto?.subtle) {
      const parts = [window.location.origin, navigator.userAgent, navigator.platform,
        navigator.languages.join(","), timezone, screen, navigator.hardwareConcurrency,
        navigator.maxTouchPoints]
      const hash = await window.crypto.subtle.digest("SHA-256", new TextEncoder().encode(JSON.stringify(parts)))
      headers["X-GatewayOps-Fingerprint"] = Array.from(new Uint8Array(hash), (value) => value.toString(16).padStart(2, "0")).join("")
    }
    return headers
  } catch {
    // Unsupported/insecure contexts still receive a server-side header hash.
    return {}
  }
}

export async function getAccessHeaders(url: string): Promise<Record<string, string>> {
  if (!isSameOriginRequest(url)) return {}
  headerPromise ??= collectAccessHeaders()
  return { ...await headerPromise }
}
