package relay

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const monitorBucketDuration = 5 * time.Minute
const monitorBucketCount = 18

// Sub2API allows 1000 usage rows per page, but caps request errors at 500.
// Use each endpoint's limit so busy groups do not exhaust the page budget early.
const monitorWindowPageSize = 1000
const monitorWindowErrorPageSize = 500
const monitorWindowMaxPages = 100
const monitorBackgroundMaxPages = 200

func monitorWindowPageLimit(ctx context.Context) int {
	if monitorIsBackgroundCollection(ctx) {
		return monitorBackgroundMaxPages
	}
	return monitorWindowMaxPages
}

const minCacheSampleRequests = 50
const minCachePromptTokens = 10_000_000
const recentCacheSampleRequests = 20

const publicMonitorDefaultRange = "90m"

type monitorWindowConfig struct {
	key            string
	windowDuration time.Duration
	bucketDuration time.Duration
	bucketCount    int
	calendarStart  time.Time
	calendarEnd    time.Time
}

func monitorWindowConfigFor(raw string) (monitorWindowConfig, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "90m":
		return monitorWindowConfig{key: "90m", windowDuration: 90 * time.Minute, bucketDuration: 5 * time.Minute, bucketCount: 18}, true
	case "yesterday":
		return monitorWindowConfigAt(time.Now(), monitorWindowConfig{key: "yesterday", bucketDuration: time.Hour}), true
	case "24h":
		return monitorWindowConfig{key: "24h", windowDuration: 24 * time.Hour, bucketDuration: time.Hour, bucketCount: 24}, true
	case "7d":
		return monitorWindowConfig{key: "7d", windowDuration: 7 * 24 * time.Hour, bucketDuration: 6 * time.Hour, bucketCount: 28}, true
	case "30d":
		return monitorWindowConfig{key: "30d", windowDuration: 30 * 24 * time.Hour, bucketDuration: 24 * time.Hour, bucketCount: 30}, true
	default:
		return monitorWindowConfig{}, false
	}
}

// NormalizePublicMonitorRange validates and canonicalizes the public range query.
func NormalizePublicMonitorRange(raw string) (string, bool) {
	config, ok := monitorWindowConfigFor(raw)
	return config.key, ok
}

func monitorWindowConfigAt(now time.Time, config monitorWindowConfig) monitorWindowConfig {
	if config.key == "yesterday" {
		local := now.In(time.Local)
		end := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.Local)
		config.calendarStart, config.calendarEnd = end.AddDate(0, 0, -1), end
		config.windowDuration = end.Sub(config.calendarStart)
		config.bucketDuration = time.Hour
		config.bucketCount = int((config.windowDuration + time.Hour - 1) / time.Hour)
	}
	return config
}

func monitorWindowStart(now time.Time, config monitorWindowConfig) time.Time {
	if !config.calendarStart.IsZero() {
		return config.calendarStart
	}
	return now.Truncate(config.bucketDuration).Add(-time.Duration(config.bucketCount-1) * config.bucketDuration)
}

func monitorWindowEnd(now time.Time, config monitorWindowConfig) time.Time {
	if !config.calendarEnd.IsZero() {
		// Raw event APIs and aggregation use an inclusive upper bound.
		return config.calendarEnd.Add(-time.Nanosecond)
	}
	return now
}

func publicMonitorViewMatchesCurrentCalendar(view PublicGroupMonitor, now time.Time) bool {
	if view.Range != "yesterday" {
		return true
	}
	config := monitorWindowConfigAt(now, monitorWindowConfig{key: "yesterday"})
	for _, group := range view.Groups {
		if len(group.Buckets) != config.bucketCount || !group.Buckets[0].StartAt.Equal(config.calendarStart) || !group.Buckets[len(group.Buckets)-1].EndAt.Equal(config.calendarEnd) {
			return false
		}
	}
	return true
}

type PublicGroupMonitorBucket struct {
	StartAt      time.Time `json:"start_at"`
	EndAt        time.Time `json:"end_at"`
	Total        int       `json:"total"`
	SuccessCount int       `json:"success_count"`
	FailureCount int       `json:"failure_count"`
	Availability *float64  `json:"availability,omitempty"`
	FirstTokenMS *int64    `json:"first_token_ms,omitempty"`
	DurationMS   *int64    `json:"duration_ms,omitempty"`
	DataComplete bool      `json:"data_complete"`
}

