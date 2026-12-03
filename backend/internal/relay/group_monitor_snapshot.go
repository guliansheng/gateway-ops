package relay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

const (
	publicMonitorRetainTTL                = 30 * time.Minute
	publicMonitorCacheEntries             = 128
	publicMonitorCacheBytes         int64 = 16 << 20
	publicMonitorRefreshConcurrency       = 2
	publicMonitorRefreshRetry             = 15 * time.Second
	publicMonitorRefreshAhead             = groupMonitorCacheTTL / 2
)

var errMonitorConfigurationChanged = errors.New("monitor configuration changed during collection")

type publicMonitorRefresh struct {
	running     bool
	revision    uint64
	scope       string
	nextAttempt time.Time
}

type publicMonitorInputs struct {
	station storage.RelayStation
	groups  []storage.RelayGroup
	scope   string
}

type publicMonitorSnapshotStore interface {
	LoadPublicMonitorSnapshot(context.Context, uint, string, string, time.Time) (*storage.RelayPublicMonitorSnapshot, error)
	SavePublicMonitorSnapshot(context.Context, storage.RelayPublicMonitorSnapshot) error
	PrunePublicMonitorSnapshots(context.Context, time.Time) error
}

// EnablePublicMonitorSnapshotPersistence opts the production service into the
// durable display-only projection. Tests and lightweight callers stay memory-only.
func (s *Service) EnablePublicMonitorSnapshotPersistence() {
	if s.stations != nil {
		s.publicMonitorSnapshotStore = s.stations
	}
}

func publicMonitorSnapshotCacheKey(stationID uint, rangeKey, scope string) string {
	return fmt.Sprintf("%d:%s:%s", stationID, rangeKey, scope)
}

// The browser needs configuration identity, not the private source-scope hash.
func publicMonitorConfigurationKey(scope string) string {
	token := sha256.Sum256([]byte("public-monitor-configuration-v1:" + scope))
	return fmt.Sprintf("%x", token)
}

func (s *Service) rememberPublicMonitorSnapshotMiss(key string, retryAfter time.Duration) {
	now := time.Now()
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	if s.publicMonitorSnapshotMissUntil == nil {
		s.publicMonitorSnapshotMissUntil = make(map[string]time.Time)
	}
	for candidate, until := range s.publicMonitorSnapshotMissUntil {
		if !now.Before(until) {
			delete(s.publicMonitorSnapshotMissUntil, candidate)
		}
	}
	if len(s.publicMonitorSnapshotMissUntil) >= publicMonitorCacheEntries {
		oldestKey := ""
		var oldest time.Time
		for candidate, until := range s.publicMonitorSnapshotMissUntil {
			if oldestKey == "" || until.Before(oldest) {
				oldestKey, oldest = candidate, until
			}
		}
		delete(s.publicMonitorSnapshotMissUntil, oldestKey)
	}
	s.publicMonitorSnapshotMissUntil[key] = now.Add(retryAfter)
}

