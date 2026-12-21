package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestMonitorStatisticsPlanKeepsShanghaiYesterdayAsOneNativeDatePerKind(t *testing.T) {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, time.December, 16, 0, 0, 0, 0, location)
	end := start.AddDate(0, 0, 1)
	now := end.Add(8 * time.Hour)
	plan := monitorStatisticsPlan(nil, []int64{41, 42}, start, end, now)
	if len(plan) != 2 {
		t.Fatalf("plan has %d jobs, want one shared job per kind: %+v", len(plan), plan)
	}

	seen := map[monitorFetchKind]bool{}
	for _, job := range plan {
		if seen[job.kind] {
			t.Fatalf("kind %d was split into multiple jobs: %+v", job.kind, plan)
		}
		seen[job.kind] = true
		if !job.start.Equal(start) || !job.end.Equal(end) {
			t.Errorf("kind %d interval=%s..%s, want the whole Shanghai calendar day %s..%s", job.kind, job.start, job.end, start, end)
		}
		if !reflect.DeepEqual(job.groups, []int64{41, 42}) {
			t.Errorf("kind %d groups=%v, want one shared job for [41 42]", job.kind, job.groups)
		}
	}
	if !seen[monitorFetchUsage] || !seen[monitorFetchErrors] {
		t.Fatalf("plan kinds=%v, want usage and request-errors", seen)
	}

	usage := planForKind(t, plan, monitorFetchUsage)
	query := make(url.Values)
	if !setClosedCalendarDates(query, usage.start, usage.end) {
		t.Fatal("Shanghai yesterday did not qualify for a native closed-date usage query")
	}
	if query.Get("timezone") != "Asia/Shanghai" || query.Get("start_date") != "2026-12-16" || query.Get("end_date") != "2026-12-16" {
		t.Fatalf("native usage date query=%v, want timezone=Asia/Shanghai and only 2026-12-16", query)
	}
}

func TestMonitorStatisticsPlanKeepsShortTailCrossingMidnightAsOneJob(t *testing.T) {
	start := time.Date(2026, time.December, 20, 23, 50, 0, 0, time.UTC)
	end := time.Date(2026, time.December, 21, 1, 20, 0, 0, time.UTC)
	plan := monitorStatisticsPlan(nil, []int64{1, 2}, start, end, end)
	if len(plan) != 2 {
		t.Fatalf("plan has %d jobs, want one shared job per kind: %+v", len(plan), plan)
	}
	for _, job := range plan {
		if !job.start.Equal(start) || !job.end.Equal(end) {
			t.Errorf("kind %d interval=%s..%s, want the whole short tail %s..%s", job.kind, job.start, job.end, start, end)
		}
		if !reflect.DeepEqual(job.groups, []int64{1, 2}) {
			t.Errorf("kind %d groups=%v, want one shared job for [1 2]", job.kind, job.groups)
		}
		if !job.day.Equal(time.Date(2026, time.December, 21, 0, 0, 0, 0, time.UTC)) {
			t.Errorf("kind %d day=%s, want the UTC day containing the window end", job.kind, job.day)
		}
	}
}

func TestMonitorStatisticsPlanPreservesNewYorkDSTCalendarDays(t *testing.T) {
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		date     time.Time
		wantSpan time.Duration
		wantDate string
	}{
		{name: "spring forward", date: time.Date(2026, time.March, 8, 0, 0, 0, 0, location), wantSpan: 23 * time.Hour, wantDate: "2026-03-08"},
		{name: "fall back", date: time.Date(2026, time.November, 1, 0, 0, 0, 0, location), wantSpan: 25 * time.Hour, wantDate: "2026-11-01"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			start := test.date
			end := start.AddDate(0, 0, 1)
			now := end.Add(72 * time.Hour)
			plan := monitorStatisticsPlan(nil, []int64{7}, start, end, now)
			if len(plan) != 2 {
				t.Fatalf("plan=%+v, want exactly one interval for each kind", plan)
			}
			for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
				job := planForKind(t, plan, kind)
				if !job.start.Equal(start) || !job.end.Equal(end) || job.end.Sub(job.start) != test.wantSpan {
					t.Errorf("kind %d interval=%s..%s (%s), want local day %s..%s (%s)", kind, job.start, job.end, job.end.Sub(job.start), start, end, test.wantSpan)
				}
			}
			query := make(url.Values)
			if !setClosedCalendarDates(query, planForKind(t, plan, monitorFetchUsage).start, planForKind(t, plan, monitorFetchUsage).end) {
				t.Fatal("DST calendar day did not qualify for a native date query")
			}
			if query.Get("timezone") != "America/New_York" || query.Get("start_date") != test.wantDate || query.Get("end_date") != test.wantDate {
				t.Fatalf("native usage date query=%v, want the single local date %s", query, test.wantDate)
			}
		})
	}
}

