package relay

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// The journal retains complete intervals independently of display snapshots.
// A restart or a different selected range can reuse the same measured coverage.
type monitorStatisticsStore interface {
	SaveMonitorInterval(context.Context, uint, string, []int64, int, int64, int64, time.Time, []storage.RelayMonitorMetricEvent) error
	ReadMonitorCoverage(context.Context, uint, string, []int64, int64, int64) ([]storage.RelayMonitorCoverage, error)
	ReadMonitorStatistics(context.Context, uint, string, []int64, int64, int64, int64) (storage.RelayMonitorStatistics, error)
	PruneMonitorStatistics(context.Context, time.Time) error
}

const (
	monitorStatisticsRoundTimeout   = groupMonitorBackgroundTimeout
	monitorStatisticsReadTimeout    = 8 * time.Second
	monitorStatisticsWriteTimeout   = time.Minute
	monitorStatisticsPublishTimeout = 32 * time.Second
	monitorStatisticsRecheck        = 6 * time.Hour
	monitorStatisticsRecentCheck    = 30 * time.Minute
	monitorStatisticsBatch          = 32
	monitorStatisticsSharedPages    = 16
	monitorStatisticsSharedTimeout  = 60 * time.Second
	// A short moving tail is read in one shared pass. Its volume fits the
	// round's per-kind budget; a small probe would keep failing on busy
	// stations and fall back to per-group reads that cannot finish in the
	// round wall. Long closed windows keep the small probe so a huge
	// historical read fails fast.
	monitorStatisticsTailPages   = 128
	monitorStatisticsTailTimeout = 7 * time.Minute
	monitorStatisticsTailSpan    = 2 * time.Hour
)

type monitorMetricCaptureKey struct{}

type monitorMetricCapture struct {
	inputs   publicMonitorInputs
	revision uint64
}

type monitorStatisticsInterval struct {
	start, end time.Time
	day        time.Time // Stable scheduling identity, never an interval boundary.
	groups     []int64
	starts     map[int64]time.Time // Per-group missing prefix, retained for scoped recovery.
	kind       monitorFetchKind
	refresh    bool
	recovery   bool // scoped continuation does not advance the date cursor
}

