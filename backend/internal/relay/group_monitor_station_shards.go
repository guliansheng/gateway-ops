package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

const (
	monitorStationShardEntries = 128
	monitorStationShardEvents  = 200_000
	monitorStationShardBytes   = 64 << 20
	// Coverage retention is deliberately longer than the full-read cadence.
	// Recheck cadence and memory eviction are separate: successful closed days
	// remain reusable across expensive refresh rounds, while getMonitorStationShard
	// forces an upstream recheck after monitorStationShardRefreshAfter.
	monitorStationShardTTL = 7 * 24 * time.Hour
	// A worker can spend nearly the full 15-minute round collecting one long
	// range. Keep completed-day coverage reusable across that next attempt, but
	// force a periodic upstream recheck to pick up late-arriving rows.
	monitorStationShardRefreshAfter = 2 * monitorWindowFullRefresh
)

// A completed UTC-day scan is immutable evidence for one exact logical range.
// It survives subsequent refresh rounds in-process, never stores upstream rows,
// and never claims coverage for a partial day or failed read.
type monitorStationDayShard struct {
	Start       time.Time
	End         time.Time // exclusive
	CompletedAt time.Time
	Events      []monitorEvent
	bytes       int
}

type monitorStationShardCursor struct {
	NextDate  string
	UpdatedAt time.Time
}

const monitorStationShardCursorEntries = 128