func (s *Service) restorePublicMonitorSnapshot(ctx context.Context, inputs publicMonitorInputs, config monitorWindowConfig, revision uint64) (PublicGroupMonitor, bool) {
	store := s.publicMonitorSnapshotStore
	if store == nil || len(inputs.groups) == 0 {
		return PublicGroupMonitor{}, false
	}
	key := publicMonitorSnapshotCacheKey(inputs.station.ID, config.key, inputs.scope)
	s.publicMonitorMu.Lock()
	if until := s.publicMonitorSnapshotMissUntil[key]; time.Now().Before(until) {
		s.publicMonitorMu.Unlock()
		return PublicGroupMonitor{}, false
	}
	s.publicMonitorMu.Unlock()

	resultCh := s.publicMonitorSnapshotFlights.DoChan(key, func() (any, error) {
		// A completed in-memory result may have arrived while another request was
		// reading the database. Never replace it with an older durable copy.
		if current, ok := s.cachedPublicMonitorSnapshot(fmt.Sprintf("%d:%s", inputs.station.ID, config.key), inputs.scope, revision, time.Now()); ok && publicMonitorComplete(current) {
			return current, nil
		}
		workerCtx, done, running := s.beginMonitorBackgroundWork()
		if !running {
			return nil, context.Canceled
		}
		defer done()
		loadCtx, cancel := context.WithTimeout(workerCtx, time.Second)
		defer cancel()
		snapshot, err := store.LoadPublicMonitorSnapshot(loadCtx, inputs.station.ID, config.key, inputs.scope, time.Now().UTC())
		if err != nil || snapshot == nil {
			s.rememberPublicMonitorSnapshotMiss(key, 5*time.Second)
			return nil, err
		}
		view, ok := decodePersistedPublicMonitorSnapshot(*snapshot, inputs, config, time.Now().UTC())
		if !ok {
			s.rememberPublicMonitorSnapshotMiss(key, 30*time.Second)
			return nil, nil
		}
		stale := stalePublicMonitor(view)
		retainedUntil := view.UpdatedAt.Add(publicMonitorRetainTTL)
		cacheKey := fmt.Sprintf("%d:%s", inputs.station.ID, config.key)
		s.publicMonitorMu.Lock()
		defer s.publicMonitorMu.Unlock()
		if s.publicMonitorRevisions[inputs.station.ID] != revision || s.publicMonitorScopes[inputs.station.ID] != inputs.scope {
			return nil, errMonitorConfigurationChanged
		}
		if current, exists := s.publicMonitorCache[cacheKey]; exists && current.Revision == revision && current.Scope == inputs.scope && time.Now().Before(current.RetainUntil) {
			candidate := publicMonitorCacheProjection(current, time.Now())
			// A newer partial attempt is not a replacement for a completed result.
			if publicMonitorHasCompleteData(candidate) && !candidate.UpdatedAt.Before(view.UpdatedAt) {
				return candidate, nil
			}
		}
		known := clonePublicGroupMonitor(view)
		entry := publicMonitorCacheEntry{
			ExpiresAt: view.UpdatedAt, RetainUntil: retainedUntil, Revision: revision, Scope: inputs.scope,
			View: stale, LastKnown: &known, LastKnownUntil: retainedUntil, LastKnownExpiresAt: view.UpdatedAt,
			EstimatedBytes: estimatePublicMonitorBytes(stale) + estimatePublicMonitorBytes(known),
		}
		if s.publicMonitorCache == nil {
			s.publicMonitorCache = make(map[string]publicMonitorCacheEntry)
		}
		s.publicMonitorCache[cacheKey] = entry
		delete(s.publicMonitorSnapshotMissUntil, key)
		s.trimPublicMonitorCacheLocked(time.Now())
		return clonePublicGroupMonitor(stale), nil
	})
	select {
	case <-ctx.Done():
		return PublicGroupMonitor{}, false
	case result := <-resultCh:
		if result.Err != nil || result.Val == nil {
			return PublicGroupMonitor{}, false
		}
		view, ok := result.Val.(PublicGroupMonitor)
		return clonePublicGroupMonitor(view), ok
	}
}