func monitorStatisticsGroupIDs(groups []storage.RelayGroup) []int64 {
	ids := make([]int64, 0, len(groups))
	for _, group := range groups {
		if group.MonitorEnabled {
			ids = append(ids, group.ExternalID)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// This checks actual interval coverage, including explicit zero-request scans.
// Adjacent measurements may have different collection times. Their oldest time
// is retained when reporting the provenance of the combined interval.
func monitorStatisticsCoverage(rows []storage.RelayMonitorCoverage, groupID int64, kind monitorFetchKind, start, end int64) (bool, time.Time) {
	matching := make([]storage.RelayMonitorCoverage, 0)
	for _, row := range rows {
		if row.GroupID == groupID && row.Kind == int(kind) && row.End > start && row.Start < end {
			matching = append(matching, row)
		}
	}
	sort.Slice(matching, func(i, j int) bool { return matching[i].Start < matching[j].Start })
	cursor := start
	var oldest time.Time
	for _, row := range matching {
		if row.Start > cursor {
			return false, time.Time{}
		}
		if row.End <= cursor || row.CollectedAt.IsZero() {
			continue
		}
		if oldest.IsZero() || row.CollectedAt.Before(oldest) {
			oldest = row.CollectedAt
		}
		cursor = row.End
		if cursor >= end {
			return true, oldest
		}
	}
	return false, time.Time{}
}

// Missing closed dates precede the moving tail and revalidation. Preserve a
// complete local calendar day as one native date query, including DST days.
// Other windows share UTC-day coverage across their overlapping ranges.
func monitorStatisticsPlan(rows []storage.RelayMonitorCoverage, ids []int64, start, end, now time.Time) []monitorStatisticsInterval {
	var work []monitorStatisticsInterval
	positions := make(map[string]int)
	ordered := append([]storage.RelayMonitorCoverage(nil), rows...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Start < ordered[j].Start })
	calendarDay := channelStatisticsIsMidnight(start) && channelStatisticsIsMidnight(end.In(start.Location())) && start.AddDate(0, 0, 1).Equal(end)
	// A short rolling tail is read in one pass even when it crosses UTC
	// midnight. Splitting it into two date queries would spend the per-kind
	// page budget twice and leave the tail incomplete for the rest of the
	// round on a busy station.
	type statisticsSpan struct {
		day, start, until time.Time
	}
	var spans []statisticsSpan
	if !calendarDay && end.Sub(start) <= monitorStatisticsTailSpan {
		spans = append(spans, statisticsSpan{day: end.UTC().Truncate(24 * time.Hour), start: start, until: end})
	} else {
		first := start.UTC().Truncate(24 * time.Hour)
		if calendarDay {
			first = start
		}
		for day := first; day.Before(end); day = day.AddDate(0, 0, 1) {
			intervalStart := day
			if start.After(intervalStart) {
				intervalStart = start
			}
			until := day.AddDate(0, 0, 1)
			if until.After(end) {
				until = end
			}
			spans = append(spans, statisticsSpan{day: day, start: intervalStart, until: until})
		}
	}
	for _, span := range spans {
		day, intervalStart, until := span.day, span.start, span.until
		for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
			for _, id := range ids {
				complete, collected := monitorStatisticsCoverage(ordered, id, kind, intervalStart.UnixNano(), until.UnixNano())
				recheck := monitorStatisticsRecheck
				if until.After(now.Add(-48 * time.Hour)) {
					recheck = monitorStatisticsRecentCheck
				}
				if complete && now.Before(collected.Add(recheck)) {
					continue
				}
				fetchStart := intervalStart
				if !complete && !(calendarDay && kind == monitorFetchUsage) {
					// Extend a covered prefix only when the upstream supports this
					// interval. Keep a closed local usage day intact so date filters
					// cannot expand its suffix into an extra UTC date.
					for _, row := range ordered {
						if row.GroupID == id && row.Kind == int(kind) && row.Start <= fetchStart.UnixNano() && row.End > fetchStart.UnixNano() {
							fetchStart = time.Unix(0, row.End).UTC()
						}
					}
					fetchStart = fetchStart.Add(-monitorWindowOverlap)
					if fetchStart.Before(intervalStart) {
						fetchStart = intervalStart
					}
				}
				jobKey := fmt.Sprintf("%d:%d:%d:%t:%d", kind, day.UnixNano(), until.UnixNano(), complete, fetchStart.UnixNano())
				if position, exists := positions[jobKey]; exists {
					work[position].groups = append(work[position].groups, id)
					work[position].starts[id] = fetchStart
					if fetchStart.Before(work[position].start) {
						work[position].start = fetchStart
					}
				} else {
					positions[jobKey] = len(work)
					work = append(work, monitorStatisticsInterval{
						start: fetchStart, end: until, day: day, kind: kind, refresh: complete,
						groups: []int64{id}, starts: map[int64]time.Time{id: fetchStart},
					})
				}
			}
		}
	}
	sort.SliceStable(work, func(i, j int) bool {
		if work[i].refresh != work[j].refresh {
			return !work[i].refresh
		}
		iClosed := !work[i].end.After(now.UTC().Truncate(24 * time.Hour))
		jClosed := !work[j].end.After(now.UTC().Truncate(24 * time.Hour))
		if iClosed != jClosed {
			return iClosed
		}
		return work[i].start.After(work[j].start)
	})
	return work
}

// Rotate dates within the highest-priority lane. The marker is a date rather
// than a shrinking plan index, and group fallbacks never advance it twice.
func rotateMonitorStatisticsJobs(jobs []monitorStatisticsInterval, last string, now time.Time) []monitorStatisticsInterval {
	if len(jobs) < 2 || last == "" {
		return jobs
	}
	closedEnd := now.UTC().Truncate(24 * time.Hour)
	closed := !jobs[0].end.After(closedEnd)
	limit := 1
	for limit < len(jobs) && jobs[limit].refresh == jobs[0].refresh && (!jobs[limit].end.After(closedEnd)) == closed {
		limit++
	}
	position := -1
	for index := 0; index < limit; index++ {
		if jobs[index].start.UTC().Format(time.DateOnly) < last {
			position = index
			break
		}
	}
	if position <= 0 {
		return jobs
	}
	rotated := make([]monitorStatisticsInterval, 0, len(jobs))
	rotated = append(rotated, jobs[position:limit]...)
	rotated = append(rotated, jobs[:position]...)
	return append(rotated, jobs[limit:]...)
}

// A rolling window can be projected at its last fully measured cutoff while a
// later delta is still running. Stay in the current bucket so its start and
// bucket layout remain identical to the requested window.
func monitorStatisticsCutoff(rows []storage.RelayMonitorCoverage, ids []int64, config monitorWindowConfig, now time.Time) time.Time {
	if len(ids) == 0 || !config.calendarEnd.IsZero() {
		return now
	}
	start := monitorWindowStart(now, config).UnixNano()
	end := now.Add(time.Nanosecond).UnixNano()
	ordered := append([]storage.RelayMonitorCoverage(nil), rows...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Start < ordered[j].Start })
	for _, id := range ids {
		for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
			cursor := start
			for _, row := range ordered {
				if row.GroupID != id || row.Kind != int(kind) || row.CollectedAt.IsZero() || row.End <= cursor {
					continue
				}
				if row.Start > cursor {
					break
				}
				cursor = row.End
			}
			if cursor < end {
				end = cursor
			}
		}
	}
	cutoff := time.Unix(0, end).Add(-time.Nanosecond).UTC()
	if cutoff.Before(now.Truncate(config.bucketDuration)) || cutoff.After(now) {
		return now
	}
	return cutoff
}

func monitorMetricHash(secret, namespace, value string, groupID int64) string {
	if value == "" {
		return ""
	}
	hash := hmac.New(sha256.New, []byte(secret))
	_, _ = fmt.Fprintf(hash, "monitor-metrics-v1\x00%s\x00%d\x00%s", namespace, groupID, value)
	return hex.EncodeToString(hash.Sum(nil))
}

