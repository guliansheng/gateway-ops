import type { RelayAccountView } from "./api-types"

export type RelayAccountSortKey = "created_at" | "latency" | "priority" | "cost" | "usage"
export type RelayAccountSort = { key: RelayAccountSortKey; direction: "asc" | "desc" } | null

function sortValue(account: RelayAccountView, key: RelayAccountSortKey): number | null {
  if (key === "created_at") return account.created_at ? Date.parse(account.created_at) : null
  if (key === "latency") {
    const samples = account.latency_samples ?? []
    if (samples.length === 0) return null
    return samples.reduce((sum, sample) => sum + sample.first_token_ms / 10_000 + sample.duration_ms / 60_000, 0) / samples.length
  }
  if (key === "priority") return account.priority
  if (key === "cost") return account.cost_multiplier ?? null
  return account.user_charge_amount ?? null
}

/** Keep missing values last in either direction; derive costly dates/latency once per row. */
export function sortRelayAccounts(accounts: RelayAccountView[], sort: RelayAccountSort): RelayAccountView[] {
  if (!sort) return accounts
  const direction = sort.direction === "asc" ? 1 : -1
  const values = new Map(accounts.map((account) => [account, sortValue(account, sort.key)]))
  return [...accounts].sort((a, b) => {
    const first = values.get(a) ?? null
    const second = values.get(b) ?? null
    if (first == null && second == null) return a.name.localeCompare(b.name, "zh-CN")
    if (first == null) return 1
    if (second == null) return -1
    const compared = (first - second) * direction
    // The old date comparator falls back to names for equal/invalid dates.
    if (sort.key === "created_at") return compared || a.name.localeCompare(b.name, "zh-CN")
    if (compared !== 0) return compared
    if (sort.key === "usage") {
      const tokenCompared = ((a.usage_total_tokens ?? 0) - (b.usage_total_tokens ?? 0)) * direction
      if (tokenCompared !== 0) return tokenCompared
    }
    return a.name.localeCompare(b.name, "zh-CN")
  })
}