func decodePersistedPublicMonitorSnapshot(snapshot storage.RelayPublicMonitorSnapshot, inputs publicMonitorInputs, config monitorWindowConfig, now time.Time) (PublicGroupMonitor, bool) {
	if snapshot.SnapshotVersion != 1 || snapshot.RelayStationID != inputs.station.ID || snapshot.RangeKey != config.key || snapshot.ScopeHash != inputs.scope || snapshot.SnapshotAt.IsZero() || snapshot.SnapshotAt.After(now) || now.Sub(snapshot.SnapshotAt) > 30*time.Minute || len(snapshot.SnapshotJSON) == 0 || len(snapshot.SnapshotJSON) > storage.MaxRelayPublicMonitorSnapshotBytes {
		return PublicGroupMonitor{}, false
	}
	var view PublicGroupMonitor
	if err := json.Unmarshal([]byte(snapshot.SnapshotJSON), &view); err != nil {
		return PublicGroupMonitor{}, false
	}
	if view.StationID != inputs.station.ID || view.StationName != inputs.station.Name || view.Range != config.key || view.Stale || view.Refreshing || view.UpdatedAt.IsZero() || view.UpdatedAt.After(now) || now.Sub(view.UpdatedAt) > publicMonitorRetainTTL || len(view.Groups) != len(inputs.groups) || !publicMonitorComplete(view) {
		return PublicGroupMonitor{}, false
	}
	if delta := view.UpdatedAt.Sub(snapshot.SnapshotAt); delta > time.Millisecond || delta < -time.Millisecond {
		return PublicGroupMonitor{}, false
	}
	configurationKey := publicMonitorConfigurationKey(inputs.scope)
	if view.ConfigurationKey != "" && view.ConfigurationKey != configurationKey {
		return PublicGroupMonitor{}, false
	}
	for index, configured := range inputs.groups {
		group := view.Groups[index]
		if group.ExternalID != configured.ExternalID || group.Name != configured.Name || group.Description != configured.Description || group.Platform != configured.Platform || group.GroupStatus != configured.Status || group.RateMultiplier != configured.RateMultiplier || group.Enabled != configured.MonitorEnabled || !group.DataComplete {
			return PublicGroupMonitor{}, false
		}
	}
	view.ConfigurationKey = configurationKey
	return clonePublicGroupMonitor(view), true
}