func TestMonitorStatisticsClosedDayCollectorUsesNativeUsageDateAndExactErrorInterval(t *testing.T) {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, time.December, 16, 0, 0, 0, 0, location)
	end := start.AddDate(0, 0, 1)
	requests := make(map[string]int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		requests[r.URL.Path]++
		switch r.URL.Path {
		case "/api/v1/admin/usage":
			if query.Get("timezone") != "Asia/Shanghai" || query.Get("start_date") != "2026-12-16" || query.Get("end_date") != "2026-12-16" || query.Has("start_time") || query.Has("end_time") {
				t.Errorf("usage request does not preserve the single local date: %v", query)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": remoteUsagePage{Page: 1, Pages: 1, PageSize: monitorWindowPageSize}})
		case "/api/v1/admin/ops/request-errors":
			if query.Get("start_time") != start.Format(time.RFC3339Nano) || query.Get("end_time") != end.Add(-time.Nanosecond).Format(time.RFC3339Nano) || query.Has("start_date") || query.Has("end_date") {
				t.Errorf("request-errors did not use the exact closed-day interval: %v", query)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": remoteRequestErrorPage{Page: 1, Pages: 1, PageSize: monitorWindowErrorPageSize}})
		default:
			t.Errorf("unexpected endpoint %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		if _, err := service.fetchMonitorInterval(context.Background(), server.URL, "fixture-key", 41, kind, start, end.Add(-time.Nanosecond)); err != nil {
			t.Fatalf("kind %d fetch failed: %v", kind, err)
		}
	}
	if requests["/api/v1/admin/usage"] != 1 || requests["/api/v1/admin/ops/request-errors"] != 1 {
		t.Fatalf("endpoint request counts=%v, want one request per kind", requests)
	}
}

func TestMonitorStatisticsPlanDoesNotExtendIncompleteShanghaiUsageToUTCDate(t *testing.T) {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, time.December, 16, 0, 0, 0, 0, location)
	end := start.AddDate(0, 0, 1)
	now := end.Add(72 * time.Hour)
	rows := []storage.RelayMonitorCoverage{
		statisticsCoverageAt(9, monitorFetchUsage, start, start.Add(8*time.Hour), now.Add(-time.Hour)),
	}
	plan := monitorStatisticsPlan(rows, []int64{9}, start, end, now)
	usage := planForKind(t, plan, monitorFetchUsage)
	if !usage.start.Equal(start) || !usage.end.Equal(end) {
		t.Fatalf("incomplete local-day usage became a suffix %s..%s, want the original Shanghai date %s..%s", usage.start, usage.end, start, end)
	}
	query := make(url.Values)
	if !setClosedCalendarDates(query, usage.start, usage.end) || query.Get("timezone") != "Asia/Shanghai" || query.Get("start_date") != "2026-12-16" || query.Get("end_date") != "2026-12-16" {
		t.Fatalf("incomplete local-day usage no longer names only its native date: %v", query)
	}
}

func TestMonitorStatisticsPlanClosedDatesRotateStablyAfterCoverageShrinks(t *testing.T) {
	now := time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC)
	start := time.Date(2026, time.December, 10, 0, 0, 0, 0, time.UTC)
	plan := monitorStatisticsPlan(nil, []int64{3}, start, now, now)
	closedEnd := now.UTC().Truncate(24 * time.Hour)
	closed := make([]monitorStatisticsInterval, 0)
	openSeen := false
	for _, job := range plan {
		isClosed := !job.end.After(closedEnd)
		if isClosed && openSeen {
			t.Fatalf("closed date appeared after an open interval: %+v", plan)
		}
		if !isClosed {
			openSeen = true
		}
		if isClosed {
			closed = append(closed, job)
		}
	}
	if len(closed) != 10 {
		t.Fatalf("closed jobs=%d, want five dates for each kind: %+v", len(closed), plan)
	}

	lastAttemptedDate := "2026-12-14"
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		jobs := planJobsForKind(plan, kind)
		rotated := rotateMonitorStatisticsJobs(jobs, lastAttemptedDate, now)
		want := []string{"2026-12-13", "2026-12-12", "2026-12-11", "2026-12-10", "2026-12-14", "2026-12-15"}
		if got := planStartDates(rotated); !reflect.DeepEqual(got, want) {
			t.Fatalf("kind %d rotated dates=%v, want %v", kind, got, want)
		}
		if !samePlannedJobs(jobs, rotated) {
			t.Fatalf("kind %d rotation changed plan membership: before=%+v after=%+v", kind, jobs, rotated)
		}
	}

	measured := now.Add(-time.Minute)
	coveredStart := time.Date(2026, time.December, 13, 0, 0, 0, 0, time.UTC)
	coveredEnd := coveredStart.Add(24 * time.Hour)
	rows := []storage.RelayMonitorCoverage{
		statisticsCoverageAt(3, monitorFetchUsage, coveredStart, coveredEnd, measured),
		statisticsCoverageAt(3, monitorFetchErrors, coveredStart, coveredEnd, measured),
	}
	shrunk := monitorStatisticsPlan(rows, []int64{3}, start, now, now)
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		jobs := planJobsForKind(shrunk, kind)
		rotated := rotateMonitorStatisticsJobs(jobs, lastAttemptedDate, now)
		want := []string{"2026-12-12", "2026-12-11", "2026-12-10", "2026-12-14", "2026-12-15"}
		if got := planStartDates(rotated); !reflect.DeepEqual(got, want) {
			t.Fatalf("kind %d dates after coverage shrink=%v, want %v; jobs=%+v", kind, got, want, jobs)
		}
		if !samePlannedJobs(jobs, rotated) {
			t.Fatalf("kind %d rotation skipped or duplicated a remaining date: before=%+v after=%+v", kind, jobs, rotated)
		}
	}
}

