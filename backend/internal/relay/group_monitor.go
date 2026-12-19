package relay

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

const (
	groupMonitorLimit    = 60
	groupMonitorCacheTTL = 15 * time.Second
	groupMonitorWorkers  = 6
	// Leave time for aggregation and JSON projection before the caller's 30s deadline.
	groupMonitorCollectTimeout = 28 * time.Second
	// Snapshot readers never wait for upstream I/O. Their bounded background
	// refresh must survive a full high-volume window and shared read pacing.
	groupMonitorBackgroundTimeout = 15 * time.Minute
)

type monitorBackgroundCollectionKey struct{}

func monitorCollectionTimeout(background bool) time.Duration {
	if background {
		return groupMonitorBackgroundTimeout
	}
	return groupMonitorCollectTimeout
}

func monitorIsBackgroundCollection(ctx context.Context) bool {
	background, _ := ctx.Value(monitorBackgroundCollectionKey{}).(bool)
	return background
}

// PublicGroupMonitor is deliberately a small, non-sensitive projection of the
// relay station. It contains no users, accounts, API keys, IPs, or raw errors.
type PublicGroupMonitor struct {
	StationID        uint                      `json:"station_id"`
	StationName      string                    `json:"station_name"`
	Range            string                    `json:"range"`
	ConfigurationKey string                    `json:"configuration_key"`
	UpdatedAt        time.Time                 `json:"updated_at"`
	Groups           []PublicGroupMonitorGroup `json:"groups"`
	Summary          PublicGroupMonitorSummary `json:"summary"`
	// SummaryComplete is false for mixed-time per-group historical fallback;
	// counts are then intentionally unknown instead of a fabricated aggregate.
	SummaryComplete bool `json:"summary_complete"`
	// A mixed per-group projection may retain a separately completed station
	// summary. Its original timestamp never becomes current collection coverage.
	LastCompleteSummary *PublicGroupMonitorLastCompleteSummary `json:"last_complete_summary,omitempty"`
	Stale               bool                                   `json:"stale,omitempty"`
	Refreshing          bool                                   `json:"refreshing"`
}

// PublicGroupMonitorLastCompleteSummary contains only aggregate public metrics
// from one completed station frame, never raw logs or private event watermarks.
type PublicGroupMonitorLastCompleteSummary struct {
	StationID        uint                      `json:"station_id"`
	Range            string                    `json:"range"`
	ConfigurationKey string                    `json:"configuration_key"`
	GroupIDs         []int64                   `json:"group_ids"`
	UpdatedAt        time.Time                 `json:"updated_at"`
	GroupCount       int                       `json:"group_count"`
	Summary          PublicGroupMonitorSummary `json:"summary"`
	Availability     *float64                  `json:"availability"`
	CacheRate        *float64                  `json:"cache_rate"`
	CacheGroupCount  int                       `json:"cache_group_count"`
}

type PublicGroupMonitorSummary struct {
	Total       int `json:"total"`
	Available   int `json:"available"`
	Degraded    int `json:"degraded"`
	Unavailable int `json:"unavailable"`
	Idle        int `json:"idle"`
	Disabled    int `json:"disabled"`
	Unknown     int `json:"unknown"`
}

type PublicGroupMonitorGroup struct {
	ExternalID            int64                      `json:"external_id"`
	Name                  string                     `json:"name"`
	Description           string                     `json:"description,omitempty"`
	Platform              string                     `json:"platform,omitempty"`
	RateMultiplier        float64                    `json:"rate_multiplier"`
	Enabled               bool                       `json:"enabled"`
	GroupStatus           string                     `json:"group_status,omitempty"`
	Status                string                     `json:"status"`
	DataComplete          bool                       `json:"data_complete"`
	Stale                 bool                       `json:"stale,omitempty"`
	CollectionIssue       string                     `json:"collection_issue,omitempty"`
	UpdatedAt             time.Time                  `json:"updated_at"`
	LatestCallAt          *time.Time                 `json:"latest_call_at,omitempty"`
	SuccessCount          int                        `json:"success_count"`
	FailureCount          int                        `json:"failure_count"`
	ConsecutiveFailures   int                        `json:"consecutive_failures"`
	FailureSummary        string                     `json:"-"`
	Calls                 []PublicGroupMonitorCall   `json:"calls"`
	Buckets               []PublicGroupMonitorBucket `json:"buckets"`
	CacheRate             *float64                   `json:"cache_rate,omitempty"`
	CacheSampleCount      int                        `json:"cache_sample_count"`
	CachePromptTokens     int64                      `json:"cache_prompt_tokens"`
	CacheReadTokens       int64                      `json:"cache_read_tokens"`
	CacheRatePromptTokens int64                      `json:"cache_rate_prompt_tokens"`
	CacheRateReadTokens   int64                      `json:"cache_rate_read_tokens"`
	CacheSampleStatus     string                     `json:"cache_sample_status"`
	FirstTokenMS          *int64                     `json:"first_token_ms,omitempty"`
	SourceCollectedAt     *time.Time                 `json:"source_collected_at,omitempty"`
	SourceUpdatedAt       *time.Time                 `json:"source_updated_at,omitempty"`
	// Collection time is independent of UpdatedAt, which is the window cutoff
	// (and remains fixed throughout the day for yesterday).
	collectedAt time.Time
}

type PublicGroupMonitorCall struct {
	Success      bool      `json:"success"`
	CreatedAt    time.Time `json:"created_at"`
	Model        string    `json:"model,omitempty"`
	FirstTokenMS *int64    `json:"first_token_ms,omitempty"`
	DurationMS   *int64    `json:"duration_ms,omitempty"`
}

