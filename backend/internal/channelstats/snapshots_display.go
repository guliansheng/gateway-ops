package channelstats

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// previousStatisticsDisplay can serve an already validated capture even when
// local configuration preparation fails. It does not queue an upstream read.
func (s *Service) previousStatisticsDisplay(ctx context.Context, inputs statisticsInputs) (Snapshot, bool) {
	state := s.snapshots
	latest := func() (Snapshot, bool) {
		state.mu.Lock()
		defer state.mu.Unlock()
		var view Snapshot
		found := false
		for _, entry := range state.entries {
			if entry.view.Range == inputs.rangeName && statisticsDisplayable(entry.view) && (!found || view.UpdatedAt.Before(*entry.view.UpdatedAt)) {
				view = entry.view
				found = true
			}
		}
		if !found {
			return Snapshot{}, false
		}
		view = statisticsForDisplay(view, inputs)
		view.Complete, view.Stale, view.Refreshing = false, true, false
		return view, true
	}
	if view, found := latest(); found {
		return view, true
	}
	s.restoreStatistics(ctx, inputs)
	return latest()
}

// decodeStatisticsPreviousCapture validates a complete capture against its own
// stored identity and interval. Mutable accounts, rates or channel membership
// cannot invalidate historical amounts. The result is display-only: its original
// key, amounts and timestamps remain intact, and it cannot qualify for alerts or
// become current coverage simply because it was read again.
func decodeStatisticsPreviousCapture(row *storage.ChannelStatisticsSnapshot, inputs statisticsInputs, now time.Time) (Snapshot, bool) {
	var view Snapshot
	if row == nil || row.SnapshotVersion != 1 || row.RangeKey != inputs.rangeName || row.SnapshotAt.IsZero() || row.SnapshotAt.After(now) || len(row.SnapshotJSON) == 0 || len(row.SnapshotJSON) > storage.MaxChannelStatisticsSnapshotBytes {
		return view, false
	}
	decoded, err := hex.DecodeString(row.ScopeHash)
	if err != nil || len(decoded) != 32 || json.Unmarshal([]byte(row.SnapshotJSON), &view) != nil || view.ConfigurationKey != statisticsConfigurationKey(row.ScopeHash) || view.RangeEnd == nil || (row.ConfigurationHash != "" && row.ConfigurationHash != view.DisplayConfigurationKey) {
		return Snapshot{}, false
	}
	historical := inputs
	historical.scope = row.ScopeHash
	historical.configurationHash = view.DisplayConfigurationKey
	historical.until = *view.RangeEnd
	if view.RangeStart != nil {
		historical.since = *view.RangeStart
	} else {
		historical.since = time.Time{}
	}
	// Reuse the complete amount/sum/metadata validator using the captured IDs,
	// never today's set. Duplicated/zero IDs are not a valid captured projection.
	historical.channels = make([]storage.Channel, 0, len(view.Metrics))
	seen := make(map[uint]bool, len(view.Metrics))
	for _, metric := range view.Metrics {
		if metric.ChannelID == 0 || seen[metric.ChannelID] {
			return Snapshot{}, false
		}
		seen[metric.ChannelID] = true
		historical.channels = append(historical.channels, storage.Channel{ID: metric.ChannelID})
	}
	if !validPreviousStatisticsInterval(view) || !validStatisticsSnapshot(view, historical, now) {
		return Snapshot{}, false
	}
	if delta := view.UpdatedAt.Sub(row.SnapshotAt); delta > time.Millisecond || delta < -time.Millisecond {
		return Snapshot{}, false
	}
	view = statisticsForDisplay(view, inputs)
	view.Complete = false
	view.Stale = true
	return view, true
}

func validPreviousStatisticsInterval(view Snapshot) bool {
	if view.RangeEnd == nil {
		return false
	}
	if view.Range == "all" {
		return view.RangeStart == nil
	}
	if view.RangeStart == nil || !view.RangeStart.Before(*view.RangeEnd) {
		return false
	}
	if view.Range == "24h" {
		return view.RangeEnd.Sub(*view.RangeStart) == 24*time.Hour
	}
	start, end := *view.RangeStart, *view.RangeEnd
	if start.Hour() != 0 || start.Minute() != 0 || start.Second() != 0 || start.Nanosecond() != 0 {
		return false
	}
	// Compare civil dates independently from offsets: yesterday may last 23 or
	// 25 hours across DST, and a later process timezone must not erase history.
	startDay := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	endDay := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
	days := map[string]int{"today": 0, "yesterday": 1, "7d": 6, "30d": 29}
	count, ok := days[view.Range]
	if !ok || !startDay.AddDate(0, 0, count).Equal(endDay) {
		return false
	}
	if view.Range == "yesterday" {
		duration := end.Sub(start)
		return end.Hour() == 0 && end.Minute() == 0 && end.Second() == 0 && end.Nanosecond() == 0 && duration >= 23*time.Hour && duration <= 25*time.Hour
	}
	return true
}