// Scope is a private hash: it never exposes a credential or an upstream URL.
// Include every displayed configuration field, including the order of groups.
func publicMonitorScope(station storage.RelayStation, groups []storage.RelayGroup) string {
	h := sha256.New()
	_ = json.NewEncoder(h).Encode([]string{station.Name, station.BaseURL, station.APIKeyCipher})
	for _, group := range groups {
		if !group.MonitorEnabled {
			continue
		}
		_ = json.NewEncoder(h).Encode(struct {
			ID                                  int64
			Name, Description, Platform, Status string
			Rate                                float64
			Order                               int
		}{group.ExternalID, group.Name, group.Description, group.Platform, group.Status, group.RateMultiplier, group.SortOrder})
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (s *Service) monitorRevision(stationID uint) uint64 {
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	return s.publicMonitorRevisions[stationID]
}

// A local configuration read is deliberately required even on a public cache
// hit. It prevents deleted/disabled groups or a changed source from remaining
// visible during the longer last-known retention period.
func (s *Service) monitorInputs(ctx context.Context, stationID uint) (publicMonitorInputs, uint64, error) {
	before := s.monitorRevision(stationID)
	station, groups, err := s.stations.MonitorInputs(ctx, stationID)
	if err != nil {
		return publicMonitorInputs{}, 0, err
	}
	inputs := publicMonitorInputs{station: *station, groups: groups, scope: publicMonitorScope(*station, groups)}
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	if s.publicMonitorRevisions[stationID] != before {
		return publicMonitorInputs{}, 0, errMonitorConfigurationChanged
	}
	if previous, exists := s.publicMonitorScopes[stationID]; exists && previous != inputs.scope {
		s.invalidatePublicMonitorLocked(stationID)
	}
	if s.publicMonitorScopes == nil {
		s.publicMonitorScopes = make(map[uint]string)
	}
	s.publicMonitorScopes[stationID] = inputs.scope
	return inputs, s.publicMonitorRevisions[stationID], nil
}

// PublicGroupMonitorSnapshotForRange never waits for upstream HTTP. Only local
// configuration and a small owned projection are read on the request path.
func (s *Service) PublicGroupMonitorSnapshotForRange(ctx context.Context, stationID uint, rawRange string) (PublicGroupMonitor, error) {
	config, ok := monitorWindowConfigFor(rawRange)
	if !ok {
		return PublicGroupMonitor{}, fmt.Errorf("unsupported monitor range %q", rawRange)
	}
	inputs, revision, err := s.monitorInputs(ctx, stationID)
	if err != nil {
		return PublicGroupMonitor{}, err
	}
	// An empty monitored set is authoritative local data, not an expired remote
	// snapshot. It needs no upstream refresh, including after a previous TTL.
	if len(inputs.groups) == 0 {
		view := coldPublicMonitor(inputs, config)
		view.Refreshing = false
		view.UpdatedAt = time.Now().UTC()
		if !s.storePublicMonitorRevision(stationID, config.key, view, revision, inputs.scope) {
			return PublicGroupMonitor{}, errMonitorConfigurationChanged
		}
		return view, nil
	}
	cacheKey := fmt.Sprintf("%d:%s", stationID, config.key)
	if view, ok := s.cachedPublicMonitorSnapshot(cacheKey, inputs.scope, revision, time.Now()); ok {
		// Startup prewarming can publish a partial attempt before the first
		// viewer arrives. Prefer a durable completed projection over that attempt.
		if !publicMonitorHasCompleteData(view) {
			if restored, found := s.restorePublicMonitorSnapshot(ctx, inputs, config, revision); found {
				view = restored
			}
		}
		if view.Stale {
			s.queuePublicMonitorRefresh(inputs, config, revision)
		}
		view.Refreshing = s.publicMonitorWorkRunning(inputs, config, revision)
		return view, nil
	}
	if view, ok := s.restorePublicMonitorSnapshot(ctx, inputs, config, revision); ok {
		s.queuePublicMonitorRefresh(inputs, config, revision)
		view.Refreshing = s.publicMonitorWorkRunning(inputs, config, revision)
		return view, nil
	}
	view := coldPublicMonitor(inputs, config)
	s.queuePublicMonitorRefresh(inputs, config, revision)
	view.Refreshing = s.publicMonitorWorkRunning(inputs, config, revision)
	return view, nil
}

func coldPublicMonitor(inputs publicMonitorInputs, config monitorWindowConfig) PublicGroupMonitor {
	view := PublicGroupMonitor{StationID: inputs.station.ID, StationName: inputs.station.Name, Range: config.key, ConfigurationKey: publicMonitorConfigurationKey(inputs.scope), Groups: []PublicGroupMonitorGroup{}, Refreshing: true}
	for _, group := range inputs.groups {
		if !group.MonitorEnabled {
			continue
		}
		item := buildPublicGroupMonitorGroupFromEvents(group, nil, false, time.Time{})
		item.CollectionIssue = "collecting"
		item.CacheSampleStatus = "incomplete"
		item.Buckets = []PublicGroupMonitorBucket{}
		view.Groups = append(view.Groups, item)
		if item.Status == "disabled" {
			view.Summary.Disabled++
		} else {
			view.Summary.Unknown++
		}
	}
	view.Summary.Total = len(view.Groups)
	return view
}

func stalePublicMonitor(view PublicGroupMonitor) PublicGroupMonitor {
	// Stale describes freshness, not whether the last completed collection was
	// internally complete. Keep its original metrics and timestamp visible while
	// a newer projection is collected; callers must label it as historical.
	view = clonePublicGroupMonitor(view)
	view.Stale, view.Refreshing = true, false
	return view
}

func publicMonitorComplete(view PublicGroupMonitor) bool {
	return !view.Stale && publicMonitorHasCompleteData(view)
}

func publicMonitorHasCompleteData(view PublicGroupMonitor) bool {
	for _, group := range view.Groups {
		if !group.DataComplete {
			return false
		}
	}
	return true
}

func (s *Service) cachedPublicMonitorSnapshot(cacheKey, scope string, revision uint64, now time.Time) (PublicGroupMonitor, bool) {
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	entry, ok := s.publicMonitorCache[cacheKey]
	if !ok || entry.Revision != revision || entry.Scope != scope {
		return PublicGroupMonitor{}, false
	}
	if !now.Before(entry.RetainUntil) {
		delete(s.publicMonitorCache, cacheKey)
		return PublicGroupMonitor{}, false
	}
	return publicMonitorCacheProjection(entry, now), true
}

// Called with an owned entry or under publicMonitorMu. The returned projection
// never shares mutable backing storage and always carries this entry's scope.
func publicMonitorCacheProjection(entry publicMonitorCacheEntry, now time.Time) PublicGroupMonitor {
	known := entry.LastKnown != nil && now.Before(entry.LastKnownUntil)
	var view PublicGroupMonitor
	if known && now.Before(entry.LastKnownExpiresAt) {
		view = clonePublicGroupMonitor(*entry.LastKnown)
	} else if now.Before(entry.ExpiresAt) && (publicMonitorComplete(entry.View) || !known) {
		view = clonePublicGroupMonitor(entry.View)
	} else if known {
		view = stalePublicMonitor(*entry.LastKnown)
	} else {
		view = stalePublicMonitor(entry.View)
	}
	view.ConfigurationKey = publicMonitorConfigurationKey(entry.Scope)
	return view
}

// The estimate includes backing arrays, pointer values and strings, with room
// for map/struct overhead. Public projections contain at most the recent 60 calls
// and fixed timeline buckets per group, not the raw usage history.
func estimatePublicMonitorBytes(view PublicGroupMonitor) int64 {
	bytes := int64(256 + len(view.StationName) + len(view.Range))
	for _, group := range view.Groups {
		bytes += int64(512 + len(group.Name) + len(group.Description) + len(group.Platform) + len(group.GroupStatus) + len(group.Status) + len(group.CollectionIssue) + len(group.CacheSampleStatus) + len(group.FailureSummary))
		bytes += int64(len(group.Buckets)) * 128
		for _, call := range group.Calls {
			bytes += int64(96 + len(call.Model))
		}
	}
	return bytes
}

func (s *Service) trimPublicMonitorCacheLocked(now time.Time) {
	var bytes int64
	for key, entry := range s.publicMonitorCache {
		if !now.Before(entry.RetainUntil) {
			delete(s.publicMonitorCache, key)
			continue
		}
		bytes += entry.EstimatedBytes
	}
	for len(s.publicMonitorCache) > publicMonitorCacheEntries || bytes > publicMonitorCacheBytes {
		oldestKey := ""
		var oldest time.Time
		for key, entry := range s.publicMonitorCache {
			if oldestKey == "" || entry.RetainUntil.Before(oldest) {
				oldestKey, oldest = key, entry.RetainUntil
			}
		}
		if oldestKey == "" {
			break
		}
		bytes -= s.publicMonitorCache[oldestKey].EstimatedBytes
		delete(s.publicMonitorCache, oldestKey)
	}
}

// Refresh status comes from active work, not from incomplete data or a retry
// deadline. Historical bootstrap tasks can outlive a public projection refresh.
func (s *Service) publicMonitorWorkRunning(inputs publicMonitorInputs, config monitorWindowConfig, revision uint64) bool {
	cacheKey := fmt.Sprintf("%d:%s:%d:%s", inputs.station.ID, config.key, revision, inputs.scope)
	s.publicMonitorMu.Lock()
	refresh := s.publicMonitorRefreshes[cacheKey]
	running := refresh != nil && refresh.running
	s.publicMonitorMu.Unlock()
	if running {
		return true
	}
	return s.monitorBootstrapRunning(inputs.station, inputs.groups, config)
}

func (s *Service) monitorBootstrapRunning(station storage.RelayStation, groups []storage.RelayGroup, config monitorWindowConfig) bool {
	if s.cipher == nil {
		return false
	}
	key, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return false
	}
	ids := make([]int64, 0, len(groups))
	for _, group := range groups {
		if group.MonitorEnabled {
			ids = append(ids, group.ExternalID)
		}
	}
	s.monitorBootstrapMu.Lock()
	defer s.monitorBootstrapMu.Unlock()
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		job := s.monitorBootstraps[monitorBootstrapKey(station.BaseURL, key, ids, kind, config.key)]
		if job != nil && job.finished.IsZero() {
			return true
		}
	}
	return false
}