type publicMonitorCacheEntry struct {
	ExpiresAt          time.Time
	RetainUntil        time.Time
	Revision           uint64
	Scope              string
	View               PublicGroupMonitor
	LastKnown          *PublicGroupMonitor
	LastKnownUntil     time.Time
	LastKnownExpiresAt time.Time
	EstimatedBytes     int64
}

type monitorEvent struct {
	groupID             int64
	rowID               int64
	success             bool
	createdAt           time.Time
	model               string
	requestID           string
	clientRequestID     string
	stream              bool
	firstTokenMS        *int64
	durationMS          *int64
	failureReason       string
	cacheReadTokens     int64
	inputTokens         int64
	cacheCreationTokens int64
}

type monitorModelStats struct {
	failures  int
	successes int
}

const (
	monitorFailureModelUnavailable = "模型当前不可用"
	monitorFailureUpstream         = "上游响应异常"
)

type remoteRequestError struct {
	ID                 int64  `json:"id"`
	RequestID          string `json:"request_id"`
	ClientRequestID    string `json:"client_request_id"`
	CreatedAt          string `json:"created_at"`
	ErrorPhase         string `json:"error_phase"`
	Phase              string `json:"phase"`
	Type               string `json:"type"`
	Message            string `json:"message"`
	ErrorOwner         string `json:"error_owner"`
	StatusCode         int    `json:"status_code"`
	Platform           string `json:"platform"`
	Model              string `json:"model"`
	RequestedModel     string `json:"requested_model"`
	UpstreamModel      string `json:"upstream_model"`
	AccountID          int64  `json:"account_id"`
	GroupID            int64  `json:"group_id"`
	DurationMS         *int64 `json:"duration_ms"`
	TimeToFirstTokenMS *int64 `json:"time_to_first_token_ms"`
}

type remoteRequestErrorPage struct {
	Items []remoteRequestError `json:"items"`
	// Total 是该过滤条件下的失败总数（不只是当前页），用于成功率统计。
	Total    int64 `json:"total"`
	Page     int   `json:"page"`
	Pages    int   `json:"pages"`
	PageSize int   `json:"page_size"`
}

type monitorFetchKind uint8

const (
	monitorFetchUsage monitorFetchKind = iota
	monitorFetchErrors
)

type monitorFetchResult struct {
	index     int
	kind      monitorFetchKind
	usage     []monitorEvent
	errors    []monitorEvent
	err       error
	deferred  bool
	scheduled bool
	scoped    bool
}

// A completed model probe changes presentation, not the source, monitored set or
// log coverage. Keep a running scan and its generation so frequent scheduled
// results cannot continually discard the same high-volume history.
func (s *Service) expirePublicMonitorDisplay(stationID uint) {
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	prefix := fmt.Sprintf("%d:", stationID)
	for key, entry := range s.publicMonitorCache {
		if strings.HasPrefix(key, prefix) {
			entry.ExpiresAt, entry.LastKnownExpiresAt = time.Time{}, time.Time{}
			s.publicMonitorCache[key] = entry
		}
	}
}

