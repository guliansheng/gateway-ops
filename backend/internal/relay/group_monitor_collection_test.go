package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchMonitorWindowHighTrafficRemainsComplete(t *testing.T) {
	const total = 10_684 // More than the former 200 rows x 50 pages ceiling.
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		query := r.URL.Query()
		pageNumber, _ := strconv.Atoi(query.Get("page"))
		pageSize, _ := strconv.Atoi(query.Get("page_size"))
		if r.URL.Path != "/api/v1/admin/usage" || query.Get("group_id") != "6" || pageNumber < 1 {
			t.Errorf("unexpected usage request: %s", r.URL)
		}
		if query.Get("start_date") == "" || query.Get("end_date") == "" || query.Get("sort_order") != "desc" {
			t.Errorf("missing usage window or ordering: %s", r.URL)
		}
		// Match Sub2API's pagination contract, including its invalid-size fallback.
		if pageSize < 1 || pageSize > 1000 {
			pageSize = 20
		}
		// Sub2API's default fast total only promises that another page exists.
		reportedTotal := min(total, pageNumber*pageSize+1)
		page := remoteUsagePage{Total: reportedTotal, Page: pageNumber, Pages: (reportedTotal + pageSize - 1) / pageSize, PageSize: pageSize}
		for index := (pageNumber - 1) * pageSize; index < total && index < pageNumber*pageSize; index++ {
			page.Items = append(page.Items, remoteUsage{
				RequestID: fmt.Sprintf("request-%d", index), GroupID: 6,
				CreatedAt: now.Add(-time.Duration(index) * 400 * time.Millisecond).Format(time.RFC3339Nano),
				Stream:    true, InputTokens: 2000, CacheReadTokens: 18000, FirstTokenMS: 123,
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()

	service := &Service{client: server.Client()}
	events, err := service.fetchMonitorWindow(context.Background(), server.URL, "local-test-key", 6, monitorFetchUsage, now)
	if err != nil {
		t.Fatalf("high-traffic window was incomplete after %d requests: %v", requests.Load(), err)
	}
	if len(events) != total || requests.Load() < 11 || requests.Load() > 11+monitorPageLookahead-1 {
		t.Fatalf("events=%d requests=%d, want %d events with bounded lookahead", len(events), requests.Load(), total)
	}
	buckets, cacheRate, firstToken, cacheSummary := buildMonitorBuckets(events, nil, true, now)
	collected := 0
	for _, bucket := range buckets {
		if !bucket.DataComplete {
			t.Fatal("complete high-traffic collection produced an incomplete bucket")
		}
		collected += bucket.Total
	}
	if collected != total || cacheSummary.SampleCount != total || cacheRate == nil || *cacheRate != 0.9 || firstToken == nil || *firstToken != 123 {
		t.Fatalf("high-traffic statistics missing: total=%d cache=%v samples=%d first=%v", collected, cacheRate, cacheSummary.SampleCount, firstToken)
	}
	if status := cacheSampleStatus(cacheSummary.SampleCount, cacheSummary.PromptTokens, true); status != cacheSampleStatusReady {
		t.Fatalf("cache sample status = %s, want ready", status)
	}
}

func TestFetchMonitorWindowErrorsUseExactSelectedRange(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 123456789, time.UTC)
	for _, rangeKey := range []string{"90m", "24h", "7d", "30d"} {
		t.Run(rangeKey, func(t *testing.T) {
			config, _ := monitorWindowConfigFor(rangeKey)
			since := monitorWindowStart(now, config)
			failureAt := since.Add(time.Minute) // Older than the ops API's default one-hour window.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				start, startErr := time.Parse(time.RFC3339Nano, query.Get("start_time"))
				end, endErr := time.Parse(time.RFC3339Nano, query.Get("end_time"))
				if r.URL.Path != "/api/v1/admin/ops/request-errors" || query.Get("group_id") != "6" || query.Get("page_size") != "500" {
					t.Errorf("unexpected ops request: %s", r.URL)
				}
				if startErr != nil || endErr != nil || !start.Equal(since) || !end.Equal(now) || query.Has("start_date") || query.Has("end_date") {
					t.Errorf("ops window = %s .. %s, want %s .. %s", query.Get("start_time"), query.Get("end_time"), since, now)
				}
				page := remoteRequestErrorPage{}
				if !start.After(failureAt) && !end.Before(failureAt) {
					page.Total = 1
					page.Items = []remoteRequestError{{RequestID: "older-failure", GroupID: 6, CreatedAt: failureAt.Format(time.RFC3339Nano), ErrorOwner: "provider", StatusCode: 502, Message: "upstream unavailable"}}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
			}))
			defer server.Close()

			service := &Service{client: server.Client()}
			events, err := service.fetchMonitorWindowForConfig(context.Background(), server.URL, "local-test-key", 6, monitorFetchErrors, now, config)
			if err != nil || len(events) != 1 || !events[0].createdAt.Equal(failureAt) {
				t.Fatalf("selected range lost its older failure: events=%v error=%v", events, err)
			}
		})
	}
}

