package relay

import (
	"context"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestMonitorStatisticsSchedulingKeySurvivesMovingBoundaries(t *testing.T) {
	day := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	original := monitorStatisticsInterval{day: day, start: day, end: day.Add(10 * time.Hour), kind: monitorFetchUsage, groups: []int64{1, 2, 3}}
	advanced := original
	advanced.start = day.Add(8 * time.Hour)
	advanced.end = day.Add(11 * time.Hour)
	if monitorStatisticsJobKey(3, "source-a", original) != monitorStatisticsJobKey(3, "source-a", advanced) {
		t.Fatal("moving bounds reset the scheduling identity")
	}

	service := &Service{}
	now := day.Add(12 * time.Hour)
	service.rememberMonitorStatisticsScoped(3, "source-a", original, now)
	first := service.monitorStatisticsGroupJob(3, "source-a", original)
	second := service.monitorStatisticsGroupJob(3, "source-a", advanced)
	if !service.monitorStatisticsScopedJob(3, "source-a", advanced, now.Add(time.Minute)) || first.groups[0] != 1 || second.groups[0] != 2 {
		t.Fatalf("moving interval lost suppression or rotation: first=%v second=%v", first.groups, second.groups)
	}
	if !second.start.Equal(advanced.start) || !second.end.Equal(advanced.end) {
		t.Fatal("scheduling changed the exact collection interval")
	}

	otherDay := original
	otherDay.day = day.AddDate(0, 0, 1)
	otherKind := original
	otherKind.kind = monitorFetchErrors
	for _, key := range []string{
		monitorStatisticsJobKey(4, "source-a", original),
		monitorStatisticsJobKey(3, "source-b", original),
		monitorStatisticsJobKey(3, "source-a", otherDay),
		monitorStatisticsJobKey(3, "source-a", otherKind),
	} {
		if key == monitorStatisticsJobKey(3, "source-a", original) {
			t.Fatal("unrelated station, source, day or log kind shared a scheduling identity")
		}
	}
	if service.monitorStatisticsScopedJob(3, "source-a", advanced, now.Add(time.Hour)) {
		t.Fatal("expired shared-probe suppression remained active")
	}
}

func TestMonitorStatisticsShortWindowSuppressionRetriesSooner(t *testing.T) {
	day := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	short := monitorStatisticsInterval{day: day, start: day.Add(8 * time.Hour), end: day.Add(9*time.Hour + 30*time.Minute), kind: monitorFetchUsage, groups: []int64{1, 2}}
	long := monitorStatisticsInterval{day: day.AddDate(0, 0, 1), start: day.AddDate(0, 0, 1), end: day.AddDate(0, 0, 2), kind: monitorFetchUsage, groups: []int64{1, 2}}
	service := &Service{}
	now := day.Add(10 * time.Hour)
	service.rememberMonitorStatisticsScoped(3, "source-a", short, now)
	if !service.monitorStatisticsScopedJob(3, "source-a", short, now.Add(4*time.Minute)) {
		t.Fatal("short moving-tail suppression expired before the retry interval")
	}
	if service.monitorStatisticsScopedJob(3, "source-a", short, now.Add(5*time.Minute)) {
		t.Fatal("short moving-tail suppression outlived its retry interval")
	}
	service.rememberMonitorStatisticsScoped(3, "source-a", long, now)
	if !service.monitorStatisticsScopedJob(3, "source-a", long, now.Add(59*time.Minute)) {
		t.Fatal("long historical suppression expired early")
	}
	if service.monitorStatisticsScopedJob(3, "source-a", long, now.Add(time.Hour)) {
		t.Fatal("long historical suppression did not expire")
	}
}

func TestMonitorStatisticsPlanGroupsColdAndCoveredPrefixesOnSameDay(t *testing.T) {
	day := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	start, end := day.Add(2*time.Hour), day.Add(12*time.Hour)
	rows := []storage.RelayMonitorCoverage{
		statisticsCoverageAt(1, monitorFetchUsage, start, day.Add(10*time.Hour), end),
		statisticsCoverageAt(2, monitorFetchUsage, start, day.Add(8*time.Hour), end),
	}
	plan := monitorStatisticsPlan(rows, []int64{1, 2, 3}, start, end, end)
	wantStarts := map[int64]time.Time{1: day.Add(10*time.Hour - monitorWindowOverlap), 2: day.Add(8*time.Hour - monitorWindowOverlap), 3: start}
	usageJobs := 0
	for _, job := range plan {
		if job.kind != monitorFetchUsage {
			continue
		}
		if len(job.groups) != 1 {
			t.Fatalf("peers with different missing prefixes shared one job: %+v", job)
		}
		id := job.groups[0]
		if !job.starts[id].Equal(wantStarts[id]) || !job.start.Equal(wantStarts[id]) {
			t.Fatalf("group %d lost its own missing prefix: start=%s map=%s want %s", id, job.start, job.starts[id], wantStarts[id])
		}
		if !job.day.Equal(day) || !job.end.Equal(end) {
			t.Fatalf("group %d changed its interval identity: %+v", id, job)
		}
		usageJobs++
	}
	if usageJobs != 3 {
		t.Fatalf("usage plan has %d jobs, want one per missing prefix", usageJobs)
	}
	errors := planForKind(t, plan, monitorFetchErrors)
	if !reflect.DeepEqual(errors.groups, []int64{1, 2, 3}) || !errors.start.Equal(start) || !errors.end.Equal(end) {
		t.Fatalf("peers without coverage did not share one cold job: %+v", errors)
	}
}

func TestMonitorStatisticsRecoveryFinishesPeersBeforeProbingOlderDates(t *testing.T) {
	const groupCount = 35
	service, inputs, _ := backgroundMonitorFixture(t, groupCount)
	store := &monitorStatisticsMemoryStore{}
	service.monitorStatisticsStore = store
	previousLocal := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = previousLocal })
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	config, _ := monitorWindowConfigFor("yesterday")
	config = monitorWindowConfigAt(now, config)
	selectedDay := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	var attempts []string
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		query := request.URL.Query()
		kind, date := "usage", query.Get("start_date")
		if strings.HasSuffix(request.URL.Path, "request-errors") {
			kind = "errors"
			at, err := time.Parse(time.RFC3339Nano, query.Get("start_time"))
			if err != nil {
				return nil, err
			}
			date = at.UTC().Format(time.DateOnly)
		}
		group := query.Get("group_id")
		attempts = append(attempts, kind+":"+date+":"+group)
		if group == "" {
			return backgroundMonitorResponse(map[string]any{"items": []map[string]any{{
				"id": 1, "created_at": selectedDay.Add(time.Hour).Format(time.RFC3339Nano),
			}}, "total": 1, "pages": 1})
		}
		return backgroundMonitorResponse(map[string]any{"items": []any{}, "total": 0, "pages": 1})
	})}
	if _, err := service.buildPublicMonitorStatistics(context.Background(), inputs, config, 0, now); err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2*(groupCount+1) {
		t.Fatalf("attempts=%d, want every planned peer after two shared probes (%d)", len(attempts), 2*(groupCount+1))
	}
	_, writes, _, _ := store.snapshot()
	if len(writes) != 2*groupCount {
		t.Fatalf("completed writes=%d, want %d scoped peers after two shared probes", len(writes), 2*groupCount)
	}
	var completed [2]map[int64]bool
	completed[0], completed[1] = map[int64]bool{}, map[int64]bool{}
	for _, write := range writes {
		if write.start != selectedDay.UnixNano() || write.end != selectedDay.AddDate(0, 0, 1).UnixNano() || len(write.groups) != 1 {
			t.Fatalf("date recovery escaped its selected day: %+v", write)
		}
		completed[write.kind][write.groups[0]] = true
	}
	for kind, groups := range completed {
		if len(groups) != groupCount {
			t.Fatalf("kind %d completed %d peers, want %d", kind, len(groups), groupCount)
		}
	}
	for index, attempt := range attempts {
		wantKind := "usage:"
		if index%2 == 1 {
			wantKind = "errors:"
		}
		if !strings.HasPrefix(attempt, wantKind+selectedDay.Format(time.DateOnly)+":") {
			t.Fatalf("attempt %d=%s skipped peers or stopped alternating log kinds", index, attempt)
		}
	}
}