// Queue at most two public refreshes, share a station/range/generation task, and
// retain only bounded retry metadata. No unbounded worker or waiting queue exists.
func (s *Service) persistPublicMonitorSnapshot(ctx context.Context, inputs publicMonitorInputs, config monitorWindowConfig, revision uint64, view PublicGroupMonitor) {
	store := s.publicMonitorSnapshotStore
	if store == nil || !publicMonitorComplete(view) || view.StationID != inputs.station.ID || view.Range != config.key || view.UpdatedAt.IsZero() {
		return
	}
	cacheKey := fmt.Sprintf("%d:%s", inputs.station.ID, config.key)
	if cached, ok := s.cachedPublicMonitorSnapshot(cacheKey, inputs.scope, revision, time.Now()); !ok || !publicMonitorComplete(cached) || !cached.UpdatedAt.Equal(view.UpdatedAt) {
		return
	}
	persisted := clonePublicGroupMonitor(view)
	persisted.Stale = false
	persisted.Refreshing = false
	encoded, err := json.Marshal(persisted)
	if err != nil || len(encoded) == 0 || len(encoded) > storage.MaxRelayPublicMonitorSnapshotBytes {
		return
	}
	snapshot := storage.RelayPublicMonitorSnapshot{
		RelayStationID: inputs.station.ID, RangeKey: config.key, ScopeHash: inputs.scope,
		SnapshotVersion: 1, SnapshotJSON: string(encoded), SnapshotAt: view.UpdatedAt.UTC(),
	}
	writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := store.SavePublicMonitorSnapshot(writeCtx, snapshot); err != nil {
		return
	}
	s.publicMonitorSnapshotPruneMu.Lock()
	defer s.publicMonitorSnapshotPruneMu.Unlock()
	if time.Since(s.publicMonitorSnapshotPrunedAt) < time.Hour {
		return
	}
	if err := store.PrunePublicMonitorSnapshots(writeCtx, time.Now().UTC()); err == nil {
		s.publicMonitorSnapshotPrunedAt = time.Now()
	}
}

