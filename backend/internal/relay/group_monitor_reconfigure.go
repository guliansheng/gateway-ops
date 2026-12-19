package relay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// This identity deliberately excludes the monitored set. A peer can keep its
// completed metrics when another group is added/removed, but never borrow them
// from another station, endpoint or credential.
func publicMonitorSourceScope(station storage.RelayStation) string {
	h := sha256.New()
	// v2 separates pre-filtered error facts from projections using the corrected
	// rule that excludes only explicit model-unavailable 404 responses.
	_ = json.NewEncoder(h).Encode([]any{"public-monitor-source-v2", station.ID, station.BaseURL, station.APIKeyCipher})
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Requires publicMonitorConfigMu and publicMonitorMu. Every local configuration
// commit observes its identity before releasing the short configuration lock;
// A -> B -> A therefore cannot admit a worker captured before B.
func (s *Service) observePublicMonitorInputsLocked(inputs publicMonitorInputs) {
	stationID := inputs.station.ID
	source := publicMonitorSourceScope(inputs.station)
	if previous, exists := s.publicMonitorScopes[stationID]; exists && previous != inputs.scope {
		if s.publicMonitorSources[stationID] == source {
			s.reconfigurePublicMonitorGroupsLocked(inputs)
		} else {
			s.invalidatePublicMonitorLocked(stationID)
		}
	}
	if s.publicMonitorScopes == nil {
		s.publicMonitorScopes = make(map[uint]string)
	}
	if s.publicMonitorSources == nil {
		s.publicMonitorSources = make(map[uint]string)
	}
	s.publicMonitorScopes[stationID], s.publicMonitorSources[stationID] = inputs.scope, source
}

// Requires publicMonitorConfigMu. Only a local lightweight read is needed after
// a committed group change. Unchanged/display-only inputs do not expire/reset
// a running collector's generation or retry deadline.
func (s *Service) observePublicMonitorConfiguration(ctx context.Context, stationID uint) {
	station, groups, err := s.stations.MonitorInputs(ctx, stationID)
	if err != nil {
		s.invalidatePublicMonitor(stationID)
		return
	}
	inputs := publicMonitorInputs{station: *station, groups: groups, scope: publicMonitorScope(*station, groups)}
	s.publicMonitorMu.Lock()
	s.observePublicMonitorInputsLocked(inputs)
	s.publicMonitorMu.Unlock()
}

func reprojectPublicMonitorGroups(previous PublicGroupMonitor, inputs publicMonitorInputs, config monitorWindowConfig) (PublicGroupMonitor, bool) {
	view := coldPublicMonitor(inputs, config)
	view.UpdatedAt, view.Stale, view.Refreshing = previous.UpdatedAt, true, false
	known := make(map[int64]PublicGroupMonitorGroup, len(previous.Groups))
	for _, group := range previous.Groups {
		if _, duplicate := known[group.ExternalID]; duplicate {
			return PublicGroupMonitor{}, false
		}
		if group.DataComplete && !group.UpdatedAt.IsZero() && monitorGroupBucketsComplete(group) {
			group.collectedAt = monitorGroupCollectionTime(group, previous.UpdatedAt)
			known[group.ExternalID] = group
		}
	}
	found := false
	for i, group := range view.Groups {
		if old, exists := known[group.ExternalID]; exists {
			old.Stale = true
			view.Groups[i] = old
			found = true
		}
	}
	if !found {
		return PublicGroupMonitor{}, false
	}
	// The old summary belongs to the old EXACT set. Even removing a group does
	// not manufacture a newly completed station summary from an old frame.
	view.LastCompleteSummary = nil
	setPublicMonitorSummary(&view, false)
	return projectPublicMonitorMetadata(view, inputs)
}

// Requires publicMonitorMu, with the same source already verified. Increment the
// generation/cancel old-set workers, but keep each still-monitored peer's owned
// history and its ORIGINAL capture time. Private windows already have independent
// source/credential/group/type/range keys and are intentionally left untouched.
func (s *Service) reconfigurePublicMonitorGroupsLocked(inputs publicMonitorInputs) {
	stationID := inputs.station.ID
	if s.publicMonitorRevisions == nil {
		s.publicMonitorRevisions = make(map[uint]uint64)
	}
	s.publicMonitorRevisions[stationID]++
	prefix, now := fmt.Sprintf("%d:", stationID), time.Now()
	for key, entry := range s.publicMonitorCache {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		config, valid := monitorWindowConfigFor(entry.View.Range)
		if !valid || !now.Before(entry.RetainUntil) {
			delete(s.publicMonitorCache, key)
			continue
		}
		previous := publicMonitorCacheProjection(entry, now)
		view, found := reprojectPublicMonitorGroups(previous, inputs, config)
		if !found {
			delete(s.publicMonitorCache, key)
			continue
		}
		entry.View, entry.Scope, entry.Revision = view, inputs.scope, s.publicMonitorRevisions[stationID]
		entry.ExpiresAt, entry.LastKnownExpiresAt, entry.LastKnownUntil = time.Time{}, time.Time{}, time.Time{}
		entry.LastKnown = nil
		entry.EstimatedBytes = estimatePublicMonitorBytes(view)
		s.publicMonitorCache[key] = entry
	}
	s.cancelPublicMonitorRefreshesLocked(stationID)
	s.trimPublicMonitorCacheLocked(now)
}

// Requires publicMonitorMu. Canceling does not remove running records: all old
// paging/prefetch must exit before their existing global task capacity is freed.
func (s *Service) cancelPublicMonitorRefreshesLocked(stationID uint) {
	prefix := fmt.Sprintf("%d:", stationID)
	for key, refresh := range s.publicMonitorRefreshes {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if refresh.running {
			if refresh.cancel != nil {
				refresh.cancel()
			}
		} else {
			delete(s.publicMonitorRefreshes, key)
		}
	}
}

// Old v2 full frames prove their own original set against the CURRENT private
// source. This bounded compatibility path recovers peers immediately on upgrade
// or restart, without loosening source/credential isolation or changing history.
func publicMonitorCandidateInputs(row storage.RelayPublicMonitorSnapshot, inputs publicMonitorInputs, config monitorWindowConfig) (publicMonitorInputs, bool) {
	if row.RelayStationID != inputs.station.ID || row.RangeKey != config.key || row.SnapshotVersion != 1 || len(row.SnapshotJSON) == 0 || len(row.SnapshotJSON) > storage.MaxRelayPublicMonitorSnapshotBytes || !publicMonitorStoredSummaryComplete([]byte(row.SnapshotJSON)) {
		return publicMonitorInputs{}, false
	}
	var view PublicGroupMonitor
	if json.Unmarshal([]byte(row.SnapshotJSON), &view) != nil || view.StationID != inputs.station.ID || view.Range != config.key || len(view.Groups) == 0 {
		return publicMonitorInputs{}, false
	}
	candidate := publicMonitorInputs{station: inputs.station, groups: make([]storage.RelayGroup, 0, len(view.Groups))}
	seen := make(map[int64]bool, len(view.Groups))
	for _, group := range view.Groups {
		if group.ExternalID <= 0 || !group.Enabled || seen[group.ExternalID] {
			return publicMonitorInputs{}, false
		}
		seen[group.ExternalID] = true
		candidate.groups = append(candidate.groups, storage.RelayGroup{ExternalID: group.ExternalID, Name: group.Name,
			Description: group.Description, Platform: group.Platform, Status: group.GroupStatus, RateMultiplier: group.RateMultiplier, MonitorEnabled: true})
	}
	candidate.station.Name = view.StationName
	candidate.scope = publicMonitorScope(candidate.station, candidate.groups)
	return candidate, row.ScopeHash == candidate.scope
}

func (s *Service) restoreReconfiguredPublicMonitorSnapshot(ctx context.Context, inputs publicMonitorInputs, config monitorWindowConfig) (PublicGroupMonitor, bool) {
	store, ok := s.publicMonitorSnapshotStore.(publicMonitorSnapshotCandidateStore)
	if !ok {
		return PublicGroupMonitor{}, false
	}
	rows, err := store.PublicMonitorSnapshotCandidates(ctx, inputs.station.ID, config.key, time.Now().UTC())
	if err != nil {
		return PublicGroupMonitor{}, false
	}
	var result PublicGroupMonitor
	found := false
	for _, row := range rows {
		candidate, valid := publicMonitorCandidateInputs(row, inputs, config)
		if !valid || candidate.scope == inputs.scope {
			continue
		}
		previous, valid := decodePersistedPublicMonitorSnapshot(row, candidate, config, time.Now().UTC())
		if !valid {
			continue
		}
		view, valid := reprojectPublicMonitorGroups(previous, inputs, config)
		if !valid {
			continue
		}
		if !found {
			result, found = view, true
		} else {
			result = retainCompletedPublicMonitorGroups(result, view)
		}
	}
	return result, found
}