// Read the requested window, rather than treating the most recent calls as a
// complete time series. A bounded fetch is reported as incomplete, never healthy.
func (s *Service) fetchMonitorWindow(ctx context.Context, baseURL, key string, groupID int64, kind monitorFetchKind, now time.Time) ([]monitorEvent, error) {
	config, _ := monitorWindowConfigFor(publicMonitorDefaultRange)
	return s.fetchMonitorWindowForConfig(ctx, baseURL, key, groupID, kind, now, config)
}

func (s *Service) fetchMonitorWindowForConfig(ctx context.Context, baseURL, key string, groupID int64, kind monitorFetchKind, now time.Time, config monitorWindowConfig) ([]monitorEvent, error) {
	since := monitorWindowStart(now, config)
	if config.key == "yesterday" {
		// Public projections provide the bounded cache. Re-read the fixed day
		// rather than incrementing a sliding raw-event watermark into today.
		return s.fetchMonitorInterval(ctx, baseURL, key, groupID, kind, since, monitorWindowEnd(now, config))
	}
	cacheKey := monitorWindowCacheKey(baseURL, key, groupID, kind, config.key)
	previous, reusable := s.cachedMonitorWindow(cacheKey, since, now)
	fetchSince := since
	if reusable {
		// Re-read a complete overlap to pick up late-finishing requests and errors.
		fetchSince = previous.End.Add(-monitorWindowOverlap)
		if fetchSince.Before(since) {
			fetchSince = since
		}
	}
	events, err := s.fetchMonitorInterval(ctx, baseURL, key, groupID, kind, fetchSince, now)
	if reusable || (err != nil && !previous.End.IsZero()) {
		// Preserve known rows after a failed delta or mandatory full refresh.
		// Stale coverage is display-only: it never changes the full-read start
		// or advances either watermark until a complete replacement succeeds.
		events = mergeMonitorWindowEvents(previous.Events, events, since, now, fetchSince, err == nil)
	}
	if err == nil {
		fullReadAt, completedAt := now, time.Time{}
		if reusable {
			fullReadAt, completedAt = previous.FullReadAt, previous.FullReadCompletedAt
		} else if monitorIsBackgroundCollection(ctx) {
			completedAt = time.Now()
		}
		s.storeMonitorWindow(cacheKey, monitorWindowSnapshot{Start: since, End: now, FullReadAt: fullReadAt, FullReadCompletedAt: completedAt, Events: events})
	}
	return events, err
}