func TestMonitorStatisticsRoundCoversAllGroupsBeyondFixedBatch(t *testing.T) {
	const groupCount = monitorStatisticsBatch + 8
	service, inputs, _ := backgroundMonitorFixture(t, groupCount)
	store := &monitorStatisticsMemoryStore{}
	service.monitorStatisticsStore = store
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	config, _ := monitorWindowConfigFor("90m")
	requests := 0
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		requests++
		if request.URL.Query().Get("group_id") == "" {
			// Unattributed shared output forces the per-group fallback, as the
			// production high-volume station does when the probe hits its limit.
			return backgroundMonitorResponse(map[string]any{"items": []map[string]any{{
				"id": 1, "created_at": now.Add(-time.Minute).Format(time.RFC3339Nano),
			}}, "total": 1, "pages": 1})
		}
		return backgroundMonitorResponse(map[string]any{"items": []any{}, "total": 0, "pages": 1})
	})}
	view, err := service.buildPublicMonitorStatistics(context.Background(), inputs, config, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if requests != 2*(groupCount+1) {
		t.Fatalf("requests=%d, want two shared probes and one scoped read per peer (%d)", requests, 2*(groupCount+1))
	}
	if !publicMonitorComplete(view) || !view.SummaryComplete {
		t.Fatalf("round left an incomplete frame for %d groups: stale=%t summary=%t", groupCount, view.Stale, view.SummaryComplete)
	}
	_, writes, _, _ := store.snapshot()
	if len(writes) != 2*groupCount {
		t.Fatalf("writes=%d, want %d scoped peer intervals", len(writes), 2*groupCount)
	}
}