func (s *Service) invalidatePublicMonitor(stationID uint) {
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	// Mutations often change only presentation or unrelated account/degradation
	// state. Stop old workers publishing and expire freshness, but let the next
	// authoritative MonitorInputs read decide whether data identity changed.
	if s.publicMonitorRevisions == nil {
		s.publicMonitorRevisions = make(map[uint]uint64)
	}
	s.publicMonitorRevisions[stationID]++
	prefix := fmt.Sprintf("%d:", stationID)
	for key, entry := range s.publicMonitorCache {
		if strings.HasPrefix(key, prefix) {
			entry.Revision = s.publicMonitorRevisions[stationID]
			entry.ExpiresAt, entry.LastKnownExpiresAt = time.Time{}, time.Time{}
			s.publicMonitorCache[key] = entry
		}
	}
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

func (s *Service) invalidatePublicMonitorLocked(stationID uint) {
	if s.publicMonitorRevisions == nil {
		s.publicMonitorRevisions = make(map[uint]uint64)
	}
	s.publicMonitorRevisions[stationID]++
	prefix := fmt.Sprintf("%d:", stationID)
	for key := range s.publicMonitorCache {
		if strings.HasPrefix(key, prefix) {
			delete(s.publicMonitorCache, key)
		}
	}
	// Leave running records in place: invalidation must not hide an active
	// worker from the global concurrency limit. Its revision prevents publish.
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

// PublicGroupMonitor keeps the original 90-minute API contract for internal callers.
func (s *Service) PublicGroupMonitor(ctx context.Context, stationID uint) (PublicGroupMonitor, error) {
	return s.PublicGroupMonitorForRange(ctx, stationID, publicMonitorDefaultRange)
}

// PublicGroupMonitorForRange aggregates a public monitor window without exposing
// upstream credentials, raw errors, accounts, or request identifiers.
func (s *Service) PublicGroupMonitorForRange(ctx context.Context, stationID uint, rawRange string) (PublicGroupMonitor, error) {
	config, ok := monitorWindowConfigFor(rawRange)
	if !ok {
		return PublicGroupMonitor{}, fmt.Errorf("unsupported monitor range %q", rawRange)
	}
	return s.publicGroupMonitorForRange(ctx, stationID, config, s.monitorRevision(stationID), nil)
}

func (s *Service) publicGroupMonitorForRange(ctx context.Context, stationID uint, config monitorWindowConfig, revision uint64, inputs *publicMonitorInputs) (PublicGroupMonitor, error) {
	return s.loadPublicGroupMonitor(ctx, stationID, config, revision, inputs, false)
}

func (s *Service) loadPublicGroupMonitor(ctx context.Context, stationID uint, config monitorWindowConfig, revision uint64, inputs *publicMonitorInputs, refresh bool) (PublicGroupMonitor, error) {
	cacheKey := fmt.Sprintf("%d:%s", stationID, config.key)
	scope := ""
	if inputs != nil {
		scope = inputs.scope
	}
	if cached, ok := s.cachedPublicMonitorForLoad(cacheKey, revision, scope, time.Now()); ok && !refresh {
		return clonePublicGroupMonitor(cached), nil
	}
	waitTimeout := 30 * time.Second
	if refresh {
		waitTimeout = monitorCollectionTimeout(true) + 2*time.Second
	}
	waitCtx, cancel := context.WithTimeout(ctx, waitTimeout)
	defer cancel()
	if err := waitCtx.Err(); err != nil {
		return PublicGroupMonitor{}, err
	}
	flightKey := fmt.Sprintf("%s:%d:%s", cacheKey, revision, scope)
	resultCh := s.publicMonitorFlights.DoChan(flightKey, func() (any, error) {
		if cached, ok := s.cachedPublicMonitorForLoad(cacheKey, revision, scope, time.Now()); ok && !refresh {
			return cached, nil
		}
		background, done, ok := s.beginMonitorBackgroundWork()
		if !ok {
			return nil, context.Canceled
		}
		defer done()
		loadCtx, loadCancel := context.WithTimeout(background, monitorCollectionTimeout(refresh))
		defer loadCancel()
		if refresh {
			// Only the owned refresh lifetime cancels shared collection. Ordinary
			// HTTP readers remain independently cancelable without stopping it.
			stop := context.AfterFunc(waitCtx, loadCancel)
			defer stop()
			if waitCtx.Err() != nil {
				loadCancel()
			}
		}
		return s.buildPublicGroupMonitorRevision(loadCtx, stationID, config, revision, inputs, refresh)
	})
	select {
	case <-waitCtx.Done():
		if refresh {
			// Keep the refresh slot occupied until canceled paging/prefetch exits.
			// The worker is independently wall-bounded even when sharing a flight.
			<-resultCh
		}
		return PublicGroupMonitor{}, waitCtx.Err()
	case result := <-resultCh:
		if result.Err != nil {
			return PublicGroupMonitor{}, result.Err
		}
		view, ok := result.Val.(PublicGroupMonitor)
		if !ok {
			return PublicGroupMonitor{}, fmt.Errorf("invalid public monitor result")
		}
		return clonePublicGroupMonitor(view), nil
	}
}

func (s *Service) buildPublicGroupMonitor(ctx context.Context, stationID uint, config monitorWindowConfig) (PublicGroupMonitor, error) {
	return s.buildPublicGroupMonitorRevision(ctx, stationID, config, s.monitorRevision(stationID), nil, false)
}

func (s *Service) buildPublicGroupMonitorRevision(ctx context.Context, stationID uint, config monitorWindowConfig, revision uint64, inputs *publicMonitorInputs, refresh bool) (PublicGroupMonitor, error) {
	ctx, cancel := context.WithTimeout(ctx, monitorCollectionTimeout(refresh))
	defer cancel()
	if refresh {
		ctx = context.WithValue(ctx, monitorBackgroundCollectionKey{}, true)
	}
	now := time.Now().UTC()
	config = monitorWindowConfigAt(now, config)
	cacheKey := fmt.Sprintf("%d:%s", stationID, config.key)
	scope := ""
	if inputs != nil {
		scope = inputs.scope
	}
	if cached, ok := s.cachedPublicMonitorForLoad(cacheKey, revision, scope, now); ok && !refresh {
		return cached, nil
	}
	if s.monitorRevision(stationID) != revision {
		return PublicGroupMonitor{}, errMonitorConfigurationChanged
	}
	var station *storage.RelayStation
	var groups []storage.RelayGroup
	var err error
	if inputs != nil {
		station, groups = &inputs.station, inputs.groups
	} else {
		station, err = s.stations.FindByID(stationID)
		if err != nil {
			return PublicGroupMonitor{}, err
		}
		groups, err = s.stations.ListGroups(stationID)
		if err != nil {
			return PublicGroupMonitor{}, err
		}
		scope = publicMonitorScope(*station, groups)
	}
	view := PublicGroupMonitor{StationID: stationID, StationName: station.Name, Range: config.key, ConfigurationKey: publicMonitorConfigurationKey(scope), UpdatedAt: now, Groups: []PublicGroupMonitorGroup{}}
	monitored := make([]int, 0, len(groups))
	for index := range groups {
		if groups[index].MonitorEnabled {
			monitored = append(monitored, index)
		}
	}
	if len(monitored) == 0 {
		view.Summary.Total = 0
		if !s.storePublicMonitorRevision(stationID, config.key, view, revision, scope) {
			return PublicGroupMonitor{}, errMonitorConfigurationChanged
		}
		return view, nil
	}

	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return PublicGroupMonitor{}, fmt.Errorf("decrypt admin API key: %w", err)
	}
	if refresh {
		monitoredGroups := make([]storage.RelayGroup, len(monitored))
		for index, groupIndex := range monitored {
			monitoredGroups[index] = groups[groupIndex]
		}
		plan := s.newMonitorRecoveryPlan(stationID, revision, station.BaseURL, apiKey, monitoredGroups, allMonitoredIndexes(len(monitored)), config.key)
		ctx = context.WithValue(ctx, monitorRecoveryPlanKey{}, plan)
	}
	ctx = context.WithValue(ctx, monitorStationIdentityKey{}, stationID)
	ctx = context.WithValue(ctx, monitorStationScopeKey{}, scope)
	if refresh {
		progressInputs := publicMonitorInputs{station: *station, scope: scope, groups: make([]storage.RelayGroup, 0, len(monitored))}
		for _, index := range monitored {
			progressInputs.groups = append(progressInputs.groups, groups[index])
		}
		ctx = context.WithValue(ctx, monitorProgressKey{}, s.monitorProgress(ctx, progressInputs, config, revision, now))
		if s.monitorStatisticsStore != nil {
			// Use the same bounded, durable collector for every public range.
			// The legacy 90m scan can otherwise hold this station's refresh slot
			// for nearly the whole round when the shared request queue is busy.
			return s.buildPublicMonitorStatistics(ctx, progressInputs, config, revision, now)
		}
	}

	// Up to four station results per group can be emitted (partial rows plus
	// deferred markers for both kinds), in addition to the two scoped workers.
	// Keep this bounded channel large enough that batch completion cannot block
	// while workers are waiting for jobs to close.
	results := make(chan monitorFetchResult, len(monitored)*6)
	jobs := make(chan struct {
		index int
		kind  monitorFetchKind
	}, len(monitored)*2)
	workerCount := groupMonitorWorkers
	if workerCount > len(monitored)*2 {
		workerCount = len(monitored) * 2
	}
	var workers sync.WaitGroup
	for worker := 0; worker < workerCount; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for job := range jobs {
				group := groups[monitored[job.index]]
				result := monitorFetchResult{index: job.index, kind: job.kind, scoped: true}
				result.usage, result.err = s.fetchMonitorWindowForConfig(ctx, station.BaseURL, apiKey, group.ExternalID, job.kind, now, config)
				if job.kind == monitorFetchErrors {
					result.errors = result.usage
					result.usage = nil
				}
				publishMonitorProgress(ctx, result)
				results <- result
			}
		}()
	}
	// Start the bounded scoped pool before shared scans. A cold subset and a
	// failed shared kind can progress immediately while another kind is slow.
	// Every [group, kind] job is scheduled at most once, with the same fixed cutoff
	// and parent budget; all paths still share the six upstream HTTP slots.
	var scheduleMu sync.Mutex
	scheduled := make([][2]bool, len(monitored))
	schedule := monitorGroupScheduleFunc(func(index int, kind monitorFetchKind) {
		scheduleMu.Lock()
		if scheduled[index][kind] {
			scheduleMu.Unlock()
			return
		}
		scheduled[index][kind] = true
		scheduleMu.Unlock()
		jobs <- struct {
			index int
			kind  monitorFetchKind
		}{index: index, kind: kind}
	})
	ctx = context.WithValue(ctx, monitorGroupScheduleKey{}, schedule)
	batchResults, _ := s.fetchMonitorStationDeltas(ctx, station.BaseURL, apiKey, groups, monitored, now, config)
	batchDone := make([][2]bool, len(monitored))
	for _, result := range batchResults {
		batchDone[result.index][result.kind] = true
		if result.scheduled {
			// The scoped worker was already enqueued by the bounded recovery
			// scheduler. Mark this pair handled so the generic fallback below
			// cannot fan the deferred batch back out to every group.
			continue
		}
		results <- result
	}
	for index := range monitored {
		for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
			if !batchDone[index][kind] {
				schedule(index, kind)
			}
		}
	}
	close(jobs)
	workers.Wait()
	close(results)

	perGroup := make([]monitorGroupFetchState, len(monitored))
	collectedResults := make([]monitorFetchResult, 0, len(monitored)*2)
	for result := range results {
		perGroup[result.index].accept(result)
		collectedResults = append(collectedResults, result)
	}
	if plan, ok := ctx.Value(monitorRecoveryPlanKey{}).(*monitorRecoveryPlan); ok {
		s.finishMonitorRecoveryPlan(plan, collectedResults)
	}
	for index, groupIndex := range monitored {
		item := monitorGroupFromFetch(groups[groupIndex], perGroup[index], now, config)
		view.Groups = append(view.Groups, item)
		switch item.Status {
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
		case "unknown":
			view.Summary.Unknown++
		}
	}
	view.Summary.Total = len(view.Groups)
	view.SummaryComplete = publicMonitorHasCoherentGroups(view)
	// A failed collection is incomplete but no longer running. Detached history
	// tasks are the only work that can still be active after this build returns.
	view.Refreshing = s.monitorBootstrapRunning(*station, groups, config)
	if !s.storePublicMonitorRevision(stationID, config.key, view, revision, scope) {
		return PublicGroupMonitor{}, errMonitorConfigurationChanged
	}
	return view, nil
}

