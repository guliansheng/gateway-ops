import assert from "node:assert/strict"
import { test } from "node:test"
// @ts-expect-error -- Node's native TS runner needs a source extension.
import { backendPinnedChannelIds, legacyPinMigrationIds, parsePinnedChannelIds, prioritizePinnedChannels, togglePinnedChannelId } from "./channel-pins.ts"

const channels = [
  { id: 8, name: "Z-first" }, { id: 2, name: "A-second" },
  { id: 5, name: "C-third" }, { id: 1, name: "B-fourth" },
]
const ids = (items: { id: number }[]) => items.map((item) => item.id)

test("pinning is a stable partition of default, balance-sorted and filtered results", () => {
  const pinned = new Set([1, 2, 999])
  for (const [source, expected] of [
    [channels, [2, 1, 8, 5]],
    [[channels[2], channels[0], channels[3], channels[1]], [1, 2, 5, 8]],
    [[channels[1], channels[3], channels[0], channels[2]], [2, 1, 8, 5]],
    [channels.filter((item) => item.id !== 2), [1, 8, 5]],
  ] as const) {
    const before = [...source]
    const result = prioritizePinnedChannels(source, pinned)
    assert.deepEqual(ids(result), expected)
    assert.deepEqual(source, before, "API order and previously sorted input must remain unchanged")
    assert.notEqual(result, source)
  }
  assert.deepEqual([...pinned], [1, 2, 999], "pin priority never depends on click order or stale IDs")
})

test("unpinning restores the original relative position and updater replay stays pure", () => {
  const original = new Set<number>()
  const first = togglePinnedChannelId(original, 5)
  const replay = togglePinnedChannelId(original, 5)
  assert.deepEqual([...first], [5])
  assert.deepEqual([...replay], [5])
  assert.deepEqual([...original], [], "replayed React updater never mutates its input")
  assert.deepEqual(ids(prioritizePinnedChannels(channels, first)), [5, 8, 2, 1])
  const unpinned = togglePinnedChannelId(first, 5)
  assert.deepEqual(ids(prioritizePinnedChannels(channels, unpinned)), [8, 2, 5, 1])
  assert.deepEqual([...first], [5])
})

test("backend pins and legacy migration respect explicit false, null and missing fields", () => {
  const source = [
    { id: 8, pinned: null }, { id: 2, pinned: true },
    { id: 5, pinned: false }, { id: 1 }, { id: 6, pinned: null },
  ]
  assert.deepEqual([...backendPinnedChannelIds(source)], [2])
  assert.deepEqual(legacyPinMigrationIds(source, "[5,2,8,1,6,999]"), [8, 6])
  assert.deepEqual(legacyPinMigrationIds(source, "bad-json"), [])
  assert.deepEqual(source[2], { id: 5, pinned: false }, "local pins cannot revive a saved false")
})

test("saved pins accept only unique positive safe-integer IDs and tolerate invalid storage", () => {
  assert.deepEqual([...parsePinnedChannelIds('[5,2,5,0,-1,1.5,"8",null,9007199254740992]')], [5, 2])
  for (const value of [null, "", "bad-json", "null", "{}", '"5"', "true", "[null]"]) {
    assert.deepEqual([...parsePinnedChannelIds(value)], [])
  }
  const pinned = new Set([5, 2])
  assert.deepEqual([...parsePinnedChannelIds(JSON.stringify([...pinned]))], [...pinned])
})
