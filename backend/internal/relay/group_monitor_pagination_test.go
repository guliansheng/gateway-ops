package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestMonitorWindowClampedUsageWithoutTotalsConfirmsCoverage(t *testing.T) {
	for _, metadata := range []bool{true, false} {
		t.Run(fmt.Sprintf("page-size-metadata-%t", metadata), func(t *testing.T) {
			now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
				page := remoteUsagePage{}
				if metadata {
					page.Page, page.PageSize = pageNumber, 200
				}
				for index := (pageNumber - 1) * 200; index < 401 && index < pageNumber*200; index++ {
					page.Items = append(page.Items, remoteUsage{ID: int64(index + 1), RequestID: fmt.Sprintf("request-%d", index), GroupID: 6, CreatedAt: now.Add(-time.Duration(index) * time.Second).Format(time.RFC3339Nano)})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
			}))
			defer server.Close()
			service := &Service{client: server.Client()}
			events, err := service.fetchMonitorWindow(context.Background(), server.URL, "fixture-key", 6, monitorFetchUsage, now)
			wantRequests := 4 // No declared page size: confirm EOF with an empty page.
			if metadata {
				wantRequests = 3
			}
			if err != nil || len(events) != 401 || requests != wantRequests || len(service.monitorWindows) != 1 {
				t.Fatalf("clamped coverage: rows=%d requests=%d cache=%d err=%v", len(events), requests, len(service.monitorWindows), err)
			}
		})
	}
}

func TestMonitorWindowInvalidCoverageNeverCached(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	row := func(id int64, at time.Time) remoteUsage {
		return remoteUsage{ID: id, RequestID: fmt.Sprintf("request-%d", id), GroupID: 6, CreatedAt: at.Format(time.RFC3339Nano)}
	}
	for _, test := range []struct {
		name string
		page func(int) remoteUsagePage
	}{
		{name: "wrong page number", page: func(int) remoteUsagePage {
			return remoteUsagePage{Page: 2, Total: 1, Items: []remoteUsage{row(1, now)}}
		}},
		{name: "repeated page", page: func(int) remoteUsagePage {
			return remoteUsagePage{Total: 3, Items: []remoteUsage{row(1, now)}}
		}},
		{name: "unsorted page", page: func(int) remoteUsagePage {
			return remoteUsagePage{Total: 2, Items: []remoteUsage{row(1, now.Add(-2*time.Hour)), row(2, now)}}
		}},
		{name: "unsorted cross-page row", page: func(page int) remoteUsagePage {
			return remoteUsagePage{Total: 2, Items: []remoteUsage{row(int64(page), now.Add(time.Duration(page-2)*time.Minute))}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
				_ = json.NewEncoder(w).Encode(map[string]any{"data": test.page(pageNumber)})
			}))
			defer server.Close()
			service := &Service{client: server.Client()}
			_, err := service.fetchMonitorWindow(context.Background(), server.URL, "fixture-key", 6, monitorFetchUsage, now)
			if err == nil || monitorCollectionIssue(err) != "invalid_response" || len(service.monitorWindows) != 0 {
				t.Fatalf("invalid coverage was retained as complete: cache=%d err=%v", len(service.monitorWindows), err)
			}
		})
	}
}

func TestMonitorWindowForeignOlderRowDoesNotTruncate(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
		page := remoteUsagePage{Page: pageNumber, Pages: 2, Total: 3}
		if pageNumber == 1 {
			page.Items = []remoteUsage{
				{ID: 1, GroupID: 6, CreatedAt: now.Format(time.RFC3339Nano)},
				{ID: 2, GroupID: 99, CreatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339Nano)},
			}
		} else {
			page.Items = []remoteUsage{{ID: 3, GroupID: 6, CreatedAt: now.Add(-time.Minute).Format(time.RFC3339Nano)}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	events, err := service.fetchMonitorWindow(context.Background(), server.URL, "fixture-key", 6, monitorFetchUsage, now)
	if err != nil || requests != 2 || len(events) != 2 {
		t.Fatalf("foreign row truncated target coverage: rows=%d requests=%d err=%v", len(events), requests, err)
	}
}

func TestMonitorWindowOffsetOverlapWithPostSnapshotInsertRemainsComplete(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 3, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
		ids := []int64{3, 2}
		if pageNumber == 2 {
			// A row created after the fixed collection cutoff (now) shifts OFFSET:
			// ID 4 is outside this snapshot, and the tail repeats ID 2. This does
			// not claim completeness for arbitrary backdated inserts; overlap and
			// periodic full reads handle delayed logs on subsequent collections.
			ids = []int64{2, 1}
		}
		page := remoteUsagePage{Page: pageNumber, Pages: 2, PageSize: 2, Total: 4}
		for _, id := range ids {
			page.Items = append(page.Items, remoteUsage{ID: id, GroupID: 6, CreatedAt: now.Add(-time.Duration(4-id) * time.Minute).Format(time.RFC3339Nano)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	events, err := service.fetchMonitorWindow(context.Background(), server.URL, "fixture-key", 6, monitorFetchUsage, now)
	if err != nil || len(events) != 3 {
		t.Fatalf("legitimate OFFSET overlap failed: rows=%d err=%v", len(events), err)
	}
}