func TestMonitorStatisticsMovingTailRotatesFailedPeersAcrossRounds(t *testing.T) {
	const groupCount = 35
	service, inputs, _ := backgroundMonitorFixture(t, groupCount)
	store := &monitorStatisticsMemoryStore{}
	service.monitorStatisticsStore = store
	day := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	config := monitorWindowConfig{key: "24h", bucketDuration: time.Hour, bucketCount: 1}
	seen := [2]map[int64]bool{{}, {}}
	shared := 0
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		kind := 0
		if strings.HasSuffix(request.URL.Path, "request-errors") {
			kind = 1
		}
		group := request.URL.Query().Get("group_id")
		if group == "" {
			shared++
			return backgroundMonitorResponse(map[string]any{"items": []map[string]any{{
				"id": 1, "created_at": day.Add(12 * time.Hour).Format(time.RFC3339Nano),
			}}, "total": 1, "pages": 1})
		}
		id, err := strconv.ParseInt(group, 10, 64)
		if err != nil {
			return nil, err
		}
		seen[kind][id] = true
		// A failed peer must leave room for every other peer without claiming coverage.
		return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}, Body: http.NoBody}, nil
	})}
	for round := 0; round < 3; round++ {
		now := day.Add(12*time.Hour + time.Duration(round)*time.Minute)
		if _, err := service.buildPublicMonitorStatistics(context.Background(), inputs, config, 0, now); err != nil {
			t.Fatal(err)
		}
	}
	if shared != 2 {
		t.Fatalf("moving tails repeated shared probes %d times, want one per kind", shared)
	}
	for kind, groups := range seen {
		if len(groups) != groupCount {
			t.Fatalf("kind %d reached %d/%d peers across moving-tail rounds: %v", kind, len(groups), groupCount, groups)
		}
	}
	_, writes, _, _ := store.snapshot()
	if len(writes) != 0 {
		t.Fatalf("failed peers saved %d intervals", len(writes))
	}
}