func monitorMetricEvents(station storage.RelayStation, kind monitorFetchKind, events []monitorEvent, ids []int64, start, end time.Time) []storage.RelayMonitorMetricEvent {
	selected := make(map[int64]bool, len(ids))
	for _, id := range ids {
		selected[id] = true
	}
	out := make([]storage.RelayMonitorMetricEvent, 0, len(events))
	for _, event := range events {
		if event.groupID == 0 && len(ids) == 1 {
			event.groupID = ids[0]
		}
		if !selected[event.groupID] || event.createdAt.Before(start) || !event.createdAt.Before(end) {
			continue
		}
		request, client := "", ""
		for _, key := range monitorEventRequestKeys(event) {
			if strings.HasPrefix(key, "client:") {
				client = key
			} else {
				request = key
			}
		}
		identity := monitorWindowEventKey(event)
		if event.rowID != 0 {
			identity = "row:" + strconv.FormatInt(event.rowID, 10)
		}
		if identity == "" {
			identity = fmt.Sprintf("anonymous:%x", monitorStationAnonymousEventFingerprint(event))
		}
		out = append(out, storage.RelayMonitorMetricEvent{
			GroupID: event.groupID, Kind: int(kind),
			Identity:    monitorMetricHash(station.APIKeyCipher, "identity:"+strconv.Itoa(int(kind)), identity, event.groupID),
			RequestHash: monitorMetricHash(station.APIKeyCipher, "request", request, event.groupID),
			ClientHash:  monitorMetricHash(station.APIKeyCipher, "client", client, event.groupID),
			CreatedAt:   event.createdAt.UnixNano(), Success: event.success, Model: event.model,
			Stream: event.stream, FirstTokenMS: event.firstTokenMS, DurationMS: event.durationMS,
			FailureReason: event.failureReason, InputTokens: event.inputTokens,
			CacheReadTokens: event.cacheReadTokens, CacheCreationTokens: event.cacheCreationTokens,
		})
	}
	return out
}

func monitorMetricRecent(events []storage.RelayMonitorMetricEvent, id int64) []monitorEvent {
	out := make([]monitorEvent, 0, groupMonitorLimit)
	for _, event := range events {
		if event.GroupID != id {
			continue
		}
		out = append(out, monitorEvent{
			groupID: id, createdAt: time.Unix(0, event.CreatedAt).UTC(), success: event.Success,
			model: event.Model, stream: event.Stream, firstTokenMS: event.FirstTokenMS,
			durationMS: event.DurationMS, failureReason: event.FailureReason,
		})
	}
	return out
}

