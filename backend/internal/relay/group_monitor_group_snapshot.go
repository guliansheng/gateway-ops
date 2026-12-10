package relay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// Legacy per-group rows included the entire monitor set. New rows isolate the
// source/credential and this group only, so unrelated opt-in changes cannot erase
// its completed history. Whole-station summaries still require the exact set.
func publicMonitorGroupScope(scope string, id int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("public-monitor-group-v1:%s:%d", scope, id)))
	return fmt.Sprintf("%x", sum)
}

type persistedPublicMonitorGroup struct {
	StationID        uint                    `json:"station_id"`
	Range            string                  `json:"range"`
	ConfigurationKey string                  `json:"configuration_key"`
	CollectedAt      time.Time               `json:"collected_at"`
	Group            PublicGroupMonitorGroup `json:"group"`
}

func (s *Service) persistPublicMonitorGroups(ctx context.Context, inputs publicMonitorInputs, config monitorWindowConfig, revision uint64, view PublicGroupMonitor) {
	s.publicMonitorConfigMu.RLock()
	defer s.publicMonitorConfigMu.RUnlock()
	store := s.publicMonitorSnapshotStore
	if store == nil || view.UpdatedAt.IsZero() {
		return
	}
	s.publicMonitorMu.Lock()
	current := s.publicMonitorRevisions[inputs.station.ID] == revision && s.publicMonitorScopes[inputs.station.ID] == inputs.scope
	s.publicMonitorMu.Unlock()
	if !current {
		return
	}
	configured := make(map[int64]bool, len(inputs.groups))
	for _, group := range inputs.groups {
		configured[group.ExternalID] = group.MonitorEnabled
	}
	writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for _, group := range view.Groups {
		if !configured[group.ExternalID] || !group.DataComplete || group.Stale || group.UpdatedAt.IsZero() {
			continue
		}
		collectedAt := group.collectedAt
		if collectedAt.IsZero() {
			collectedAt = view.UpdatedAt
		}
		scope := publicMonitorGroupScope(publicMonitorSourceScope(inputs.station), group.ExternalID)
		payload := persistedPublicMonitorGroup{inputs.station.ID, config.key, publicMonitorConfigurationKey(scope), collectedAt, group}
		encoded, err := json.Marshal(payload)
		if err != nil || len(encoded) > storage.MaxRelayPublicMonitorSnapshotBytes {
			continue
		}
		_ = store.SavePublicMonitorSnapshot(writeCtx, storage.RelayPublicMonitorSnapshot{
			RelayStationID: inputs.station.ID, RangeKey: config.key, ScopeHash: scope,
			SnapshotVersion: 1, SnapshotAt: collectedAt.UTC(), SnapshotJSON: string(encoded),
		})
	}
	s.prunePublicMonitorSnapshots(writeCtx)
}

func (s *Service) restorePublicMonitorGroups(ctx context.Context, inputs publicMonitorInputs, config monitorWindowConfig) (PublicGroupMonitor, bool) {
	view := coldPublicMonitor(inputs, config)
	found := false
	for i, configured := range inputs.groups {
		scope := publicMonitorGroupScope(publicMonitorSourceScope(inputs.station), configured.ExternalID)
		configurationKey := publicMonitorConfigurationKey(scope)
		row, err := s.publicMonitorSnapshotStore.LoadPublicMonitorSnapshot(ctx, inputs.station.ID, config.key, scope, time.Now().UTC())
		if err == nil && row == nil {
			// One exact-set compatibility lookup; never widen an old row's identity.
			scope = publicMonitorGroupScope(inputs.scope, configured.ExternalID)
			configurationKey = publicMonitorConfigurationKey(inputs.scope)
			row, err = s.publicMonitorSnapshotStore.LoadPublicMonitorSnapshot(ctx, inputs.station.ID, config.key, scope, time.Now().UTC())
		}
		if err != nil || row == nil {
			continue
		}
		var payload persistedPublicMonitorGroup
		now := time.Now().UTC()
		if row.ScopeHash != scope || row.RelayStationID != inputs.station.ID || row.RangeKey != config.key || row.SnapshotVersion != 1 || row.SnapshotAt.IsZero() || row.SnapshotAt.After(now) || len(row.SnapshotJSON) == 0 || len(row.SnapshotJSON) > storage.MaxRelayPublicMonitorSnapshotBytes || json.Unmarshal([]byte(row.SnapshotJSON), &payload) != nil {
			continue
		}
		group := payload.Group
		if payload.StationID != inputs.station.ID || payload.Range != config.key || payload.ConfigurationKey != configurationKey || payload.CollectedAt.IsZero() || payload.CollectedAt.After(now) || !monitorSnapshotTimesMatch(payload.CollectedAt, row.SnapshotAt) || group.ExternalID != configured.ExternalID || !group.DataComplete || group.Stale || group.UpdatedAt.IsZero() || group.UpdatedAt.After(payload.CollectedAt) || !monitorGroupBucketsComplete(group) {
			continue
		}
		group.Stale, group.collectedAt = true, payload.CollectedAt
		view.Groups[i] = group
		if view.UpdatedAt.IsZero() || payload.CollectedAt.Before(view.UpdatedAt) {
			view.UpdatedAt = payload.CollectedAt
		}
		found = true
	}
	if !found {
		return PublicGroupMonitor{}, false
	}
	// Independent group completions do not establish a coherent station frame.
	// Keep each real group as-of, but never publish a synthesized normal summary.
	view.Stale, view.Refreshing = true, false
	setPublicMonitorSummary(&view, false)
	return projectPublicMonitorMetadata(view, inputs)
}