func monitorStationShardCursorKey(stationID uint, baseURL, key, scope, rangeKey string, groups []storage.RelayGroup, kind monitorFetchKind) string {
	ids := make([]int64, 0, len(groups))
	for _, group := range groups {
		ids = append(ids, group.ExternalID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%d\x00%s\x00%s\x00%s\x00%d\x00", stationID, monitorSourceKey(baseURL, key), scope, rangeKey, kind)
	for _, id := range ids {
		_, _ = fmt.Fprintf(hash, "%d\x00", id)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func (s *Service) monitorStationShardNextDate(cursorKey string) string {
	s.monitorStationShardMu.Lock()
	defer s.monitorStationShardMu.Unlock()
	if cursor := s.monitorStationShardCursors[cursorKey]; cursor != nil {
		return cursor.NextDate
	}
	return ""
}

func (s *Service) advanceMonitorStationShardCursor(cursorKey, nextDate string, now time.Time) {
	if cursorKey == "" || nextDate == "" {
		return
	}
	s.monitorStationShardMu.Lock()
	defer s.monitorStationShardMu.Unlock()
	if s.monitorStationShardCursors == nil {
		s.monitorStationShardCursors = make(map[string]*monitorStationShardCursor)
	}
	if _, exists := s.monitorStationShardCursors[cursorKey]; !exists && len(s.monitorStationShardCursors) >= monitorStationShardCursorEntries {
		oldestKey := ""
		var oldest time.Time
		for candidate, cursor := range s.monitorStationShardCursors {
			if oldestKey == "" || cursor.UpdatedAt.Before(oldest) {
				oldestKey, oldest = candidate, cursor.UpdatedAt
			}
		}
		delete(s.monitorStationShardCursors, oldestKey)
	}
	s.monitorStationShardCursors[cursorKey] = &monitorStationShardCursor{NextDate: nextDate, UpdatedAt: now}
}

func rotateMonitorUTCDateShards(segments [][2]time.Time, nextDate string) [][2]time.Time {
	if len(segments) < 2 || nextDate == "" {
		return segments
	}
	index := -1
	for i, segment := range segments {
		if segment[0].UTC().Format(time.DateOnly) == nextDate {
			index = i
			break
		}
	}
	if index <= 0 {
		return segments
	}
	rotated := make([][2]time.Time, 0, len(segments))
	rotated = append(rotated, segments[index:]...)
	rotated = append(rotated, segments[:index]...)
	return rotated
}

func monitorStationShardKey(stationID uint, baseURL, key, scope string, groups []storage.RelayGroup, kind monitorFetchKind, start, end time.Time) string {
	ids := make([]int64, 0, len(groups))
	for _, group := range groups {
		ids = append(ids, group.ExternalID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%d\x00%s\x00%s\x00utc-day-v1\x00%d\x00%s\x00%s\x00", stationID, monitorSourceKey(baseURL, key), scope, kind, start.UTC().Format(time.DateOnly), end.UTC().Format(time.DateOnly))
	for _, id := range ids {
		_, _ = fmt.Fprintf(hash, "%d\x00", id)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func monitorUTCDateShards(start, end time.Time) [][2]time.Time {
	if !end.After(start) {
		return nil
	}
	start, end = start.UTC(), end.UTC()
	out := make([][2]time.Time, 0, 32)
	if end.Sub(start) < 20*time.Hour {
		// Keep short windows narrow; fetching a whole date for a 90-minute view
		// would spend the shared page budget on irrelevant history.
		cursor := start
		for cursor.Before(end) {
			boundary := time.Date(cursor.Year(), cursor.Month(), cursor.Day()+1, 0, 0, 0, 0, time.UTC)
			next := boundary
			if next.After(end) {
				next = end
			}
			out = append(out, [2]time.Time{cursor, next})
			cursor = next
		}
		return out
	}
	// Usage filters are date-granular. Query and cache a complete UTC date for
	// each closed intersecting date, then clip only when projecting into the
	// requested range. The current date stays clipped to the fixed cutoff and
	// cannot be mislabeled as a complete day.
	cursor := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	for cursor.Before(end) {
		next := cursor.AddDate(0, 0, 1)
		if next.After(end) {
			partialStart := cursor
			if start.After(partialStart) {
				partialStart = start
			}
			out = append(out, [2]time.Time{partialStart, end})
			break
		}
		out = append(out, [2]time.Time{cursor, next})
		cursor = next
	}
	return out
}

func monitorStationEventBytes(events []monitorEvent) int {
	bytes := 0
	for _, event := range events {
		bytes += monitorEventBytes(event)
	}
	return bytes
}

func cloneMonitorEvents(events []monitorEvent) []monitorEvent {
	out := append([]monitorEvent(nil), events...)
	for i := range out {
		out[i].firstTokenMS = cloneInt64Pointer(out[i].firstTokenMS)
		out[i].durationMS = cloneInt64Pointer(out[i].durationMS)
	}
	return out
}

func (s *Service) getMonitorStationShard(cacheKey string, start, end, now time.Time) (monitorStationDayShard, bool) {
	return s.getMonitorStationShardWithin(cacheKey, start, end, now, monitorStationShardRefreshAfter)
}

// getMonitorStationShardRetained returns old-but-still-bounded coverage for an
// explicitly incomplete fallback while an upstream revalidation is attempted.
// It must never be treated as the successful fresh read in getMonitor... above.
func (s *Service) getMonitorStationShardRetained(cacheKey string, start, end, now time.Time) (monitorStationDayShard, bool) {
	return s.getMonitorStationShardWithin(cacheKey, start, end, now, monitorStationShardTTL)
}

func (s *Service) getMonitorStationShardWithin(cacheKey string, start, end, now time.Time, maxAge time.Duration) (monitorStationDayShard, bool) {
	s.monitorStationShardMu.Lock()
	defer s.monitorStationShardMu.Unlock()
	shard, ok := s.monitorStationShards[cacheKey]
	if !ok {
		return monitorStationDayShard{}, false
	}
	if !shard.Start.Equal(start) || !shard.End.Equal(end) || shard.CompletedAt.IsZero() || shard.CompletedAt.After(now) || now.Sub(shard.CompletedAt) >= maxAge {
		return monitorStationDayShard{}, false
	}
	shard.Events = cloneMonitorEvents(shard.Events)
	return shard, true
}

func (s *Service) putMonitorStationShard(cacheKey string, shard monitorStationDayShard) {
	bytes := monitorStationEventBytes(shard.Events)
	if bytes > monitorStationShardBytes || len(shard.Events) > monitorStationShardEvents {
		return
	}
	shard.bytes = bytes
	shard.Events = cloneMonitorEvents(shard.Events)
	s.monitorStationShardMu.Lock()
	defer s.monitorStationShardMu.Unlock()
	if s.monitorStationShards == nil {
		s.monitorStationShards = make(map[string]monitorStationDayShard)
	}
	if previous, ok := s.monitorStationShards[cacheKey]; ok && previous.CompletedAt.After(shard.CompletedAt) {
		return
	}
	s.monitorStationShards[cacheKey] = shard
	var totalEvents, totalBytes int
	for key, entry := range s.monitorStationShards {
		if !shard.CompletedAt.Before(entry.CompletedAt) && shard.CompletedAt.Sub(entry.CompletedAt) >= monitorStationShardTTL {
			delete(s.monitorStationShards, key)
			continue
		}
		totalEvents += len(entry.Events)
		totalBytes += entry.bytes
	}
	for len(s.monitorStationShards) > monitorStationShardEntries || totalEvents > monitorStationShardEvents || totalBytes > monitorStationShardBytes {
		oldestKey := ""
		var oldest time.Time
		for key, entry := range s.monitorStationShards {
			if oldestKey == "" || entry.CompletedAt.Before(oldest) {
				oldestKey, oldest = key, entry.CompletedAt
			}
		}
		if oldestKey == "" {
			break
		}
		entry := s.monitorStationShards[oldestKey]
		totalEvents -= len(entry.Events)
		totalBytes -= entry.bytes
		delete(s.monitorStationShards, oldestKey)
	}
}