func publicMonitorFromStatistics(inputs publicMonitorInputs, config monitorWindowConfig, now time.Time, statistics storage.RelayMonitorStatistics) PublicGroupMonitor {
	view := coldPublicMonitor(inputs, config)
	start := monitorWindowStart(now, config)
	end := monitorWindowEnd(now, config).Add(time.Nanosecond)
	for _, row := range statistics.Coverage {
		latest := row.LatestCollectedAt
		if latest.IsZero() {
			latest = row.CollectedAt
		}
		if row.End > start.UnixNano() && row.Start < end.UnixNano() && latest.After(view.UpdatedAt) {
			view.UpdatedAt = latest
		}
	}
	allComplete := true
	for index, group := range inputs.groups {
		usageComplete, usageAt := monitorStatisticsCoverage(statistics.Coverage, group.ExternalID, monitorFetchUsage, start.UnixNano(), end.UnixNano())
		errorsComplete, errorsAt := monitorStatisticsCoverage(statistics.Coverage, group.ExternalID, monitorFetchErrors, start.UnixNano(), end.UnixNano())
		complete := usageComplete && errorsComplete
		item := buildPublicGroupMonitorGroupFromEvents(group, monitorMetricRecent(statistics.Recent, group.ExternalID), complete, monitorWindowEnd(now, config))
		item.Buckets = make([]PublicGroupMonitorBucket, config.bucketCount)
		var cache cacheRateSummary
		var firstSum, firstCount int64
		for bucketIndex := range item.Buckets {
			bucketStart := start.Add(time.Duration(bucketIndex) * config.bucketDuration)
			bucketEnd := bucketStart.Add(config.bucketDuration)
			coverageEnd := bucketEnd
			if coverageEnd.After(end) {
				coverageEnd = end
			}
			if !config.calendarEnd.IsZero() && bucketEnd.After(config.calendarEnd) {
				bucketEnd = config.calendarEnd
			}
			usageOK, _ := monitorStatisticsCoverage(statistics.Coverage, group.ExternalID, monitorFetchUsage, bucketStart.UnixNano(), coverageEnd.UnixNano())
			errorsOK, _ := monitorStatisticsCoverage(statistics.Coverage, group.ExternalID, monitorFetchErrors, bucketStart.UnixNano(), coverageEnd.UnixNano())
			bucket := PublicGroupMonitorBucket{StartAt: bucketStart, EndAt: bucketEnd, DataComplete: usageOK && errorsOK}
			for _, stats := range statistics.Buckets {
				if stats.GroupID != group.ExternalID || stats.Bucket != bucketIndex {
					continue
				}
				bucket.Total, bucket.SuccessCount, bucket.FailureCount = int(stats.Total), int(stats.SuccessCount), int(stats.FailureCount)
				if stats.Total > 0 {
					value := float64(stats.SuccessCount) / float64(stats.Total)
					bucket.Availability = &value
				}
				if stats.FirstTokenCount > 0 {
					value := stats.FirstTokenSum / stats.FirstTokenCount
					bucket.FirstTokenMS = &value
				}
				if stats.DurationCount > 0 {
					value := stats.DurationSum / stats.DurationCount
					bucket.DurationMS = &value
				}
				firstSum += stats.FirstTokenSum
				firstCount += stats.FirstTokenCount
				cache.SampleCount += int(stats.CacheSampleCount)
				cache.PromptTokens += stats.CachePromptTokens
				cache.ReadTokens += stats.CacheReadTokens
			}
			item.Buckets[bucketIndex] = bucket
		}
		item.CacheSampleCount, item.CachePromptTokens, item.CacheReadTokens = cache.SampleCount, cache.PromptTokens, cache.ReadTokens
		item.CacheRatePromptTokens, item.CacheRateReadTokens = cache.PromptTokens, cache.ReadTokens
		item.CacheSampleStatus = cacheSampleStatus(cache.SampleCount, cache.PromptTokens, usageComplete)
		if item.CacheSampleStatus == cacheSampleStatusReady {
			value := float64(cache.ReadTokens) / float64(cache.PromptTokens)
			item.CacheRate = &value
		}
		if firstCount > 0 {
			value := firstSum / firstCount
			item.FirstTokenMS = &value
		}
		if !complete {
			item.CollectionIssue = "collecting"
			allComplete = false
		}
		collected := usageAt
		if collected.IsZero() || (!errorsAt.IsZero() && errorsAt.Before(collected)) {
			collected = errorsAt
		}
		item.collectedAt = collected
		if !collected.IsZero() {
			item.SourceCollectedAt = cloneTimePointer(&collected)
		}
		var latest time.Time
		for _, row := range statistics.Coverage {
			updated := row.LatestCollectedAt
			if updated.IsZero() {
				updated = row.CollectedAt
			}
			if row.GroupID == group.ExternalID && row.End > start.UnixNano() && row.Start < end.UnixNano() && updated.After(latest) {
				latest = updated
			}
		}
		if !latest.IsZero() {
			item.SourceUpdatedAt = cloneTimePointer(&latest)
			item.collectedAt = latest
		}
		view.Groups[index] = item
	}
	// The frame was read atomically from the local statistics transaction. Every
	// group still needs explicit coverage of both logs through this fixed cutoff.
	// Per-group source timestamps retain the provenance of the accumulated data.
	if allComplete {
		for index := range view.Groups {
			view.Groups[index].collectedAt = view.UpdatedAt
		}
	}
	setPublicMonitorSummary(&view, allComplete)
	return view
}

func (s *Service) saveMonitorStatisticsInterval(ctx context.Context, capture monitorMetricCapture, groupIDs []int64, kind monitorFetchKind, start, end time.Time, events []monitorEvent) error {
	if s.monitorStatisticsStore == nil || ctx.Err() != nil {
		return ctx.Err()
	}
	s.publicMonitorConfigMu.RLock()
	defer s.publicMonitorConfigMu.RUnlock()
	s.publicMonitorMu.Lock()
	current := s.publicMonitorRevisions[capture.inputs.station.ID] == capture.revision &&
		s.publicMonitorScopes[capture.inputs.station.ID] == capture.inputs.scope
	s.publicMonitorMu.Unlock()
	if !current {
		return errMonitorConfigurationChanged
	}
	facts := monitorMetricEvents(capture.inputs.station, kind, events, groupIDs, start, end)
	writeCtx, cancel := context.WithTimeout(ctx, monitorStatisticsWriteTimeout)
	defer cancel()
	started := time.Now()
	err := s.monitorStatisticsStore.SaveMonitorInterval(writeCtx, capture.inputs.station.ID,
		publicMonitorSourceScope(capture.inputs.station), groupIDs, int(kind), start.UnixNano(), end.UnixNano(), started.UTC(), facts)
	if s.adminReadLogger != nil {
		outcome := "complete"
		if err != nil {
			switch {
			case errors.Is(err, context.DeadlineExceeded), errors.Is(writeCtx.Err(), context.DeadlineExceeded):
				outcome = "timeout"
			case errors.Is(err, context.Canceled), errors.Is(writeCtx.Err(), context.Canceled):
				outcome = "canceled"
			default:
				outcome = "failed"
			}
		}
		s.adminReadLogger.Info("relay monitor statistics interval saved",
			"station_id", capture.inputs.station.ID, "kind", int(kind), "groups", len(groupIDs),
			"events", len(facts), "elapsed_ms", time.Since(started).Milliseconds(), "outcome", outcome,
			"window_start", start, "window_end", end)
	}
	return err
}

