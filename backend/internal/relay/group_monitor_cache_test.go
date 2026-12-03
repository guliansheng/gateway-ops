package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMonitorWindowIncrementalUsagePreservesWindowAndBoundsPages(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	current := now
	requests := 0
	const originalRows = 10_000
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		query := r.URL.Query()
		if query.Get("timezone") != "UTC" {
			t.Errorf("usage timezone = %q, want UTC", query.Get("timezone"))
		}
		pageNumber, _ := strconv.Atoi(query.Get("page"))
		pageSize, _ := strconv.Atoi(query.Get("page_size"))
		added := 0
		if current.After(now) {
			added = 1
		}
		total := originalRows + added
		reportedTotal := min(total, pageNumber*pageSize+1)
		page := remoteUsagePage{Total: reportedTotal, Pages: (reportedTotal + pageSize - 1) / pageSize}
		for index := (pageNumber - 1) * pageSize; index < total && index < pageNumber*pageSize; index++ {
			row := index - added
			at := now.Add(-time.Duration(row) * time.Second / 2)
			if row == -1 {
				at = current.Add(-time.Second)
			}
			page.Items = append(page.Items, remoteUsage{ID: int64(row + 2), RequestID: fmt.Sprintf("request-%d", row), GroupID: 6, CreatedAt: at.Format(time.RFC3339Nano), Stream: true, InputTokens: 1000, CacheReadTokens: 9000, FirstTokenMS: 123})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	config, _ := monitorWindowConfigFor("90m")
	first, err := service.fetchMonitorWindowForConfig(context.Background(), server.URL, "fixture-key", 6, monitorFetchUsage, current, config)
	if err != nil || len(first) != originalRows || requests != 10 {
		t.Fatalf("cold collection: rows=%d requests=%d err=%v", len(first), requests, err)
	}
	current = now.Add(30 * time.Second)
	before := requests
	second, err := service.fetchMonitorWindowForConfig(context.Background(), server.URL, "fixture-key", 6, monitorFetchUsage, current, config)
	if err != nil || len(second) != originalRows+1 || requests-before != 1 {
		t.Fatalf("incremental collection: rows=%d requests=%d err=%v", len(second), requests-before, err)
	}
	buckets, rate, firstToken, summary := buildMonitorBucketsForConfig(second, nil, true, true, current, config)
	total := 0
	for _, bucket := range buckets {
		total += bucket.Total
	}
	if total != originalRows+1 || summary.SampleCount != total || rate == nil || *rate != 0.9 || firstToken == nil || *firstToken != 123 {
		t.Fatalf("incremental statistics changed: total=%d samples=%d rate=%v first=%v", total, summary.SampleCount, rate, firstToken)
	}
	cacheKey := monitorWindowCacheKey(server.URL, "fixture-key", 6, monitorFetchUsage, "90m")
	cached, ok := service.cachedMonitorWindow(cacheKey, monitorWindowStart(current, config), current)
	if !ok || !cached.FullReadAt.Equal(now) || !cached.End.Equal(current) {
		t.Fatalf("coverage/full-refresh watermarks: %#v, reusable=%v", cached, ok)
	}
}

func TestMonitorWindowIncrementalErrorsCoversIdleGapAndLateRows(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	current := now
	var starts []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, _ := time.Parse(time.RFC3339Nano, r.URL.Query().Get("start_time"))
		starts = append(starts, start)
		rows := []remoteRequestError{{ID: 1, RequestID: "old", CreatedAt: now.Add(-30 * time.Minute).Format(time.RFC3339Nano), GroupID: 6, ErrorOwner: "provider", StatusCode: 502, Message: "fixture failure"}}
		if current.After(now) {
			rows = append(rows,
				remoteRequestError{ID: 2, RequestID: "late", CreatedAt: now.Add(-4 * time.Minute).Format(time.RFC3339Nano), GroupID: 6, ErrorOwner: "provider", StatusCode: 502, Message: "fixture failure"},
				remoteRequestError{ID: 3, RequestID: "idle-gap", CreatedAt: now.Add(2 * time.Minute).Format(time.RFC3339Nano), GroupID: 6, ErrorOwner: "provider", StatusCode: 502, Message: "fixture failure"},
			)
		}
		page := remoteRequestErrorPage{}
		for _, row := range rows {
			at, _ := time.Parse(time.RFC3339Nano, row.CreatedAt)
			if !at.Before(start) && !at.After(current) {
				page.Items = append(page.Items, row)
			}
		}
		sort.Slice(page.Items, func(i, j int) bool { return page.Items[i].CreatedAt > page.Items[j].CreatedAt })
		page.Total = int64(len(page.Items))
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	config, _ := monitorWindowConfigFor("90m")
	first, err := service.fetchMonitorWindowForConfig(context.Background(), server.URL, "fixture-key", 6, monitorFetchErrors, current, config)
	if err != nil || len(first) != 1 {
		t.Fatalf("cold errors: rows=%d err=%v", len(first), err)
	}
	current = now.Add(10 * time.Minute)
	second, err := service.fetchMonitorWindowForConfig(context.Background(), server.URL, "fixture-key", 6, monitorFetchErrors, current, config)
	if err != nil || len(second) != 3 || len(starts) != 2 || !starts[1].Equal(now.Add(-monitorWindowOverlap)) {
		t.Fatalf("idle gap/overlap lost rows: rows=%d starts=%v err=%v", len(second), starts, err)
	}
}

func TestMonitorWindowFailureDoesNotAdvanceCoverage(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	current := now
	fail := false
	var starts []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, _ := time.Parse(time.RFC3339Nano, r.URL.Query().Get("start_time"))
		starts = append(starts, start)
		if fail {
			http.Error(w, "fixture transient failure", http.StatusBadGateway)
			return
		}
		page := remoteRequestErrorPage{Total: 1, Items: []remoteRequestError{{ID: 1, RequestID: "old", CreatedAt: now.Add(-30 * time.Minute).Format(time.RFC3339Nano), GroupID: 6, ErrorOwner: "provider", StatusCode: 502, Message: "fixture failure"}}}
		if current.After(now) {
			page = remoteRequestErrorPage{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	config, _ := monitorWindowConfigFor("90m")
	_, err := service.fetchMonitorWindowForConfig(context.Background(), server.URL, "fixture-key", 6, monitorFetchErrors, current, config)
	if err != nil {
		t.Fatal(err)
	}
	current = now.Add(time.Minute)
	fail = true
	events, err := service.fetchMonitorWindowForConfig(context.Background(), server.URL, "fixture-key", 6, monitorFetchErrors, current, config)
	if err == nil || len(events) != 1 || monitorCollectionIssue(err) != "upstream_error" {
		t.Fatalf("failed tail must retain known rows but stay incomplete: rows=%d err=%v", len(events), err)
	}
	key := monitorWindowCacheKey(server.URL, "fixture-key", 6, monitorFetchErrors, "90m")
	cached, ok := service.cachedMonitorWindow(key, monitorWindowStart(current, config), current)
	if !ok || !cached.End.Equal(now) {
		t.Fatalf("failure advanced watermark: %#v", cached)
	}
	fail = false
	current = now.Add(2 * time.Minute)
	_, err = service.fetchMonitorWindowForConfig(context.Background(), server.URL, "fixture-key", 6, monitorFetchErrors, current, config)
	if err != nil || len(starts) != 4 || !starts[3].Equal(now.Add(-monitorWindowOverlap)) {
		t.Fatalf("retry skipped failed gap: starts=%v err=%v", starts, err)
	}
}

func TestMonitorWindowPeriodicFullReadFindsOlderLateRows(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	current := now
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, _ := time.Parse(time.RFC3339Nano, r.URL.Query().Get("start_time"))
		page := remoteRequestErrorPage{}
		lateAt := now.Add(-20 * time.Minute)
		if current.After(now) && !lateAt.Before(start) {
			page = remoteRequestErrorPage{Total: 1, Items: []remoteRequestError{{RequestID: "older-late", CreatedAt: lateAt.Format(time.RFC3339Nano), GroupID: 6, ErrorOwner: "provider", StatusCode: 502, Message: "fixture failure"}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	config, _ := monitorWindowConfigFor("90m")
	for _, offset := range []time.Duration{0, time.Minute, monitorWindowFullRefresh} {
		current = now.Add(offset)
		events, err := service.fetchMonitorWindowForConfig(context.Background(), server.URL, "fixture-key", 6, monitorFetchErrors, current, config)
		want := 0
		if offset == monitorWindowFullRefresh {
			want = 1
		}
		if err != nil || len(events) != want {
			t.Fatalf("offset=%v rows=%d want=%d err=%v", offset, len(events), want, err)
		}
	}
}

func TestMonitorWindowFailedFullRefreshRetainsDisplayOnlySnapshot(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusBadGateway} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			now := time.Date(2026, 11, 30, 4, 3, 0, 0, time.UTC)
			config, _ := monitorWindowConfigFor("90m")
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Query().Get("start_time") != monitorWindowStart(now, config).Format(time.RFC3339Nano) {
					t.Error("expired coverage was reused as an incremental start")
				}
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(status)
			}))
			defer server.Close()
			service := &Service{client: server.Client()}
			key := monitorWindowCacheKey(server.URL, "fixture-key", 6, monitorFetchErrors, config.key)
			end, fullAt := now.Add(-time.Minute), now.Add(-monitorWindowFullRefresh)
			service.storeMonitorWindow(key, monitorWindowSnapshot{Start: monitorWindowStart(now, config), End: end, FullReadAt: fullAt, Events: []monitorEvent{{rowID: 1, createdAt: now.Add(-30 * time.Minute)}}})
			events, err := service.fetchMonitorWindowForConfig(context.Background(), server.URL, "fixture-key", 6, monitorFetchErrors, now, config)
			cached, reusable := service.cachedMonitorWindow(key, monitorWindowStart(now, config), now)
			if err == nil || len(events) != 1 || reusable || len(cached.Events) != 1 || !cached.End.Equal(end) || !cached.FullReadAt.Equal(fullAt) {
				t.Fatalf("full refresh lost stale display or advanced coverage: events=%d reusable=%v err=%v cached=%+v", len(events), reusable, err, cached)
			}
			wantRequests := int32(2)
			if status == http.StatusTooManyRequests {
				wantRequests = 1
			}
			if requests.Load() != wantRequests {
				t.Fatalf("refresh requests=%d want=%d", requests.Load(), wantRequests)
			}
		})
	}
}