func (s *Service) cachedPublicMonitor(cacheKey string, now time.Time) (PublicGroupMonitor, bool) {
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	cached, ok := s.publicMonitorCache[cacheKey]
	if !ok || !now.Before(cached.ExpiresAt) {
		if ok && !now.Before(cached.RetainUntil) {
			delete(s.publicMonitorCache, cacheKey)
		}
		return PublicGroupMonitor{}, false
	}
	return clonePublicGroupMonitor(cached.View), true
}

func (s *Service) cachedPublicMonitorForLoad(cacheKey string, revision uint64, scope string, now time.Time) (PublicGroupMonitor, bool) {
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	entry, ok := s.publicMonitorCache[cacheKey]
	if !ok || entry.Revision != revision || (scope != "" && entry.Scope != scope) || !now.Before(entry.ExpiresAt) {
		return PublicGroupMonitor{}, false
	}
	if !publicMonitorViewMatchesCurrentCalendar(entry.View, now) {
		return PublicGroupMonitor{}, false
	}
	return clonePublicGroupMonitor(entry.View), true
}

func clonePublicGroupMonitor(view PublicGroupMonitor) PublicGroupMonitor {
	view.LastCompleteSummary = clonePublicMonitorSummary(view.LastCompleteSummary)
	if view.Groups != nil {
		groups := make([]PublicGroupMonitorGroup, len(view.Groups))
		copy(groups, view.Groups)
		for i := range groups {
			group := &groups[i]
			group.LatestCallAt = cloneTimePointer(group.LatestCallAt)
			group.SourceCollectedAt = cloneTimePointer(group.SourceCollectedAt)
			group.SourceUpdatedAt = cloneTimePointer(group.SourceUpdatedAt)
			group.CacheRate = cloneFloat64Pointer(group.CacheRate)
			group.FirstTokenMS = cloneInt64Pointer(group.FirstTokenMS)
			if group.Calls != nil {
				calls := make([]PublicGroupMonitorCall, len(group.Calls))
				copy(calls, group.Calls)
				for j := range calls {
					calls[j].FirstTokenMS = cloneInt64Pointer(calls[j].FirstTokenMS)
					calls[j].DurationMS = cloneInt64Pointer(calls[j].DurationMS)
				}
				group.Calls = calls
			}
			if group.Buckets != nil {
				buckets := make([]PublicGroupMonitorBucket, len(group.Buckets))
				copy(buckets, group.Buckets)
				for j := range buckets {
					buckets[j].Availability = cloneFloat64Pointer(buckets[j].Availability)
					buckets[j].FirstTokenMS = cloneInt64Pointer(buckets[j].FirstTokenMS)
					buckets[j].DurationMS = cloneInt64Pointer(buckets[j].DurationMS)
				}
				group.Buckets = buckets
			}
		}
		view.Groups = groups
	}
	return view
}