// Successful recent-window scans continuously build the same journal used by
// historical ranges. Only validated EOF and coverage can reach this hook.
func (s *Service) captureMonitorStatistics(ctx context.Context, groupID int64, kind monitorFetchKind, start, end time.Time, events []monitorEvent) {
	capture, ok := ctx.Value(monitorMetricCaptureKey{}).(monitorMetricCapture)
	if !ok || s.monitorStatisticsStore == nil {
		return
	}
	ids := monitorStatisticsGroupIDs(capture.inputs.groups)
	if groupID != monitorAllGroups {
		ids = []int64{groupID}
	}
	_ = s.saveMonitorStatisticsInterval(ctx, capture, ids, kind, start, end, events)
}

// A shared job may need one probe plus one scoped read for every peer when
// that probe cannot establish coverage. Size the attempt budget from the plan
// so a station with more groups than the base batch can still finish one
// coherent frame; the round wall and per-kind active budgets remain the hard
// limits on actual work.
func monitorStatisticsAttemptLimit(pending [2][]monitorStatisticsInterval) int {
	limit := monitorStatisticsBatch
	for _, jobs := range pending {
		for _, job := range jobs {
			limit++
			if len(job.groups) > 1 {
				limit += len(job.groups)
			}
		}
	}
	return limit
}

func monitorStatisticsJobKey(stationID uint, source string, job monitorStatisticsInterval) string {
	day := job.day
	if day.IsZero() {
		day = job.start.UTC().Truncate(24 * time.Hour)
	}
	// Suppression and group rotation survive a moving tail or a covered prefix.
	// Fetching and durable coverage continue to use the exact start/end fields.
	return fmt.Sprintf("%d:%s:%d:%d", stationID, source, job.kind, day.UnixNano())
}

func (s *Service) monitorStatisticsScopedJob(stationID uint, source string, job monitorStatisticsInterval, now time.Time) bool {
	s.monitorStatisticsMu.Lock()
	defer s.monitorStatisticsMu.Unlock()
	key := monitorStatisticsJobKey(stationID, source, job)
	until, ok := s.monitorStatisticsScoped[key]
	if ok && !now.Before(until) {
		delete(s.monitorStatisticsScoped, key)
		return false
	}
	return ok
}

func (s *Service) rememberMonitorStatisticsScoped(stationID uint, source string, job monitorStatisticsInterval, now time.Time) {
	s.monitorStatisticsMu.Lock()
	defer s.monitorStatisticsMu.Unlock()
	if s.monitorStatisticsScoped == nil {
		s.monitorStatisticsScoped = make(map[string]time.Time)
	}
	for key, until := range s.monitorStatisticsScoped {
		if !now.Before(until) {
			delete(s.monitorStatisticsScoped, key)
		}
	}
	if len(s.monitorStatisticsScoped) >= 256 {
		oldestKey := ""
		var oldest time.Time
		for key, until := range s.monitorStatisticsScoped {
			if oldestKey == "" || until.Before(oldest) {
				oldestKey, oldest = key, until
			}
		}
		delete(s.monitorStatisticsScoped, oldestKey)
	}
	s.monitorStatisticsScoped[monitorStatisticsJobKey(stationID, source, job)] = now.Add(monitorStatisticsScopedSuppression(job))
}

// A shared probe that failed on a short moving tail can be retried soon: its
// volume is small and a slow shared gate must not force an hour of per-group
// reads that cannot finish inside the round wall. Long historical windows keep
// the longer suppression because probing them again is expensive.
func monitorStatisticsScopedSuppression(job monitorStatisticsInterval) time.Duration {
	if !job.end.IsZero() && job.end.Sub(job.start) <= monitorStatisticsTailSpan {
		return 5 * time.Minute
	}
	return time.Hour
}

func monitorStatisticsSharedLimits(job monitorStatisticsInterval) (int, time.Duration) {
	if !job.end.IsZero() && job.end.Sub(job.start) <= monitorStatisticsTailSpan {
		return monitorStatisticsTailPages, monitorStatisticsTailTimeout
	}
	return monitorStatisticsSharedPages, monitorStatisticsSharedTimeout
}

func (s *Service) monitorStatisticsGroupJob(stationID uint, source string, job monitorStatisticsInterval) monitorStatisticsInterval {
	if len(job.groups) <= 1 {
		return job
	}
	s.monitorStatisticsMu.Lock()
	defer s.monitorStatisticsMu.Unlock()
	if s.monitorStatisticsGroups == nil {
		s.monitorStatisticsGroups = make(map[string]int64)
	}
	groupKey := monitorStatisticsJobKey(stationID, source, job)
	last := s.monitorStatisticsGroups[groupKey]
	position := sort.Search(len(job.groups), func(index int) bool { return job.groups[index] > last })
	if position == len(job.groups) {
		position = 0
	}
	if len(s.monitorStatisticsGroups) >= 512 {
		s.monitorStatisticsGroups = make(map[string]int64)
	}
	s.monitorStatisticsGroups[groupKey] = job.groups[position]
	job.groups = []int64{job.groups[position]}
	return job
}

