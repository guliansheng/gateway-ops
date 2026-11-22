import assert from "node:assert/strict"
import { test } from "node:test"
import type { RelayUserAutoDisableLog, UserRiskReason } from "./api-types"
// Node's native TS runner requires the extension; the app tsconfig forbids it.
// @ts-expect-error -- executed directly without emitting JavaScript.
import { groupUserAutoDisableLogs } from "./user-auto-disable-log-groups.ts"

function log(id: number, userID = id, extra: Partial<RelayUserAutoDisableLog> = {}): RelayUserAutoDisableLog {
  return { id, user_id: userID, email: `user-${userID}@example.com`, risk_score: 90, threshold: 80, reasons: [], triggered_at: "2026-11-14T10:00:00Z", ...extra }
}

function concurrent(ids: number[], extra: Partial<UserRiskReason> = {}): UserRiskReason {
  return { key: "same_ip_concurrent", label: "同 IP 不同账号并发", condition: "同 IP 并发", score: 80, calculation: "命中 +80 分", related_user_ids: ids, ...extra }
}

const members = (logs: RelayUserAutoDisableLog[]) => groupUserAutoDisableLogs(logs).map((group) => group.logs.map((item) => item.id))

test("empty history has no fabricated groups", () => {
  assert.deepEqual(groupUserAutoDisableLogs([]), [])
})

test("groups confirmed registration IPs but keeps blank or unrelated IPs separate", () => {
  const groups = groupUserAutoDisableLogs([
    log(1, 1, { registration_ip: "203.0.113.1" }),
    log(2),
    log(3, 3, { registration_ip: " 203.0.113.1 " }),
    log(4, 4, { registration_ip: "203.0.113.2" }),
    log(5, 5, { registration_ip: " " }),
  ])
  assert.deepEqual(groups.map((group) => group.logs.map((item) => item.id)), [[5], [4], [3, 1], [2]])
  assert.deepEqual(groups[2].userIDs, [1, 3])
  assert.deepEqual(groups[2].registrationIPs, ["203.0.113.1"])
  assert.equal(groups[2].hasConcurrentRelation, false)
})

test("uses saved registration evidence and respects a top-level snapshot", () => {
  const reason: UserRiskReason = { key: "registration_ip", label: "同注册 IP", condition: "2 个账号", score: 80, calculation: "+80", registration_ip: "203.0.113.1" }
  const groups = groupUserAutoDisableLogs([
    log(1, 1, { reasons: [reason] }),
    log(2, 2, { registration_ip: "203.0.113.1" }),
    log(3, 3, { registration_ip: "203.0.113.2", reasons: [reason] }),
    log(4, 4, { reasons: [{ ...reason, key: "suspicious_email" }] }),
    log(5, 5, { reasons: [{ ...reason, score: 0 }] }),
  ])
  assert.deepEqual(groups.map((group) => group.logs.map((item) => item.id)), [[5], [4], [3], [2, 1]])
})

test("does not promote partial concurrent evidence to a confirmed group edge", () => {
  const groups = groupUserAutoDisableLogs([
    log(1, 1, { association_evidence: { version: 1, status: "partial", concurrent_user_ids: [2], sources: [{ kind: "same_ip_concurrent", status: "partial", reference_ids: [2] }] } }),
    log(2, 2, { association_evidence: { version: 1, status: "partial", concurrent_user_ids: [1], sources: [{ kind: "same_ip_concurrent", status: "partial", reference_ids: [1] }] } }),
  ])
  assert.deepEqual(groups.map((group) => group.logs.map((item) => item.id)), [[2], [1]])
})

