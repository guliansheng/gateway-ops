package relay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

const (
	// Keep stale complete public data in memory for the same bounded horizon as
	// durable snapshots. Freshness still expires after groupMonitorCacheTTL.
	publicMonitorRetainTTL                = 30 * 24 * time.Hour
	publicMonitorCacheEntries             = 128
	publicMonitorCacheBytes         int64 = 16 << 20
	publicMonitorRefreshConcurrency       = 2
	publicMonitorRefreshRetry             = 15 * time.Second
	publicMonitorRefreshAhead             = groupMonitorCacheTTL / 2
	publicMonitorYesterdayRefresh         = 30 * time.Minute
	publicMonitorActiveFor                = 2 * time.Minute
)

// Long windows often take most of their bounded collection budget. Re-reading
// from page one immediately after such a scan can monopolize both background
// slots. Keep 90m's responsive cadence, but let other windows cool down by at
// least the time their last full attempt actually took. Yesterday is closed and
// fixed to a local calendar date, so it only needs a bounded late-arrival check.
func publicMonitorRefreshDelay(rangeKey string, elapsed time.Duration) time.Duration {
	if rangeKey == publicMonitorDefaultRange {
		return publicMonitorRefreshAhead
	}
	if rangeKey == "yesterday" && elapsed < publicMonitorYesterdayRefresh {
		return publicMonitorYesterdayRefresh
	}
	if elapsed < publicMonitorRefreshRetry {
		return publicMonitorRefreshRetry
	}
	return elapsed
}

func publicMonitorRefreshDelayForWindow(rangeKey string, elapsed time.Duration, scanned monitorWindowConfig, now time.Time, complete bool) time.Duration {
	if rangeKey == "yesterday" && !scanned.calendarStart.IsZero() {
		current := monitorWindowConfigAt(now, monitorWindowConfig{key: "yesterday"})
		if !current.calendarStart.Equal(scanned.calendarStart) {
			// A scan crossing local midnight completed the prior day's fixed
			// window. Do not apply its late-arrival cooldown to the new day.
			return publicMonitorRefreshRetry
		}
		if !complete {
			// A fixed-day window can still need many bounded recovery rounds. The
			// late-arrival interval is only for a successfully covered day; using it
			// after pagination/timeout would strand rotating group recovery for 30m.
			return max(publicMonitorRefreshRetry, elapsed)
		}
	}
	return publicMonitorRefreshDelay(rangeKey, elapsed)
}

var errMonitorConfigurationChanged = errors.New("monitor configuration changed during collection")