func (s *Service) collectMonitorStatistics(ctx context.Context, capture monitorMetricCapture, apiKey string, job monitorStatisticsInterval) error {
	ids := job.groups
	groupID := monitorAllGroups
	if len(ids) == 1 {
		groupID = ids[0]
		if start, ok := job.starts[groupID]; ok {
			job.start = start
		}
	}
	fetchParent := ctx
	var fetchCtx context.Context
	var stop context.CancelFunc
	if len(ids) > 1 {
		// Keep the shared probe bounded; completed shared reads are saved under
		// the round context and the independent storage deadline.
		pages, timeout := monitorStatisticsSharedLimits(job)
		fetchParent = context.WithValue(fetchParent, monitorPageLimitKey{}, pages)
		fetchCtx, stop = context.WithTimeout(fetchParent, timeout)
	} else {
		// A scoped read may wait in the shared fair queue. Let the existing
		// per-kind active budget and admission no-progress timeout decide when
		// it stops; a separate wall deadline would discard useful progress while
		// gate time is intentionally excluded from active work accounting.
		fetchCtx, stop = context.WithCancel(fetchParent)
	}
	events, err := s.fetchMonitorInterval(fetchCtx, capture.inputs.station.BaseURL, apiKey, groupID, job.kind, job.start, job.end.Add(-time.Nanosecond))
	stop()
	if err != nil {
		return err
	}
	if groupID != monitorAllGroups {
		for index := range events {
			events[index].groupID = groupID
		}
	}
	return s.saveMonitorStatisticsInterval(ctx, capture, ids, job.kind, job.start, job.end, events)
}

func (s *Service) monitorStatisticsCaptureCurrent(inputs publicMonitorInputs, revision uint64) bool {
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	return s.publicMonitorRevisions[inputs.station.ID] == revision && s.publicMonitorScopes[inputs.station.ID] == inputs.scope
}

func (s *Service) readPublicMonitorCoverage(ctx context.Context, inputs publicMonitorInputs, ids []int64, start, end time.Time, revision uint64) ([]storage.RelayMonitorCoverage, error) {
	if s.monitorStatisticsStore == nil || !s.monitorStatisticsCaptureCurrent(inputs, revision) {
		return nil, errMonitorConfigurationChanged
	}
	ctx, cancel := context.WithTimeout(ctx, monitorStatisticsReadTimeout)
	defer cancel()
	rows, err := s.monitorStatisticsStore.ReadMonitorCoverage(ctx, inputs.station.ID, publicMonitorSourceScope(inputs.station), ids, start.UnixNano(), end.UnixNano())
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !s.monitorStatisticsCaptureCurrent(inputs, revision) {
		return nil, errMonitorConfigurationChanged
	}
	return rows, nil
}

// The preview chooses only the boundary. All published evidence, including
// coverage and collection times, must come from the metrics transaction.
func (s *Service) projectPublicMonitorStatistics(ctx context.Context, inputs publicMonitorInputs, config monitorWindowConfig, now time.Time, ids []int64, preview []storage.RelayMonitorCoverage, revision uint64) (PublicGroupMonitor, error) {
	if !s.monitorStatisticsCaptureCurrent(inputs, revision) {
		return PublicGroupMonitor{}, errMonitorConfigurationChanged
	}
	cutoff := monitorStatisticsCutoff(preview, ids, config, now)
	start := monitorWindowStart(now, config)
	end := monitorWindowEnd(cutoff, config).Add(time.Nanosecond)
	ctx, cancel := context.WithTimeout(ctx, monitorStatisticsReadTimeout)
	defer cancel()
	statistics, err := s.monitorStatisticsStore.ReadMonitorStatistics(ctx, inputs.station.ID, publicMonitorSourceScope(inputs.station), ids, start.UnixNano(), end.UnixNano(), int64(config.bucketDuration))
	if err != nil {
		return PublicGroupMonitor{}, err
	}
	if err := ctx.Err(); err != nil {
		return PublicGroupMonitor{}, err
	}
	if !s.monitorStatisticsCaptureCurrent(inputs, revision) {
		return PublicGroupMonitor{}, errMonitorConfigurationChanged
	}
	return publicMonitorFromStatistics(inputs, config, cutoff, statistics), nil
}

func (s *Service) readPublicMonitorStatistics(ctx context.Context, inputs publicMonitorInputs, config monitorWindowConfig, now time.Time, revision uint64) (PublicGroupMonitor, error) {
	ctx, cancel := context.WithTimeout(ctx, monitorStatisticsReadTimeout)
	defer cancel()
	ids := monitorStatisticsGroupIDs(inputs.groups)
	preview, err := s.readPublicMonitorCoverage(ctx, inputs, ids, monitorWindowStart(now, config), monitorWindowEnd(now, config).Add(time.Nanosecond), revision)
	if err != nil {
		return PublicGroupMonitor{}, err
	}
	return s.projectPublicMonitorStatistics(ctx, inputs, config, now, ids, preview, revision)
}