test("unavailable, unsupported and incomplete snapshots cannot fall back to reasons or forged source flags", () => {
  const reason: UserRiskReason = { key: "registration_ip", label: "x", condition: "x", score: 25, calculation: "x", registration_ip: "203.0.113.1" }
  const forged = { registration: { ip: "203.0.113.1", match_method: "registration_audit_email_exact" }, sources: [{ kind: "registration_audit", status: "confirmed" }] }
  const logs: RelayUserAutoDisableLog[] = [
    log(1, 1, { registration_ip: "203.0.113.1", reasons: [reason] }),
    log(2, 2, { registration_ip: "203.0.113.1", reasons: [reason], association_evidence: { version: 1, status: "unavailable", ...forged } }),
    log(3, 3, { registration_ip: "203.0.113.1", reasons: [reason], association_evidence: { version: 2, status: "legacy", ...forged } }),
    log(4, 4, { registration_ip: "203.0.113.1", reasons: [reason], association_evidence: { version: 1, status: "complete", ...forged } }),
    log(5, 5, { reasons: [concurrent([1])], association_evidence: { version: 1, status: "partial", concurrent_user_ids: [1], sources: [{ kind: "same_ip_concurrent", status: "confirmed", reference_ids: [99], window_seconds: 60 }] } }),
  ]
  assert.deepEqual(members(logs), [[5], [4], [3], [2], [1]])
  const valid = log(6, 6, { association_evidence: { version: 1, status: "partial", registration: { ip: "203.0.113.1", match_method: "registration_audit_email_exact", audit_log_ids: [7] }, sources: [{ kind: "registration_audit", status: "confirmed", reference_ids: [7] }, { kind: "same_ip_concurrent", status: "partial" }] } })
  assert.deepEqual(members([logs[0], valid]), [[6, 1]])
})

test("merges transitive registration/concurrency links, without duplicating logs", () => {
  const logs = [
    log(1, 1, { registration_ip: "203.0.113.1" }),
    log(2, 2, { registration_ip: "203.0.113.1", reasons: [concurrent([3, 3])] }),
    log(3, 3, { registration_ip: "203.0.113.2", reasons: [concurrent([2])] }),
    log(4, 4, { registration_ip: "203.0.113.2" }),
  ]
  const before = structuredClone(logs)
  const groups = groupUserAutoDisableLogs(logs)
  assert.deepEqual(groups[0].logs.map((item) => item.id), [4, 3, 2, 1])
  assert.deepEqual(groups[0].registrationIPs, ["203.0.113.1", "203.0.113.2"])
  assert.equal(groups[0].hasConcurrentRelation, true)
  assert.equal(groups.length, 1)
  assert.deepEqual(logs, before, "grouping never changes historical snapshots or their order")
})

test("an absent related user can bridge records but is never counted as banned", () => {
  const groups = groupUserAutoDisableLogs([
    log(1, 1, { reasons: [concurrent([99])] }),
    log(2, 2, { reasons: [concurrent([99])] }),
  ])
  assert.deepEqual(groups[0].userIDs, [1, 2])
  assert.deepEqual(groups[0].logs.map((item) => item.id), [2, 1])
})

test("keeps repeated bans of one user together and sorts records/groups newest first", () => {
  const groups = groupUserAutoDisableLogs([
    log(10, 7, { triggered_at: "2026-11-14T11:00:00Z" }),
    log(20, 8, { triggered_at: "2026-11-14T10:00:00Z" }),
    log(1, 7, { triggered_at: "2026-11-14T12:00:00Z" }),
    log(2, 7, { triggered_at: "2026-11-14T12:00:00Z" }),
  ])
  assert.deepEqual(groups.map((group) => group.logs.map((item) => item.id)), [[2, 1, 10], [20]])
  assert.deepEqual(groups[0].userIDs, [7])
})

test("never groups by equal risk counts, email patterns, timestamps, or other rule metadata", () => {
  const reason = { ...concurrent([]), observed: 5, observed_value: "5 个账号" }
  assert.deepEqual(members([
    log(1, 1, { email: "similar.12345@gmail.com", reasons: [reason] }),
    log(2, 2, { email: "similar.67890@gmail.com", reasons: [reason] }),
    log(3, 3, { reasons: [concurrent([1], { key: "same_user_multi_ip" })] }),
    log(4, 4, { reasons: [concurrent([1], { score: 0 })] }),
  ]), [[4], [3], [2], [1]])
})

test("ignores invalid identities and related IDs rather than merging unknown accounts", () => {
  assert.deepEqual(members([
    log(1, 0),
    log(2, 0),
    log(3, 3, { reasons: [concurrent([0, -1, 3, 4.5, Number.NaN, Number.MAX_SAFE_INTEGER + 1])] }),
    log(4, 4, { reasons: [concurrent([0, -1])] }),
    log(5, 0, { reasons: [concurrent([3])] }),
  ]), [[5], [4], [3], [2], [1]])
})
