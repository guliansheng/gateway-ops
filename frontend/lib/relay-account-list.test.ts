import assert from "node:assert/strict"
import { test } from "node:test"
import type { RelayAccountView } from "./api-types"
// @ts-expect-error -- Node's native TS runner needs a source extension.
import { sortRelayAccounts, type RelayAccountSortKey } from "./relay-account-list.ts"

const account = (external_id: number, fields: Partial<RelayAccountView> = {}) => ({ external_id, name: `账号${external_id}`, priority: external_id, latency_samples: [], ...fields } as RelayAccountView)
const ids = (accounts: RelayAccountView[]) => accounts.map((value) => value.external_id)

test("all account sort modes keep unknown values last in either direction without mutating input", () => {
  const a = account(1, { created_at: "2026-01-01T00:00:00Z", priority: 1, cost_multiplier: 0.5, user_charge_amount: 1, latency_samples: [{ first_token_ms: 100, duration_ms: 1_000 } as RelayAccountView["latency_samples"][number]] })
  const b = account(2, { created_at: "2026-01-02T00:00:00Z", priority: 2, cost_multiplier: 1, user_charge_amount: 2, latency_samples: [{ first_token_ms: 200, duration_ms: 2_000 } as RelayAccountView["latency_samples"][number]] })
  const missing = account(3)
  const original = [b, a, missing]
  for (const key of ["created_at", "latency", "cost", "usage"] as RelayAccountSortKey[]) {
    assert.deepEqual(ids(sortRelayAccounts(original, { key, direction: "asc" })), [1, 2, 3], key)
    assert.deepEqual(ids(sortRelayAccounts(original, { key, direction: "desc" })), [2, 1, 3], key)
  }
  assert.deepEqual(ids(sortRelayAccounts(original, { key: "priority", direction: "asc" })), [1, 2, 3])
  assert.deepEqual(ids(sortRelayAccounts(original, { key: "priority", direction: "desc" })), [3, 2, 1])
  assert.deepEqual(ids(original), [2, 1, 3])
  assert.equal(sortRelayAccounts(original, null), original)
})

test("usage ties preserve token then Chinese-name fallback and zero values are known", () => {
  const rows = [account(1, { user_charge_amount: 0, usage_total_tokens: 100 }), account(2, { user_charge_amount: 0, usage_total_tokens: 200 }), account(3, { user_charge_amount: null })]
  assert.deepEqual(ids(sortRelayAccounts(rows, { key: "usage", direction: "desc" })), [2, 1, 3])
  assert.deepEqual(ids(sortRelayAccounts(rows, { key: "usage", direction: "asc" })), [1, 2, 3])
  const equal = [account(2, { name: "B", cost_multiplier: 1 }), account(1, { name: "A", cost_multiplier: 1 })]
  assert.deepEqual(ids(sortRelayAccounts(equal, { key: "cost", direction: "desc" })), [1, 2])
})

test("large latency lists scan each row's samples once rather than in every comparator", () => {
  let sampleReads = 0
  const rows = Array.from({ length: 2_000 }, (_, index) => account(index, {
    latency_samples: Array.from({ length: 60 }, () => ({
      get first_token_ms() { sampleReads++; return 2_000 - index },
      duration_ms: index,
    } as RelayAccountView["latency_samples"][number])),
  }))
  const sorted = sortRelayAccounts(rows, { key: "latency", direction: "asc" })
  assert.equal(sorted.length, rows.length)
  assert.equal(sampleReads, 2_000 * 60)
  assert.equal(sorted[0].external_id, 1_999)
  assert.equal(sorted.at(-1)?.external_id, 0)
})
