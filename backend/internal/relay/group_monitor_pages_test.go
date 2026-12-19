package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMonitorPagesBusyUsageReadsSequentially(t *testing.T) {
	now := time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC)
	// The production 90-minute window exceeded the former 50,000-row cap.
	const total = 75_500
	var active, peak, requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		current := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); current > old && !peak.CompareAndSwap(old, current); old = peak.Load() {
		}
		pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
		// Usage only supports date filters. Never request a later OFFSET while
		// an earlier page is still loading: inserts could otherwise create gaps.
		// The fast total only declares the next page, not the exact total.
		reported := min(total, pageNumber*1000+1)
		page := remoteUsagePage{Page: pageNumber, PageSize: 1000, Total: reported, Pages: (reported + 999) / 1000}
		for index := (pageNumber - 1) * 1000; index < total && index < pageNumber*1000; index++ {
			page.Items = append(page.Items, remoteUsage{ID: int64(index + 1), RequestID: fmt.Sprintf("fixture-%d", index), GroupID: 6, CreatedAt: now.Add(-time.Duration(index) * time.Millisecond).Format(time.RFC3339Nano)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()
	// This deadline tests ordered pagination, not send pacing; the shared pacing
	// budget is covered separately by real-HTTP timing tests.
	service := &Service{client: server.Client(), adminReadInterval: time.Nanosecond}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events, err := service.fetchMonitorWindow(ctx, server.URL, "fake-key", 6, monitorFetchUsage, now)
	if err != nil || len(events) != total || peak.Load() != 1 {
		t.Fatalf("ordered prefetch: events=%d peak=%d requests=%d err=%v", len(events), peak.Load(), requests.Load(), err)
	}
	for index, event := range events {
		if event.rowID != int64(index+1) {
			t.Fatalf("page consumption reordered row %d: %d", index, event.rowID)
		}
	}
	if requests.Load() > (total+999)/1000+monitorPageLookahead-1 || active.Load() != 0 {
		t.Fatalf("lookahead work escaped collection: requests=%d active=%d", requests.Load(), active.Load())
	}
}

func TestMonitorPagesLiveOffsetDuplicateNeverClaimsCompleteCoverage(t *testing.T) {
	now := time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
		requests.Add(1)
		page := remoteUsagePage{Page: pageNumber, PageSize: 1000, Total: 2000, Pages: 2}
		if pageNumber == 1 {
			for index := 0; index < 1000; index++ {
				id := int64(2000 - index)
				page.Items = append(page.Items, remoteUsage{ID: id, GroupID: 6, CreatedAt: now.Add(-time.Duration(2000-id) * time.Millisecond).Format(time.RFC3339Nano)})
			}
		} else {
			// A live row inserted ahead of OFFSET 1000 shifted this prior row onto
			// page two. Deduplicating it would silently omit another row while
			// reporting complete coverage.
			page.Items = append(page.Items, remoteUsage{ID: 1001, GroupID: 6, CreatedAt: now.Add(-999 * time.Millisecond).Format(time.RFC3339Nano)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()
	service := &Service{client: server.Client(), adminReadInterval: time.Nanosecond}
	events, err := service.fetchMonitorInterval(context.Background(), server.URL, "fake-key", 6, monitorFetchUsage, now.Add(-time.Hour), now)
	if !errors.Is(err, errMonitorInvalidPagination) || len(events) != 1000 || requests.Load() != 2 {
		t.Fatalf("offset duplicate: events=%d requests=%d err=%v", len(events), requests.Load(), err)
	}
	if len(service.monitorWindows) != 0 {
		t.Fatal("unstable OFFSET scan claimed complete coverage")
	}
}

func TestMonitorPagesSpeculativeErrorCannotCorruptCompleteWindow(t *testing.T) {
	now := time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if pageNumber > 3 {
			http.Error(w, "out of range", http.StatusBadRequest)
			return
		}
		count := 1000
		if pageNumber == 3 {
			count = 1
		}
		reported := min(2001, pageNumber*1000+1)
		page := remoteUsagePage{Page: pageNumber, PageSize: 1000, Total: reported, Pages: (reported + 999) / 1000}
		for index := 0; index < count; index++ {
			id := int64((pageNumber-1)*1000 + index + 1)
			page.Items = append(page.Items, remoteUsage{ID: id, GroupID: 6, CreatedAt: now.Add(-time.Duration(id) * time.Millisecond).Format(time.RFC3339Nano)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	events, err := service.fetchMonitorWindow(context.Background(), server.URL, "fake-key", 6, monitorFetchUsage, now)
	if err != nil || len(events) != 2001 || len(service.monitorWindows) != 1 {
		t.Fatalf("unneeded speculative failure affected coverage: events=%d cache=%d err=%v", len(events), len(service.monitorWindows), err)
	}
}

func TestMonitorPagesMissingMiddleNeverClaimsCoverage(t *testing.T) {
	now := time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if pageNumber == 3 {
			http.Error(w, "fixture unavailable", http.StatusForbidden)
			return
		}
		page := remoteUsagePage{Page: pageNumber, PageSize: 1000, Total: 5000, Pages: 5}
		for index := 0; index < 1000; index++ {
			id := int64((pageNumber-1)*1000 + index + 1)
			page.Items = append(page.Items, remoteUsage{ID: id, GroupID: 6, CreatedAt: now.Add(-time.Duration(id) * time.Millisecond).Format(time.RFC3339Nano)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	events, err := service.fetchMonitorWindow(context.Background(), server.URL, "fake-key", 6, monitorFetchUsage, now)
	if err == nil || len(events) != 2000 || len(service.monitorWindows) != 0 {
		t.Fatalf("missing middle claimed coverage: events=%d cache=%d err=%v", len(events), len(service.monitorWindows), err)
	}
}

func TestMonitorPagesAllRangesShareRequestLimit(t *testing.T) {
	var active, peak atomic.Int32
	arrived := make(chan struct{}, monitorPageConcurrency)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); current > old && !peak.CompareAndSwap(old, current); old = peak.Load() {
		}
		arrived <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var workers sync.WaitGroup
	results := make(chan error, 24)
	for index := 0; index < 24; index++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			var page monitorRemotePage[monitorRemoteUsage]
			results <- service.getMonitorPage(ctx, server.URL, "fake-key", &page)
		}()
	}
	for index := 0; index < monitorPageConcurrency; index++ {
		select {
		case <-arrived:
		case <-time.After(3 * time.Second):
			t.Fatal("request slots did not fill")
		}
	}
	cancel()
	workers.Wait()
	close(results)
	for err := range results {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("queued request ignored cancellation: %v", err)
		}
	}
	if peak.Load() != monitorPageConcurrency {
		t.Fatalf("global request concurrency=%d, want %d", peak.Load(), monitorPageConcurrency)
	}
}