func TestMonitorWindowCacheIsolationEvictionAndOwnership(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	config, _ := monitorWindowConfigFor("90m")
	since := monitorWindowStart(now, config)
	service := &Service{}
	firstToken := int64(123)
	events := []monitorEvent{{rowID: 1, success: true, createdAt: now, firstTokenMS: &firstToken}}
	key := monitorWindowCacheKey("https://fixture.invalid", "fake-key", 6, monitorFetchUsage, "90m")
	service.storeMonitorWindow(key, monitorWindowSnapshot{Start: since, End: now, Events: events})
	events[0].model = "caller mutation"
	firstToken = 999
	cached, ok := service.cachedMonitorWindow(key, since, now)
	if !ok || cached.Events[0].model != "" || *cached.Events[0].firstTokenMS != 123 {
		t.Fatal("caller mutation escaped into cache")
	}
	for _, other := range []string{
		monitorWindowCacheKey("https://other.invalid", "fake-key", 6, monitorFetchUsage, "90m"),
		monitorWindowCacheKey("https://fixture.invalid", "different-key", 6, monitorFetchUsage, "90m"),
		monitorWindowCacheKey("https://fixture.invalid", "fake-key", 7, monitorFetchUsage, "90m"),
		monitorWindowCacheKey("https://fixture.invalid", "fake-key", 6, monitorFetchErrors, "90m"),
		monitorWindowCacheKey("https://fixture.invalid", "fake-key", 6, monitorFetchUsage, "24h"),
	} {
		if _, ok := service.cachedMonitorWindow(other, since, now); ok || strings.Contains(other, "fake-key") {
			t.Fatalf("source/range/kind cache isolation failed: %q", other)
		}
	}
	if _, ok := service.cachedMonitorWindow(key, since, now.Add(-time.Second)); ok {
		t.Fatal("older concurrent caller reused future coverage")
	}
	service.storeMonitorWindow(key, monitorWindowSnapshot{Start: since, End: now.Add(-time.Second)})
	cached, ok = service.cachedMonitorWindow(key, since, now)
	if !ok || !cached.End.Equal(now) || len(cached.Events) != 1 {
		t.Fatal("older concurrent caller removed or overwrote newer coverage")
	}
	for index := 0; index < monitorWindowCacheEntries; index++ {
		service.storeMonitorWindow(fmt.Sprintf("bounded-%d", index), monitorWindowSnapshot{Start: since, End: now.Add(time.Second)})
	}
	if len(service.monitorWindows) != monitorWindowCacheEntries {
		t.Fatalf("cache entry cap exceeded: %d", len(service.monitorWindows))
	}
	if _, ok := service.monitorWindows[key]; ok {
		t.Fatal("oldest interval not evicted at capacity")
	}
	service.storeMonitorWindow("fresh", monitorWindowSnapshot{Start: since, End: now.Add(monitorWindowIdleTTL + time.Minute)})
	if len(service.monitorWindows) != 1 {
		t.Fatalf("idle snapshots not evicted: %d", len(service.monitorWindows))
	}
}

