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
	if len(monitored) < monitorStationMinGroups || config.key == "yesterday" {
		return nil, done
	}
	since := monitorWindowStart(now, config)
	type preparedDelta struct {
		kind     monitorFetchKind
		previous []monitorWindowSnapshot
		start    time.Time
		full     bool
	}
	prepared := make([]preparedDelta, 0, 2)
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		previous := make([]monitorWindowSnapshot, len(monitored))
		start := now
		full := false
		for index, groupIndex := range monitored {
			groupID := groups[groupIndex].ExternalID
			cacheKey := monitorWindowCacheKey(baseURL, key, groupID, kind, config.key)
			snapshot, reusable := s.cachedMonitorWindow(cacheKey, since, now)
			previous[index] = snapshot
			if !reusable {
				full = true
				continue
			}
			if snapshot.End.Before(start) {
				start = snapshot.End
			}
		}
		if full {
			start = since
		} else {
			start = start.Add(-monitorWindowOverlap)
			if start.Before(since) {
				start = since
			}
		}
		prepared = append(prepared, preparedDelta{kind: kind, previous: previous, start: start, full: full})
	}
	type deltaResult struct {
		kind    monitorFetchKind
		results []monitorFetchResult
	}
	completed := make(chan deltaResult, len(prepared))
	var workers sync.WaitGroup
	for _, item := range prepared {
		workers.Add(1)
		go func() {
			defer workers.Done()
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
				completed <- deltaResult{kind: item.kind}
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
					completed <- deltaResult{kind: item.kind, results: results}
					return
				}
			} else {
				events, err = s.fetchMonitorInterval(deltaCtx, baseURL, key, monitorAllGroups, item.kind, item.start, now)
			}
			if err != nil && monitorCollectionIssue(err) != "rate_limited" {
				// Older compatible APIs may omit group IDs or reject an unfiltered
				// list. Large unrelated traffic can also exhaust this short budget.
				// Never broadcast unknown rows or turn a failed list into empty groups;
				// retry their usual group-scoped overlap inside the station deadline.
				completed <- deltaResult{kind: item.kind}
				return
			}
			byGroup := make(map[int64][]monitorEvent, len(monitored))
			for _, groupIndex := range monitored {
				byGroup[groups[groupIndex].ExternalID] = nil
			}
			for _, event := range events {
				if _, monitored := byGroup[event.groupID]; monitored {
					byGroup[event.groupID] = append(byGroup[event.groupID], event)
				}
			}
			results := make([]monitorFetchResult, 0, len(monitored))
			for index, groupIndex := range monitored {
				groupID := groups[groupIndex].ExternalID
				previous := item.previous[index]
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
				results = append(results, result)
			}
			completed <- deltaResult{kind: item.kind, results: results}
		}()
	}
	workers.Wait()
	close(completed)
	results := make([]monitorFetchResult, 0, len(monitored)*len(prepared))
	for result := range completed {
		if len(result.results) == 0 {
			continue
		}
		done[result.kind] = true
		results = append(results, result.results...)
	}
	return results, done
}
