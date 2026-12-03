package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestYesterdayUsageNativeDatesExcludeBothAdjacentDays(t *testing.T) {
	for _, test := range []struct {
		zone, day string
		hours     time.Duration
	}{
		{"Asia/Shanghai", "2026-11-30", 24},
		{"Asia/Kolkata", "2026-12-31", 24},
		{"America/New_York", "2026-03-08", 23},
		{"America/New_York", "2026-11-01", 25},
	} {
		t.Run(test.zone+"/"+test.day, func(t *testing.T) {
			loc, err := time.LoadLocation(test.zone)
			if err != nil {
				t.Fatal(err)
			}
			since, err := time.ParseInLocation(time.DateOnly, test.day, loc)
			if err != nil {
				t.Fatal(err)
			}
			until := usageRangeEnd("yesterday", since, since.Add(48*time.Hour))
			if until.Sub(since) != test.hours*time.Hour {
				t.Fatalf("duration=%v", until.Sub(since))
			}
			for _, endpoint := range []string{
				usageStatsEndpoint("http://fixture", 11, since, until),
				usageTotalEndpoint("http://fixture", since, until),
				userUsageStatsEndpoint("http://fixture", 21, since, until),
				userRankingEndpoint("http://fixture", since, until),
			} {
				r := httptest.NewRequest(http.MethodGet, endpoint, nil)
				start, end, err := statisticsNativeDateBounds(r)
				query := r.URL.Query()
				if err != nil || !start.Equal(since) || !end.Equal(until) || query.Get("start_date") != test.day || query.Get("end_date") != test.day || query.Get("timezone") != test.zone || query.Has("start_time") || query.Has("end_time") {
					t.Fatalf("native usage interval=%v..%v err=%v query=%v URL=%s", start, end, err, query, endpoint)
				}
			}
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				start, end, err := statisticsNativeDateBounds(r)
				if err != nil || !start.Equal(since) || !end.Equal(until) || r.URL.Query().Has("start_time") || r.URL.Query().Has("end_time") {
					t.Errorf("finance native bounds=%v..%v err=%v query=%v", start, end, err, r.URL.Query())
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				total := 0
				for _, event := range []struct {
					at     time.Time
					amount int
				}{{since.Add(-time.Nanosecond), 1000}, {since, 1}, {until.Add(-time.Nanosecond), 2}, {until, 2000}} {
					if !event.at.Before(start) && event.at.Before(end) {
						total += event.amount
					}
				}
				fmt.Fprintf(w, `{"code":0,"data":{"total_actual_cost":%d,"total_cost":%d,"total_account_cost":%d}}`, total, total*2, total*3)
			}))
			defer server.Close()
			account := statisticsTestAccount(11)
			multiplier := .5
			account.RateMultiplier, account.RateSource = &multiplier, "fixture"
			service := NewService(nil, nil)
			usage, err := service.CollectChannelStatistics(context.Background(), statisticsTestInputs(server.URL, account), since, until)
			if err != nil || calls != 2 || usage.TotalUserCharge != 3 || usage.Channels[1].Cost != 3 || usage.Channels[1].UserCharge != 3 || !usage.Channels[1].Complete {
				t.Fatalf("yesterday included an adjacent day: usage=%+v calls=%d err=%v", usage, calls, err)
			}
		})
	}
}

func TestYesterdayMonitorUsesFixedDayAndRetainsRolloverHistory(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	previousLocal := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = previousLocal })
	for _, test := range []struct {
		now   string
		hours int
	}{{"2026-03-09", 23}, {"2026-11-02", 25}} {
		t.Run(test.now, func(t *testing.T) {
			now, err := time.ParseInLocation(time.DateOnly, test.now, loc)
			if err != nil {
				t.Fatal(err)
			}
			now = now.Add(12 * time.Hour)
			config := monitorWindowConfigAt(now, monitorWindowConfig{key: "yesterday"})
			since, end := config.calendarStart, config.calendarEnd
			if config.bucketCount != test.hours || config.windowDuration != time.Duration(test.hours)*time.Hour {
				t.Fatalf("config=%+v", config)
			}
			events := []monitorEvent{{createdAt: since.Add(-time.Nanosecond), success: true}, {createdAt: since, success: true}, {createdAt: end.Add(-time.Nanosecond), success: true}, {createdAt: end, success: true}}
			buckets, _, _, _ := buildMonitorBucketsFromEvents(events, true, true, now, config)
			total := 0
			for _, bucket := range buckets {
				total += bucket.Total
			}
			if total != 2 || len(buckets) != test.hours || !buckets[0].StartAt.Equal(since) || !buckets[len(buckets)-1].EndAt.Equal(end) {
				t.Fatalf("bucket boundary/count total=%d buckets=%+v", total, buckets)
			}
			view := PublicGroupMonitor{Range: "yesterday", UpdatedAt: now, SummaryComplete: true, Groups: []PublicGroupMonitorGroup{{DataComplete: true, UpdatedAt: end.Add(-time.Nanosecond), collectedAt: now, SuccessCount: total, Buckets: buckets}}}
			if !publicMonitorViewMatchesCurrentCalendar(view, now) || publicMonitorViewMatchesCurrentCalendar(view, now.AddDate(0, 0, 1)) {
				t.Fatal("calendar view leaked across midnight")
			}
			service := NewService(nil, nil)
			service.publicMonitorCache = map[string]publicMonitorCacheEntry{"1:yesterday": {View: view, Revision: 1, Scope: "fixture", ExpiresAt: now.Add(48 * time.Hour), RetainUntil: now.Add(48 * time.Hour)}}
			if _, ok := service.cachedPublicMonitorForLoad("1:yesterday", 1, "fixture", now.AddDate(0, 0, 1)); ok {
				t.Fatal("load cache reused previous calendar yesterday")
			}
			history, ok := service.cachedPublicMonitorSnapshot("1:yesterday", "fixture", 1, now.AddDate(0, 0, 1))
			if !ok || !history.Stale || !history.Groups[0].Stale || !history.UpdatedAt.Equal(now) || history.Groups[0].SuccessCount != total || !history.Groups[0].Buckets[0].StartAt.Equal(since) || publicMonitorComplete(history) {
				t.Fatalf("calendar rollover must preserve original values/time as historical only: %+v found=%v", history, ok)
			}
			var captured url.Values
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				captured = r.URL.Query()
				rows := remoteUsagePage{Total: 4, Pages: 1, Page: 1, PageSize: 1000}
				// Deliberately over-return adjacent dates to verify local clipping.
				for index, at := range []time.Time{end, end.Add(-time.Nanosecond), since, since.Add(-time.Nanosecond)} {
					rows.Items = append(rows.Items, remoteUsage{ID: int64(index + 1), GroupID: 42, RequestID: fmt.Sprint(index), CreatedAt: at.Format(time.RFC3339Nano)})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": rows})
			}))
			defer server.Close()
			service.client = server.Client()
			got, err := service.fetchMonitorWindowForConfig(context.Background(), server.URL, "fixture-key", 42, monitorFetchUsage, now, config)
			if err != nil || len(got) != 2 || captured.Get("start_date") != since.Format(time.DateOnly) || captured.Get("end_date") != since.Format(time.DateOnly) || captured.Get("timezone") != loc.String() || len(service.monitorWindows) != 0 {
				t.Fatalf("fixed monitor day rows=%d query=%v raw cache=%d err=%v", len(got), captured, len(service.monitorWindows), err)
			}
		})
	}
}
