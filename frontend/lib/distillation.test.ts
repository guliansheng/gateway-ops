import assert from "node:assert/strict"
import { test } from "node:test"
// Node's native TS runner requires the extension; the app tsconfig forbids it.
// @ts-expect-error -- executed directly without emitting JavaScript.
import { distillationReviewStatusLabel, distillationReviewStatusTone, formatDistillationWhitelist, parseDistillationWhitelist } from "./distillation.ts"

test("parses and normalizes a per-group whitelist", () => {
  assert.deepEqual(parseDistillationWhitelist("12, 34，12\n56、78；90"), [12, 34, 56, 78, 90])
  assert.deepEqual(parseDistillationWhitelist("  "), [])
  assert.equal(formatDistillationWhitelist([12, 34]), "12, 34")
})

test("rejects partial, non-positive and unsafe user IDs", () => {
  for (const input of ["1.5", "2x", "0", "-1", "9007199254740992"]) {
    assert.throws(() => parseDistillationWhitelist(input), /白名单用户 ID/)
  }
})

test("limits whitelist size after removing duplicate IDs", () => {
  assert.equal(parseDistillationWhitelist(Array.from({ length: 1000 }, (_, index) => index + 1).join(" ")).length, 1000)
  assert.throws(() => parseDistillationWhitelist(Array.from({ length: 1001 }, (_, index) => index + 1).join(",")), /最多 1000/)
  assert.equal(parseDistillationWhitelist(Array.from({ length: 1001 }, (_, index) => index % 1000 + 1).join(",")).length, 1000)
})

test("maps review states to explicit non-enforcement labels", () => {
  assert.equal(distillationReviewStatusLabel("pending"), "待复核")
  assert.equal(distillationReviewStatusLabel("dismissed"), "正常业务（已忽略）")
  assert.equal(distillationReviewStatusLabel("reviewed"), "已复核（未拦截）")
  assert.equal(distillationReviewStatusTone("pending"), "warning")
  assert.equal(distillationReviewStatusTone("dismissed"), "muted")
  assert.equal(distillationReviewStatusTone("reviewed"), "brand")
})