func (s *Service) queuePublicMonitorRefresh(inputs publicMonitorInputs, config monitorWindowConfig, revision uint64) bool {
	stationID := inputs.station.ID
	cacheKey := fmt.Sprintf("%d:%s:%d:%s", stationID, config.key, revision, inputs.scope)
	now := time.Now()
	s.publicMonitorMu.Lock()
	if s.publicMonitorRevisions[stationID] != revision {
		s.publicMonitorMu.Unlock()
		return false
	}
	if scope, exists := s.publicMonitorScopes[stationID]; exists && scope != inputs.scope {
		s.publicMonitorMu.Unlock()
		return false
	}
	if existing := s.publicMonitorRefreshes[cacheKey]; existing != nil && existing.revision == revision && existing.scope == inputs.scope {
		if existing.running || now.Before(existing.nextAttempt) {
			s.publicMonitorMu.Unlock()
			return false
		}
	}
	active := 0
	for key, refresh := range s.publicMonitorRefreshes {
		if refresh.running {
			active++
		} else if !now.Before(refresh.nextAttempt) {
			delete(s.publicMonitorRefreshes, key)
		}
	}
	if active >= publicMonitorRefreshConcurrency {
		s.publicMonitorMu.Unlock()
		return false
	}
	background, done, ok := s.beginMonitorBackgroundWork()
	if !ok {
		s.publicMonitorMu.Unlock()
		return false
	}
	if s.publicMonitorRefreshes == nil {
		s.publicMonitorRefreshes = make(map[string]*publicMonitorRefresh)
	}
	if len(s.publicMonitorRefreshes) >= publicMonitorCacheEntries {
		for key, refresh := range s.publicMonitorRefreshes {
			if !refresh.running {
				delete(s.publicMonitorRefreshes, key)
				break
			}
		}
	}
	refresh := &publicMonitorRefresh{running: true, revision: revision, scope: inputs.scope}
	s.publicMonitorRefreshes[cacheKey] = refresh
	s.publicMonitorMu.Unlock()
	go func() {
		defer done()
		view, err := s.loadPublicGroupMonitor(background, stationID, config, revision, &inputs, true)
		retry := publicMonitorRefreshRetry
		if err == nil && publicMonitorComplete(view) {
			s.persistPublicMonitorSnapshot(background, inputs, config, revision, view)
			retry = publicMonitorRefreshAhead
		}
		s.publicMonitorMu.Lock()
		if s.publicMonitorRefreshes[cacheKey] == refresh {
			refresh.running = false
			refresh.nextAttempt = time.Now().Add(retry)
		}
		s.publicMonitorMu.Unlock()
	}()
	return true
}

