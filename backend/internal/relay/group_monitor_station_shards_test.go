package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestMonitorStationShardCursorKeySeparatesAdjacentGroupIDs(t *testing.T) {
	groupsA := []storage.RelayGroup{{ExternalID: 1}, {ExternalID: 23}}
	groupsB := []storage.RelayGroup{{ExternalID: 12}, {ExternalID: 3}}
	keyA := monitorStationShardCursorKey(1, "https://relay.example", "credential", "scope", "7d", groupsA, monitorFetchUsage)
	keyB := monitorStationShardCursorKey(1, "https://relay.example", "credential", "scope", "7d", groupsB, monitorFetchUsage)
	if keyA == keyB {
		t.Fatalf("different group sets collided in cursor key: %s", keyA)
	}
}

func TestMonitorUTCDateShardsCoverRolling24hWithReusableClosedDate(t *testing.T) {
	start := time.Date(2026, 12, 17, 20, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	segments := monitorUTCDateShards(start, end)
	if len(segments) != 2 || !isFullUTCDateSegment(segments[0][0], segments[0][1]) || isFullUTCDateSegment(segments[1][0], segments[1][1]) {
		t.Fatalf("rolling 24h segments = %#v", segments)
	}
	if !segments[0][0].Equal(time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)) || !segments[1][0].Equal(time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)) || !segments[1][1].Equal(end) {
		t.Fatalf("date-granular query bounds = %#v", segments)
	}
	start = time.Date(2026, 12, 17, 20, 45, 0, 0, time.UTC)
	end = time.Date(2026, 12, 18, 20, 45, 0, 0, time.UTC)
	segments = monitorUTCDateShards(start, end)
	if len(segments) != 2 || !isFullUTCDateSegment(segments[0][0], segments[0][1]) || isFullUTCDateSegment(segments[1][0], segments[1][1]) {
		t.Fatalf("rolling 24h with active day segments = %#v", segments)
	}
}

func TestMonitorStationShardFetchReusesOnlyFreshClosedDateAndClipsRequestedWindow(t *testing.T) {
	start := time.Date(2026, 12, 17, 20, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	groups := []storage.RelayGroup{{ExternalID: 7, MonitorEnabled: true}}
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		q := r.URL.Query()
		if q.Get("start_date") != q.Get("end_date") || q.Get("timezone") != "UTC" || q.Get("group_id") != "" {
			t.Errorf("unexpected date-granular query: %s", r.URL.RawQuery)
		}
		page, _ := strconv.Atoi(q.Get("page"))
		var items []remoteUsage
		if page == 1 {
			date := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
			inHour, outsideHour := 21, 10
			if q.Get("start_date") == "2026-12-18" {
				date = time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
				inHour, outsideHour = 23, 21
			}
			items = []remoteUsage{
				{ID: 1, GroupID: 7, RequestID: "in-window", CreatedAt: date.Add(time.Duration(inHour) * time.Hour).Format(time.RFC3339Nano), InputTokens: 100},
				{ID: 2, GroupID: 7, RequestID: "outside", CreatedAt: date.Add(time.Duration(outsideHour) * time.Hour).Format(time.RFC3339Nano), InputTokens: 100},
			}
		}
		_, _ = fmt.Fprintf(w, `{"code":0,"data":{"items":%s,"total":%d,"page":%d,"pages":1,"page_size":1000}}`, monitorTestJSON(t, items), len(items), page)
	}))
	defer server.Close()
	service := NewService(nil, nil)
	service.client = server.Client()
	service.adminReadInterval = time.Nanosecond
	ctx := context.WithValue(context.Background(), monitorBackgroundCollectionKey{}, true)
	first, err := service.fetchMonitorStationIntervalWithShards(ctx, 1, server.URL, "key", groups, []int{0}, monitorFetchUsage, start, end, "24h", "scope")
	if err != nil || len(first) != 1 || first[0].requestID != "in-window" || calls != 2 {
		t.Fatalf("first fetch events=%+v err=%v requests=%d", first, err, calls)
	}
	second, err := service.fetchMonitorStationIntervalWithShards(ctx, 1, server.URL, "key", groups, []int{0}, monitorFetchUsage, start, end, "24h", "scope")
	if err != nil || len(second) != 1 || second[0].requestID != "in-window" || calls != 3 {
		t.Fatalf("second fetch events=%+v err=%v requests=%d, want cached closed day plus active date", second, err, calls)
	}
}

func monitorTestJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestMonitorStationDateShardCursorRotatesFailedHotDay(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 3)
	groups := []storage.RelayGroup{{ExternalID: 7, MonitorEnabled: true}}
	var hotAttempts int
	var hotAttempt bool
	var firstPages []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		date := q.Get("start_date")
		page, _ := strconv.Atoi(q.Get("page"))
		if page == 1 {
			firstPages = append(firstPages, date)
			hotAttempt = date == "2026-12-03" && hotAttempts == 0
			if date == "2026-12-03" {
				hotAttempts++
			}
		}
		if hotAttempt && date == "2026-12-03" {
			_, _ = fmt.Fprintf(w, `{"code":0,"data":{"items":[{"id":%d,"group_id":7,"created_at":"2026-12-03T12:00:00Z","request_id":"hot-%d"}],"total":201,"page":%d,"pages":201,"page_size":1}}`, page, page, page)
			return
		}
		_, _ = fmt.Fprintf(w, `{"code":0,"data":{"items":[],"total":0,"page":%d,"pages":1,"page_size":1}}`, page)
	}))
	defer server.Close()
	service := NewService(nil, nil)
	service.client = server.Client()
	service.adminReadInterval = time.Nanosecond
	ctx := context.WithValue(context.Background(), monitorBackgroundCollectionKey{}, true)
	_, err := service.fetchMonitorStationIntervalWithShards(ctx, 1, server.URL, "key", groups, []int{0}, monitorFetchUsage, start, end, "7d", "scope")
	if monitorCollectionIssue(err) != "pagination_limit" || hotAttempts != 1 || len(firstPages) != 1 || firstPages[0] != "2026-12-03" {
		t.Fatalf("first hot-day scan issue=%s hot attempts=%d first pages=%v err=%v", monitorCollectionIssue(err), hotAttempts, firstPages, err)
	}
	_, err = service.fetchMonitorStationIntervalWithShards(ctx, 1, server.URL, "key", groups, []int{0}, monitorFetchUsage, start, end, "7d", "scope")
	if err != nil || len(firstPages) != 4 || firstPages[1] != "2026-12-02" || firstPages[2] != "2026-12-01" || firstPages[3] != "2026-12-03" {
		t.Fatalf("next round did not rotate past hot date: issue=%s first pages=%v err=%v", monitorCollectionIssue(err), firstPages, err)
	}
}

func TestMonitorStationShardStopsAfterRateLimit(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 4)
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Retry-After", "300")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	service := NewService(nil, nil)
	service.client = server.Client()
	service.adminReadInterval = time.Nanosecond
	ctx := context.WithValue(context.Background(), monitorBackgroundCollectionKey{}, true)
	budgetCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	groups := []storage.RelayGroup{{ExternalID: 7, MonitorEnabled: true}}
	_, err := service.fetchMonitorStationIntervalWithShards(budgetCtx, 1, server.URL, "key", groups, []int{0}, monitorFetchUsage, start, end, "7d", "scope")
	if monitorCollectionIssue(err) != "rate_limited" || calls != 1 {
		t.Fatalf("rate limit propagated across date shards: issue=%s requests=%d err=%v", monitorCollectionIssue(err), calls, err)
	}
}

func TestMonitorStationShardRateLimitTakesPrecedenceOverEarlierDateError(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 3)
	var dates []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("start_date")
		dates = append(dates, date)
		if date == "2026-12-03" {
			http.Error(w, "fixture unavailable", http.StatusForbidden)
			return
		}
		if date == "2026-12-02" {
			w.Header().Set("Retry-After", "300")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = fmt.Fprint(w, `{"code":0,"data":{"items":[],"total":0,"page":1,"pages":1,"page_size":1000}}`)
	}))
	defer server.Close()
	service := NewService(nil, nil)
	service.client = server.Client()
	service.adminReadInterval = time.Nanosecond
	ctx := context.WithValue(context.Background(), monitorBackgroundCollectionKey{}, true)
	groups := []storage.RelayGroup{{ExternalID: 7, MonitorEnabled: true}}
	_, err := service.fetchMonitorStationIntervalWithShards(ctx, 1, server.URL, "key", groups, []int{0}, monitorFetchUsage, start, end, "7d", "scope")
	if monitorCollectionIssue(err) != "rate_limited" || len(dates) != 2 || dates[0] != "2026-12-03" || dates[1] != "2026-12-02" {
		t.Fatalf("later 429 was masked by earlier date error: dates=%v issue=%s err=%v", dates, monitorCollectionIssue(err), err)
	}
}

func TestAppendMonitorStationEventsDeduplicatesAcrossSegmentsByGroup(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 3)
	seen := make(map[string]int)
	all, bytes, err := appendMonitorStationEvents(nil, 0, seen, []monitorEvent{
		{groupID: 7, rowID: 1, requestID: "shared", createdAt: start.Add(time.Hour), success: true, model: "old"},
		{groupID: 8, rowID: 2, requestID: "shared", createdAt: start.Add(2 * time.Hour), success: true, model: "other-group"},
	}, start, end)
	if err != nil {
		t.Fatal(err)
	}
	all, bytes, err = appendMonitorStationEvents(all, bytes, seen, []monitorEvent{
		{groupID: 7, rowID: 3, requestID: "shared", createdAt: start.AddDate(0, 0, 1).Add(time.Hour), success: true, model: "new"},
		{groupID: 7, rowID: 4, requestID: "distinct", createdAt: start.AddDate(0, 0, 2).Add(time.Hour), success: true, model: "distinct"},
	}, start, end)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].model != "new" || all[1].model != "other-group" || all[2].model != "distinct" {
		t.Fatalf("cross-segment deduplication merged or retained wrong events: %+v", all)
	}
	if want := monitorStationEventBytes(all); bytes != want {
		t.Fatalf("tracked event bytes=%d, want %d", bytes, want)
	}
}