func TestMonitorWindowCacheEnforcesEventAndByteCaps(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	service := &Service{}
	large := make([]monitorEvent, monitorWindowCacheEvents/2+1)
	service.storeMonitorWindow("first", monitorWindowSnapshot{Start: now.Add(-time.Hour), End: now, Events: large})
	service.storeMonitorWindow("second", monitorWindowSnapshot{Start: now.Add(-time.Hour), End: now.Add(time.Second), Events: large})
	if len(service.monitorWindows) != 1 || len(service.monitorWindows["second"].Events) != len(large) {
		t.Fatal("event cap did not evict the older snapshot")
	}
	// Share a small string across events; accounting must still enforce the
	// projected variable-length byte budget rather than only count events.
	bigModel := strings.Repeat("x", 4096)
	byteBound := make([]monitorEvent, monitorWindowCacheBytes/(256+len(bigModel))+1)
	for index := range byteBound {
		byteBound[index].model = bigModel
	}
	service.storeMonitorWindow("too-many-bytes", monitorWindowSnapshot{End: now, Events: byteBound})
	if _, ok := service.monitorWindows["too-many-bytes"]; ok {
		t.Fatal("oversized snapshot exceeded byte cap")
	}
}

func TestMergeMonitorWindowEventsReplacesOverlapAndClipsRoll(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	since := now.Add(-time.Hour)
	overlap := now.Add(-monitorWindowOverlap)
	old := []monitorEvent{
		{rowID: 1, createdAt: since.Add(-time.Second)},
		{rowID: 2, createdAt: since.Add(time.Minute)},
		{rowID: 3, createdAt: overlap.Add(time.Minute)},
		{createdAt: overlap.Add(2 * time.Minute)}, // Legacy row with no identifiers.
	}
	fresh := []monitorEvent{{rowID: 3, createdAt: overlap.Add(time.Minute)}, {createdAt: overlap.Add(2 * time.Minute)}, {rowID: 4, createdAt: now.Add(time.Second)}}
	merged := mergeMonitorWindowEvents(old, fresh, since, now, overlap, true)
	if len(merged) != 3 || merged[0].rowID != 2 || merged[1].rowID != 3 {
		t.Fatalf("roll/overlap merge duplicated or lost rows: %#v", merged)
	}
}

