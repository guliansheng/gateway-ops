package relay

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

const (
	monitorAllGroups           int64 = -1
	monitorStationMinGroups          = 8
	monitorStationDeltaTimeout       = 8 * time.Second
	monitorStationFullTimeout        = 24 * time.Second
	monitorStationFullFallback       = 4 * time.Second
)

var errMonitorMissingGroup = errors.New("monitor station row has no group attribution")

// Read each log type once for a large station instead of issuing two calls per
// group. Fully covered groups share a small overlap; a cold/stale kind reads the
// full window. Strict attribution is required before distributing rows. A failed
// shared read leaves time for group-scoped compatibility/volume fallback.
// Coverage is stored separately for each group, source, credential and range.
func (s *Service) fetchMonitorStationDeltas(ctx context.Context, baseURL, key string, groups []storage.RelayGroup, monitored []int, now time.Time, config monitorWindowConfig) ([]monitorFetchResult, [2]bool) {
	var done [2]bool
	if len(monitored) < monitorStationMinGroups {
		return nil, done
	}
	plan, _ := ctx.Value(monitorRecoveryPlanKey{}).(*monitorRecoveryPlan)
	stationID, _ := ctx.Value(monitorStationIdentityKey{}).(uint)
	scope, _ := ctx.Value(monitorStationScopeKey{}).(string)
	if config.key == "yesterday" {
		return s.fetchMonitorYesterdayStation(ctx, baseURL, key, groups, monitored, now, config)
	}
	since := monitorWindowStart(now, config)
	type preparedDelta struct {
		kind     monitorFetchKind
		indices  []int // indexes in monitored; cold peers can use their own group-scoped reads
		previous []monitorWindowSnapshot
		markers  []monitorFetchResult
		start    time.Time
		full     bool
		cold     []int
	}
	prepared := make([]preparedDelta, 0, 2)
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		previous := make([]monitorWindowSnapshot, len(monitored))
		indices, warm := make([]int, len(monitored)), make([]int, 0, len(monitored))
		start := now
		full := false
		for index, groupIndex := range monitored {
			indices[index] = index
			groupID := groups[groupIndex].ExternalID
			cacheKey := monitorWindowCacheKey(baseURL, key, groupID, kind, config.key)
			snapshot, reusable := s.cachedMonitorWindow(cacheKey, since, now)
			previous[index] = snapshot
			if !reusable {
				full = true
				continue
			}
			warm = append(warm, index)
			if snapshot.End.Before(start) {
				start = snapshot.End
			}
		}
		// A small new/cold subset must not force every already-covered peer to
		// reread the entire station history. Read the warm majority's overlap
		// once and rotate only a bounded number of cold scoped reads.
		var cold []int
		if monitorIsBackgroundCollection(ctx) && full && len(warm) > 0 {
			covered := make(map[int]bool, len(warm))
			cold = make([]int, 0, len(monitored)-len(warm))
			for _, index := range warm {
				covered[index] = true
			}
			for _, index := range indices {
				if !covered[index] {
					cold = append(cold, index)
				}
			}
			indices, full = warm, false
			selected := make([]monitorWindowSnapshot, len(warm))
			for i, index := range warm {
				selected[i] = previous[index]
			}
			previous = selected
		}
		if full {
			start = since
		} else {
			start = start.Add(-monitorWindowOverlap)
			if start.Before(since) {
				start = since
			}
		}
		// Cold peers can finish before a slow shared kind. They share the same
		// bounded recovery allowance, with one slot reserved for shared failure.
		markers := s.deferMonitorColdRecovery(ctx, plan, cold, kind, 1)
		prepared = append(prepared, preparedDelta{kind: kind, indices: indices, previous: previous, markers: markers, start: start, full: full, cold: cold})
	}
	type deltaResult struct {
		kind     monitorFetchKind
		results  []monitorFetchResult
		recovery []int
		handled  bool
	}
	// Each kind starts its own bounded fallback while the other scan continues.
	// The returned results account for each group once.
	completed := make(chan deltaResult, len(prepared))
	var workers sync.WaitGroup
	for _, item := range prepared {
		workers.Add(1)
		go func() {
			defer workers.Done()
			emit := func(result deltaResult) {
				// Schedule this kind as soon as it returns. Each failed shared lane
				// owns its cursor and the slot reserved beside early cold recovery.
				if len(result.recovery) > 0 {
					// Attribution failures make the shared payload unusable for every
					// station group, not just the warm subset. Rotate across the stable
					// full ring so a just-completed warm peer is not retried repeatedly.
					markers := s.deferMonitorRecovery(ctx, plan, allMonitoredIndexes(len(monitored)), item.kind)
					result.results = monitorMergeRecoveryMarkers(result.results, markers)
				}
				result.results = monitorMergeRecoveryMarkers(result.results, item.markers)
				completed <- result
			}
			budget, reserve := monitorStationDeltaTimeout, monitorStationDeltaTimeout
			if item.full {
				budget, reserve = monitorStationFullTimeout, monitorStationFullFallback
			}
			if deadline, ok := ctx.Deadline(); ok {
				remaining := time.Until(deadline)
				if monitorIsBackgroundCollection(ctx) {
					// The projection worker already owns a detached, bounded task.
					// Do not restart a large history under a 24s child deadline or
					// hand off completed coverage to a different window cutoff.
					reserve = min(30*time.Second, remaining/5)
					budget = remaining - reserve
				} else {
					budget = min(budget, remaining-reserve)
				}
			}
			if budget <= 0 {
				if monitorIsBackgroundCollection(ctx) {
					emit(deltaResult{kind: item.kind, recovery: item.indices})
				} else {
					for _, index := range item.indices {
						scheduleMonitorGroup(ctx, index, item.kind)
					}
					emit(deltaResult{kind: item.kind})
				}
				return
			}
			deltaCtx, cancel := context.WithTimeout(ctx, budget)
			defer cancel()
			var events []monitorEvent
			var err error
			if item.full && !monitorIsBackgroundCollection(ctx) {
				groupIDs := make([]int64, len(monitored))
				for index, groupIndex := range monitored {
					groupIDs[index] = groups[groupIndex].ExternalID
				}
				err = s.awaitMonitorBootstrap(deltaCtx, baseURL, key, groupIDs, item.kind, now, config)
				if err == nil || errors.Is(err, errMonitorCollecting) {
					results := s.monitorBootstrapResults(baseURL, key, groupIDs, item.kind, now, config, err)
					emit(deltaResult{kind: item.kind, results: results, handled: true})
					return
				}
			} else if item.full && monitorIsBackgroundCollection(ctx) && item.kind == monitorFetchUsage {
				// Usage supports date-granular UTC filters, so closed day shards can
				// be reused independently. Request-errors requires one exact RFC3339
				// start/end cutoff; splitting it at UTC midnight changes the query.
				events, err = s.fetchMonitorStationIntervalWithShards(deltaCtx, stationID, baseURL, key, groups, monitored, item.kind, item.start, now.Add(time.Nanosecond), config.key, scope)
			} else {
				events, err = s.fetchMonitorInterval(deltaCtx, baseURL, key, monitorAllGroups, item.kind, item.start, now)
			}
			if err != nil && monitorIsBackgroundCollection(ctx) {
				issue := monitorCollectionIssue(err)
				byGroup := make(map[int64][]monitorEvent, len(item.indices))
				for offset, index := range item.indices {
					groupID := groups[monitored[index]].ExternalID
					byGroup[groupID] = item.previous[offset].Events
					if issue == "timeout" || issue == "pagination_limit" {
						byGroup[groupID] = nil
					}
				}
				if issue == "timeout" || issue == "pagination_limit" {
					// Keep validated rows as an explicitly incomplete result, then use
					// only the bounded rotating group fallback. This lets lower-volume
					// groups finish over successive refreshes without restarting every
					// group at page one in this worker round.
					for _, event := range events {
						if !event.createdAt.Before(since) && !event.createdAt.After(now) {
							if _, ok := byGroup[event.groupID]; ok {
								byGroup[event.groupID] = append(byGroup[event.groupID], event)
							}
						}
					}
					partial := make([]monitorFetchResult, 0, len(item.indices))
					for offset, index := range item.indices {
						groupID := groups[monitored[index]].ExternalID
						merged := mergeMonitorWindowEvents(item.previous[offset].Events, byGroup[groupID], since, now, item.start, false)
						result := monitorFetchResult{index: index, kind: item.kind, err: err}
						if item.kind == monitorFetchUsage {
							result.usage = merged
						} else {
							result.errors = merged
						}
						publishMonitorProgress(ctx, result)
						partial = append(partial, result)
					}
					emit(deltaResult{kind: item.kind, results: partial, recovery: item.indices})
					return
				}
				// A source cooldown is shared by all reads; do not turn one 429 into
				// a burst of scoped retries. Other compatibility errors may still
				// benefit from the same bounded rotation.
				if issue == "rate_limited" {
					partial := make([]monitorFetchResult, 0, len(item.indices))
					for offset, index := range item.indices {
						result := monitorFetchResult{index: index, kind: item.kind, err: err}
						if item.kind == monitorFetchUsage {
							result.usage = item.previous[offset].Events
						} else {
							result.errors = item.previous[offset].Events
						}
						publishMonitorProgress(ctx, result)
						partial = append(partial, result)
					}
					emit(deltaResult{kind: item.kind, results: partial, handled: len(partial) == len(monitored)})
					return
				}
				// Attribution failures cannot safely distribute the shared payload.
				// Ask the coordinator for bounded group-scoped recovery.
				emit(deltaResult{kind: item.kind, recovery: item.indices})
				return
			}
			if err != nil && monitorCollectionIssue(err) != "rate_limited" {
				// Foreground callers retain the group-scoped compatibility fallback.
				// Background failures were already converted to incomplete results
				// and bounded rotation above.
				for _, index := range item.indices {
					scheduleMonitorGroup(ctx, index, item.kind)
				}
				emit(deltaResult{kind: item.kind})
				return
			}
			byGroup := make(map[int64][]monitorEvent, len(item.indices))
			for _, index := range item.indices {
				byGroup[groups[monitored[index]].ExternalID] = nil
			}
			for _, event := range events {
				if _, monitored := byGroup[event.groupID]; monitored {
					byGroup[event.groupID] = append(byGroup[event.groupID], event)
				}
			}
			results := make([]monitorFetchResult, 0, len(item.indices))
			for offset, index := range item.indices {
				groupID := groups[monitored[index]].ExternalID
				previous := item.previous[offset]
				merged := mergeMonitorWindowEvents(previous.Events, byGroup[groupID], since, now, item.start, err == nil)
				if err == nil {
					fullReadAt, completedAt := previous.FullReadAt, previous.FullReadCompletedAt
					if item.full {
						fullReadAt = now
						if monitorIsBackgroundCollection(ctx) {
							completedAt = time.Now()
						}
					}
					cacheKey := monitorWindowCacheKey(baseURL, key, groupID, item.kind, config.key)
					s.storeMonitorWindow(cacheKey, monitorWindowSnapshot{Start: since, End: now, FullReadAt: fullReadAt, FullReadCompletedAt: completedAt, Events: merged})
				}
				result := monitorFetchResult{index: index, kind: item.kind, err: err}
				if item.kind == monitorFetchUsage {
					result.usage = merged
				} else {
					result.errors = merged
				}
				publishMonitorProgress(ctx, result)
				results = append(results, result)
			}
			if err == nil {
				// Successful shared work releases its reserved recovery allowance to
				// cold peers without changing the shared-failure lane's position.
				markers := s.deferMonitorColdRecovery(ctx, plan, item.cold, item.kind, monitorRecoveryBatchSize)
				results = monitorMergeRecoveryMarkers(results, markers)
			}
			emit(deltaResult{kind: item.kind, results: results, handled: len(item.indices) == len(monitored)})
		}()
	}
	workers.Wait()
	close(completed)
	results := make([]monitorFetchResult, 0, len(monitored)*len(prepared))
	for item := range completed {
		// Legacy direct callers use done to identify handled shared responses,
		// including retained rate-limited rows and a running bootstrap. Actual
		// public completeness is determined by each result's error.
		done[item.kind] = item.handled && len(item.results) == len(monitored)
		results = append(results, item.results...)
	}
	return results, done
}

