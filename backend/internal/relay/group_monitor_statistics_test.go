package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// monitorStatisticsMemoryStore is intentionally a small fixture, not a second
// implementation of the SQL aggregation. It records interval writes and lets
// tests seed only the coverage/facts they need for a particular projection.
type monitorStatisticsMemoryStore struct {
	mu               sync.Mutex
	coverage         []storage.RelayMonitorCoverage
	buckets          []storage.RelayMonitorBucketStats
	recent           []storage.RelayMonitorMetricEvent
	writes           []monitorStatisticsWrite
	readErr          error
	coverageErr      error
	coverageReadHook func(context.Context, int64, int64) error
	saveErr          error
	saveHook         func(context.Context) error
	reads            int
	coverageReads    int
	prunes           int
}

type monitorStatisticsWrite struct {
	stationID uint
	source    string
	groups    []int64
	kind      int
	start     int64
	end       int64
	collected time.Time
	events    []storage.RelayMonitorMetricEvent
}

func (store *monitorStatisticsMemoryStore) SaveMonitorInterval(ctx context.Context, stationID uint, source string, groups []int64, kind int, start, end int64, collected time.Time, events []storage.RelayMonitorMetricEvent) error {
	store.mu.Lock()
	hook := store.saveHook
	store.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return err
		}
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.saveErr != nil {
		return store.saveErr
	}
	groupCopy := append([]int64(nil), groups...)
	eventCopy := append([]storage.RelayMonitorMetricEvent(nil), events...)
	store.writes = append(store.writes, monitorStatisticsWrite{stationID: stationID, source: source, groups: groupCopy, kind: kind, start: start, end: end, collected: collected, events: eventCopy})
	for _, id := range groups {
		store.coverage = append(store.coverage, storage.RelayMonitorCoverage{GroupID: id, Kind: kind, Start: start, End: end, CollectedAt: collected})
	}
	for _, event := range events {
		store.recent = append(store.recent, event)
		bucketWidth := int64(5 * time.Minute)
		// Bucket stats are fixtures only. Persisted projections in these tests
		// are seeded directly below, while save tests focus on durable coverage.
		_ = bucketWidth
	}
	return nil
}

func (store *monitorStatisticsMemoryStore) ReadMonitorCoverage(ctx context.Context, _ uint, _ string, _ []int64, start, end int64) ([]storage.RelayMonitorCoverage, error) {
	store.mu.Lock()
	store.coverageReads++
	hook, readErr := store.coverageReadHook, store.coverageErr
	rows := append([]storage.RelayMonitorCoverage(nil), store.coverage...)
	store.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, start, end); err != nil {
			return nil, err
		}
	}
	if readErr != nil {
		return nil, readErr
	}
	selected := make([]storage.RelayMonitorCoverage, 0, len(rows))
	for _, row := range rows {
		if row.End > start && row.Start < end {
			selected = append(selected, row)
		}
	}
	return selected, nil
}

func (store *monitorStatisticsMemoryStore) ReadMonitorStatistics(_ context.Context, _ uint, _ string, _ []int64, start, end, bucketNS int64) (storage.RelayMonitorStatistics, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.reads++
	if store.readErr != nil {
		return storage.RelayMonitorStatistics{}, store.readErr
	}
	result := storage.RelayMonitorStatistics{}
	for _, coverage := range store.coverage {
		if coverage.End > start && coverage.Start < end {
			result.Coverage = append(result.Coverage, coverage)
		}
	}
	result.Buckets = append(result.Buckets, store.buckets...)
	result.Recent = append(result.Recent, store.recent...)
	_ = bucketNS
	return result, nil
}

func (store *monitorStatisticsMemoryStore) PruneMonitorStatistics(context.Context, time.Time) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.prunes++
	return nil
}

func (store *monitorStatisticsMemoryStore) addCoverage(groupID int64, kind monitorFetchKind, start, end time.Time, collectedAt time.Time) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.coverage = append(store.coverage, storage.RelayMonitorCoverage{
		GroupID: groupID, Kind: int(kind), Start: start.UnixNano(), End: end.UnixNano(), CollectedAt: collectedAt,
	})
}

func (store *monitorStatisticsMemoryStore) snapshot() (coverage []storage.RelayMonitorCoverage, writes []monitorStatisticsWrite, reads, prunes int) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]storage.RelayMonitorCoverage(nil), store.coverage...), append([]monitorStatisticsWrite(nil), store.writes...), store.reads, store.prunes
}

func (store *monitorStatisticsMemoryStore) coverageReadCount() int {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.coverageReads
}

func statisticsCoverageAt(group int64, kind monitorFetchKind, start, end time.Time, collected time.Time) storage.RelayMonitorCoverage {
	return storage.RelayMonitorCoverage{GroupID: group, Kind: int(kind), Start: start.UnixNano(), End: end.UnixNano(), CollectedAt: collected}
}