func (s *Service) fetchMonitorInterval(ctx context.Context, baseURL, key string, groupID int64, kind monitorFetchKind, since, now time.Time) (events []monitorEvent, resultErr error) {
	ctx, scanBudget := newMonitorScanBudget(ctx)
	events = []monitorEvent{}
	started := time.Now()
	pageNumber, fetched, eventBytes := 0, 0, 0
	var previousTimestamp time.Time
	var validationStarted time.Time
	defer func() {
		if !validationStarted.IsZero() {
			scanBudget.addActive(validationStarted)
		}
		if resultErr == nil {
			resultErr = ctx.Err()
			if resultErr == nil {
				resultErr = scanBudget.check()
			}
		}
		// One bounded summary per shared scan: never log request URLs, API keys,
		// upstream payloads, event identities or raw error strings.
		if groupID == monitorAllGroups && s.adminReadLogger != nil {
			source := monitorSourceKey(baseURL, key)
			if len(source) > 12 {
				source = source[:12]
			}
			logKind, issue := "usage", "none"
			if kind == monitorFetchErrors {
				logKind = "request_errors"
			}
			if resultErr != nil {
				issue = monitorCollectionIssue(resultErr)
			}
			s.adminReadLogger.Info("relay monitor shared scan finished", "source_ref", source,
				"kind", logKind, "background", monitorIsBackgroundCollection(ctx),
				"pages", pageNumber, "rows", fetched, "events", len(events),
				"elapsed_ms", time.Since(started).Milliseconds(), "issue", issue,
				"gate_wait_ms", time.Duration(scanBudget.gateNS.Load()).Milliseconds(),
				"http_decode_ms", time.Duration(scanBudget.httpNS.Load()).Milliseconds(),
				"active_ms", time.Duration(scanBudget.activeNS.Load()).Milliseconds(),
				"window_start", since, "window_end", now, "oldest_row", previousTimestamp)
		}
	}()
	path := "/api/v1/admin/usage"
	pageSize := monitorWindowPageSize
	query := url.Values{
		"group_id":   {strconv.FormatInt(groupID, 10)},
		"sort_by":    {"created_at"},
		"sort_order": {"desc"},
	}
	if kind == monitorFetchErrors {
		path = "/api/v1/admin/ops/request-errors"
		pageSize = monitorWindowErrorPageSize
		// The ops API ignores date-only filters and otherwise defaults to one hour.
		query.Set("start_time", since.Format(time.RFC3339Nano))
		query.Set("end_time", now.Format(time.RFC3339Nano))
	} else if setClosedCalendarDates(query, since, now.Add(time.Nanosecond)) {
		// Yesterday is one native local date; Sub2API ignores timestamp filters.
	} else {
		// Date filters are interpreted in the requested timezone by Sub2API.
		// Explicit UTC prevents a different server timezone from silently omitting
		// part of the first or last day; exact boundaries are still clipped locally.
		query.Set("timezone", "UTC")
		query.Set("start_date", since.UTC().Format("2006-01-02"))
		query.Set("end_date", now.UTC().Format("2006-01-02"))
	}
	if groupID == monitorAllGroups {
		query.Del("group_id")
	}
	query.Set("page_size", strconv.Itoa(pageSize))
	pages := newMonitorIntervalPages(ctx, s, baseURL, key, path, query, groupID, kind)
	defer func() {
		if !validationStarted.IsZero() {
			scanBudget.addActive(validationStarted)
			validationStarted = time.Time{}
		}
		pages.close()
	}()
	seen := map[string]struct{}{}
	seenRows := map[string]struct{}{}
	seenPages := map[[32]byte]struct{}{}
	for nextPage := 1; nextPage <= monitorWindowPageLimit(ctx); nextPage++ {
		if err := scanBudget.check(); err != nil {
			return events, err
		}
		pageNumber = nextPage
		page, err := pages.next(pageNumber)
		if err != nil {
			return events, err
		}
		validationStarted = time.Now()
		count, total, declaredPages, actualPage, actualPageSize := len(page.rows), page.total, page.pages, page.pageNumber, page.pageSize
		if total < 0 || declaredPages < 0 || actualPage < 0 || actualPageSize < 0 ||
			(actualPage > 0 && actualPage != pageNumber) || (declaredPages > 0 && pageNumber > declaredPages) ||
			(actualPageSize > 0 && count > actualPageSize) {
			return events, errMonitorInvalidPagination
		}
		fetched += count
		reachedStart := false
		var lastInPage time.Time
		newRows := 0
		var signature strings.Builder
		for _, row := range page.rows {
			fmt.Fprintf(&signature, "%d:%d:%q:%q:%q\n", row.id, row.groupID, row.requestID, row.clientRequestID, row.stamp)
			at, ok := parseMonitorTime(row.stamp)
			if !ok {
				return events, errMonitorInvalidResponse
			}
			rowKey := ""
			if row.id != 0 {
				rowKey = strconv.FormatInt(row.id, 10)
				if groupID == monitorAllGroups {
					rowKey = strconv.FormatInt(row.groupID, 10) + ":" + rowKey
				}
			}
			_, repeated := seenRows[rowKey]
			if rowKey == "" || !repeated {
				newRows++
				if rowKey != "" {
					seenRows[rowKey] = struct{}{}
				}
			}
			if groupID == monitorAllGroups && row.groupID <= 0 {
				return events, errMonitorMissingGroup
			}
			if groupID != monitorAllGroups && row.groupID != 0 && row.groupID != groupID {
				// Compatible upstreams can include unrelated groups. Ignore them
				// without letting an old foreign row truncate this group's window.
				continue
			}
			if !lastInPage.IsZero() && at.After(lastInPage) {
				return events, errMonitorInvalidResponse
			}
			lastInPage = at
			if rowKey == "" || !repeated {
				if !previousTimestamp.IsZero() && at.After(previousTimestamp) {
					return events, errMonitorInvalidResponse
				}
				previousTimestamp = at
			}
			if at.Before(since) {
				reachedStart = true
			}
		}
		if count > 0 {
			digest := sha256.Sum256([]byte(signature.String()))
			if _, repeated := seenPages[digest]; repeated || newRows == 0 {
				return events, errMonitorInvalidPagination
			}
			seenPages[digest] = struct{}{}
		}
		for _, event := range page.events {
			if event.createdAt.Before(since) || event.createdAt.After(now) {
				continue
			}
			id := monitorWindowEventKey(event)
			if groupID == monitorAllGroups && id != "" {
				id = strconv.FormatInt(event.groupID, 10) + ":" + id
			}
			if id != "" {
				if _, ok := seen[id]; ok {
					continue
				}
				seen[id] = struct{}{}
			}
			eventBytes += monitorEventBytes(event)
			if len(events) >= monitorWindowCacheEvents || eventBytes > monitorWindowCacheBytes {
				return events, errMonitorPaginationLimit
			}
			events = append(events, event)
		}
		if reachedStart {
			return events, nil
		}
		if count == 0 || (declaredPages > 0 && pageNumber >= declaredPages) {
			if fetched < total || (declaredPages > 0 && pageNumber < declaredPages) {
				return events, errMonitorInvalidPagination
			}
			return events, nil
		}
		if declaredPages == 0 && total > 0 && fetched >= total {
			return events, nil
		}
		if declaredPages == 0 && total == 0 && actualPageSize > 0 && count < actualPageSize {
			return events, nil
		}
		lookahead := 1
		// Usage has only date filters: live inserts can move OFFSET positions,
		// so all usage pages remain sequential. Only the errors endpoint has a
		// fixed RFC3339 cutoff; require two full pages before its small lookahead.
		// Small/unknown/clamped responses stay sequential.
		if kind == monitorFetchErrors && pageNumber >= 2 && actualPageSize == pageSize && count == pageSize {
			lookahead = monitorPageLookahead
			if declaredPages > 0 && total != pageNumber*actualPageSize+1 {
				lookahead = min(lookahead, declaredPages-pageNumber)
			}
		}
		scanBudget.addActive(validationStarted)
		validationStarted = time.Time{}
		if err := scanBudget.check(); err != nil {
			return events, err
		}
		pages.prefetch(pageNumber, lookahead)
		// Without reliable pagination metadata, a non-empty short page may be
		// server-clamped. Confirm EOF with an empty page rather than inheriting
		// false complete coverage into subsequent incremental reads.
	}
	return events, errMonitorPaginationLimit
}

