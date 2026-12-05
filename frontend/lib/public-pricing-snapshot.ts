import type { PublicModelPricingView } from "./api-types"

// Keep v8 public history readable across the transition to background snapshots.
export function publicPricingCacheKey(stationID: number) {
  return `gatewayops:model-pricing:v8:${stationID}`
}

export function publicPricingSnapshotTime(value?: string | null): string | undefined {
  if (!value) return undefined
  const date = new Date(value)
  return Number.isFinite(date.getTime()) && date.getUTCFullYear() > 1970 ? value : undefined
}

const priceFields = ["input_price", "output_price", "cache_write_price", "cache_read_price", "image_input_price", "image_output_price", "per_request_price", "image_price_1k", "image_price_2k", "image_price_4k"] as const
const itemTextFields = ["billing_model", "provider", "platform", "billing_mode", "billing_model_source", "official_pricing_source", "channel_name", "station_name"] as const

function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value)
}

function optionalString(value: unknown): boolean {
  return value == null || typeof value === "string"
}

function optionalAmount(value: unknown): boolean {
  return value == null || (typeof value === "number" && Number.isFinite(value) && value >= 0)
}

function validPriceValues(value: Record<string, unknown>): boolean {
  return optionalString(value.billing_mode) && priceFields.every((key) => optionalAmount(value[key]))
}

export function validPublicPricingView(value: unknown, stationID: number): value is PublicModelPricingView {
  if (!isRecord(value)) return false
  // Search and rendering call string methods on these fields. Reject malformed
  // replies before they replace a usable snapshot or become persistent history.
  return value.station_id === stationID && typeof value.station_name === "string" && typeof value.updated_at === "string"
    && (value.currency === undefined || value.currency === "USD" || value.currency === "CNY")
    && Array.isArray(value.items) && value.items.every((item: unknown) => isRecord(item)
      && typeof item.model === "string" && typeof item.company === "string"
      && itemTextFields.every((key) => optionalString(item[key]))
      && (item.groups == null || (Array.isArray(item.groups) && item.groups.every((name: unknown) => typeof name === "string")))
      && validPriceValues(item) && optionalAmount(item.fast_multiplier) && optionalAmount(item.flex_multiplier)
      && (item.official_pricing == null || (isRecord(item.official_pricing) && validPriceValues(item.official_pricing))))
    && (value.public_groups_authoritative === undefined || typeof value.public_groups_authoritative === "boolean")
    && (value.public_groups === undefined || (Array.isArray(value.public_groups) && value.public_groups.every((group: unknown) => isRecord(group)
      && typeof group.name === "string" && typeof group.rate_multiplier === "number" && Number.isFinite(group.rate_multiplier) && group.rate_multiplier >= 0)))
}

export function historicalPublicPricingView(view: PublicModelPricingView): PublicModelPricingView {
  return { ...view, stale: true, refreshing: false, public_groups: view.public_groups?.map((group) => ({ ...group, stale: true })) }
}

export function readPublicPricingCache(stationID: number, storage: Pick<Storage, "getItem">): PublicModelPricingView | null {
  try {
    const cached = JSON.parse(storage.getItem(publicPricingCacheKey(stationID)) || "null") as { data?: unknown } | null
    const view = cached?.data
    // Collection time is part of the saved sample. Wall-clock cache age never deletes it.
    return validPublicPricingView(view, stationID) && publicPricingSnapshotTime(view.updated_at) ? historicalPublicPricingView(view) : null
  } catch { return null }
}

export function writePublicPricingCache(view: PublicModelPricingView, storage: Pick<Storage, "setItem">) {
  if (!validPublicPricingView(view, view.station_id) || !publicPricingSnapshotTime(view.updated_at)) return
  try { storage.setItem(publicPricingCacheKey(view.station_id), JSON.stringify({ data: view })) } catch { /* persistence is optional */ }
}

export function selectPublicPricingView(previous: PublicModelPricingView | null, next: PublicModelPricingView): PublicModelPricingView {
  const previousAt = previous?.station_id === next.station_id ? publicPricingSnapshotTime(previous.updated_at) : undefined
  const nextAt = publicPricingSnapshotTime(next.updated_at)
  // Keep the original prices and collection time. Only explicitly authoritative
  // metadata can remove hidden groups; a cold/unknown public set is not empty.
  if (previous && previousAt && (!nextAt || Date.parse(nextAt) < Date.parse(previousAt))) {
    if (next.public_groups_authoritative !== true) {
      return { ...historicalPublicPricingView(previous), refreshing: next.refreshing === true }
    }
    const previousGroups = new Map(previous.public_groups?.map((group) => [group.name, group]))
    const publicNames = new Set((next.public_groups ?? []).filter((group) => {
      const old = previousGroups.get(group.name)
      return !old || group.id == null || old.id == null || group.id === old.id
    }).map((group) => group.name))
    const publicGroups = previous.public_groups?.filter((group) => publicNames.has(group.name))
    const items = previous.items.flatMap((item) => {
      const groups = item.groups?.filter((name) => publicNames.has(name)) ?? []
      if (!groups.length) return []
      return [groups.length === item.groups?.length ? item : { ...item, groups }]
    })
    const unchanged = publicGroups?.length === previous.public_groups?.length
      && items.length === previous.items.length
      && items.every((item, index) => item === previous.items[index])
    const companies = [...new Set(items.map((item) => item.company))].sort()
    const summary = unchanged ? previous.summary : {
      models: new Set(items.map((item) => item.model)).size,
      companies: companies.length,
      channels: new Set(items.filter((item) => item.channel_id > 0).map((item) => item.channel_id)).size,
      companies_list: companies,
      platforms: [...new Set(items.flatMap((item) => item.platform ? [item.platform] : []))].sort(),
      billing_modes: [...new Set(items.flatMap((item) => item.billing_mode ? [item.billing_mode] : []))].sort(),
    }
    return { ...historicalPublicPricingView({ ...previous, public_groups: publicGroups, public_groups_authoritative: true, items, summary }), refreshing: next.refreshing === true }
  }
  return next
}