func TestMonitorStatisticsCoverageRequiresContinuousNonzeroEvidence(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	measured := start.Add(2 * time.Hour)
	cases := []struct {
		name string
		rows []storage.RelayMonitorCoverage
		want bool
		at   time.Time
	}{
		{
			name: "adjacent coverage combines and retains oldest provenance",
			rows: []storage.RelayMonitorCoverage{
				statisticsCoverageAt(7, monitorFetchUsage, start.Add(30*time.Minute), end, measured.Add(time.Minute)),
				statisticsCoverageAt(7, monitorFetchUsage, start, start.Add(30*time.Minute), measured),
			},
			want: true, at: measured,
		},
		{
			name: "one nanosecond hole is incomplete",
			rows: []storage.RelayMonitorCoverage{
				statisticsCoverageAt(7, monitorFetchUsage, start, start.Add(30*time.Minute), measured),
				statisticsCoverageAt(7, monitorFetchUsage, start.Add(30*time.Minute+time.Nanosecond), end, measured),
			},
		},
		{
			name: "wrong group cannot cover",
			rows: []storage.RelayMonitorCoverage{statisticsCoverageAt(8, monitorFetchUsage, start, end, measured)},
		},
		{
			name: "wrong log kind cannot cover",
			rows: []storage.RelayMonitorCoverage{statisticsCoverageAt(7, monitorFetchErrors, start, end, measured)},
		},
		{
			name: "zero collection time cannot cover",
			rows: []storage.RelayMonitorCoverage{{GroupID: 7, Kind: int(monitorFetchUsage), Start: start.UnixNano(), End: end.UnixNano()}},
		},
		{
			name: "explicit empty scan is valid coverage",
			rows: []storage.RelayMonitorCoverage{statisticsCoverageAt(7, monitorFetchUsage, start, end, measured)},
			want: true, at: measured,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			complete, at := monitorStatisticsCoverage(test.rows, 7, monitorFetchUsage, start.UnixNano(), end.UnixNano())
			if complete != test.want {
				t.Fatalf("complete=%t want=%t", complete, test.want)
			}
			if !at.Equal(test.at) {
				t.Fatalf("provenance=%s want=%s", at, test.at)
			}
		})
	}
}

func TestMonitorStatisticsPlanSplitsUTCDateAndExtendsCoveredPrefix(t *testing.T) {
	// The interval crosses UTC midnight; usage is date-filtered and must be
	// planned as one request per uncovered UTC date, not as local midnight.
	start := time.Date(2026, 12, 16, 23, 30, 0, 0, time.UTC)
	end := time.Date(2026, 12, 17, 1, 30, 0, 0, time.UTC)
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC) // old enough for 6h recheck
	rows := []storage.RelayMonitorCoverage{
		// The first UTC date is fully covered. The second date has only a
		// covered prefix, so it needs one overlapped suffix read.
		statisticsCoverageAt(4, monitorFetchUsage, start, time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC), now.Add(-time.Minute)),
		statisticsCoverageAt(4, monitorFetchUsage, time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 17, 1, 0, 0, 0, time.UTC), now.Add(-time.Minute)),
	}
	plan := monitorStatisticsPlan(rows, []int64{4}, start, end, now)
	var usage []monitorStatisticsInterval
	for _, job := range plan {
		if job.kind == monitorFetchUsage {
			usage = append(usage, job)
		}
	}
	if len(usage) != 1 {
		t.Fatalf("usage plan=%+v, want one uncovered UTC-day suffix (the prior covered date must not be reread)", usage)
	}
	want := []monitorStatisticsInterval{
		{start: time.Date(2026, 12, 17, 0, 55, 0, 0, time.UTC), end: time.Date(2026, 12, 17, 1, 30, 0, 0, time.UTC), kind: monitorFetchUsage, groups: []int64{4}},
	}
	for index, job := range usage {
		if !job.start.Equal(want[index].start) || !job.end.Equal(want[index].end) || job.refresh {
			t.Errorf("usage job %d=%+v want start=%s end=%s refresh=false", index, job, want[index].start, want[index].end)
		}
	}
	for _, job := range plan {
		if job.kind != monitorFetchErrors {
			continue
		}
		if !job.start.Equal(job.end) && job.start.Before(start) {
			t.Fatalf("error interval escaped requested exact range: %+v", job)
		}
	}
}

func TestMonitorStatisticsPlanSkipsFreshCompleteAndRefreshesExpiredCoverage(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	fresh := now.Add(-time.Hour)
	rows := []storage.RelayMonitorCoverage{
		statisticsCoverageAt(9, monitorFetchUsage, start, end, fresh),
		statisticsCoverageAt(9, monitorFetchErrors, start, end, fresh),
	}
	if plan := monitorStatisticsPlan(rows, []int64{9}, start, end, now); len(plan) != 0 {
		t.Fatalf("fresh completed interval was reread: %+v", plan)
	}
	old := now.Add(-monitorStatisticsRecheck - time.Second)
	for index := range rows {
		rows[index].CollectedAt = old
	}
	plan := monitorStatisticsPlan(rows, []int64{9}, start, end, now)
	if len(plan) != 2 {
		t.Fatalf("expired complete coverage plan=%+v, want usage+errors refresh", plan)
	}
	for _, job := range plan {
		if !job.refresh || !job.start.Equal(start) || !job.end.Equal(end) {
			t.Errorf("expired complete coverage did not re-read exact full interval: %+v", job)
		}
	}
}

