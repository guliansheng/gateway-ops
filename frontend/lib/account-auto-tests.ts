"use client"

import { useEffect, useRef } from "react"
import { useLiveQuery } from "@/lib/live-query"

export type AutomaticTestStatus = "pending" | "running" | "completed" | "failed" | "skipped" | "cancelled"
export type AutomaticTestSummary = {
  id: number
  status: AutomaticTestStatus
  model: string
  updated_at: string
  finished_at?: string
  result_id?: number
}
export type AccountAutomaticTests = { degradation?: AutomaticTestSummary; cache?: AutomaticTestSummary }
export type StationAutomaticTests = Record<string, AccountAutomaticTests>
export const automaticTestStatusLabels: Record<AutomaticTestStatus, string> = {
  pending: "等待执行", running: "执行中", completed: "已完成", failed: "执行失败", skipped: "已跳过", cancelled: "已取消",
}
export const automaticTestActive = (status?: string) => status === "pending" || status === "running"
export const automaticTestFingerprint = (task?: AutomaticTestSummary) => task ? `${task.id}:${task.status}:${task.updated_at}:${task.finished_at ?? ""}:${task.result_id ?? ""}` : "none"

export function useAccountAutomaticTests(stationID: number, accountID: number) {
  const query = useLiveQuery<StationAutomaticTests>(`/relay-stations/${stationID}/new-account-tests/status`)
  return { ...query, degradation: query.data?.[accountID]?.degradation, cache: query.data?.[accountID]?.cache }
}

/** Invalidate details immediately on a server-side transition, without remounting
 * a form, discarding a draft or repeating any paid request. */
export function useRefreshOnAutomaticChange(fingerprint: string, refetch: () => Promise<void>) {
  const previous = useRef(fingerprint)
  useEffect(() => {
    if (previous.current === fingerprint) return
    previous.current = fingerprint
    void refetch()
  }, [fingerprint, refetch])
}