// Completed intervals serve every overlapping range. Each projection owns an
// independent read/persist budget; one slow range cannot starve later windows.
func (s *Service) publishMonitorStatisticsRanges(ctx context.Context, inputs publicMonitorInputs, revision uint64, selected string, now time.Time) {
	if s.monitorStatisticsStore == nil || ctx.Err() != nil || !s.monitorStatisticsCaptureCurrent(inputs, revision) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, monitorStatisticsPublishTimeout)
	defer cancel()
	ranges := []string{"yesterday", "24h"}
	start := 0
	for index, key := range ranges {
		if key == selected {
			start = (index + 1) % len(ranges)
			break
		}
	}
	for offset := 0; offset < len(ranges) && ctx.Err() == nil; offset++ {
		key := ranges[(start+offset)%len(ranges)]
		if key == selected {
			continue
		}
		rangeCtx, stop := context.WithTimeout(ctx, monitorStatisticsReadTimeout)
		config, _ := monitorWindowConfigFor(key)
		config = monitorWindowConfigAt(now, config)
		view, err := s.readPublicMonitorStatistics(rangeCtx, inputs, config, now, revision)
		if err == nil && s.monitorStatisticsCaptureCurrent(inputs, revision) {
			if s.storePublicMonitorRevision(inputs.station.ID, key, view, revision, inputs.scope) {
				s.persistPublicMonitorSnapshot(rangeCtx, inputs, config, revision, view)
				s.persistPublicMonitorGroups(rangeCtx, inputs, config, revision, view)
			}
		}
		stop()
	}
}

