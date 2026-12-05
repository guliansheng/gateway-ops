/** Legacy-only: new pin state is stored by the backend, never in this key. */
export const PINNED_CHANNELS_STORAGE_KEY = "uh_pinned_channel_ids"

export function parsePinnedChannelIds(stored: string | null): Set<number> {
  try {
    const parsed: unknown = stored ? JSON.parse(stored) : []
    return new Set(Array.isArray(parsed) ? parsed.filter((id): id is number => Number.isSafeInteger(id) && id > 0) : [])
  } catch {
    return new Set()
  }
}

export function backendPinnedChannelIds(channels: readonly { id: number; pinned?: boolean | null }[]): Set<number> {
  return new Set(channels.filter((channel) => channel.pinned === true).map((channel) => channel.id))
}

/** Only a confirmed unset server preference is eligible for legacy import. */
export function legacyPinMigrationIds(channels: readonly { id: number; pinned?: boolean | null }[], stored: string | null): number[] {
  const legacy = parsePinnedChannelIds(stored)
  return channels.filter((channel) => channel.pinned === null && legacy.has(channel.id)).map((channel) => channel.id)
}

/** Keep both groups in their current sort order, without mutating API data. */
export function prioritizePinnedChannels<T extends { id: number }>(channels: readonly T[], pinnedIds: ReadonlySet<number>): T[] {
  const pinned: T[] = []
  const remaining: T[] = []
  for (const channel of channels) (pinnedIds.has(channel.id) ? pinned : remaining).push(channel)
  return [...pinned, ...remaining]
}

/** React can replay this updater in StrictMode; storage belongs in an effect. */
export function togglePinnedChannelId(current: ReadonlySet<number>, id: number): Set<number> {
  const next = new Set(current)
  if (next.has(id)) next.delete(id)
  else next.add(id)
  return next
}