func planForKind(t *testing.T, plan []monitorStatisticsInterval, kind monitorFetchKind) monitorStatisticsInterval {
	t.Helper()
	jobs := planJobsForKind(plan, kind)
	if len(jobs) != 1 {
		t.Fatalf("kind %d has %d jobs, want exactly one: %+v", kind, len(jobs), jobs)
	}
	return jobs[0]
}

func planJobsForKind(plan []monitorStatisticsInterval, kind monitorFetchKind) []monitorStatisticsInterval {
	jobs := make([]monitorStatisticsInterval, 0)
	for _, job := range plan {
		if job.kind == kind {
			jobs = append(jobs, job)
		}
	}
	return jobs
}

func planStartDates(plan []monitorStatisticsInterval) []string {
	dates := make([]string, len(plan))
	for index, job := range plan {
		dates[index] = job.start.UTC().Format(time.DateOnly)
	}
	return dates
}

func samePlannedJobs(before, after []monitorStatisticsInterval) bool {
	if len(before) != len(after) {
		return false
	}
	keys := make(map[string]int, len(before))
	for _, job := range before {
		key := job.start.UTC().Format(time.RFC3339Nano) + "/" + job.end.UTC().Format(time.RFC3339Nano)
		keys[key]++
	}
	for _, job := range after {
		key := job.start.UTC().Format(time.RFC3339Nano) + "/" + job.end.UTC().Format(time.RFC3339Nano)
		if keys[key] == 0 {
			return false
		}
		keys[key]--
	}
	for _, count := range keys {
		if count != 0 {
			return false
		}
	}
	return true
}