func TestGetMonitorPageRetriesOnlyTransientFailures(t *testing.T) {
	for _, test := range []struct {
		name     string
		status   int
		body     string
		requests int
		wantErr  bool
	}{
		{name: "gateway retry", status: 502, requests: 2},
		{name: "rate-limit cooldown", status: 429, requests: 1, wantErr: true},
		{name: "auth no retry", status: 401, requests: 1, wantErr: true},
		{name: "bad JSON no retry", status: 200, body: `{"data":`, requests: 1, wantErr: true},
		{name: "null data no retry", status: 200, body: `{"data":null}`, requests: 1, wantErr: true},
		{name: "missing items no retry", status: 200, body: `{"data":{}}`, requests: 1, wantErr: true},
		{name: "invalid items no retry", status: 200, body: `{"data":{"items":{}}}`, requests: 1, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if requests == 1 {
					w.WriteHeader(test.status)
					if test.body != "" {
						_, _ = w.Write([]byte(test.body))
					}
					return
				}
				_, _ = w.Write([]byte(`{"data":{"items":[],"total":0}}`))
			}))
			defer server.Close()
			service := &Service{client: server.Client()}
			var page monitorRemotePage[monitorRemoteUsage]
			err := service.getMonitorPage(context.Background(), server.URL, "fixture-key", &page)
			if (err != nil) != test.wantErr || requests != test.requests {
				t.Fatalf("requests=%d err=%v", requests, err)
			}
		})
	}
}