func TestMonitorMetricEventsHMACIdentityAndGroupIsolation(t *testing.T) {
	_, inputs := snapshotFixtureInputs(t, 51)
	inputs.station.APIKeyCipher = "credential-one"
	at := time.Date(2026, 12, 17, 1, 0, 0, 0, time.UTC)
	events := []monitorEvent{
		{groupID: 42, rowID: 901, requestID: "request-secret", clientRequestID: "client-secret", createdAt: at, success: true, model: "model-a"},
		{groupID: 43, rowID: 902, requestID: "foreign-request", createdAt: at, success: false},
		{groupID: 42, rowID: 903, requestID: "out-of-range", createdAt: at.Add(-time.Hour), success: true},
	}
	facts := monitorMetricEvents(inputs.station, monitorFetchUsage, events, []int64{42}, at.Add(-time.Minute), at.Add(time.Minute))
	if len(facts) != 1 || facts[0].GroupID != 42 {
		t.Fatalf("selected events=%+v, want only group 42 event in range", facts)
	}
	fact := facts[0]
	if fact.Identity == "" || fact.RequestHash == "" || fact.ClientHash == "" || fact.Identity == "request-secret" || fact.RequestHash == "request-secret" || fact.ClientHash == "client-secret" {
		t.Fatalf("event identifiers were not HMAC-protected: %+v", fact)
	}
	if fact.Identity != monitorMetricHash(inputs.station.APIKeyCipher, "identity:0", "row:901", 42) || fact.RequestHash != monitorMetricHash(inputs.station.APIKeyCipher, "request", "request:request-secret", 42) || fact.ClientHash != monitorMetricHash(inputs.station.APIKeyCipher, "client", "client:client-secret", 42) {
		t.Fatalf("stored hashes do not use namespaced HMAC identities: %+v", fact)
	}
	otherGroup := monitorMetricHash(inputs.station.APIKeyCipher, "request", "request:request-secret", 43)
	otherKey := monitorMetricHash("credential-two", "request", "request:request-secret", 42)
	if fact.RequestHash == otherGroup || fact.RequestHash == otherKey {
		t.Fatal("metric identity leaked across group or credential namespace")
	}
	if got := monitorMetricHash(inputs.station.APIKeyCipher, "request", "", 42); got != "" {
		t.Fatalf("empty identifier must not be stored, got %q", got)
	}
}

func TestPublicMonitorFromStatisticsShowsCompleteBucketsButUnknownSummaryUntilFullCoverage(t *testing.T) {
	_, inputs := snapshotFixtureInputs(t, 52)
	config, _ := monitorWindowConfigFor("24h")
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	start := monitorWindowStart(now, config)
	bucketStart := start
	bucketEnd := bucketStart.Add(config.bucketDuration)
	collected := now.Add(-10 * time.Minute)
	statistics := storage.RelayMonitorStatistics{
		Coverage: []storage.RelayMonitorCoverage{
			statisticsCoverageAt(42, monitorFetchUsage, bucketStart, bucketEnd, collected),
			statisticsCoverageAt(42, monitorFetchErrors, bucketStart, bucketEnd, collected),
		},
		Buckets: []storage.RelayMonitorBucketStats{{GroupID: 42, Bucket: 0, Total: 3, SuccessCount: 2, FailureCount: 1}},
	}
	view := publicMonitorFromStatistics(inputs, config, now, statistics)
	if view.SummaryComplete || view.Summary.Total != 1 || view.Summary.Unknown != 1 || view.Summary.Available != 0 {
		t.Fatalf("partial overall coverage should keep KPI unknown: %+v", view.Summary)
	}
	if len(view.Groups) != 1 || view.Groups[0].DataComplete || view.Groups[0].Status != "unknown" {
		t.Fatalf("partial group reported complete/status: %+v", view.Groups)
	}
	bucket := view.Groups[0].Buckets[0]
	if !bucket.DataComplete || bucket.Total != 3 || bucket.SuccessCount != 2 || bucket.FailureCount != 1 || bucket.Availability == nil || *bucket.Availability != 2.0/3.0 {
		t.Fatalf("covered bucket metrics were hidden or marked incomplete: %+v", bucket)
	}
}

func TestMonitorStatisticsPlanTreatsEmptyCompletedIntervalsAsCovered(t *testing.T) {
	start := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	rows := []storage.RelayMonitorCoverage{
		statisticsCoverageAt(2, monitorFetchUsage, start, end, now.Add(-time.Minute)),
		statisticsCoverageAt(2, monitorFetchErrors, start, end, now.Add(-time.Minute)),
	}
	if plan := monitorStatisticsPlan(rows, []int64{2}, start, end, now); len(plan) != 0 {
		t.Fatalf("valid explicit zero-count scans were treated as missing: %+v", plan)
	}
}

func TestMonitorStatisticsPlannerUsesNonEmptyGroupIDs(t *testing.T) {
	if got := monitorStatisticsGroupIDs([]storage.RelayGroup{{ExternalID: 8, MonitorEnabled: true}, {ExternalID: 4, MonitorEnabled: false}, {ExternalID: 3, MonitorEnabled: true}}); fmt.Sprint(got) != "[3 8]" {
		t.Fatalf("group ids=%v, want enabled ids sorted", got)
	}
}

type statisticsHTTPFixture struct {
	requests int
	status   int
}