func TestAppendMonitorStationEventsAnonymousDuplicateFailsClosed(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 3)
	seen := make(map[string]int)
	first := monitorEvent{groupID: 7, success: true, model: "fixture", createdAt: start.Add(time.Hour), inputTokens: 100}
	all, bytes, err := appendMonitorStationEvents(nil, 0, seen, []monitorEvent{first}, start, end)
	if err != nil || len(all) != 1 {
		t.Fatalf("first keyless event = %+v err=%v", all, err)
	}
	all, _, err = appendMonitorStationEvents(all, bytes, seen, []monitorEvent{first}, start, end)
	if !errors.Is(err, errMonitorAmbiguousDuplicate) || len(all) != 1 {
		t.Fatalf("duplicate keyless event should keep one row and fail closed: events=%+v err=%v", all, err)
	}
}

func TestMonitorStationShardDoesNotCacheIncompleteOrExpiredScan(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 1)
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "300")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if calls == 2 {
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"items":[],"total":0,"page":1,"pages":1,"page_size":1000}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"code":0,"data":{"items":[{"id":9,"group_id":7,"created_at":"2026-12-01T12:00:00Z","request_id":"late-arriving","request_type":2,"requested_model":"fixture","input_tokens":10}],"total":1,"page":1,"pages":1,"page_size":1000}}`)
	}))
	defer server.Close()
	service := NewService(nil, nil)
	service.client = server.Client()
	service.adminReadInterval = time.Nanosecond
	ctx := context.WithValue(context.Background(), monitorBackgroundCollectionKey{}, true)
	groups := []storage.RelayGroup{{ExternalID: 7, MonitorEnabled: true}}
	_, err := service.fetchMonitorStationIntervalWithShards(ctx, 1, server.URL, "key", groups, []int{0}, monitorFetchUsage, start, end, "7d", "scope")
	if monitorCollectionIssue(err) != "rate_limited" || len(service.monitorStationShards) != 0 {
		t.Fatalf("failed full day was cached: issue=%s shards=%d", monitorCollectionIssue(err), len(service.monitorStationShards))
	}
	// The production source-wide cooldown must remain intact; clear it only to
	// let this isolated fixture exercise the subsequent successful attempt.
	service.monitorSourceMu.Lock()
	service.monitorSourceCooldowns = map[string]time.Time{}
	service.monitorSourceMu.Unlock()
	_, err = service.fetchMonitorStationIntervalWithShards(ctx, 1, server.URL, "key", groups, []int{0}, monitorFetchUsage, start, end, "7d", "scope")
	if err != nil || calls != 2 || len(service.monitorStationShards) != 1 {
		t.Fatalf("valid full day not cached: err=%v requests=%d shards=%d", err, calls, len(service.monitorStationShards))
	}
	key := monitorStationShardKey(1, server.URL, "key", "scope", groups, monitorFetchUsage, start, end)
	if _, ok := service.getMonitorStationShard(key, start, end, time.Now().UTC().Add(monitorStationShardRefreshAfter)); ok {
		t.Fatal("shard older than recheck cadence was treated as fresh")
	}
	if _, ok := service.getMonitorStationShardRetained(key, start, end, time.Now().UTC().Add(monitorStationShardTTL)); ok {
		t.Fatal("expired retained coverage was reused")
	}
	// A failed explicit recheck must not use the retained old shard as if it
	// were fresh coverage. The bounded fallback may show history separately but
	// must not satisfy this fetch with the old success.
	callsBeforeRefresh := calls
	service.monitorStationShardMu.Lock()
	shard := service.monitorStationShards[key]
	shard.CompletedAt = time.Now().UTC().Add(-monitorStationShardRefreshAfter)
	service.monitorStationShards[key] = shard
	service.monitorStationShardMu.Unlock()
	refreshed, err := service.fetchMonitorStationIntervalWithShards(ctx, 1, server.URL, "key", groups, []int{0}, monitorFetchUsage, start, end, "7d", "scope")
	if err != nil || calls != callsBeforeRefresh+1 || len(refreshed) != 1 || refreshed[0].requestID != "late-arriving" {
		t.Fatalf("expired shard was not revalidated: events=%+v err=%v requests before=%d after=%d", refreshed, err, callsBeforeRefresh, calls)
	}
}