func cloneTimePointer(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneInt64Pointer(value *int64) *int64 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneFloat64Pointer(value *float64) *float64 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func (s *Service) storePublicMonitor(stationID uint, rangeKey string, view PublicGroupMonitor) {
	s.storePublicMonitorRevision(stationID, rangeKey, view, s.monitorRevision(stationID), "")
}

func (s *Service) storePublicMonitorRevision(stationID uint, rangeKey string, view PublicGroupMonitor, revision uint64, scope string) bool {
	// Freshness begins when collection finishes; retention is display-only and
	// never advances the private window watermarks or full-read anchors.
	now := time.Now()
	view = clonePublicGroupMonitor(view)
	if scope != "" {
		view.ConfigurationKey = publicMonitorConfigurationKey(scope)
	}
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	if s.publicMonitorRevisions[stationID] != revision {
		return false
	}
	if current, exists := s.publicMonitorScopes[stationID]; exists && scope != "" && current != scope {
		return false
	}
	if s.publicMonitorCache == nil {
		s.publicMonitorCache = make(map[string]publicMonitorCacheEntry)
	}
	cacheKey := fmt.Sprintf("%d:%s", stationID, rangeKey)
	previous, exists := s.publicMonitorCache[cacheKey]
	if exists && previous.Revision == revision && previous.Scope == scope && previous.View.UpdatedAt.After(view.UpdatedAt) {
		return false
	}
	completeAttempt := publicMonitorComplete(view)
	if completeAttempt {
		view.SummaryComplete = true
	}
	entry := publicMonitorCacheEntry{ExpiresAt: now.Add(groupMonitorCacheTTL), RetainUntil: now.Add(publicMonitorRetainTTL), Revision: revision, Scope: scope, View: view}
	if exists && previous.Revision == revision && previous.Scope == scope && now.Before(previous.RetainUntil) {
		entry.View = retainCompletedPublicMonitorGroups(entry.View, previous.View)
		if publicMonitorComplete(previous.View) {
			known := previous.View
			entry.LastKnown, entry.LastKnownUntil = &known, previous.RetainUntil
			entry.LastKnownExpiresAt = previous.ExpiresAt
		} else if previous.LastKnown != nil && now.Before(previous.LastKnownUntil) {
			entry.LastKnown, entry.LastKnownUntil = previous.LastKnown, previous.LastKnownUntil
			entry.LastKnownExpiresAt = previous.LastKnownExpiresAt
		}
	}
	if completeAttempt && publicMonitorComplete(entry.View) {
		entry.LastKnown, entry.LastKnownUntil, entry.LastKnownExpiresAt = nil, time.Time{}, time.Time{}
	}
	entry.EstimatedBytes = estimatePublicMonitorBytes(entry.View)
	if entry.LastKnown != nil {
		entry.EstimatedBytes += estimatePublicMonitorBytes(*entry.LastKnown)
	}
	s.publicMonitorCache[cacheKey] = entry
	s.trimPublicMonitorCacheLocked(now)
	return true
}

func usageMonitorEvents(items []remoteUsage) []monitorEvent {
	events := make([]monitorEvent, 0, len(items))
	for _, item := range items {
		created, ok := parseMonitorTime(item.CreatedAt)
		if !ok {
			continue
		}
		model := strings.TrimSpace(item.RequestedModel)
		if model == "" {
			model = strings.TrimSpace(item.Model)
		}
		first, duration := item.FirstTokenMS, item.DurationMS
		cacheCreation := item.CacheCreationTokens
		if cacheCreation == 0 {
			cacheCreation = item.CacheCreation5mTokens + item.CacheCreation1hTokens
		}
		events = append(events, monitorEvent{groupID: item.GroupID, rowID: item.ID, success: true, createdAt: created, model: model, requestID: strings.TrimSpace(item.RequestID), clientRequestID: strings.TrimSpace(item.ClientRequestID), stream: isStreamingUsage(item), firstTokenMS: &first, durationMS: &duration, cacheReadTokens: item.CacheReadTokens, inputTokens: item.InputTokens, cacheCreationTokens: cacheCreation})
	}
	return events
}

func isStreamingUsage(item remoteUsage) bool {
	if item.Stream {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(string(item.RequestType))) {
	case "stream", "streaming", "sse", "2", "4":
		return true
	default:
		return false
	}
}

var unavailableModel404WithoutID = regexp.MustCompile(`(?i)^(?:the\s+|this\s+|requested\s+)?model\s+(?:(?:is|was)\s+)?(?:not found|does not exist|unavailable|not available|unsupported|not supported|missing|cannot be used|can not be used|can't be used)\b`)
var unavailableModel404WithID = regexp.MustCompile(`(?i)^(?:the\s+|this\s+|requested\s+)?model\s+['"\x60]?([a-z0-9][a-z0-9._:/-]*)['"\x60]?\s+(?:(?:is|was)\s+)?(?:not found|does not exist|unavailable|not available|unsupported|not supported|missing|cannot be used|can not be used|can't be used)\b`)
var noSuchModel404Message = regexp.MustCompile(`(?i)^(?:unsupported|unavailable|unknown|nonexistent|no such)\s+model(?:\s+([a-z0-9][a-z0-9._:/-]*))?\s*[.!?]?$`)
var unavailableModel404ChineseMessage = regexp.MustCompile(`^(?:(?:请求的|所请求的|该|此)\s*)?模型(?:\s+([a-z0-9][a-z0-9._:/-]*))?\s*(?:不存在|不可用|无法使用|不支持|未配置|找不到(?:该)?模型)`)

func normalizeMonitorModelIdentifier(value string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(value), "'\"`"))
}