type publicMonitorSnapshotCandidateStore interface {
	PublicMonitorSnapshotCandidates(context.Context, uint, string, time.Time) ([]storage.RelayPublicMonitorSnapshot, error)
}

func (s *Service) restoreLegacyPublicMonitorSnapshot(ctx context.Context, inputs publicMonitorInputs, config monitorWindowConfig) (PublicGroupMonitor, bool) {
	store, ok := s.publicMonitorSnapshotStore.(publicMonitorSnapshotCandidateStore)
	if !ok {
		return PublicGroupMonitor{}, false
	}
	rows, err := store.PublicMonitorSnapshotCandidates(ctx, inputs.station.ID, config.key, time.Now().UTC())
	if err != nil {
		return PublicGroupMonitor{}, false
	}
	configured := make(map[int64]storage.RelayGroup, len(inputs.groups))
	for _, group := range inputs.groups {
		configured[group.ExternalID] = group
	}
	for _, row := range rows {
		if !publicMonitorStoredSummaryComplete([]byte(row.SnapshotJSON)) {
			continue
		}
		var view PublicGroupMonitor
		if json.Unmarshal([]byte(row.SnapshotJSON), &view) != nil || len(view.Groups) != len(inputs.groups) || view.StationID != inputs.station.ID || view.Range != config.key {
			continue
		}
		legacyGroups := make([]storage.RelayGroup, 0, len(view.Groups))
		ids := make(map[int64]bool, len(view.Groups))
		valid := true
		for _, group := range view.Groups {
			local, exists := configured[group.ExternalID]
			if !exists || ids[group.ExternalID] || !group.Enabled {
				valid = false
				break
			}
			ids[group.ExternalID] = true
			local.Name, local.Description, local.Platform, local.Status = group.Name, group.Description, group.Platform, group.GroupStatus
			local.RateMultiplier = group.RateMultiplier
			legacyGroups = append(legacyGroups, local)
		}
		if !valid {
			continue
		}
		legacyStation := inputs.station
		legacyStation.Name = view.StationName
		if row.ScopeHash != legacyPublicMonitorScope(legacyStation, legacyGroups) {
			continue
		}
		if view.ConfigurationKey != "" && view.ConfigurationKey != publicMonitorConfigurationKey(row.ScopeHash) {
			continue
		}
		// After verification, decode through the normal size/time/completeness gates.
		view.ConfigurationKey = publicMonitorConfigurationKey(inputs.scope)
		view.SummaryComplete = true // Only legacy records omitting the flag reach here.
		view.LastCompleteSummary = nil
		encoded, err := json.Marshal(view)
		if err != nil {
			continue
		}
		row.ScopeHash, row.SnapshotJSON = inputs.scope, string(encoded)
		if restored, valid := decodePersistedPublicMonitorSnapshot(row, inputs, config, time.Now().UTC()); valid {
			return restored, true
		}
	}
	return PublicGroupMonitor{}, false
}

func publicMonitorHasNewerGroups(view, previous PublicGroupMonitor) bool {
	known := make(map[int64]time.Time, len(previous.Groups))
	for _, group := range previous.Groups {
		if group.DataComplete {
			known[group.ExternalID] = monitorGroupCollectionTime(group, previous.UpdatedAt)
		}
	}
	for _, group := range view.Groups {
		if group.DataComplete && monitorGroupCollectionTime(group, view.UpdatedAt).After(known[group.ExternalID]) {
			return true
		}
	}
	return false
}

// Keep completed group metrics until a newer completed result replaces them.
// Never mutate private event windows; mixed frames have unknown summary.
func retainCompletedPublicMonitorGroups(view, previous PublicGroupMonitor) PublicGroupMonitor {
	known := make(map[int64]PublicGroupMonitorGroup, len(previous.Groups))
	for _, group := range previous.Groups {
		if group.DataComplete {
			known[group.ExternalID] = group
		}
	}
	mixed := false
	for i, group := range view.Groups {
		old, found := known[group.ExternalID]
		if !found || (group.DataComplete && !monitorGroupCollectionTime(old, previous.UpdatedAt).After(monitorGroupCollectionTime(group, view.UpdatedAt))) {
			continue
		}
		// Keep current local presentation while retaining the actual completed
		// metrics. This also rejects an older successful collection racing a newer one.
		old.Name, old.Description, old.Platform = group.Name, group.Description, group.Platform
		old.GroupStatus, old.RateMultiplier, old.Enabled = group.GroupStatus, group.RateMultiplier, group.Enabled
		old.Stale = true
		view.Groups[i] = old
		mixed = true
	}
	if mixed {
		view.Stale = true
		// There is no new complete station timestamp; retain the original frame time.
		view.UpdatedAt = previous.UpdatedAt
		setPublicMonitorSummary(&view, false)
	}
	return retainPublicMonitorSummary(view, previous)
}
