// Feed synthetic SQL -> real Go history/preview responses into the real
// frontend grouping function. Input is base64 from the opt-in Go test.
import assert from "node:assert/strict"
import { groupUserAutoDisableLogs } from "../lib/user-auto-disable-log-groups.ts"

const expected = new Map([
  ["source_duplicate", ["unavailable", 2]],
  ["source_alias", ["unavailable", 2]],
  ["source_unicode_alias", ["unavailable", 2]],
  ["source_escaped_duplicate", ["unavailable", 2]],
  ["root_duplicate", ["unavailable", 2]],
  ["registration_alias", ["unavailable", 2]],
  ["legacy_duplicate", ["unavailable", 2]],
  ["valid_snapshot", ["complete", 1]],
  ["valid_legacy", ["legacy", 1]],
  ["valid_escaped_key", ["complete", 1]],
])
let input = ""
for await (const chunk of process.stdin) input += chunk
for (const line of input.split("\n")) {
  const match = /^USER_RISK_BRIDGE (\S+) ([A-Za-z0-9+/=]+)$/.exec(line)
  if (!match) continue
  const [, name, encoded] = match
  const verdict = expected.get(name)
  assert.ok(verdict, `unexpected or repeated bridge case: ${name}`)
  const { history, preview } = JSON.parse(Buffer.from(encoded, "base64").toString("utf8"))
  const logs = history.data.logs
  assert.equal(logs.length, 2, name)
  assert.equal(logs[0].association_evidence.status, verdict[0], name)
  const groups = groupUserAutoDisableLogs(logs)
  assert.equal(groups.length, verdict[1], name)
  assert.equal(preview.data.groups_before.count, groups.length, name)
  assert.equal(preview.data.groups_after.count, groups.length, name)
  assert.equal(preview.data.writes, 0, name)
  assert.equal(preview.data.history_consistency_verified, true, name)
  assert.equal(preview.data.history_consistency_scope, "request", name)
  assert.equal(preview.data.history_incomplete, false, name)
  assert.equal(preview.data.registration_verification_available, false, name)
  assert.equal(history.data.history_consistency_verified, false, name)
  expected.delete(name)
}
assert.equal(expected.size, 0, `missing bridge cases: ${[...expected.keys()].join(", ")}`)
console.log("PASS: 10 SQL fixture → real history/preview API → real frontend grouping bridge cases")