func (f *statisticsHTTPFixture) roundTrip(request *http.Request) (*http.Response, error) {
	f.requests++
	if f.status != 0 {
		return &http.Response{StatusCode: f.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"offline fixture failure"}`))}, nil
	}
	response, err := backgroundMonitorResponse(map[string]any{"items": []any{}, "total": 0, "pages": 1})
	if err != nil {
		return nil, err
	}
	return response, nil
}

func TestRebuiltStatisticsServiceReusesCoveredYesterdayWithoutHTTPOrReplacingTime(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 53)
	store := &monitorStatisticsMemoryStore{}
	dayStart := time.Date(2026, 12, 16, 0, 0, 0, 0, time.Local)
	dayEnd := time.Date(2026, 12, 17, 0, 0, 0, 0, time.Local)
	now := dayEnd.Add(12 * time.Hour)
	priorCollection := now.Add(-time.Minute)
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		store.addCoverage(42, kind, dayStart, dayEnd, priorCollection)
	}
	// This simulates a process restart: a brand-new Service has no in-memory
	// public/window cache, but its statistics store retains complete coverage.
	service := NewService(nil, cipher)
	service.monitorStatisticsStore = store
	service.publicMonitorScopes = map[uint]string{inputs.station.ID: inputs.scope}
	service.publicMonitorRevisions = map[uint]uint64{inputs.station.ID: 0}
	httpFixture := &statisticsHTTPFixture{}
	service.client = &http.Client{Transport: snapshotTestTransport(httpFixture.roundTrip)}
	t.Cleanup(service.StopMonitorBackgroundWork)
	config, _ := monitorWindowConfigFor("yesterday")
	config = monitorWindowConfigAt(now, config)
	view, err := service.buildPublicMonitorStatistics(context.Background(), inputs, config, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	coverage, writes, reads, _ := store.snapshot()
	if !publicMonitorComplete(view) || len(view.Groups) != 1 || len(view.Groups[0].Buckets) != config.bucketCount {
		t.Fatalf("complete yesterday coverage was not restored: %+v", view)
	}
	if httpFixture.requests != 0 || len(writes) != 0 {
		t.Fatalf("covered yesterday caused upstream reads or replaced coverage: HTTP=%d saves=%d", httpFixture.requests, len(writes))
	}
	if len(coverage) != 2 || !view.Groups[0].UpdatedAt.Equal(dayEnd.Add(-time.Nanosecond)) || view.Groups[0].SourceCollectedAt == nil || !view.Groups[0].SourceCollectedAt.Equal(priorCollection) || view.Groups[0].SourceUpdatedAt == nil || !view.Groups[0].SourceUpdatedAt.Equal(priorCollection) {
		t.Fatalf("historical provenance/cutoff changed: group=%+v coverage=%+v", view.Groups[0], coverage)
	}
	if !view.UpdatedAt.Equal(priorCollection) {
		t.Fatalf("frame UpdatedAt should be actual latest collection, got %s want %s", view.UpdatedAt, priorCollection)
	}
	if reads < 1 {
		t.Fatal("statistics store was not read after restart")
	}
}

func TestMonitorStatisticsFailedCollectionDoesNotSaveCoverage(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 54)
	service := NewService(nil, cipher)
	store := &monitorStatisticsMemoryStore{}
	service.monitorStatisticsStore = store
	service.publicMonitorScopes = map[uint]string{inputs.station.ID: inputs.scope}
	service.publicMonitorRevisions = map[uint]uint64{inputs.station.ID: 0}
	service.client = &http.Client{Transport: snapshotTestTransport((&statisticsHTTPFixture{status: http.StatusInternalServerError}).roundTrip)}
	start := time.Now().UTC().Add(-time.Hour)
	end := time.Now().UTC()
	capture := monitorMetricCapture{inputs: inputs, revision: 0}
	err := service.collectMonitorStatistics(context.Background(), capture, "fake-admin-key", monitorStatisticsInterval{
		start: start, end: end, groups: []int64{42}, kind: monitorFetchUsage,
	})
	if err == nil {
		t.Fatal("fixture HTTP 500 unexpectedly completed collection")
	}
	coverage, writes, _, _ := store.snapshot()
	if len(writes) != 0 || len(coverage) != 0 {
		t.Fatalf("failed collection advanced durable coverage: writes=%d coverage=%d", len(writes), len(coverage))
	}
}

func TestMonitorStatisticsConfigurationChangeRejectsSave(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 55)
	service := NewService(nil, cipher)
	store := &monitorStatisticsMemoryStore{}
	service.monitorStatisticsStore = store
	service.publicMonitorScopes = map[uint]string{inputs.station.ID: inputs.scope}
	service.publicMonitorRevisions = map[uint]uint64{inputs.station.ID: 1}
	capture := monitorMetricCapture{inputs: inputs, revision: 0}
	err := service.saveMonitorStatisticsInterval(context.Background(), capture, []int64{42}, monitorFetchUsage, time.Now().Add(-time.Hour), time.Now(), nil)
	if !errors.Is(err, errMonitorConfigurationChanged) {
		t.Fatalf("stale capture save error=%v, want configuration changed", err)
	}
	_, writes, _, _ := store.snapshot()
	if len(writes) != 0 {
		t.Fatalf("configuration change persisted %d stale intervals", len(writes))
	}
}

func TestMonitorStatisticsCutoffUsesCommonContinuousCoverage(t *testing.T) {
	config, _ := monitorWindowConfigFor("24h")
	now := time.Date(2026, 12, 17, 12, 25, 0, 0, time.UTC)
	start := monitorWindowStart(now, config)
	cutoff := now.Add(-5 * time.Minute)
	collected := now.Add(-time.Minute)
	var rows []storage.RelayMonitorCoverage
	for _, groupID := range []int64{3, 8} {
		for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
			until := now.Add(time.Nanosecond)
			if groupID == 8 && kind == monitorFetchErrors {
				until = cutoff.Add(time.Nanosecond)
			}
			rows = append(rows, statisticsCoverageAt(groupID, kind, start, until, collected))
		}
	}
	if got := monitorStatisticsCutoff(rows, []int64{3, 8}, config, now); !got.Equal(cutoff) {
		t.Fatalf("cutoff=%s, want common measured cutoff %s", got, cutoff)
	}
	if !monitorWindowStart(cutoff, config).Equal(start) {
		t.Fatal("measured cutoff changed the requested bucket layout")
	}
	// A missing prefix cannot be bridged by a newer measured tail.
	rows[len(rows)-1].Start = start.Add(time.Hour).UnixNano()
	if got := monitorStatisticsCutoff(rows, []int64{3, 8}, config, now); !got.Equal(now) {
		t.Fatalf("coverage hole produced a completed historical cutoff: %s", got)
	}
}

func TestMonitorStatisticsCutoffKeepsCalendarAndOlderBucketBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 25, 0, 0, time.UTC)
	config, _ := monitorWindowConfigFor("24h")
	start := monitorWindowStart(now, config)
	oldEnd := now.Truncate(time.Hour)
	rows := []storage.RelayMonitorCoverage{
		statisticsCoverageAt(3, monitorFetchUsage, start, oldEnd, now.Add(-time.Minute)),
		statisticsCoverageAt(3, monitorFetchErrors, start, oldEnd, now.Add(-time.Minute)),
	}
	if got := monitorStatisticsCutoff(rows, []int64{3}, config, now); !got.Equal(now) {
		t.Fatalf("cutoff moved the bucket layout backwards: %s", got)
	}
	calendar, _ := monitorWindowConfigFor("yesterday")
	calendar = monitorWindowConfigAt(now, calendar)
	if got := monitorStatisticsCutoff(rows, []int64{3}, calendar, now); !got.Equal(now) {
		t.Fatalf("calendar window was changed by rolling cutoff: %s", got)
	}
}

func TestMonitorStatisticsSharedFailureFallsBackWithinRoundAndAlternatesKinds(t *testing.T) {
	service, inputs, _ := backgroundMonitorFixture(t, 2)
	store := &monitorStatisticsMemoryStore{}
	service.monitorStatisticsStore = store
	config, _ := monitorWindowConfigFor("24h")
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var requests []string
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		kind := "usage"
		if strings.HasSuffix(request.URL.Path, "request-errors") {
			kind = "errors"
		}
		group := request.URL.Query().Get("group_id")
		requests = append(requests, kind+":"+group)
		if kind == "usage" && group == "" {
			// A shared response without group attribution cannot establish coverage,
			// while the same endpoint remains usable with an explicit group filter.
			return backgroundMonitorResponse(map[string]any{"items": []map[string]any{{
				"id": 1, "created_at": now.Add(-time.Hour).Format(time.RFC3339Nano),
			}}, "total": 1, "pages": 1})
		}
		return backgroundMonitorResponse(map[string]any{"items": []any{}, "total": 0, "pages": 1})
	})}

	if _, err := service.buildPublicMonitorStatistics(context.Background(), inputs, config, 0, now); err != nil {
		t.Fatal(err)
	}
	if len(requests) < 3 || fmt.Sprint(requests[:3]) != "[usage: errors: usage:1]" {
		t.Fatalf("attempt order=%v, want alternating kinds and same-round group fallback", requests)
	}
	if len(requests) > monitorStatisticsBatch {
		t.Fatalf("attempt count=%d exceeds bounded batch", len(requests))
	}
	_, writes, _, _ := store.snapshot()
	var usageWrites, errorWrites int
	for _, write := range writes {
		if write.kind == int(monitorFetchUsage) {
			usageWrites++
			if len(write.groups) != 1 {
				t.Fatalf("failed shared usage scan recorded coverage for groups %v", write.groups)
			}
		} else {
			errorWrites++
		}
	}
	if usageWrites != 4 || errorWrites != 2 {
		t.Fatalf("saved usage=%d errors=%d, want both recovered groups on both dates and both error dates", usageWrites, errorWrites)
	}
	coverage, _, _, _ := store.snapshot()
	for _, id := range []int64{1, 2} {
		for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
			complete, _ := monitorStatisticsCoverage(coverage, id, kind, monitorWindowStart(now, config).UnixNano(), now.Add(time.Nanosecond).UnixNano())
			if !complete {
				t.Fatalf("bounded fallback left group %d kind %d without complete coverage", id, kind)
			}
		}
	}
}

func TestMonitorStatisticsSharedRateLimitStopsWithoutScopedFanout(t *testing.T) {
	service, inputs, _ := backgroundMonitorFixture(t, 2)
	store := &monitorStatisticsMemoryStore{}
	service.monitorStatisticsStore = store
	config, _ := monitorWindowConfigFor("24h")
	requests := 0
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"300"}}, Body: io.NopCloser(strings.NewReader(`{"error":"offline quota fixture"}`))}, nil
	})}
	// The outer deadline is shorter than Retry-After, so quota waiting cannot
	// consume another HTTP attempt or turn into a group-scoped retry.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := service.buildPublicMonitorStatistics(ctx, inputs, config, 0, time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	_, writes, _, _ := store.snapshot()
	if requests != 1 || len(writes) != 0 {
		t.Fatalf("rate-limit fanout or false coverage: requests=%d writes=%d", requests, len(writes))
	}
}

func TestMonitorStatisticsSharedProbeYieldsToScopedRecoveryAtPageLimit(t *testing.T) {
	service, inputs, _ := backgroundMonitorFixture(t, 2)
	store := &monitorStatisticsMemoryStore{}
	service.monitorStatisticsStore = store
	start := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 1)
	config := monitorWindowConfig{key: "yesterday", calendarStart: start, calendarEnd: end, bucketDuration: time.Hour, bucketCount: 24}
	sharedUsageReads, scopedUsageReads := 0, 0
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		query := request.URL.Query()
		if strings.HasSuffix(request.URL.Path, "request-errors") {
			return backgroundMonitorResponse(remoteRequestErrorPage{Page: 1, Pages: 1, PageSize: monitorWindowErrorPageSize})
		}
		if query.Has("group_id") {
			scopedUsageReads++
			return backgroundMonitorResponse(remoteUsagePage{Page: 1, Pages: 1, PageSize: monitorWindowPageSize})
		}
		sharedUsageReads++
		pageNumber, err := strconv.Atoi(query.Get("page"))
		if err != nil {
			return nil, err
		}
		page := remoteUsagePage{Page: pageNumber, Pages: monitorStatisticsSharedPages + 1, PageSize: monitorWindowPageSize, Total: (monitorStatisticsSharedPages + 1) * monitorWindowPageSize}
		for row := 0; row < monitorWindowPageSize; row++ {
			index := (pageNumber-1)*monitorWindowPageSize + row
			page.Items = append(page.Items, remoteUsage{
				ID: int64(index + 1), GroupID: int64(index%2 + 1), RequestID: fmt.Sprintf("probe-%d", index),
				CreatedAt: end.Add(-time.Hour - time.Duration(index)*time.Millisecond).Format(time.RFC3339Nano),
			})
		}
		return backgroundMonitorResponse(page)
	})}

	view, err := service.buildPublicMonitorStatistics(context.Background(), inputs, config, 0, end.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if sharedUsageReads != monitorStatisticsSharedPages || scopedUsageReads != len(inputs.groups) {
		t.Fatalf("shared/scoped usage reads=%d/%d, want %d/%d", sharedUsageReads, scopedUsageReads, monitorStatisticsSharedPages, len(inputs.groups))
	}
	_, writes, _, _ := store.snapshot()
	for _, write := range writes {
		if write.kind == int(monitorFetchUsage) && len(write.groups) != 1 {
			t.Fatalf("bounded shared probe published coverage: %+v", write)
		}
	}
	if !publicMonitorComplete(view) || !view.SummaryComplete {
		t.Fatal("scoped recovery did not complete the closed-day frame")
	}
}

func TestMonitorStatisticsAuthenticationFailureStopsRound(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			service, inputs, _ := backgroundMonitorFixture(t, 2)
			store := &monitorStatisticsMemoryStore{}
			service.monitorStatisticsStore = store
			config, _ := monitorWindowConfigFor("24h")
			requests := 0
			service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
				requests++
				return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody}, nil
			})}
			if _, err := service.buildPublicMonitorStatistics(context.Background(), inputs, config, 0, time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)); err != nil {
				t.Fatal(err)
			}
			_, writes, _, _ := store.snapshot()
			if requests != 1 || len(writes) != 0 {
				t.Fatalf("authentication failure kept collecting: requests=%d writes=%d", requests, len(writes))
			}
		})
	}
}

func TestMonitorStatisticsPublishedRangesReuseCoverageWithoutCollecting(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 56)
	service := NewService(nil, cipher)
	store := &monitorStatisticsMemoryStore{}
	service.monitorStatisticsStore = store
	service.publicMonitorScopes = map[uint]string{inputs.station.ID: inputs.scope}
	service.publicMonitorRevisions = map[uint]uint64{inputs.station.ID: 0}
	now := time.Now().UTC()
	collected := now.Add(-time.Minute)
	start := now.Add(-31 * 24 * time.Hour)
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		store.addCoverage(42, kind, start, now.Add(time.Nanosecond), collected)
	}
	httpFixture := &statisticsHTTPFixture{}
	service.client = &http.Client{Transport: snapshotTestTransport(httpFixture.roundTrip)}
	service.publishMonitorStatisticsRanges(context.Background(), inputs, 0, publicMonitorDefaultRange, now)
	for _, key := range []string{"yesterday", "24h"} {
		cacheKey := fmt.Sprintf("%d:%s", inputs.station.ID, key)
		view, ok := service.cachedPublicMonitorSnapshot(cacheKey, inputs.scope, 0, time.Now())
		if !ok || !publicMonitorHasCompleteData(view) {
			t.Fatalf("range %s did not receive committed coverage: %+v", key, view)
		}
		if !view.UpdatedAt.Equal(collected) {
			t.Fatalf("range %s changed the collection time: got %s want %s", key, view.UpdatedAt, collected)
		}
	}
	_, writes, reads, _ := store.snapshot()
	if httpFixture.requests != 0 || len(writes) != 0 || reads != 2 {
		t.Fatalf("local projections HTTP=%d saves=%d reads=%d, want 0/0/2", httpFixture.requests, len(writes), reads)
	}
}

func TestMonitorStatisticsPublishedRangesRejectChangedConfiguration(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 57)
	service := NewService(nil, cipher)
	service.monitorStatisticsStore = &monitorStatisticsMemoryStore{}
	service.publicMonitorScopes = map[uint]string{inputs.station.ID: inputs.scope}
	service.publicMonitorRevisions = map[uint]uint64{inputs.station.ID: 1}
	service.publishMonitorStatisticsRanges(context.Background(), inputs, 0, publicMonitorDefaultRange, time.Now().UTC())
	service.publicMonitorMu.Lock()
	defer service.publicMonitorMu.Unlock()
	if len(service.publicMonitorCache) != 0 {
		t.Fatal("changed configuration accepted an old range projection")
	}
}

func TestMonitorStatisticsDisplayFailureStillFillsCoverage(t *testing.T) {
	service, inputs, _ := backgroundMonitorFixture(t, 1)
	config, _ := monitorWindowConfigFor("yesterday")
	now := time.Now().UTC()
	config = monitorWindowConfigAt(now, config)
	store := &monitorStatisticsMemoryStore{readErr: errors.New("offline projection failure")}
	service.monitorStatisticsStore = store
	history := persistenceCompleteView(inputs, now.Add(-time.Hour))
	history.Range = config.key
	service.storePublicMonitorRevision(inputs.station.ID, config.key, history, 0, inputs.scope)
	httpFixture := &statisticsHTTPFixture{}
	service.client = &http.Client{Transport: snapshotTestTransport(httpFixture.roundTrip)}

	_, err := service.buildPublicMonitorStatistics(context.Background(), inputs, config, 0, now)
	if !errors.Is(err, store.readErr) {
		t.Fatalf("worker returned %v for a round without any display result", err)
	}
	rows, writes, _, _ := store.snapshot()
	if httpFixture.requests != 2 || len(writes) != 2 {
		t.Fatalf("display failure stopped the two missing logs: requests=%d, writes=%d", httpFixture.requests, len(writes))
	}
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		if complete, _ := monitorStatisticsCoverage(rows, inputs.groups[0].ExternalID, kind, config.calendarStart.UnixNano(), config.calendarEnd.UnixNano()); !complete {
			t.Fatalf("missing saved coverage for kind %d", kind)
		}
	}
	cached, ok := service.cachedPublicMonitorSnapshot(fmt.Sprintf("%d:%s", inputs.station.ID, config.key), inputs.scope, 0, time.Now())
	if !ok || !cached.UpdatedAt.Equal(history.UpdatedAt) || cached.Groups[0].SuccessCount != history.Groups[0].SuccessCount {
		t.Fatalf("failed display replaced history: %+v", cached)
	}
}

func TestMonitorStatisticsPlanningReadFailureStopsCollection(t *testing.T) {
	for _, cancelRead := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancelRead), func(t *testing.T) {
			service, inputs, _ := backgroundMonitorFixture(t, 1)
			config, _ := monitorWindowConfigFor("24h")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			want := errors.New("offline coverage failure")
			store := &monitorStatisticsMemoryStore{coverageErr: want}
			if cancelRead {
				want = context.Canceled
				store.coverageReadHook = func(readCtx context.Context, _, _ int64) error {
					cancel()
					<-readCtx.Done()
					return readCtx.Err()
				}
			}
			service.monitorStatisticsStore = store
			httpFixture := &statisticsHTTPFixture{}
			service.client = &http.Client{Transport: snapshotTestTransport(httpFixture.roundTrip)}
			_, err := service.buildPublicMonitorStatistics(ctx, inputs, config, 0, time.Now().UTC())
			_, writes, reads, _ := store.snapshot()
			if !errors.Is(err, want) || store.coverageReadCount() != 1 || httpFixture.requests != 0 || len(writes) != 0 || reads != 0 {
				t.Fatalf("err=%v, coverage reads=%d, stats reads=%d, HTTP=%d, writes=%d", err, store.coverageReadCount(), reads, httpFixture.requests, len(writes))
			}
		})
	}
}

func TestMonitorStatisticsRangeTimeoutAllowsLaterProjections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, inputs, _ := backgroundMonitorFixture(t, 1)
		store := &monitorStatisticsMemoryStore{}
		service.monitorStatisticsStore = store
		now := time.Now().UTC()
		collected := now.Add(-time.Minute)
		for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
			store.addCoverage(1, kind, now.AddDate(0, 0, -31), now.Add(time.Nanosecond), collected)
		}
		var deadlines []time.Time
		store.coverageReadHook = func(ctx context.Context, _, _ int64) error {
			deadline, ok := ctx.Deadline()
			if !ok || deadline.Sub(time.Now()) != monitorStatisticsReadTimeout {
				t.Fatalf("range %d has deadline %v at %v", len(deadlines), deadline, time.Now())
			}
			deadlines = append(deadlines, deadline)
			if len(deadlines) < 2 {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		service.publishMonitorStatisticsRanges(context.Background(), inputs, 0, publicMonitorDefaultRange, now)
		if len(deadlines) != 2 || time.Since(now) != monitorStatisticsReadTimeout {
			t.Fatalf("range deadlines=%v elapsed=%v", deadlines, time.Since(now))
		}
		for _, key := range []string{"yesterday", "24h"} {
			view, ok := service.cachedPublicMonitorSnapshot(fmt.Sprintf("%d:%s", inputs.station.ID, key), inputs.scope, 0, time.Now())
			if key == "24h" {
				if !ok || !publicMonitorHasCompleteData(view) || !view.UpdatedAt.Equal(collected) {
					t.Fatalf("later range %s lost its independent publication opportunity", key)
				}
			} else if ok {
				t.Fatalf("timed-out range %s unexpectedly published", key)
			}
		}
	})
}

func TestMonitorStatisticsCutoffUsesSingleMetricsTransaction(t *testing.T) {
	service, inputs, _ := backgroundMonitorFixture(t, 1)
	store := &monitorStatisticsMemoryStore{}
	service.monitorStatisticsStore = store
	config, _ := monitorWindowConfigFor("24h")
	now := time.Date(2026, 12, 17, 12, 25, 0, 0, time.UTC)
	start, cutoff := monitorWindowStart(now, config), now.Add(-5*time.Minute)
	collected := now.Add(-time.Minute)
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		store.addCoverage(1, kind, start, cutoff.Add(time.Nanosecond), collected)
	}
	view, err := service.readPublicMonitorStatistics(context.Background(), inputs, config, now, 0)
	_, _, reads, _ := store.snapshot()
	if err != nil || store.coverageReadCount() != 1 || reads != 1 || !publicMonitorComplete(view) || !view.Groups[0].UpdatedAt.Equal(cutoff) || !view.UpdatedAt.Equal(collected) {
		t.Fatalf("err=%v, previews=%d, metric reads=%d, view=%+v", err, store.coverageReadCount(), reads, view)
	}
	// The preview still sees both kinds, then the metrics transaction sees a hole.
	store.coverageReadHook = func(context.Context, int64, int64) error {
		store.mu.Lock()
		defer store.mu.Unlock()
		store.coverage = store.coverage[:1]
		return nil
	}
	view, err = service.readPublicMonitorStatistics(context.Background(), inputs, config, now, 0)
	if err != nil || publicMonitorComplete(view) || view.Groups[0].DataComplete {
		t.Fatalf("preview coverage promoted a transaction with incomplete evidence: err=%v view=%+v", err, view)
	}
}

func TestMonitorStatisticsScopedCollectionUsesRoundDeadlineAcrossFairQueueWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, inputs, _ := backgroundMonitorFixture(t, 1)
		service.adminReadInterval = 40 * time.Second
		store := &monitorStatisticsMemoryStore{}
		service.monitorStatisticsStore = store
		now := time.Now().UTC()
		var requests int
		service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
			pageNumber, err := strconv.Atoi(request.URL.Query().Get("page"))
			if err != nil {
				return nil, err
			}
			requests++
			stamp := now.Add(-time.Duration(pageNumber) * time.Second)
			return backgroundMonitorResponse(remoteUsagePage{
				Page: pageNumber, Pages: 9, PageSize: monitorWindowPageSize, Total: 9,
				Items: []remoteUsage{{ID: int64(pageNumber), GroupID: 42, RequestID: fmt.Sprintf("queue-%d", pageNumber), CreatedAt: stamp.Format(time.RFC3339Nano)}},
			})
		})}
		background := context.WithValue(context.Background(), monitorBackgroundCollectionKey{}, true)
		roundCtx, cancel := context.WithTimeout(background, monitorStatisticsRoundTimeout)
		defer cancel()
		ctx, _ := withMonitorScanBudget(roundCtx)
		started := time.Now()
		err := service.collectMonitorStatistics(ctx, monitorMetricCapture{inputs: inputs}, "fixture-key", monitorStatisticsInterval{
			start: now.Add(-time.Hour), end: now, groups: []int64{42}, kind: monitorFetchUsage,
		})
		elapsed := time.Since(started)
		_, writes, _, _ := store.snapshot()
		if err != nil || requests != 9 || len(writes) != 1 || elapsed < 8*service.adminReadInterval || elapsed >= monitorStatisticsRoundTimeout {
			t.Fatalf("fair-queue wait discarded a still-valid interval: err=%v requests=%d writes=%d elapsed=%v", err, requests, len(writes), elapsed)
		}
	})
}

func TestMonitorStatisticsCompletedIntervalUsesIndependentWriteBudget(t *testing.T) {
	for _, groupCount := range []int{1, 2} {
		t.Run(fmt.Sprintf("groups=%d", groupCount), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service, inputs, _ := backgroundMonitorFixture(t, groupCount)
				store := &monitorStatisticsMemoryStore{}
				service.monitorStatisticsStore = store
				store.saveHook = func(ctx context.Context) error {
					deadline, ok := ctx.Deadline()
					if !ok || deadline.Sub(time.Now()) != monitorStatisticsWriteTimeout {
						t.Fatalf("save deadline=%v, want an independent %v budget", deadline, monitorStatisticsWriteTimeout)
					}
					time.Sleep(10 * time.Second)
					return ctx.Err()
				}
				httpFixture := &statisticsHTTPFixture{}
				service.client = &http.Client{Transport: snapshotTestTransport(httpFixture.roundTrip)}
				now := time.Now().UTC()
				ctx, cancel := context.WithTimeout(context.Background(), monitorStatisticsRoundTimeout)
				defer cancel()
				err := service.collectMonitorStatistics(ctx, monitorMetricCapture{inputs: inputs}, "fixture-key", monitorStatisticsInterval{
					start: now.Add(-time.Hour), end: now, groups: monitorStatisticsGroupIDs(inputs.groups), kind: monitorFetchUsage,
				})
				coverage, writes, _, _ := store.snapshot()
				if err != nil || len(writes) != 1 || len(coverage) != groupCount || httpFixture.requests != 1 {
					t.Fatalf("completed interval lost during save: err=%v writes=%d coverage=%d HTTP=%d", err, len(writes), len(coverage), httpFixture.requests)
				}
			})
		})
	}
}

func TestMonitorStatisticsWriteCancellationDoesNotAdvanceCoverage(t *testing.T) {
	for _, cancelParent := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel_parent=%t", cancelParent), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service, inputs, _ := backgroundMonitorFixture(t, 1)
				store := &monitorStatisticsMemoryStore{}
				service.monitorStatisticsStore = store
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				wantErr := context.DeadlineExceeded
				wantElapsed := monitorStatisticsWriteTimeout
				if cancelParent {
					wantErr = context.Canceled
					wantElapsed = 3 * time.Second
					time.AfterFunc(wantElapsed, cancel)
				}
				store.saveHook = func(writeCtx context.Context) error {
					<-writeCtx.Done()
					return writeCtx.Err()
				}
				now := time.Now().UTC()
				err := service.saveMonitorStatisticsInterval(ctx, monitorMetricCapture{inputs: inputs}, []int64{1}, monitorFetchUsage, now.Add(-time.Hour), now, nil)
				coverage, writes, _, _ := store.snapshot()
				if !errors.Is(err, wantErr) || time.Since(now) != wantElapsed || len(writes) != 0 || len(coverage) != 0 {
					t.Fatalf("save cancellation err=%v elapsed=%v writes=%d coverage=%d", err, time.Since(now), len(writes), len(coverage))
				}
			})
		})
	}
}

func TestMonitorStatisticsCoverageHolesDoNotBecomeCoveredPrefix(t *testing.T) {
	start := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	rows := []storage.RelayMonitorCoverage{
		statisticsCoverageAt(3, monitorFetchUsage, start.Add(12*time.Hour), end, now.Add(-time.Hour)),
	}
	plan := monitorStatisticsPlan(rows, []int64{3}, start, end, now)
	for _, job := range plan {
		if job.kind == monitorFetchUsage && !job.start.Equal(start) {
			t.Fatalf("tail coverage invented a checkpoint across the leading hole: %+v", job)
		}
	}
}