func TestGetMonitorPageCancellationDoesNotRetry(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		<-r.Context().Done()
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var page monitorRemotePage[monitorRemoteUsage]
	err := service.getMonitorPage(ctx, server.URL, "fixture-key", &page)
	if !errors.Is(err, context.DeadlineExceeded) || requests.Load() != 1 || monitorCollectionIssue(err) != "timeout" {
		t.Fatalf("cancellation: requests=%d err=%v", requests.Load(), err)
	}
}

func TestMonitorWindowInvalidTimestampsStayIncomplete(t *testing.T) {
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		t.Run(strconv.Itoa(int(kind)), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"data":{"items":[{"group_id":6,"created_at":"invalid"}],"total":1}}`))
			}))
			defer server.Close()
			service := &Service{client: server.Client()}
			_, err := service.fetchMonitorWindow(context.Background(), server.URL, "fixture-key", 6, kind, time.Now())
			if !errors.Is(err, errMonitorInvalidResponse) || monitorCollectionIssue(err) != "invalid_response" || len(service.monitorWindows) != 0 {
				t.Fatalf("invalid timestamp marked complete: %v", err)
			}
		})
	}
}

func TestMonitorWindowUsageTimezoneCrossesMidnight(t *testing.T) {
	now := time.Date(2026, 10, 21, 0, 10, 0, 0, time.FixedZone("fixture-east", 8*3600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("timezone") != "UTC" || query.Get("start_date") != "2026-10-20" || query.Get("end_date") != "2026-10-20" {
			t.Errorf("date filter omitted timezone boundary: %s", r.URL)
		}
		_, _ = w.Write([]byte(`{"data":{"items":[],"total":0}}`))
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	if _, err := service.fetchMonitorWindow(context.Background(), server.URL, "fixture-key", 6, monitorFetchUsage, now); err != nil {
		t.Fatal(err)
	}
}

func TestPublicMonitorCacheTTLStartsAfterCollection(t *testing.T) {
	service := &Service{}
	updated := time.Now().Add(-2 * groupMonitorCacheTTL)
	before := time.Now()
	service.storePublicMonitor(1, "90m", PublicGroupMonitor{UpdatedAt: updated})
	cached, ok := service.cachedPublicMonitor("1:90m", before.Add(groupMonitorCacheTTL-time.Second))
	if !ok || !cached.UpdatedAt.Equal(updated) {
		t.Fatal("slow collection was already expired when stored")
	}
	if _, ok := service.cachedPublicMonitor("1:90m", time.Now().Add(groupMonitorCacheTTL+time.Second)); ok {
		t.Fatal("cache failed to expire after its completion-based TTL")
	}
}

func TestMonitorWindowCacheConcurrentRanges(t *testing.T) {
	service := &Service{}
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	var workers sync.WaitGroup
	for _, rangeKey := range []string{"90m", "24h", "7d", "30d"} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			config, _ := monitorWindowConfigFor(rangeKey)
			key := monitorWindowCacheKey("https://fixture.invalid", "fake-key", 6, monitorFetchUsage, rangeKey)
			for index := 0; index < 25; index++ {
				at := now.Add(time.Duration(index) * time.Second)
				start := monitorWindowStart(at, config)
				service.storeMonitorWindow(key, monitorWindowSnapshot{Start: start, End: at})
				if _, ok := service.cachedMonitorWindow(key, start, at); !ok {
					t.Errorf("independent range %s lost coverage", rangeKey)
				}
			}
		}()
	}
	workers.Wait()
	if len(service.monitorWindows) != 4 {
		t.Fatalf("range caches crossed: %d", len(service.monitorWindows))
	}
}
