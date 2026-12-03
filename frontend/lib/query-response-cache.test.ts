import assert from "node:assert/strict"
import { test } from "node:test"
// @ts-expect-error -- Node's native TS runner needs a source extension.
import { QueryResponseCache } from "./query-response-cache.ts"

test("completed queries share the same response only before the TTL boundary", () => {
  let now = 0
  const cache = new QueryResponseCache<object>(800, 128, () => now)
  const data = { accounts: [1, 2, 3] }
  cache.set("/station#0#0", data)
  now = 799
  assert.equal(cache.get("/station#0#0"), data)
  now = 800
  assert.equal(cache.get("/station#0#0"), undefined)
  assert.equal(cache.size, 0)
})

test("a polling tick removes expired payloads even when old keys are never read again", () => {
  let now = 0
  const cache = new QueryResponseCache<object>(800, 128, () => now)
  for (let tick = 0; tick < 2_000; tick++) {
    now = tick * 30_000
    cache.set(`/overview#${tick}#0`, { tick, accounts: new Array(1_000).fill(tick) })
    cache.set(`/metrics#${tick}#0`, { tick })
    assert.equal(cache.size, 2)
  }
  now += 800
  cache.prune()
  assert.equal(cache.size, 0)
})

test("capacity evicts oldest completed responses without mixing paths or query generations", () => {
  const cache = new QueryResponseCache<string>(800, 3, () => 0)
  cache.set("/stations/1#0#0", "old")
  cache.set("/stations/2#0#0", "other station")
  cache.set("/stations/1#1#0", "new tick")
  cache.set("/stations/1#1#1", "manual refresh")
  assert.equal(cache.size, 3)
  assert.equal(cache.get("/stations/1#0#0"), undefined)
  assert.equal(cache.get("/stations/2#0#0"), "other station")
  assert.equal(cache.get("/stations/1#1#0"), "new tick")
  assert.equal(cache.get("/stations/1#1#1"), "manual refresh")
})

test("replacement renews expiry and does not evict an unrelated entry", () => {
  let now = 0
  const cache = new QueryResponseCache<string>(800, 2, () => now)
  cache.set("a", "first")
  cache.set("b", "other")
  now = 400
  cache.set("a", "replacement")
  assert.equal(cache.size, 2)
  now = 800
  assert.equal(cache.get("b"), undefined)
  assert.equal(cache.get("a"), "replacement")
  now = 1_200
  assert.equal(cache.get("a"), undefined)
})

test("null and false response values remain cacheable", () => {
  const cache = new QueryResponseCache<null | boolean>(800, 128, () => 0)
  cache.set("null", null)
  cache.set("false", false)
  assert.equal(cache.get("null"), null)
  assert.equal(cache.get("false"), false)
})