func TestFetchMonitorWindowErrorsContinueAfterFullPageWithoutTotal(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
		items := []remoteRequestError{}
		for index := (pageNumber - 1) * 500; index < 501 && index < pageNumber*500; index++ {
			items = append(items, remoteRequestError{RequestID: fmt.Sprintf("failure-%d", index), GroupID: 6, CreatedAt: now.Add(-time.Duration(index) * time.Second).Format(time.RFC3339), ErrorOwner: "provider", StatusCode: 502, Message: "upstream unavailable"})
		}
		// Older compatible upstreams may omit pagination metadata.
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"items": items}})
	}))
	defer server.Close()

	service := &Service{client: server.Client()}
	events, err := service.fetchMonitorWindow(context.Background(), server.URL, "local-test-key", 6, monitorFetchErrors, now)
	if err != nil || requests != 3 || len(events) != 501 {
		t.Fatalf("requests=%d events=%d error=%v", requests, len(events), err)
	}
}

func TestFetchMonitorWindowClampedUsagePagesRemainComplete(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
		page := remoteUsagePage{Total: 401, Page: pageNumber, Pages: 3, PageSize: 200}
		for index := (pageNumber - 1) * 200; index < 401 && index < pageNumber*200; index++ {
			page.Items = append(page.Items, remoteUsage{RequestID: fmt.Sprintf("request-%d", index), GroupID: 6, CreatedAt: now.Add(-time.Duration(index) * time.Second).Format(time.RFC3339)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()

	service := &Service{client: server.Client()}
	events, err := service.fetchMonitorWindow(context.Background(), server.URL, "local-test-key", 6, monitorFetchUsage, now)
	if err != nil || requests != 3 || len(events) != 401 {
		t.Fatalf("clamped pagination: requests=%d events=%d error=%v", requests, len(events), err)
	}
}

func TestFetchMonitorWindowInconsistentPaginationRemainsIncomplete(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	tests := []struct {
		name string
		kind monitorFetchKind
		page any
	}{
		{name: "empty usage with remaining pages", kind: monitorFetchUsage, page: remoteUsagePage{Total: 2, Pages: 2}},
		{name: "terminal usage with missing rows", kind: monitorFetchUsage, page: remoteUsagePage{Total: 2, Pages: 1, Items: []remoteUsage{{RequestID: "only-row", GroupID: 6, CreatedAt: now.Format(time.RFC3339)}}}},
		{name: "empty errors with remaining rows", kind: monitorFetchErrors, page: remoteRequestErrorPage{Total: 2}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": test.page})
			}))
			defer server.Close()
			service := &Service{client: server.Client()}
			_, err := service.fetchMonitorWindow(context.Background(), server.URL, "local-test-key", 6, test.kind, now)
			if err == nil || !strings.Contains(err.Error(), "pagination ended before") {
				t.Fatalf("inconsistent pagination must stay incomplete, got %v", err)
			}
		})
	}
}

func TestFetchMonitorWindowPaginationLimitRemainsIncomplete(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		page := remoteUsagePage{Total: 1_000_000, Pages: 1000, Items: []remoteUsage{{RequestID: fmt.Sprintf("request-%d", requests), GroupID: 6, CreatedAt: now.Format(time.RFC3339)}}}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()

	service := &Service{client: server.Client()}
	events, err := service.fetchMonitorWindow(context.Background(), server.URL, "local-test-key", 6, monitorFetchUsage, now)
	if err == nil || !strings.Contains(err.Error(), "pagination limit") || requests != monitorWindowMaxPages || len(events) != requests {
		t.Fatalf("pagination guard: requests=%d events=%d error=%v", requests, len(events), err)
	}
	if status := cacheSampleStatus(1000, 100_000_000, err == nil); status != cacheSampleStatusIncomplete {
		t.Fatalf("bounded collection must stay incomplete, got %s", status)
	}
}