// Yesterday is a fixed local-calendar day, not a sliding interval. Keep this
// full read separate from monitorWindows: that cache's End is also a sliding
// coverage watermark and delta start, so writing a calendar boundary there
// would either expire the entry immediately or advance the next read into today.
// A large station therefore shares each fixed-day endpoint once, but only the
// public complete projection is retained across requests.
func (s *Service) fetchMonitorYesterdayStation(ctx context.Context, baseURL, key string, groups []storage.RelayGroup, monitored []int, now time.Time, config monitorWindowConfig) ([]monitorFetchResult, [2]bool) {
	var done [2]bool
	plan, _ := ctx.Value(monitorRecoveryPlanKey{}).(*monitorRecoveryPlan)
	since := config.calendarStart
	until := monitorWindowEnd(now, config)
	if since.IsZero() || !config.calendarEnd.After(since) || until.Before(since) {
		return nil, done
	}

	type deltaResult struct {
		kind     monitorFetchKind
		results  []monitorFetchResult
		complete bool
	}
	completed := make(chan deltaResult, 2)
	var workers sync.WaitGroup
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		kind := kind
		workers.Add(1)
		go func() {
			defer workers.Done()
			budget, reserve := monitorStationFullTimeout, monitorStationFullFallback
			if deadline, ok := ctx.Deadline(); ok {
				remaining := time.Until(deadline)
				if monitorIsBackgroundCollection(ctx) {
					// Keep the shared fair queue and the bounded worker lifetime. The
					// remaining reserve is available to scoped fallback, not a second
					// attempt to claim partial station coverage.
					reserve = min(30*time.Second, remaining/5)
					budget = remaining - reserve
				} else {
					budget = min(budget, remaining-reserve)
				}
			}
			if budget <= 0 {
				if !monitorIsBackgroundCollection(ctx) {
					for index := range monitored {
						scheduleMonitorGroup(ctx, index, kind)
					}
				}
				completed <- deltaResult{kind: kind}
				return
			}
			scanCtx, cancel := context.WithTimeout(ctx, budget)
			defer cancel()
			events, err := s.fetchMonitorInterval(scanCtx, baseURL, key, monitorAllGroups, kind, since, until)
			if err != nil {
				issue := monitorCollectionIssue(err)
				if monitorIsBackgroundCollection(ctx) && (issue == "timeout" || issue == "pagination_limit" || issue == "rate_limited") {
					// Keep only rows validated before the bounded background scan
					// stopped. They remain incomplete and do not trigger 2N fresh
					// page-one fallbacks in this round.
					results := monitorYesterdayResults(groups, monitored, kind, events, since, until, err)
					for _, result := range results {
						publishMonitorProgress(ctx, result)
					}
					if issue != "rate_limited" {
						markers := s.deferMonitorRecovery(ctx, plan, allMonitoredIndexes(len(monitored)), kind)
						results = monitorMergeRecoveryMarkers(results, markers)
					}
					completed <- deltaResult{kind: kind, results: results}
					return
				}
				// Attribution failures must remain isolated to scoped reads. The
				// background coordinator rotates a bounded batch across attempts.
				if monitorIsBackgroundCollection(ctx) {
					markers := s.deferMonitorRecovery(ctx, plan, allMonitoredIndexes(len(monitored)), kind)
					completed <- deltaResult{kind: kind, results: markers}
				} else {
					for index := range monitored {
						scheduleMonitorGroup(ctx, index, kind)
					}
					completed <- deltaResult{kind: kind}
				}
				return
			}

			byGroup := make(map[int64][]monitorEvent, len(monitored))
			for _, groupIndex := range monitored {
				byGroup[groups[groupIndex].ExternalID] = nil
			}
			for _, event := range events {
				if event.createdAt.Before(since) || event.createdAt.After(until) {
					continue
				}
				if _, ok := byGroup[event.groupID]; ok {
					byGroup[event.groupID] = append(byGroup[event.groupID], event)
				}
			}
			results := make([]monitorFetchResult, 0, len(monitored))
			for index, groupIndex := range monitored {
				groupID := groups[groupIndex].ExternalID
				result := monitorFetchResult{index: index, kind: kind, err: err}
				if kind == monitorFetchUsage {
					result.usage = byGroup[groupID]
				} else {
					result.errors = byGroup[groupID]
				}
				publishMonitorProgress(ctx, result)
				results = append(results, result)
			}
			completed <- deltaResult{kind: kind, results: results, complete: err == nil}
		}()
	}
	workers.Wait()
	close(completed)
	results := make([]monitorFetchResult, 0, len(monitored)*2)
	for item := range completed {
		done[item.kind] = item.complete && len(item.results) == len(monitored)
		results = append(results, item.results...)
	}
	return results, done
}

func monitorYesterdayResults(groups []storage.RelayGroup, monitored []int, kind monitorFetchKind, events []monitorEvent, since, until time.Time, err error) []monitorFetchResult {
	byGroup := make(map[int64][]monitorEvent, len(monitored))
	for _, groupIndex := range monitored {
		byGroup[groups[groupIndex].ExternalID] = nil
	}
	for _, event := range events {
		if event.createdAt.Before(since) || event.createdAt.After(until) {
			continue
		}
		if _, ok := byGroup[event.groupID]; ok {
			byGroup[event.groupID] = append(byGroup[event.groupID], event)
		}
	}
	results := make([]monitorFetchResult, 0, len(monitored))
	for index, groupIndex := range monitored {
		groupID := groups[groupIndex].ExternalID
		result := monitorFetchResult{index: index, kind: kind, err: err}
		if kind == monitorFetchUsage {
			result.usage = byGroup[groupID]
		} else {
			result.errors = byGroup[groupID]
		}
		results = append(results, result)
	}
	return results
}