// Refresh a complete view before its 15s TTL ends. The existing snapshot remains
// readable while that work runs; an incomplete view keeps the normal retry delay.
func (s *Service) publicMonitorNeedsWarmup(cacheKey, scope string, revision uint64, now time.Time) bool {
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	entry, exists := s.publicMonitorCache[cacheKey]
	return !exists || entry.Revision != revision || entry.Scope != scope ||
		!publicMonitorComplete(entry.View) || !now.Add(publicMonitorRefreshAhead).Before(entry.ExpiresAt)
}

// Warm only the default 90m range. Use keyset rotation so a busy station cannot
// starve later stations when the two refresh slots are occupied.
func (s *Service) WarmPublicMonitors(ctx context.Context) (int, error) {
	if s.stations == nil {
		return 0, nil
	}
	s.monitorWarmMu.Lock()
	defer s.monitorWarmMu.Unlock()
	ids, err := s.stations.MonitorStationIDs(ctx, s.monitorWarmCursor, 64)
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 && s.monitorWarmCursor != 0 {
		s.monitorWarmCursor = 0
		ids, err = s.stations.MonitorStationIDs(ctx, 0, 64)
		if err != nil {
			return 0, err
		}
	}
	config, _ := monitorWindowConfigFor(publicMonitorDefaultRange)
	queued := 0
	for _, stationID := range ids {
		if err := ctx.Err(); err != nil {
			return queued, err
		}
		inputs, revision, err := s.monitorInputs(ctx, stationID)
		if err != nil {
			return queued, err
		}
		cacheKey := fmt.Sprintf("%d:%s", stationID, config.key)
		if !s.publicMonitorNeedsWarmup(cacheKey, inputs.scope, revision, time.Now()) {
			s.monitorWarmCursor = stationID
			continue
		}
		if s.queuePublicMonitorRefresh(inputs, config, revision) {
			queued++
		}
		s.publicMonitorMu.Lock()
		active := 0
		for _, refresh := range s.publicMonitorRefreshes {
			if refresh.running {
				active++
			}
		}
		s.publicMonitorMu.Unlock()
		s.monitorWarmCursor = stationID
		if active >= publicMonitorRefreshConcurrency {
			break
		}
	}
	return queued, nil
}

// All monitor-owned goroutines (including bootstrap and singleflight work) use
// this service lifecycle, not a caller HTTP context. Stop excludes new Add calls
// under the same lock before canceling and joining the existing workers.
func (s *Service) beginMonitorBackgroundWork() (context.Context, func(), bool) {
	s.monitorBackgroundMu.Lock()
	defer s.monitorBackgroundMu.Unlock()
	if s.monitorBackgroundStopped {
		return nil, nil, false
	}
	if s.monitorBackgroundContext == nil {
		s.monitorBackgroundContext, s.monitorBackgroundCancel = context.WithCancel(context.Background())
	}
	s.monitorBackgroundWorkers.Add(1)
	return s.monitorBackgroundContext, s.monitorBackgroundWorkers.Done, true
}

func (s *Service) StopMonitorBackgroundWork() {
	s.monitorBackgroundMu.Lock()
	s.monitorBackgroundStopped = true
	if s.monitorBackgroundCancel != nil {
		s.monitorBackgroundCancel()
	}
	s.monitorBackgroundMu.Unlock()
	s.monitorBackgroundWorkers.Wait()
}