func trustedUnavailableModelIdentifier(item remoteRequestError, candidate string) bool {
	candidate = normalizeMonitorModelIdentifier(candidate)
	if candidate == "" {
		return true
	}
	knownModels := []string{item.RequestedModel, item.UpstreamModel, item.Model}
	matchedStructuredModel := false
	for _, known := range knownModels {
		known = normalizeMonitorModelIdentifier(known)
		if known == "" {
			continue
		}
		matchedStructuredModel = true
		if candidate == known {
			return true
		}
	}
	if matchedStructuredModel {
		return false
	}
	// A missing structured model field is common in older upstream error rows.
	// Reject common API resource nouns so e.g. "model endpoint not found"
	// cannot be mistaken for a missing inference model. Other identifiers are
	// accepted only in this explicitly model-oriented message grammar.
	switch candidate {
	case "account", "accounts", "endpoint", "endpoints", "route", "routes", "service", "services", "deployment", "deployments", "credential", "credentials", "key", "keys", "token", "tokens", "user", "users", "group", "groups", "channel", "channels", "request", "requests", "resource", "resources", "configuration", "config", "model-list", "models":
		return false
	default:
		return true
	}
}

func isUnavailableModel404(item remoteRequestError) bool {
	if item.StatusCode != http.StatusNotFound {
		return false
	}
	normalizeType := func(value string) string {
		return strings.Join(strings.Fields(strings.NewReplacer("_", " ", "-", " ").Replace(strings.ToLower(value))), " ")
	}
	normalizeText := func(value string) string {
		return strings.Join(strings.Fields(strings.ReplaceAll(strings.ToLower(value), "_", " ")), " ")
	}
	// Only treat a dedicated model error type as authoritative. Do not mix an
	// unrelated Type and Message to infer that an account/resource 404 is a
	// model error.
	switch normalizeType(item.Type) {
	case "model not found", "model does not exist", "model unavailable", "model not available", "model unsupported", "model not supported":
		return true
	}
	message := normalizeText(item.Message)
	// A few upstreams put the machine-readable model reason in Message rather
	// than Type. Accept only the exact normalized reason, not arbitrary text
	// containing these words.
	switch normalizeType(message) {
	case "model not found", "model does not exist", "model unavailable", "model not available", "model unsupported", "model not supported":
		return true
	}
	if unavailableModel404WithoutID.MatchString(message) {
		return true
	}
	if matches := unavailableModel404WithID.FindStringSubmatch(message); len(matches) > 0 && trustedUnavailableModelIdentifier(item, matches[1]) {
		return true
	}
	if matches := noSuchModel404Message.FindStringSubmatch(message); len(matches) > 0 && trustedUnavailableModelIdentifier(item, matches[1]) {
		return true
	}
	if matches := unavailableModel404ChineseMessage.FindStringSubmatch(message); len(matches) > 0 && trustedUnavailableModelIdentifier(item, matches[1]) {
		return true
	}
	return false
}

func errorMonitorEvents(items []remoteRequestError, groupID int64) []monitorEvent {
	events := make([]monitorEvent, 0, len(items))
	for _, item := range items {
		if groupID != monitorAllGroups && item.GroupID != 0 && item.GroupID != groupID {
			continue
		}
		owner := strings.ToLower(strings.TrimSpace(item.ErrorOwner))
		phase := strings.ToLower(strings.TrimSpace(item.ErrorPhase))
		if phase == "" {
			phase = strings.ToLower(strings.TrimSpace(item.Phase))
		}
		if owner == "client" || (owner != "provider" && phase != "upstream") {
			continue
		}
		// The admin endpoint exposes the upstream status, not the final gateway
		// status. Its message still preserves the request outcome: failover rows
		// say "Recovered upstream error ...", while a client disconnect (499)
		// has an empty message. Neither is a user-visible group failure.
		message := strings.TrimSpace(item.Message)
		if message == "" || strings.HasPrefix(strings.ToLower(message), "recovered upstream error") {
			continue
		}
		if item.StatusCode < http.StatusBadRequest || item.StatusCode >= 600 || item.StatusCode == 499 || isUnavailableModel404(item) {
			continue
		}
		created, ok := parseMonitorTime(item.CreatedAt)
		if !ok {
			continue
		}
		model := strings.TrimSpace(item.RequestedModel)
		if model == "" {
			model = strings.TrimSpace(item.Model)
		}
		if model == "" {
			model = strings.TrimSpace(item.UpstreamModel)
		}
		events = append(events, monitorEvent{groupID: item.GroupID, rowID: item.ID, createdAt: created, model: model, requestID: strings.TrimSpace(item.RequestID), clientRequestID: strings.TrimSpace(item.ClientRequestID), firstTokenMS: item.TimeToFirstTokenMS, durationMS: item.DurationMS, failureReason: monitorFailureReason(item)})
	}
	return events
}

