import type { RelayUserAutoDisableLog } from "./api-types"

export interface UserAutoDisableLogGroup {
  key: string
  logs: RelayUserAutoDisableLog[]
  userIDs: number[]
  registrationIPs: string[]
  hasConcurrentRelation: boolean
}

function validUserID(id: number) {
  return Number.isSafeInteger(id) && id > 0
}

function hasConfirmedSource(log: RelayUserAutoDisableLog, kind: string) {
  const evidence = log.association_evidence
  if (!evidence) return true
  if (evidence.version !== 1) return false
  if (evidence.status === "legacy") return true
  if (evidence.status !== "complete" && evidence.status !== "partial") return false
  const sameIDs = (left: number[] | undefined, right: number[] | undefined) => {
    if (!left?.length || !right?.length || left.length !== right.length) return false
    const a = [...new Set(left)].sort((x, y) => x - y)
    const b = [...new Set(right)].sort((x, y) => x - y)
    return a.length === left.length && b.length === right.length && a.every((id, index) => validUserID(id) && id === b[index])
  }
  return evidence.sources?.some((source) => {
    if (source.kind !== kind || source.status !== "confirmed") return false
    if (kind === "registration_audit") return evidence.registration?.match_method === "registration_audit_email_exact" && sameIDs(evidence.registration.audit_log_ids, source.reference_ids)
    if (kind === "same_ip_concurrent") return Number.isSafeInteger(source.window_seconds) && (source.window_seconds ?? 0) > 0 && sameIDs(evidence.concurrent_user_ids, source.reference_ids)
    return false
  }) ?? false
}

function registrationIPs(log: RelayUserAutoDisableLog) {
  const snapshotIP = log.association_evidence?.registration?.ip?.trim()
  if (snapshotIP && hasConfirmedSource(log, "registration_audit")) return [snapshotIP]
  // Compatibility for records written before AssociationEvidenceJSON existed.
  if (log.association_evidence == null) {
    const ip = log.registration_ip?.trim()
    if (ip) return [ip]
    return [...new Set(log.reasons
      .filter((reason) => reason.key === "registration_ip" && reason.score > 0)
      .map((reason) => reason.registration_ip?.trim())
      .filter((value): value is string => Boolean(value)))]
  }
  return []
}

function concurrentUserIDs(log: RelayUserAutoDisableLog) {
  const snapshotIDs = log.association_evidence?.concurrent_user_ids ?? []
  if (snapshotIDs.length > 0 && hasConfirmedSource(log, "same_ip_concurrent")) {
    return [...new Set(snapshotIDs.filter((id) => validUserID(id) && id !== log.user_id))]
  }
  // Compatibility for records written before AssociationEvidenceJSON existed.
  if (log.association_evidence == null) {
    return [...new Set(log.reasons
      .filter((reason) => reason.key === "same_ip_concurrent" && reason.score > 0)
      .flatMap((reason) => reason.related_user_ids ?? [])
      .filter((id) => validUserID(id) && id !== log.user_id))]
  }
  return []
}

function newestFirst(left: RelayUserAutoDisableLog, right: RelayUserAutoDisableLog) {
  const leftTime = Date.parse(left.triggered_at)
  const rightTime = Date.parse(right.triggered_at)
  return (Number.isNaN(rightTime) ? 0 : rightTime) - (Number.isNaN(leftTime) ? 0 : leftTime) || right.id - left.id
}

/** Group only confirmed relationships, including transitive links, without changing saved records. */
export function groupUserAutoDisableLogs(logs: readonly RelayUserAutoDisableLog[]): UserAutoDisableLogGroup[] {
  const parents = logs.map((_, index) => index)
  const owners = new Map<string, number>()
  const root = (index: number): number => {
    while (parents[index] !== index) {
      parents[index] = parents[parents[index]]
      index = parents[index]
    }
    return index
  }
  const join = (index: number, key: string) => {
    const previous = owners.get(key)
    if (previous == null) owners.set(key, index)
    else parents[root(index)] = root(previous)
  }

  logs.forEach((log, index) => {
    if (validUserID(log.user_id)) {
      join(index, `user:${log.user_id}`)
      // A known related user outside this result window can still bridge two
      // saved records. It never becomes an extra displayed/banned account.
      concurrentUserIDs(log).forEach((id) => join(index, `user:${id}`))
    }
    registrationIPs(log).forEach((ip) => join(index, `registration-ip:${ip}`))
  })

  const grouped = new Map<number, RelayUserAutoDisableLog[]>()
  logs.forEach((log, index) => {
    const key = root(index)
    const members = grouped.get(key) ?? []
    members.push(log)
    grouped.set(key, members)
  })

  return [...grouped.values()].map((members) => {
    const ordered = [...members].sort(newestFirst)
    const userIDs = [...new Set(members.map((log) => log.user_id).filter(validUserID))].sort((a, b) => a - b)
    return {
      key: members.map((log) => log.id).sort((a, b) => a - b).join("-"),
      logs: ordered,
      userIDs,
      registrationIPs: [...new Set(members.flatMap(registrationIPs))].sort(),
      hasConcurrentRelation: members.some((log) => concurrentUserIDs(log).length > 0),
    }
  }).sort((left, right) => newestFirst(left.logs[0], right.logs[0]))
}