type cacheRateSummary struct {
	Rate               *float64
	SampleCount        int
	PromptTokens       int64
	ReadTokens         int64
	RatePromptTokens   int64
	RateReadTokens     int64
	RecentSampleCount  int
	RecentPromptTokens int64
	RecentReadTokens   int64
}

type cacheRateSample struct {
	createdAt    time.Time
	promptTokens int64
	readTokens   int64
}

func buildMonitorBuckets(usage, failures []monitorEvent, complete bool, now time.Time) ([]PublicGroupMonitorBucket, *float64, *int64, cacheRateSummary) {
	config, _ := monitorWindowConfigFor(publicMonitorDefaultRange)
	return buildMonitorBucketsForConfig(usage, failures, complete, complete, now, config)
}

func buildMonitorBucketsForConfig(usage, failures []monitorEvent, complete, cacheComplete bool, now time.Time, config monitorWindowConfig) ([]PublicGroupMonitorBucket, *float64, *int64, cacheRateSummary) {
	failures = filterRecoveredMonitorFailures(usage, failures)
	events := append(append(make([]monitorEvent, 0, len(usage)+len(failures)), usage...), failures...)
	return buildMonitorBucketsFromEvents(events, complete, cacheComplete, now, config)
}

func buildMonitorBucketsFromEvents(events []monitorEvent, complete, cacheComplete bool, now time.Time, config monitorWindowConfig) ([]PublicGroupMonitorBucket, *float64, *int64, cacheRateSummary) {
	start := monitorWindowStart(now, config)
	until := monitorWindowEnd(now, config)
	buckets := make([]PublicGroupMonitorBucket, config.bucketCount)
	for index := range buckets {
		buckets[index] = PublicGroupMonitorBucket{
			StartAt:      start.Add(time.Duration(index) * config.bucketDuration),
			EndAt:        start.Add(time.Duration(index+1) * config.bucketDuration),
			DataComplete: complete,
		}
		if !config.calendarEnd.IsZero() && buckets[index].EndAt.After(config.calendarEnd) {
			buckets[index].EndAt = config.calendarEnd
		}
	}
	firstSums := make([]int64, config.bucketCount)
	durationSums := make([]int64, config.bucketCount)
	firstCounts := make([]int64, config.bucketCount)
	durationCounts := make([]int64, config.bucketCount)
	cacheSamples := make([]cacheRateSample, 0)
	var allFirst, allFirstCount int64
	for _, event := range events {
		if event.createdAt.Before(start) || event.createdAt.After(until) {
			continue
		}
		index := int(event.createdAt.Sub(start) / config.bucketDuration)
		if event.createdAt.Equal(until) || index >= len(buckets) {
			index = len(buckets) - 1
		}
		if index < 0 || index >= len(buckets) {
			continue
		}
		bucket := &buckets[index]
		bucket.Total++
		if !event.success {
			bucket.FailureCount++
			continue
		}
		bucket.SuccessCount++
		if event.stream && !isCacheSampleModelExcluded(event.model) {
			promptTokens := event.inputTokens + event.cacheReadTokens + event.cacheCreationTokens
			if promptTokens > 0 {
				cacheSamples = append(cacheSamples, cacheRateSample{createdAt: event.createdAt, promptTokens: promptTokens, readTokens: event.cacheReadTokens})
			}
		}
		if event.firstTokenMS != nil && *event.firstTokenMS >= 0 {
			firstSums[index] += *event.firstTokenMS
			firstCounts[index]++
		}
		if event.durationMS != nil && *event.durationMS >= 0 {
			durationSums[index] += *event.durationMS
			durationCounts[index]++
		}
	}
	for index := range buckets {
		bucket := &buckets[index]
		if bucket.Total > 0 {
			value := float64(bucket.SuccessCount) / float64(bucket.Total)
			bucket.Availability = &value
		}
		if firstCounts[index] > 0 {
			value := firstSums[index] / firstCounts[index]
			bucket.FirstTokenMS = &value
		}
		if durationCounts[index] > 0 {
			value := durationSums[index] / durationCounts[index]
			bucket.DurationMS = &value
		}
		allFirst += firstSums[index]
		allFirstCount += firstCounts[index]
	}
	cacheSummary := summarizeCacheRateSamples(cacheSamples, cacheComplete)
	var first *int64
	if allFirstCount > 0 {
		value := allFirst / allFirstCount
		first = &value
	}
	return buckets, cacheSummary.Rate, first, cacheSummary
}

