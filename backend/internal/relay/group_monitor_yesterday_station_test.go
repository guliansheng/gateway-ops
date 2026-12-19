package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestMonitorYesterdayStationSharesFixedCalendarRead(t *testing.T) {
	for _, test := range []struct {
		name, zone, today string
		hours             int
	}{
		{name: "normal", zone: "Asia/Shanghai", today: "2026-12-01", hours: 24},
		{name: "spring-forward", zone: "America/New_York", today: "2026-03-09", hours: 23},
		{name: "fall-back", zone: "America/New_York", today: "2026-11-02", hours: 25},
	} {
		t.Run(test.name, func(t *testing.T) {
			loc, err := time.LoadLocation(test.zone)
			if err != nil {
				t.Fatal(err)
			}
			previousLocal := time.Local
			time.Local = loc
			t.Cleanup(func() { time.Local = previousLocal })
			today, err := time.ParseInLocation(time.DateOnly, test.today, loc)
			if err != nil {
				t.Fatal(err)
			}
			now := today.Add(12 * time.Hour)
			config := monitorWindowConfigAt(now, monitorWindowConfig{key: "yesterday"})
			if int(config.windowDuration/time.Hour) != test.hours {
				t.Fatalf("yesterday duration=%v, want %dh", config.windowDuration, test.hours)
			}
			since, until := config.calendarStart, config.calendarEnd

			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Query().Has("group_id") {
					t.Errorf("shared yesterday query must not be group-scoped: %v", r.URL.Query())
				}
				switch r.URL.Path {
				case "/api/v1/admin/usage":
					query := r.URL.Query()
					if query.Get("timezone") != test.zone || query.Get("start_date") != since.Format(time.DateOnly) || query.Get("end_date") != since.Format(time.DateOnly) || query.Has("start_time") || query.Has("end_time") {
						t.Errorf("usage must request only the local yesterday date: %v", query)
					}
					page := remoteUsagePage{Page: 1, Pages: 1, PageSize: monitorWindowPageSize}
					for _, at := range []time.Time{until, until.Add(-time.Nanosecond), since, since.Add(-time.Nanosecond)} {
						for groupID := int64(1); groupID <= monitorStationMinGroups+1; groupID++ {
							id := int64(len(page.Items) + 1)
							page.Items = append(page.Items, remoteUsage{ID: id, GroupID: groupID, RequestID: fmt.Sprintf("usage-%d-%d", groupID, id), CreatedAt: at.Format(time.RFC3339Nano), Stream: true, FirstTokenMS: 12, InputTokens: 100})
						}
					}
					page.Total = len(page.Items)
					_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
				case "/api/v1/admin/ops/request-errors":
					query := r.URL.Query()
					if query.Get("start_time") != since.Format(time.RFC3339Nano) || query.Get("end_time") != until.Add(-time.Nanosecond).Format(time.RFC3339Nano) || query.Has("start_date") || query.Has("end_date") {
						t.Errorf("errors must use the fixed yesterday interval: %v", query)
					}
					page := remoteRequestErrorPage{Page: 1, Pages: 1, PageSize: monitorWindowErrorPageSize}
					for _, at := range []time.Time{until, until.Add(-time.Nanosecond), since, since.Add(-time.Nanosecond)} {
						for groupID := int64(1); groupID <= monitorStationMinGroups+1; groupID++ {
							id := int64(len(page.Items) + 1)
							page.Items = append(page.Items, remoteRequestError{ID: id, GroupID: groupID, RequestID: fmt.Sprintf("error-%d-%d", groupID, id), CreatedAt: at.Format(time.RFC3339Nano), ErrorOwner: "provider", StatusCode: http.StatusBadGateway, Message: "fixture upstream failure"})
						}
					}
					page.Total = int64(len(page.Items))
					_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			service := &Service{client: server.Client(), adminReadInterval: time.Nanosecond}
			groups := make([]storage.RelayGroup, monitorStationMinGroups)
			monitored := make([]int, len(groups))
			for index := range groups {
				groups[index] = storage.RelayGroup{ExternalID: int64(index + 1), MonitorEnabled: true}
				monitored[index] = index
			}
			results, done := service.fetchMonitorStationDeltas(context.Background(), server.URL, "fixture-key", groups, monitored, now, config)
			if !done[monitorFetchUsage] || !done[monitorFetchErrors] || requests.Load() != 2 || len(results) != len(groups)*2 {
				t.Fatalf("fixed-day station read: done=%v requests=%d results=%d", done, requests.Load(), len(results))
			}
			states := make([]monitorGroupFetchState, len(groups))
			for _, result := range results {
				if result.err != nil {
					t.Fatalf("group %d kind %d failed: %v", result.index+1, result.kind, result.err)
				}
				states[result.index].accept(result)
				if result.kind == monitorFetchUsage {
					if len(result.usage) != 2 {
						t.Fatalf("usage group %d contains out-of-window/unattributed rows: %d", result.index+1, len(result.usage))
					}
					for _, event := range result.usage {
						if event.groupID != groups[result.index].ExternalID || event.createdAt.Before(since) || !event.createdAt.Before(until) {
							t.Fatalf("usage crossed group or calendar boundary: %+v", event)
						}
					}
				} else {
					if len(result.errors) != 2 {
						t.Fatalf("error group %d contains out-of-window/unattributed rows: %d", result.index+1, len(result.errors))
					}
					for _, event := range result.errors {
						if event.groupID != groups[result.index].ExternalID || event.createdAt.Before(since) || !event.createdAt.Before(until) {
							t.Fatalf("errors crossed group or calendar boundary: %+v", event)
						}
					}
				}
			}
			view := PublicGroupMonitor{Range: "yesterday", UpdatedAt: now, SummaryComplete: true, Groups: make([]PublicGroupMonitorGroup, len(groups))}
			for index := range groups {
				view.Groups[index] = monitorGroupFromFetch(groups[index], states[index], now, config)
			}
			if !publicMonitorHasCoherentGroups(view) {
				t.Fatal("fully completed fixed-day reads did not form one coherent station frame")
			}
			if len(service.monitorWindows) != 0 {
				t.Fatal("fixed calendar coverage was mixed into the sliding-window cache")
			}
		})
	}
}

func TestMonitorYesterdayStationDoesNotClaimIncompleteSharedRead(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	previousLocal := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = previousLocal })
	today, _ := time.ParseInLocation(time.DateOnly, "2026-03-09", loc)
	now := today.Add(12 * time.Hour)
	config := monitorWindowConfigAt(now, monitorWindowConfig{key: "yesterday"})

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/api/v1/admin/usage" {
			// Missing attribution must fail the station read before any rows are
			// assigned to groups; the implementation schedules scoped fallback.
			_ = json.NewEncoder(w).Encode(map[string]any{"data": remoteUsagePage{Page: 1, Pages: 1, PageSize: monitorWindowPageSize, Total: 1, Items: []remoteUsage{{ID: 1, CreatedAt: now.Format(time.RFC3339Nano)}}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": remoteRequestErrorPage{Page: 1, Pages: 1, PageSize: monitorWindowErrorPageSize, Total: 0}})
	}))
	defer server.Close()
	service := &Service{client: server.Client(), adminReadInterval: time.Nanosecond}
	groups := make([]storage.RelayGroup, monitorStationMinGroups)
	monitored := make([]int, len(groups))
	for index := range groups {
		groups[index] = storage.RelayGroup{ExternalID: int64(index + 1), MonitorEnabled: true}
		monitored[index] = index
	}
	results, done := service.fetchMonitorStationDeltas(context.Background(), server.URL, "fixture-key", groups, monitored, now, config)
	if done[monitorFetchUsage] || !done[monitorFetchErrors] || len(results) != len(groups) {
		t.Fatalf("invalid usage attribution or complete errors kind: done=%v results=%d", done, len(results))
	}
	for _, result := range results {
		if result.kind != monitorFetchErrors || result.err != nil {
			t.Fatalf("only the independently complete error kind may publish: %+v", result)
		}
	}
	if len(service.monitorWindows) != 0 {
		t.Fatal("an incomplete fixed-day scan wrote sliding coverage")
	}
	if requests.Load() != 2 {
		t.Fatalf("unexpected reads before the queued fallback is drained: %d", requests.Load())
	}
}