func monitorFailureReason(item remoteRequestError) string {
	detail := strings.ToLower(strings.Join([]string{item.Type, item.Message}, " "))
	containsAny := func(values ...string) bool {
		for _, value := range values {
			if strings.Contains(detail, value) {
				return true
			}
		}
		return false
	}
	switch {
	case item.StatusCode == http.StatusNotFound && isUnavailableModel404(item):
		return monitorFailureModelUnavailable
	case item.StatusCode != http.StatusNotFound && containsAny("model_not_found", "model_not_supported", "model not found", "unsupported model", "model is not supported", "model does not exist", "does not exist or you do not have access", "模型不存在", "模型不可用", "模型无法使用", "不支持该模型", "未配置模型", "no available account"):
		return monitorFailureModelUnavailable
	case containsAny("insufficient", "quota", "credit", "balance", "额度不足", "余额不足"):
		return "可用额度不足"
	case item.StatusCode == http.StatusTooManyRequests || containsAny("rate limit", "too many request", "concurrency", "并发", "频率限制"):
		return "请求频率或并发已达上限"
	case item.StatusCode == http.StatusUnauthorized || item.StatusCode == http.StatusForbidden || containsAny("unauthorized", "forbidden", "invalid api key", "authentication", "permission", "凭证", "权限"):
		return "凭证或权限异常"
	case item.StatusCode == http.StatusBadRequest || item.StatusCode == http.StatusUnprocessableEntity || containsAny("invalid parameter", "invalid request", "bad request", "参数错误"):
		return "请求参数不符合要求"
	case item.StatusCode >= http.StatusInternalServerError || containsAny("timeout", "timed out", "temporarily unavailable", "connection", "network", "服务不可用", "超时"):
		return monitorFailureUpstream
	default:
		return "请求未能完成"
	}
}

func parseMonitorTime(raw string) (time.Time, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	return parsed, err == nil
}

func monitorEventRequestKeys(event monitorEvent) []string {
	keys := make([]string, 0, 2)
	add := func(raw, kind string) {
		value := strings.TrimSpace(raw)
		if value == "" {
			return
		}
		key := "request:" + value
		if kind == "client" || strings.HasPrefix(strings.ToLower(value), "client:") {
			if strings.HasPrefix(strings.ToLower(value), "client:") {
				value = strings.TrimSpace(value[len("client:"):])
			}
			key = "client:" + value
		}
		for _, existing := range keys {
			if existing == key {
				return
			}
		}
		keys = append(keys, key)
	}
	add(event.requestID, "request")
	add(event.clientRequestID, "client")
	return keys
}

func monitorEventRequestGroupKey(keys []string) string {
	for _, key := range keys {
		if strings.HasPrefix(key, "client:") {
			return key
		}
	}
	if len(keys) > 0 {
		return keys[0]
	}
	return ""
}

// filterRecoveredMonitorFailures removes failover attempts that belong to a
// request which eventually succeeded, and collapses multiple error rows for a
// request that did end in failure to its last recorded error.
func filterRecoveredMonitorFailures(usage, failures []monitorEvent) []monitorEvent {
	completed := make(map[string]struct{}, len(usage))
	for _, event := range usage {
		for _, key := range monitorEventRequestKeys(event) {
			completed[key] = struct{}{}
		}
	}
	latest := make(map[string]monitorEvent, len(failures))
	uncorrelated := make([]monitorEvent, 0, len(failures))
	for _, event := range failures {
		keys := monitorEventRequestKeys(event)
		if len(keys) == 0 {
			uncorrelated = append(uncorrelated, event)
			continue
		}
		recovered := false
		for _, key := range keys {
			if _, ok := completed[key]; ok {
				recovered = true
				break
			}
		}
		if recovered {
			continue
		}
		key := monitorEventRequestGroupKey(keys)
		if previous, ok := latest[key]; !ok || event.createdAt.After(previous.createdAt) {
			latest[key] = event
		}
	}
	filtered := make([]monitorEvent, 0, len(uncorrelated)+len(latest))
	filtered = append(filtered, uncorrelated...)
	for _, event := range latest {
		filtered = append(filtered, event)
	}
	return filtered
}

func buildPublicGroupMonitorGroup(group storage.RelayGroup, usage, failures []monitorEvent, complete bool, now time.Time) PublicGroupMonitorGroup {
	failures = filterRecoveredMonitorFailures(usage, failures)
	events := append(append(make([]monitorEvent, 0, len(usage)+len(failures)), usage...), failures...)
	return buildPublicGroupMonitorGroupFromEvents(group, events, complete, now)
}