func summarizeCacheRateSamples(samples []cacheRateSample, complete bool) cacheRateSummary {
	var summary cacheRateSummary
	for _, sample := range samples {
		summary.SampleCount++
		summary.PromptTokens += sample.promptTokens
		summary.ReadTokens += sample.readTokens
	}
	if cacheSampleStatus(summary.SampleCount, summary.PromptTokens, complete) != cacheSampleStatusReady {
		return summary
	}

	summary.RatePromptTokens = summary.PromptTokens
	summary.RateReadTokens = summary.ReadTokens
	overallRate := float64(summary.ReadTokens) / float64(summary.PromptTokens)
	summary.Rate = &overallRate

	if len(samples) < recentCacheSampleRequests {
		return summary
	}
	recent := latestMonitorItems(samples, recentCacheSampleRequests, func(sample cacheRateSample) time.Time { return sample.createdAt })
	for _, sample := range recent {
		summary.RecentSampleCount++
		summary.RecentPromptTokens += sample.promptTokens
		summary.RecentReadTokens += sample.readTokens
	}
	recentRate := float64(summary.RecentReadTokens) / float64(summary.RecentPromptTokens)
	if recentRate > overallRate {
		summary.Rate = &recentRate
		summary.RatePromptTokens = summary.RecentPromptTokens
		summary.RateReadTokens = summary.RecentReadTokens
	}
	return summary
}

func isCacheSampleModelExcluded(model string) bool {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "gpt-5.6-luna", "gpt-6-luna":
		return true
	default:
		return false
	}
}

const (
	cacheSampleStatusReady        = "ready"
	cacheSampleStatusInsufficient = "insufficient"
	cacheSampleStatusIncomplete   = "incomplete"
)

func cacheSampleStatus(sampleCount int, promptTokens int64, complete bool) string {
	if !complete {
		return cacheSampleStatusIncomplete
	}
	if sampleCount <= minCacheSampleRequests || promptTokens <= minCachePromptTokens {
		return cacheSampleStatusInsufficient
	}
	return cacheSampleStatusReady
}
