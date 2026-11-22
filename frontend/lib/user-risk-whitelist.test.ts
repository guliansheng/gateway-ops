import assert from "node:assert/strict"
import { test } from "node:test"
// Node's native TS runner requires the extension; the app tsconfig forbids it.
// @ts-expect-error -- executed directly without emitting JavaScript.
import { MAX_USER_RISK_WHITELIST_IDS, parseUserRiskWhitelist } from "./user-risk-whitelist.ts"

test("accepts supported separators, removes duplicates, and sorts IDs", () => {
  assert.deepEqual(parseUserRiskWhitelist(" 42, 17，42\n9\t17 "), [9, 17, 42])
})

test("uses an empty value to clear the whitelist", () => {
  assert.deepEqual(parseUserRiskWhitelist(" \n， "), [])
})

test("rejects an illegal token instead of filtering it", () => {
  assert.throws(() => parseUserRiskWhitelist("42, nope"), /用户白名单 ID 无效：nope/)
  assert.throws(() => parseUserRiskWhitelist("1;2"), /用户白名单 ID 无效：1;2/)
})

test("accepts only positive JavaScript safe integers", () => {
  assert.throws(() => parseUserRiskWhitelist("0"))
  assert.throws(() => parseUserRiskWhitelist("-1"))
  assert.throws(() => parseUserRiskWhitelist("9007199254740992"))
  assert.deepEqual(parseUserRiskWhitelist("+7"), [7])
})

test(`limits the whitelist to ${MAX_USER_RISK_WHITELIST_IDS} distinct IDs`, () => {
  const ids = Array.from({ length: MAX_USER_RISK_WHITELIST_IDS + 1 }, (_, index) => String(index + 1)).join(",")
  assert.throws(() => parseUserRiskWhitelist(ids), new RegExp(`最多支持 ${MAX_USER_RISK_WHITELIST_IDS}`))
})
