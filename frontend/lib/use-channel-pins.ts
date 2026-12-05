"use client"

import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { toast } from "sonner"
import { saveChannelPin } from "@/lib/api"
import type { Channel } from "@/lib/api-types"
import { backendPinnedChannelIds, legacyPinMigrationIds, parsePinnedChannelIds, PINNED_CHANNELS_STORAGE_KEY } from "@/lib/channel-pins"

function legacyStoredPins(): string | null {
  try { return window.localStorage.getItem(PINNED_CHANNELS_STORAGE_KEY) }
  catch { return null }
}

/** Retire only resolved IDs; failed imports remain available for an explicit reload. */
function retireLegacyPins(ids: ReadonlySet<number>) {
  try {
    const stored = window.localStorage.getItem(PINNED_CHANNELS_STORAGE_KEY)
    if (stored === null) return
    const remaining = [...parsePinnedChannelIds(stored)].filter((id) => !ids.has(id))
    if (remaining.length) window.localStorage.setItem(PINNED_CHANNELS_STORAGE_KEY, JSON.stringify(remaining))
    else window.localStorage.removeItem(PINNED_CHANNELS_STORAGE_KEY)
  } catch {
    // Backend persistence must work even if browser storage is unavailable.
  }
}

export function useChannelPins(
  channels: Channel[] | null,
  acceptPinned: (id: number, pinned: boolean) => void,
  refetch: () => Promise<void>,
) {
  const [savingIds, setSavingIds] = useState<ReadonlySet<number>>(() => new Set())
  const active = useRef(new Set<number>())
  const migrationAttempted = useRef(new Set<number>())
  const mounted = useRef(false)
  useEffect(() => {
    mounted.current = true
    return () => { mounted.current = false }
  }, [])

  const persist = useCallback(async (id: number, pinned: boolean, onlyIfUnset = false) => {
    if (active.current.has(id)) return
    active.current.add(id)
    if (mounted.current) setSavingIds(new Set(active.current))
    try {
      // Do not change priority/borders until the server acknowledges this value.
      const saved = await saveChannelPin(id, pinned, onlyIfUnset)
      retireLegacyPins(new Set([id]))
      if (!mounted.current) return
      acceptPinned(id, saved.pinned)
      try {
        await refetch()
      } catch {
        // A successful PUT stays successful when the subsequent GET fails.
        // The query keeps its patched data and reports a separate read error.
      }
    } catch (error) {
      if (mounted.current) toast.error(onlyIfUnset ? "原有置顶同步失败，请重新加载重试" : (error instanceof Error ? error.message : "渠道置顶保存失败"))
      // No automatic write retries: a network failure may have committed already.
    } finally {
      active.current.delete(id)
      if (mounted.current) setSavingIds(new Set(active.current))
    }
  }, [acceptPinned, refetch])

  useEffect(() => {
    if (!channels) return
    const stored = legacyStoredPins()
    if (stored === null) return
    const known = new Map(channels.map((channel) => [channel.id, channel]))
    const resolved = new Set([...parsePinnedChannelIds(stored)].filter((id) => {
      const channel = known.get(id)
      return !channel || typeof channel.pinned === "boolean"
    }))
    retireLegacyPins(resolved)
    const candidates = legacyPinMigrationIds(channels, stored).filter((id) => !migrationAttempted.current.has(id))
    candidates.forEach((id) => migrationAttempted.current.add(id))
    // The attempted set lives across StrictMode effect replays. Import absolute
    // true only when the row is still unset; a saved false can never be revived.
    void (async () => {
      for (const id of candidates) {
        if (!mounted.current) break
        await persist(id, true, true)
      }
    })()
  }, [channels, persist])

  const pinnedIds = useMemo(() => backendPinnedChannelIds(channels ?? []), [channels])
  const togglePinned = useCallback((id: number) => {
    if (!channels?.some((channel) => channel.id === id)) return
    void persist(id, !pinnedIds.has(id))
  }, [channels, pinnedIds, persist])

  return { pinnedIds, savingIds, togglePinned }
}