func TestMonitorYesterdayShortForegroundBudgetSchedulesScopedFallback(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	today := time.Date(2026, 12, 2, 12, 0, 0, 0, loc)
	config := monitorWindowConfigAt(today, monitorWindowConfig{key: "yesterday"})
	groups := make([]storage.RelayGroup, monitorStationMinGroups)
	monitored := make([]int, len(groups))
	for index := range groups {
		groups[index] = storage.RelayGroup{ExternalID: int64(index + 1), MonitorEnabled: true}
		monitored[index] = index
	}
	var scheduled atomic.Int32
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	ctx = context.WithValue(ctx, monitorGroupScheduleKey{}, monitorGroupScheduleFunc(func(int, monitorFetchKind) {
		scheduled.Add(1)
	}))
	service := &Service{}
	results, done := service.fetchMonitorYesterdayStation(ctx, "https://example.invalid", "fixture", groups, monitored, today, config)
	if len(results) != 0 || done[monitorFetchUsage] || done[monitorFetchErrors] {
		t.Fatalf("expired foreground budget returned false coverage: results=%d done=%v", len(results), done)
	}
	if got, want := scheduled.Load(), int32(len(monitored)*2); got != want {
		t.Fatalf("scheduled fallback tasks=%d, want %d", got, want)
	}
}