func buildPublicGroupMonitorGroupFromEvents(group storage.RelayGroup, allEvents []monitorEvent, complete bool, now time.Time) PublicGroupMonitorGroup {
	events := latestMonitorItems(allEvents, groupMonitorLimit, func(event monitorEvent) time.Time { return event.createdAt })
	successCount := 0
	failureCount := 0
	failureReasons := make(map[string]int)
	failureReasonOrder := make([]string, 0)
	for _, event := range events {
		if event.success {
			successCount++
		} else {
			failureCount++
			reason := strings.TrimSpace(event.failureReason)
			if reason == "" {
				reason = "请求未能完成"
			}
			if failureReasons[reason] == 0 {
				failureReasonOrder = append(failureReasonOrder, reason)
			}
			failureReasons[reason]++
		}
	}
	failureSummary := buildFailureSummary(events, failureReasons, failureReasonOrder)
	status := classifyGroupMonitor(group.Status, complete, events)
	consecutiveFailures := 0
	for _, event := range events {
		if event.success {
			break
		}
		consecutiveFailures++
	}
	var latest *time.Time
	if len(events) > 0 {
		value := events[0].createdAt
		latest = &value
	}
	calls := make([]PublicGroupMonitorCall, 0, len(events))
	for _, event := range events {
		calls = append(calls, PublicGroupMonitorCall{Success: event.success, CreatedAt: event.createdAt, Model: event.model, FirstTokenMS: event.firstTokenMS, DurationMS: event.durationMS})
	}
	return PublicGroupMonitorGroup{ExternalID: group.ExternalID, Name: group.Name, Description: group.Description, Platform: group.Platform, RateMultiplier: group.RateMultiplier, Enabled: group.MonitorEnabled, GroupStatus: group.Status, Status: status, DataComplete: complete, UpdatedAt: now, LatestCallAt: latest, SuccessCount: successCount, FailureCount: failureCount, ConsecutiveFailures: consecutiveFailures, FailureSummary: failureSummary, Calls: calls}
}

// buildFailureSummary deliberately uses only the requested model and a small
// set of safe categories. Raw provider messages, account names, credentials,
// request IDs, and internal endpoints never leave the backend.
func buildFailureSummary(events []monitorEvent, failureReasons map[string]int, failureReasonOrder []string) string {
	mainReason, mainReasonCount := mostCommonFailureReason(failureReasons, failureReasonOrder)
	modelStatsByName := make(map[string]monitorModelStats)
	modelOrder := make([]string, 0)
	for _, event := range events {
		model := strings.TrimSpace(event.model)
		if model == "" {
			continue
		}
		if _, ok := modelStatsByName[model]; !ok {
			modelOrder = append(modelOrder, model)
		}
		stats := modelStatsByName[model]
		if event.success {
			stats.successes++
		} else {
			stats.failures++
		}
		modelStatsByName[model] = stats
	}

	// An explicit model-not-available response is the strongest signal. Only
	// surface its model when it is the leading failure category, so one
	// isolated model error does not hide a larger unrelated problem.
	explicitModel, explicitCount := mostCommonUnavailableModel(events, modelOrder)
	if explicitCount > 0 && explicitCount >= mainReasonCount {
		if explicitModel != "" {
			return fmt.Sprintf("报错主要原因：%s 模型当前不可用（%d 次）", explicitModel, explicitCount)
		}
		return fmt.Sprintf("报错主要原因：请求的模型当前不可用（%d 次）", explicitCount)
	}

	// Some gateways return a generic 5xx even when every attempt for one model
	// fails. If another model succeeds in the same 60-call window, that model
	// distribution is enough to explain the user-visible problem without
	// exposing the provider's raw error text.
	totalFailures := 0
	totalSuccesses := 0
	for _, stats := range modelStatsByName {
		totalFailures += stats.failures
		totalSuccesses += stats.successes
	}
	if totalFailures >= 2 && totalSuccesses > 0 {
		candidate, candidateCount := mostCommonFailedOnlyModel(modelStatsByName, modelOrder)
		if candidate != "" && candidateCount >= 2 && candidateCount*100 >= totalFailures*60 {
			otherModelSuccess := false
			for model, stats := range modelStatsByName {
				if model != candidate && stats.successes > 0 {
					otherModelSuccess = true
					break
				}
			}
			if otherModelSuccess {
				return fmt.Sprintf("报错主要原因：%s 模型当前不可用（%d 次）", candidate, candidateCount)
			}
		}
	}

	if mainReasonCount > 0 {
		return fmt.Sprintf("报错主要原因：%s（%d 次）", mainReason, mainReasonCount)
	}
	return ""
}

func mostCommonFailureReason(counts map[string]int, order []string) (string, int) {
	mainReason := ""
	mainCount := 0
	for _, reason := range order {
		if counts[reason] > mainCount {
			mainReason = reason
			mainCount = counts[reason]
		}
	}
	return mainReason, mainCount
}

func mostCommonUnavailableModel(events []monitorEvent, order []string) (string, int) {
	counts := make(map[string]int)
	for _, event := range events {
		if event.success || strings.TrimSpace(event.failureReason) != monitorFailureModelUnavailable {
			continue
		}
		model := strings.TrimSpace(event.model)
		counts[model]++
	}
	return mostCommonModel(counts, order)
}

func mostCommonFailedOnlyModel(stats map[string]monitorModelStats, order []string) (string, int) {
	counts := make(map[string]int)
	for model, item := range stats {
		if item.failures > 0 && item.successes == 0 {
			counts[model] = item.failures
		}
	}
	return mostCommonModel(counts, order)
}

func mostCommonModel(counts map[string]int, order []string) (string, int) {
	model := ""
	count := 0
	for _, candidate := range order {
		if counts[candidate] > count {
			model = candidate
			count = counts[candidate]
		}
	}
	return model, count
}

func classifyGroupMonitor(groupStatus string, complete bool, events []monitorEvent) string {
	if !strings.EqualFold(strings.TrimSpace(groupStatus), "active") {
		return "disabled"
	}
	if !complete {
		return "unknown"
	}
	if len(events) == 0 {
		return "idle"
	}
	consecutiveFailures := 0
	for _, event := range events {
		if event.success {
			break
		}
		consecutiveFailures++
	}
	if consecutiveFailures >= 3 {
		return "unavailable"
	}
	if consecutiveFailures > 0 {
		return "degraded"
	}
	return "available"
}