func TestMonitorStatisticsScopedRecoveryKeepsEachGroupsMissingStart(t *testing.T) {
	service, inputs, _ := backgroundMonitorFixture(t, 3)
	store := &monitorStatisticsMemoryStore{}
	service.monitorStatisticsStore = store
	day := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	end := day.Add(12 * time.Hour)
	starts := map[int64]time.Time{1: day.Add(10 * time.Hour), 2: day.Add(8 * time.Hour), 3: day}
	job := monitorStatisticsInterval{day: day, start: day, end: end, starts: starts, kind: monitorFetchErrors}
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		id, err := strconv.ParseInt(request.URL.Query().Get("group_id"), 10, 64)
		if err != nil {
			return nil, err
		}
		if request.URL.Query().Get("start_time") != starts[id].Format(time.RFC3339Nano) || request.URL.Query().Get("end_time") != end.Add(-time.Nanosecond).Format(time.RFC3339Nano) {
			t.Fatalf("group %d lost its exact missing interval: %v", id, request.URL.Query())
		}
		return backgroundMonitorResponse(map[string]any{"items": []any{}, "total": 0, "pages": 1})
	})}
	for _, id := range []int64{1, 2, 3} {
		job.groups = []int64{id}
		if err := service.collectMonitorStatistics(context.Background(), monitorMetricCapture{inputs: inputs}, "fixture-key", job); err != nil {
			t.Fatal(err)
		}
	}
	_, writes, _, _ := store.snapshot()
	if len(writes) != 3 {
		t.Fatalf("writes=%d, want three exact group intervals", len(writes))
	}
	for _, write := range writes {
		if write.start != starts[write.groups[0]].UnixNano() || write.end != end.UnixNano() {
			t.Fatalf("scoped recovery saved expanded coverage: %+v", write)
		}
	}
}

func TestMonitorStatisticsExhaustedPagesDoNotSkipUnattemptedPeers(t *testing.T) {
	service, inputs, _ := backgroundMonitorFixture(t, 3)
	store := &monitorStatisticsMemoryStore{}
	service.monitorStatisticsStore = store
	day := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	now := day.Add(12 * time.Hour)
	config := monitorWindowConfig{key: "24h", bucketDuration: time.Hour, bucketCount: 1}
	usageRequests, errorRequests := 0, 0
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		if strings.HasSuffix(request.URL.Path, "request-errors") {
			errorRequests++
			return backgroundMonitorResponse(map[string]any{"items": []any{}, "total": 0, "pages": 1})
		}
		usageRequests++
		if request.URL.Query().Get("group_id") == "" {
			return backgroundMonitorResponse(map[string]any{"items": []map[string]any{{
				"id": 1, "created_at": now.Format(time.RFC3339Nano),
			}}, "total": 1, "pages": 1})
		}
		// Simulate the final allowed page of a failed hot group. Its next peer
		// must retain its turn for the following round without entering admission.
		monitorBudgetFor(request.Context()).pages.Store(monitorBackgroundMaxPages)
		return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}, Body: http.NoBody}, nil
	})}
	if _, err := service.buildPublicMonitorStatistics(context.Background(), inputs, config, 0, now); err != nil {
		t.Fatal(err)
	}
	job := monitorStatisticsInterval{day: day, start: day, end: now, kind: monitorFetchUsage}
	cursor := service.monitorStatisticsGroups[monitorStatisticsJobKey(inputs.station.ID, publicMonitorSourceScope(inputs.station), job)]
	if usageRequests != 2 || errorRequests != 1 || cursor != 1 {
		t.Fatalf("exhausted pages skipped a peer or blocked the other log kind: usage=%d errors=%d cursor=%d", usageRequests, errorRequests, cursor)
	}
	_, writes, _, _ := store.snapshot()
	if len(writes) != 1 || writes[0].kind != int(monitorFetchErrors) {
		t.Fatalf("exhausted usage budget established coverage: %+v", writes)
	}
}