func TestMonitorYesterdayForegroundRateLimitSchedulesScopedFallback(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	today := time.Date(2026, 12, 2, 12, 0, 0, 0, loc)
	config := monitorWindowConfigAt(today, monitorWindowConfig{key: "yesterday"})
	var groupReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.Query().Has("group_id") {
			w.Header().Set("Retry-After", "60")
			http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
			return
		}
		groupReads.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": remoteUsagePage{Page: 1, Pages: 1, Total: 0}})
	}))
	defer server.Close()
	groups := make([]storage.RelayGroup, monitorStationMinGroups)
	monitored := make([]int, len(groups))
	for index := range groups {
		groups[index] = storage.RelayGroup{ExternalID: int64(index + 1), MonitorEnabled: true}
		monitored[index] = index
	}
	var scheduled atomic.Int32
	ctx := context.WithValue(context.Background(), monitorGroupScheduleKey{}, monitorGroupScheduleFunc(func(int, monitorFetchKind) {
		scheduled.Add(1)
	}))
	service := &Service{client: server.Client(), adminReadInterval: time.Nanosecond}
	results, done := service.fetchMonitorYesterdayStation(ctx, server.URL, "fixture", groups, monitored, time.Now(), config)
	if len(results) != 0 || done[monitorFetchUsage] || done[monitorFetchErrors] {
		t.Fatalf("rate-limited station read returned false coverage: results=%d done=%v", len(results), done)
	}
	if got, want := scheduled.Load(), int32(len(monitored)*2); got != want {
		t.Fatalf("scheduled compatibility fallbacks=%d, want %d", got, want)
	}
	if groupReads.Load() != 0 {
		t.Fatalf("test fixture should record scheduling without performing scoped reads, got %d", groupReads.Load())
	}
}

func TestMonitorYesterdayBackgroundRateLimitDoesNotRestartPerGroup(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	today := time.Date(2026, 12, 2, 12, 0, 0, 0, loc)
	config := monitorWindowConfigAt(today, monitorWindowConfig{key: "yesterday"})
	var sharedReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sharedReads.Add(1)
		w.Header().Set("Retry-After", "60")
		http.Error(w, `{"error":"rate limited"}`, http.StatusTooManyRequests)
	}))
	defer server.Close()
	groups := make([]storage.RelayGroup, monitorStationMinGroups)
	monitored := make([]int, len(groups))
	for index := range groups {
		groups[index] = storage.RelayGroup{ExternalID: int64(index + 1), MonitorEnabled: true}
		monitored[index] = index
	}
	var scheduled atomic.Int32
	ctx := context.WithValue(context.Background(), monitorBackgroundCollectionKey{}, true)
	ctx = context.WithValue(ctx, monitorGroupScheduleKey{}, monitorGroupScheduleFunc(func(int, monitorFetchKind) {
		scheduled.Add(1)
	}))
	service := &Service{client: server.Client(), adminReadInterval: time.Nanosecond}
	results, done := service.fetchMonitorYesterdayStation(ctx, server.URL, "fixture", groups, monitored, time.Now(), config)
	if sharedReads.Load() != 2 || len(results) != len(monitored)*2 || done[monitorFetchUsage] || done[monitorFetchErrors] {
		t.Fatalf("background rate limit claimed complete coverage: reads=%d results=%d done=%v", sharedReads.Load(), len(results), done)
	}
	if scheduled.Load() != 0 {
		t.Fatalf("background rate limit restarted %d group-scoped reads", scheduled.Load())
	}
	for _, result := range results {
		if result.err == nil || monitorCollectionIssue(result.err) != "rate_limited" {
			t.Fatalf("rate limit lost incomplete state: %+v", result)
		}
	}
}

func TestMonitorYesterdayUsageQueryKeepsLocalCalendarZone(t *testing.T) {
	loc, err := time.LoadLocation("Pacific/Chatham")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, loc)
	end := start.AddDate(0, 0, 1)
	query := make(url.Values)
	if !setClosedCalendarDates(query, start, end) || query.Get("timezone") != loc.String() || query.Get("start_date") != "2026-01-02" || query.Get("end_date") != "2026-01-02" {
		t.Fatalf("calendar timezone/date contract changed: %v", query)
	}
}