func (s *Service) buildPublicMonitorStatistics(ctx context.Context, inputs publicMonitorInputs, config monitorWindowConfig, revision uint64, now time.Time) (PublicGroupMonitor, error) {
	ctx, cancel := context.WithTimeout(ctx, monitorStatisticsRoundTimeout)
	defer cancel()
	ids := monitorStatisticsGroupIDs(inputs.groups)
	start := monitorWindowStart(now, config)
	end := monitorWindowEnd(now, config).Add(time.Nanosecond)
	source := publicMonitorSourceScope(inputs.station)
	if !s.monitorStatisticsCaptureCurrent(inputs, revision) {
		return PublicGroupMonitor{}, errMonitorConfigurationChanged
	}
	coverage, err := s.readPublicMonitorCoverage(ctx, inputs, ids, start, end, revision)
	if err != nil {
		return PublicGroupMonitor{}, err
	}
	// Display aggregation is opportunistic. If the heavy projection fails, keep
	// the caller's history untouched and continue planning from coverage only.
	view, projectionErr := s.projectPublicMonitorStatistics(ctx, inputs, config, now, ids, coverage, revision)
	displayAvailable := projectionErr == nil
	if displayAvailable {
		s.storePublicMonitorRevision(inputs.station.ID, config.key, view, revision, inputs.scope)
	}
	if err := ctx.Err(); err != nil {
		return PublicGroupMonitor{}, err
	}
	if !s.monitorStatisticsCaptureCurrent(inputs, revision) {
		return PublicGroupMonitor{}, errMonitorConfigurationChanged
	}
	// Long ranges on the same station share one bounded collector. Another range
	// can immediately project committed intervals without duplicating reads.
	s.monitorStatisticsMu.Lock()
	if s.monitorStatisticsRunning == nil {
		s.monitorStatisticsRunning = make(map[uint]bool)
	}
	if s.monitorStatisticsRunning[inputs.station.ID] {
		s.monitorStatisticsMu.Unlock()
		if !displayAvailable {
			return PublicGroupMonitor{}, projectionErr
		}
		return view, nil
	}
	s.monitorStatisticsRunning[inputs.station.ID] = true
	s.monitorStatisticsMu.Unlock()
	defer func() {
		s.monitorStatisticsMu.Lock()
		delete(s.monitorStatisticsRunning, inputs.station.ID)
		s.monitorStatisticsMu.Unlock()
	}()
	apiKey, err := s.cipher.Decrypt(inputs.station.APIKeyCipher)
	if err != nil {
		return view, err
	}
	plan := monitorStatisticsPlan(coverage, ids, start, end, now)
	capture := monitorMetricCapture{inputs: inputs, revision: revision}
	var kindContexts [2]context.Context
	var pending [2][]monitorStatisticsInterval
	var cursorKeys [2]string
	for _, job := range plan {
		pending[job.kind] = append(pending[job.kind], job)
	}
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		background := context.WithValue(ctx, monitorBackgroundCollectionKey{}, true)
		kindContexts[kind], _ = withMonitorScanBudget(background)
		cursorKeys[kind] = fmt.Sprintf("%d:%s:%s:%d", inputs.station.ID, source, config.key, kind)
		s.monitorStatisticsMu.Lock()
		last := s.monitorStatisticsCursors[cursorKeys[kind]]
		s.monitorStatisticsMu.Unlock()
		pending[kind] = rotateMonitorStatisticsJobs(pending[kind], last, now)
	}
	s.publishMonitorStatisticsRanges(ctx, inputs, revision, config.key, now)
	lastProjection := time.Now()
	var collectionErr error
	var lastDates [2]string
	attempts := 0
	attemptLimit := monitorStatisticsAttemptLimit(pending)
	nextKind := monitorFetchUsage
	for attempts < attemptLimit && ctx.Err() == nil {
		kind := nextKind
		if len(pending[kind]) == 0 {
			kind = 1 - kind
		}
		if len(pending[kind]) == 0 {
			break
		}
		// Alternate log types within the bounded round. A slow usage date must
		// leave an opportunity for request-errors and vice versa.
		nextKind = 1 - kind
		if err := monitorBudgetFor(kindContexts[kind]).checkNextPage(); err != nil {
			collectionErr = err
			pending[kind] = nil
			continue
		}
		job := pending[kind][0]
		pending[kind] = pending[kind][1:]
		if !job.recovery {
			lastDates[kind] = job.start.UTC().Format(time.DateOnly)
		}
		if job.recovery || s.monitorStatisticsScopedJob(inputs.station.ID, source, job, time.Now()) {
			originalGroups := append([]int64(nil), job.groups...)
			job = s.monitorStatisticsGroupJob(inputs.station.ID, source, job)
			if len(job.groups) == 1 && len(originalGroups) > 1 {
				remaining := job
				remaining.recovery = true
				remaining.groups = make([]int64, 0, len(originalGroups)-1)
				for _, id := range originalGroups {
					if id != job.groups[0] {
						remaining.groups = append(remaining.groups, id)
					}
				}
				if len(remaining.groups) > 0 {
					// Complete more peers on this date before probing another date.
					// The outer kind alternation and bounded round still apply.
					pending[kind] = append([]monitorStatisticsInterval{remaining}, pending[kind]...)
				}
			}
		}
		// The bounded page probe uses the shared kind budget. A successful EOF
		// is saved under the round deadline and its independent write budget.
		err := s.collectMonitorStatistics(kindContexts[kind], capture, apiKey, job)
		attempts++
		if err != nil {
			collectionErr = err
			issue := monitorCollectionIssue(err)
			var status remoteHTTPStatusError
			authFailure := errors.As(err, &status) && (status == http.StatusUnauthorized || status == http.StatusForbidden)
			if issue == "rate_limited" || authFailure || errors.Is(err, errMonitorConfigurationChanged) || ctx.Err() != nil {
				break
			}
			if len(job.groups) > 1 {
				s.rememberMonitorStatisticsScoped(inputs.station.ID, source, job, time.Now())
				// Retain the whole group set. Each recovery attempt selects one
				// group and returns the others to this kind's bounded queue.
				job.recovery = true
				pending[kind] = append([]monitorStatisticsInterval{job}, pending[kind]...)
			}
			continue
		}
		// Publish each successful segment before moving to a slower date. The
		// database read keeps metrics and exact coverage in one transaction.
		if projected, readErr := s.readPublicMonitorStatistics(ctx, inputs, config, now, revision); readErr == nil {
			view = projected
			displayAvailable = true
			s.storePublicMonitorRevision(inputs.station.ID, config.key, view, revision, inputs.scope)
			if !s.monitorStatisticsCaptureCurrent(inputs, revision) {
				return PublicGroupMonitor{}, errMonitorConfigurationChanged
			}
		} else {
			projectionErr = readErr
		}
		if time.Since(lastProjection) >= groupMonitorCacheTTL {
			s.publishMonitorStatisticsRanges(ctx, inputs, revision, config.key, time.Now().UTC())
			lastProjection = time.Now()
		}
	}
	s.publishMonitorStatisticsRanges(ctx, inputs, revision, config.key, time.Now().UTC())
	s.monitorStatisticsMu.Lock()
	if s.monitorStatisticsCursors == nil {
		s.monitorStatisticsCursors = make(map[string]string)
	}
	if len(s.monitorStatisticsCursors) >= 512 {
		// Scheduling hints carry no coverage. Durable measurements stay intact.
		s.monitorStatisticsCursors = make(map[string]string)
	}
	for kind, marker := range lastDates {
		if marker != "" {
			s.monitorStatisticsCursors[cursorKeys[kind]] = marker
		}
	}
	prune := time.Since(s.monitorStatisticsPrunedAt) >= time.Hour
	if prune {
		s.monitorStatisticsPrunedAt = time.Now()
	}
	s.monitorStatisticsMu.Unlock()
	if prune {
		pruneCtx, stop := context.WithTimeout(ctx, 3*time.Second)
		_ = s.monitorStatisticsStore.PruneMonitorStatistics(pruneCtx, time.Now().UTC())
		stop()
	}
	if !displayAvailable {
		return PublicGroupMonitor{}, projectionErr
	}
	if collectionErr != nil && !publicMonitorComplete(view) {
		for index := range view.Groups {
			if !view.Groups[index].DataComplete {
				view.Groups[index].CollectionIssue = monitorCollectionIssue(collectionErr)
			}
		}
		// A newer retained projection may win the display race in the same scope.
		s.storePublicMonitorRevision(inputs.station.ID, config.key, view, revision, inputs.scope)
		if !s.monitorStatisticsCaptureCurrent(inputs, revision) {
			return PublicGroupMonitor{}, errMonitorConfigurationChanged
		}
	}
	return view, nil
}