type publicMonitorRefresh struct {
	running     bool
	stationID   uint
	revision    uint64
	scope       string
	nextAttempt time.Time
	cancel      context.CancelFunc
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
		s.monitorStatisticsStore = s.stations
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
		var view PublicGroupMonitor
		var ok bool
		if err == nil && snapshot != nil {
			view, ok = decodePersistedPublicMonitorSnapshot(*snapshot, inputs, config, time.Now().UTC())
		}
		if err == nil && !ok && s.monitorStatisticsStore == nil {
			// Legacy complete frames predate the model-unavailable 404 exclusion.
			// In durable-statistics mode they cannot be safely reclassified from
			// aggregate display data, so do not promote them as current history.
			view, ok = s.restoreLegacyPublicMonitorSnapshot(loadCtx, inputs, config)
		}
		if err == nil && !ok && s.monitorStatisticsStore == nil {
			view, ok = s.restoreReconfiguredPublicMonitorSnapshot(loadCtx, inputs, config)
		}
		if err == nil {
			if groups, found := s.restorePublicMonitorGroups(loadCtx, inputs, config); found {
				if !ok {
					view, ok = groups, true
				} else if publicMonitorHasNewerGroups(groups, view) {
					view = retainCompletedPublicMonitorGroups(groups, view)
				}
			}
		}
		if err != nil || !ok {
			s.rememberPublicMonitorSnapshotMiss(key, 5*time.Second)
			return nil, err
		}
		retainedUntil := time.Now().Add(publicMonitorRetainTTL)
		cacheKey := fmt.Sprintf("%d:%s", inputs.station.ID, config.key)
		s.publicMonitorMu.Lock()
		defer s.publicMonitorMu.Unlock()
		if s.publicMonitorRevisions[inputs.station.ID] != revision || s.publicMonitorScopes[inputs.station.ID] != inputs.scope {
			return nil, errMonitorConfigurationChanged
		}
		if current, exists := s.publicMonitorCache[cacheKey]; exists && current.Revision == revision && current.Scope == inputs.scope && time.Now().Before(current.RetainUntil) {
			candidate := publicMonitorCacheProjection(current, time.Now())
			// A newer partial attempt is not a replacement for a completed result.
			if publicMonitorHasCompleteData(candidate) && !candidate.UpdatedAt.Before(view.UpdatedAt) && !publicMonitorHasNewerGroups(view, candidate) {
				return candidate, nil
			}
			view = retainCompletedPublicMonitorGroups(view, candidate)
		}
		stale := stalePublicMonitor(view)
		known := clonePublicGroupMonitor(view)
		entry := publicMonitorCacheEntry{
			ExpiresAt: view.UpdatedAt, RetainUntil: retainedUntil, Revision: revision, Scope: inputs.scope,
			View: stale, EstimatedBytes: estimatePublicMonitorBytes(stale),
		}
		if publicMonitorHasCompleteData(known) {
			entry.LastKnown, entry.LastKnownUntil, entry.LastKnownExpiresAt = &known, retainedUntil, view.UpdatedAt
			entry.EstimatedBytes += estimatePublicMonitorBytes(known)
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
	if snapshot.SnapshotVersion != 1 || snapshot.RelayStationID != inputs.station.ID || snapshot.RangeKey != config.key || snapshot.ScopeHash != inputs.scope || snapshot.SnapshotAt.IsZero() || snapshot.SnapshotAt.After(now) || len(snapshot.SnapshotJSON) == 0 || len(snapshot.SnapshotJSON) > storage.MaxRelayPublicMonitorSnapshotBytes || !publicMonitorStoredSummaryComplete([]byte(snapshot.SnapshotJSON)) {
		return PublicGroupMonitor{}, false
	}
	var view PublicGroupMonitor
	if err := json.Unmarshal([]byte(snapshot.SnapshotJSON), &view); err != nil {
		return PublicGroupMonitor{}, false
	}
	if view.StationID != inputs.station.ID || view.Range != config.key || view.Stale || view.Refreshing || view.UpdatedAt.IsZero() || view.UpdatedAt.After(now) || len(view.Groups) != len(inputs.groups) || !publicMonitorHasCoherentGroups(view) || !monitorSnapshotTimesMatch(view.UpdatedAt, snapshot.SnapshotAt) {
		return PublicGroupMonitor{}, false
	}
	for i := range view.Groups {
		if view.Groups[i].UpdatedAt.After(view.UpdatedAt) || view.Groups[i].Stale {
			return PublicGroupMonitor{}, false
		}
		view.Groups[i].collectedAt = view.UpdatedAt
	}
	configurationKey := publicMonitorConfigurationKey(inputs.scope)
	if view.ConfigurationKey != "" && view.ConfigurationKey != configurationKey {
		return PublicGroupMonitor{}, false
	}
	view.SummaryComplete = true    // v1 complete rows predate the explicit flag.
	view.LastCompleteSummary = nil // Recompute from the validated completed frame only.
	return projectPublicMonitorMetadata(view, inputs)
}

// Scope identifies metrics, not their presentation. Exact source, credential,
// station and monitored group set remain isolated; renames/rates/order are safe
// to project onto the original metrics without pretending they were recollected.
func publicMonitorScope(station storage.RelayStation, groups []storage.RelayGroup) string {
	h := sha256.New()
	_ = json.NewEncoder(h).Encode([]any{"public-monitor-data-v4", station.ID, station.BaseURL, station.APIKeyCipher})
	ids := make([]int64, 0, len(groups))
	for _, group := range groups {
		if group.MonitorEnabled {
			ids = append(ids, group.ExternalID)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	_ = json.NewEncoder(h).Encode(ids)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Legacy rows can be recovered only by reconstituting their exact old scope
// using their own display metadata and the CURRENT private source/credential.
// A payload from another source cannot manufacture the required old hash.
func legacyPublicMonitorScope(station storage.RelayStation, groups []storage.RelayGroup) string {
	h := sha256.New()
	_ = json.NewEncoder(h).Encode([]string{station.Name, station.BaseURL, station.APIKeyCipher})
	for _, group := range groups {
		if group.MonitorEnabled {
			_ = json.NewEncoder(h).Encode(struct {
				ID                                  int64
				Name, Description, Platform, Status string
				Rate                                float64
				Order                               int
			}{group.ExternalID, group.Name, group.Description, group.Platform, group.Status, group.RateMultiplier, group.SortOrder})
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func projectPublicMonitorMetadata(view PublicGroupMonitor, inputs publicMonitorInputs) (PublicGroupMonitor, bool) {
	view = clonePublicGroupMonitor(view)
	// Older persisted projections used a recent-call cache rate when it exceeded
	// the selected-window rate. Their full-window token totals are still stored,
	// so normalize both group cards and any summary derived from this frame.
	for i := range view.Groups {
		normalizePublicMonitorCacheRate(&view.Groups[i])
	}
	byID := make(map[int64]PublicGroupMonitorGroup, len(view.Groups))
	for _, group := range view.Groups {
		if _, duplicate := byID[group.ExternalID]; duplicate {
			return PublicGroupMonitor{}, false
		}
		byID[group.ExternalID] = group
	}
	groups := make([]PublicGroupMonitorGroup, 0, len(inputs.groups))
	changed := view.StationName != inputs.station.Name
	for _, configured := range inputs.groups {
		if !configured.MonitorEnabled {
			continue
		}
		group, found := byID[configured.ExternalID]
		if !found {
			return PublicGroupMonitor{}, false
		}
		if !group.Enabled {
			return PublicGroupMonitor{}, false
		}
		changed = changed || group.Name != configured.Name || group.Description != configured.Description || group.Platform != configured.Platform || group.GroupStatus != configured.Status || group.RateMultiplier != configured.RateMultiplier
		group.Name, group.Description, group.Platform = configured.Name, configured.Description, configured.Platform
		group.GroupStatus, group.RateMultiplier, group.Enabled = configured.Status, configured.RateMultiplier, configured.MonitorEnabled
		// Recompute only the display status affected by active/disabled metadata.
		events := make([]monitorEvent, len(group.Calls))
		for i, call := range group.Calls {
			events[i].success = call.Success
		}
		group.Status = classifyGroupMonitor(configured.Status, group.DataComplete, events)
		groups = append(groups, group)
	}
	if len(groups) != len(byID) {
		return PublicGroupMonitor{}, false
	}
	view.StationName, view.ConfigurationKey, view.Groups = inputs.station.Name, publicMonitorConfigurationKey(inputs.scope), groups
	if changed {
		view = stalePublicMonitor(view)
	}
	setPublicMonitorSummary(&view, view.SummaryComplete)
	return view, true
}

func normalizePublicMonitorCacheRate(group *PublicGroupMonitorGroup) {
	if group == nil {
		return
	}
	group.CacheRatePromptTokens, group.CacheRateReadTokens = group.CachePromptTokens, group.CacheReadTokens
	if group.CacheSampleStatus != cacheSampleStatusReady || group.CachePromptTokens <= 0 || group.CacheReadTokens < 0 || group.CacheReadTokens > group.CachePromptTokens {
		group.CacheRate = nil
		return
	}
	rate := float64(group.CacheReadTokens) / float64(group.CachePromptTokens)
	group.CacheRate = &rate
}

func setPublicMonitorSummary(view *PublicGroupMonitor, complete bool) {
	view.SummaryComplete = complete
	view.Summary = PublicGroupMonitorSummary{Total: len(view.Groups)}
	for _, group := range view.Groups {
		status := group.Status
		if !complete {
			status = "unknown"
		}
		switch status {
		case "available":
			view.Summary.Available++
		case "degraded":
			view.Summary.Degraded++
		case "unavailable":
			view.Summary.Unavailable++
		case "idle":
			view.Summary.Idle++
		case "disabled":
			view.Summary.Disabled++
		default:
			view.Summary.Unknown++
		}
	}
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
	s.publicMonitorConfigMu.RLock()
	defer s.publicMonitorConfigMu.RUnlock()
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
	s.observePublicMonitorInputsLocked(inputs)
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
	s.rememberPublicMonitorVisit(stationID, config.key, time.Now())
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
		if projected, valid := projectPublicMonitorMetadata(view, inputs); valid {
			view = projected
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
	for i := range view.Groups {
		view.Groups[i].Stale = view.Groups[i].DataComplete
	}
	return view
}

func publicMonitorComplete(view PublicGroupMonitor) bool {
	return !view.Stale && publicMonitorHasCompleteData(view)
}

func publicMonitorHasCompleteData(view PublicGroupMonitor) bool {
	return (len(view.Groups) == 0 || view.SummaryComplete) && publicMonitorHasCoherentGroups(view)
}

// Complete historical frames remain usable for display, but independently
// completed groups cannot establish a common summary simply by sharing a cutoff.
func publicMonitorHasCoherentGroups(view PublicGroupMonitor) bool {
	var asOf, collectedAt time.Time
	for _, group := range view.Groups {
		if !group.DataComplete || group.UpdatedAt.IsZero() || !monitorGroupBucketsComplete(group) {
			return false
		}
		if !asOf.IsZero() && !asOf.Equal(group.UpdatedAt) {
			return false
		}
		capture := monitorGroupCollectionTime(group, view.UpdatedAt)
		if capture.IsZero() || (!collectedAt.IsZero() && !capture.Equal(collectedAt)) {
			return false
		}
		asOf, collectedAt = group.UpdatedAt, capture
	}
	return true
}

func monitorGroupCollectionTime(group PublicGroupMonitorGroup, frame time.Time) time.Time {
	if !group.collectedAt.IsZero() {
		return group.collectedAt
	}
	return frame
}

func monitorSnapshotTimesMatch(left, right time.Time) bool {
	// PostgreSQL stores microseconds; the JSON projection retains nanoseconds.
	delta := left.Sub(right)
	return delta <= time.Millisecond && delta >= -time.Millisecond
}

func monitorGroupBucketsComplete(group PublicGroupMonitorGroup) bool {
	for _, bucket := range group.Buckets {
		if !bucket.DataComplete {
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
	view := publicMonitorCacheProjection(entry, now)
	if !publicMonitorViewMatchesCurrentCalendar(view, now) {
		view = stalePublicMonitor(view)
	}
	return view, true
}

// Called with an owned entry or under publicMonitorMu. The returned projection
// never shares mutable backing storage and always carries this entry's scope.
func publicMonitorCacheProjection(entry publicMonitorCacheEntry, now time.Time) PublicGroupMonitor {
	known := entry.LastKnown != nil && now.Before(entry.LastKnownUntil)
	var view PublicGroupMonitor
	if known && publicMonitorHasNewerGroups(entry.View, *entry.LastKnown) {
		view = clonePublicGroupMonitor(entry.View)
		if !now.Before(entry.ExpiresAt) {
			view = stalePublicMonitor(view)
		}
	} else if known && now.Before(entry.LastKnownExpiresAt) {
		view = clonePublicGroupMonitor(*entry.LastKnown)
	} else if now.Before(entry.ExpiresAt) && (publicMonitorComplete(entry.View) || !known) {
		view = clonePublicGroupMonitor(entry.View)
	} else if known {
		view = stalePublicMonitor(*entry.LastKnown)
	} else {
		view = stalePublicMonitor(entry.View)
	}
	view.ConfigurationKey = publicMonitorConfigurationKey(entry.Scope)
	if known {
		view = retainPublicMonitorSummary(view, *entry.LastKnown)
	}
	return view
}

// The estimate includes backing arrays, pointer values and strings, with room
// for map/struct overhead. Public projections contain at most the recent 60 calls
// and fixed timeline buckets per group, not the raw usage history.
func estimatePublicMonitorBytes(view PublicGroupMonitor) int64 {
	bytes := int64(256 + len(view.StationName) + len(view.Range))
	if view.LastCompleteSummary != nil {
		bytes += int64(256 + len(view.LastCompleteSummary.ConfigurationKey) + len(view.LastCompleteSummary.Range) + 8*len(view.LastCompleteSummary.GroupIDs))
	}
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
	s.publicMonitorConfigMu.RLock()
	defer s.publicMonitorConfigMu.RUnlock()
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
	s.prunePublicMonitorSnapshots(writeCtx)
}

func (s *Service) prunePublicMonitorSnapshots(ctx context.Context) {
	s.publicMonitorSnapshotPruneMu.Lock()
	defer s.publicMonitorSnapshotPruneMu.Unlock()
	if time.Since(s.publicMonitorSnapshotPrunedAt) < time.Hour {
		return
	}
	if err := s.publicMonitorSnapshotStore.PrunePublicMonitorSnapshots(ctx, time.Now().UTC()); err == nil {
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
			// Statistics gaps are shared by range, so keep one collector per station.
			if s.monitorStatisticsStore != nil && refresh.stationID == stationID {
				s.publicMonitorMu.Unlock()
				return false
			}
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
	background, cancel := context.WithCancel(background)
	refresh := &publicMonitorRefresh{running: true, stationID: stationID, revision: revision, scope: inputs.scope, cancel: cancel}
	s.publicMonitorRefreshes[cacheKey] = refresh
	s.publicMonitorMu.Unlock()
	go func() {
		defer done()
		defer cancel()
		started := time.Now()
		if config.key == publicMonitorDefaultRange {
			s.publishMonitorStatisticsRanges(background, inputs, revision, config.key, started.UTC())
		}
		view, err := s.loadPublicGroupMonitor(background, stationID, config, revision, &inputs, true)
		if config.key == publicMonitorDefaultRange {
			s.publishMonitorStatisticsRanges(background, inputs, revision, config.key, time.Now().UTC())
		}
		// An incomplete scan must retry in a bounded cadence so rotating recovery
		// can make progress; do not apply the long yesterday late-arrival interval
		// until a complete fixed-day frame exists.
		elapsed := time.Since(started)
		complete := err == nil && publicMonitorComplete(view)
		retry := publicMonitorRefreshRetry
		if config.key != publicMonitorDefaultRange {
			retry = publicMonitorRefreshDelayForWindow(config.key, elapsed, config, time.Now(), complete)
		}
		if err == nil {
			if complete {
				s.persistPublicMonitorSnapshot(background, inputs, config, revision, view)
				if config.key == publicMonitorDefaultRange {
					retry = publicMonitorRefreshAhead
				}
			}
			s.persistPublicMonitorGroups(background, inputs, config, revision, view)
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

// Visits control extra prewarming only, never the retention of completed data.
// A range opened once must not consume paging quota forever after its viewer
// leaves. The default 90m range remains proactively warm without a viewer.
func (s *Service) rememberPublicMonitorVisit(stationID uint, rangeKey string, now time.Time) {
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	if s.publicMonitorVisited == nil {
		s.publicMonitorVisited = make(map[string]time.Time)
	}
	for key, at := range s.publicMonitorVisited {
		if !now.Before(at.Add(publicMonitorActiveFor)) {
			delete(s.publicMonitorVisited, key)
		}
	}
	key := fmt.Sprintf("%d:%s", stationID, rangeKey)
	if _, exists := s.publicMonitorVisited[key]; !exists && len(s.publicMonitorVisited) >= publicMonitorCacheEntries {
		oldestKey := ""
		var oldest time.Time
		for candidate, at := range s.publicMonitorVisited {
			if oldestKey == "" || at.Before(oldest) {
				oldestKey, oldest = candidate, at
			}
		}
		delete(s.publicMonitorVisited, oldestKey)
	}
	s.publicMonitorVisited[key] = now
}

// publicMonitorWarmRangesLocked requires publicMonitorMu. Expiration changes
// scheduling only: no memory projection, durable history or watermark is erased.
func (s *Service) publicMonitorWarmRangesLocked(stationID uint, now time.Time) []string {
	if s.monitorStatisticsStore != nil {
		// Durable collection continues without a viewer. Reuse the existing two
		// projection workers and source-wide pacing for the supported range turns.
		return []string{publicMonitorDefaultRange, "yesterday", "24h"}
	}
	ranges := []string{publicMonitorDefaultRange}
	for _, rangeKey := range []string{"yesterday", "24h"} {
		key := fmt.Sprintf("%d:%s", stationID, rangeKey)
		if at, exists := s.publicMonitorVisited[key]; exists {
			if !now.Before(at.Add(publicMonitorActiveFor)) {
				delete(s.publicMonitorVisited, key)
			} else {
				ranges = append(ranges, rangeKey)
			}
		}
	}
	return ranges
}

// Warm 90m and recently viewed ranges in per-station round-robin order. Keep
// keyset station rotation and the existing global two-task/six-request limits.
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
	queued := 0
	for _, stationID := range ids {
		if err := ctx.Err(); err != nil {
			return queued, err
		}
		inputs, revision, err := s.monitorInputs(ctx, stationID)
		if err != nil {
			return queued, err
		}
		s.publicMonitorMu.Lock()
		ranges := s.publicMonitorWarmRangesLocked(stationID, time.Now())
		if s.publicMonitorWarmRanges == nil {
			s.publicMonitorWarmRanges = make(map[uint]int)
		}
		start := s.publicMonitorWarmRanges[stationID] % len(ranges)
		s.publicMonitorMu.Unlock()
		for offset := 0; offset < len(ranges); offset++ {
			config, _ := monitorWindowConfigFor(ranges[(start+offset)%len(ranges)])
			cacheKey := fmt.Sprintf("%d:%s", stationID, config.key)
			if s.publicMonitorNeedsWarmup(cacheKey, inputs.scope, revision, time.Now()) && s.queuePublicMonitorRefresh(inputs, config, revision) {
				s.publicMonitorMu.Lock()
				s.publicMonitorWarmRanges[stationID] = (start + offset + 1) % len(ranges)
				s.publicMonitorMu.Unlock()
				queued++
				break // one turn per station prevents a large range monopolizing slots
			}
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
