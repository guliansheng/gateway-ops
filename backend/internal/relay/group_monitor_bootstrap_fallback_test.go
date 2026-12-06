package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func bootstrapFallbackWriteUsagePage(w http.ResponseWriter, page remoteUsagePage) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
}

func bootstrapFallbackUsage(id, groupID int64, createdAt time.Time) remoteUsage {
	return remoteUsage{
		ID:        id,
		RequestID: fmt.Sprintf("bootstrap-fallback-%d", id),
		GroupID:   groupID,
		CreatedAt: createdAt.Format(time.RFC3339Nano),
	}
}

func awaitMonitorBootstrapJob(t *testing.T, job *monitorBootstrap) {
	t.Helper()
	if job == nil {
		t.Fatal("bootstrap task was not scheduled")
	}
	select {
	case <-job.done:
	case <-time.After(15 * time.Second):
		t.Fatal("bootstrap task did not finish")
	}
}

// A station can exceed the shared 100-page budget even when its individual
// groups fit. The fallback must collect each group independently and publish
// only successful, exact-cutoff coverage.
func TestMonitorBootstrapPaginationLimitFallsBackToScopedGroupReads(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	var globalReads, groupReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if group := r.URL.Query().Get("group_id"); group != "" {
			groupID, _ := strconv.ParseInt(group, 10, 64)
			groupReads.Add(1)
			bootstrapFallbackWriteUsagePage(w, remoteUsagePage{
				Total: 1, Items: []remoteUsage{bootstrapFallbackUsage(1000+groupID, groupID, now.Add(-time.Minute))},
			})
			return
		}
		globalReads.Add(1)
		pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
		groupID := int64(1 + pageNumber%2)
		bootstrapFallbackWriteUsagePage(w, remoteUsagePage{
			Page: pageNumber, PageSize: 1, Total: 200_000,
			Items: []remoteUsage{bootstrapFallbackUsage(int64(pageNumber), groupID, now.Add(-time.Duration(pageNumber)*time.Second))},
		})
	}))
	defer server.Close()

	// Keep pagination/fallback deadlines independent of send pacing; the shared
	// pacing budget has separate real-HTTP timing tests.
	service := &Service{client: server.Client(), adminReadInterval: time.Nanosecond}
	t.Cleanup(service.StopMonitorBackgroundWork)
	config, _ := monitorWindowConfigFor("90m")
	groupIDs := []int64{1, 2}
	job := service.monitorBootstrapFor(server.URL, "test-key", groupIDs, monitorFetchUsage, now, config)
	awaitMonitorBootstrapJob(t, job)

	if job.err != nil {
		t.Fatalf("scoped fallback failed: %v", job.err)
	}
	if got := globalReads.Load(); got != monitorWindowMaxPages {
		t.Fatalf("shared read pages=%d, want pagination cap %d", got, monitorWindowMaxPages)
	}
	if got := groupReads.Load(); got != int32(len(groupIDs)) {
		t.Fatalf("scoped reads=%d, want one for each group (%d)", got, len(groupIDs))
	}
	for _, groupID := range groupIDs {
		cached, reusable := service.cachedMonitorWindow(monitorWindowCacheKey(server.URL, "test-key", groupID, monitorFetchUsage, config.key), monitorWindowStart(now, config), now)
		if !reusable || !cached.End.Equal(now) || !cached.FullReadAt.Equal(now) || len(cached.Events) != 1 || cached.Events[0].groupID != groupID {
			t.Fatalf("group %d did not get exact complete scoped coverage: reusable=%t snapshot=%+v", groupID, reusable, cached)
		}
	}
}

// Canceling the public waiter must not cancel the detached bootstrap fallback.
func TestMonitorBootstrapForegroundCancellationDoesNotCancelScopedFallback(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var globalReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if group := r.URL.Query().Get("group_id"); group != "" {
			groupID, _ := strconv.ParseInt(group, 10, 64)
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			bootstrapFallbackWriteUsagePage(w, remoteUsagePage{
				Total: 1, Items: []remoteUsage{bootstrapFallbackUsage(2000+groupID, groupID, now.Add(-time.Minute))},
			})
			return
		}
		globalReads.Add(1)
		pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
		bootstrapFallbackWriteUsagePage(w, remoteUsagePage{
			Page: pageNumber, PageSize: 1, Total: 200_000,
			Items: []remoteUsage{bootstrapFallbackUsage(int64(pageNumber), 1, now.Add(-time.Duration(pageNumber)*time.Second))},
		})
	}))
	defer server.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	// Keep pagination/fallback deadlines independent of send pacing; the shared
	// pacing budget has separate real-HTTP timing tests.
	service := &Service{client: server.Client(), adminReadInterval: time.Nanosecond}
	t.Cleanup(service.StopMonitorBackgroundWork)
	config, _ := monitorWindowConfigFor("90m")
	groupIDs := []int64{1, 2}
	waitCtx, cancelWait := context.WithCancel(context.Background())
	waitResult := make(chan error, 1)
	go func() {
		waitResult <- service.awaitMonitorBootstrap(waitCtx, server.URL, "test-key", groupIDs, monitorFetchUsage, now, config)
	}()

	for range groupIDs {
		select {
		case <-started:
		case <-time.After(15 * time.Second):
			cancelWait()
			t.Fatal("scoped fallback did not start for every group")
		}
	}
	job := service.monitorBootstrapFor(server.URL, "test-key", groupIDs, monitorFetchUsage, now, config)
	cancelWait()
	select {
	case err := <-waitResult:
		if !errors.Is(err, errMonitorCollecting) {
			t.Fatalf("canceled foreground waiter returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("foreground waiter did not honor cancellation")
	}
	select {
	case <-job.done:
		t.Fatal("foreground cancellation stopped the detached fallback")
	default:
	}

	close(release)
	awaitMonitorBootstrapJob(t, job)
	if job.err != nil {
		t.Fatalf("detached fallback failed after caller cancellation: %v", job.err)
	}
	if globalReads.Load() != monitorWindowMaxPages {
		t.Fatalf("shared read pages=%d, want %d", globalReads.Load(), monitorWindowMaxPages)
	}
}

// A failed scoped group keeps its prior events and watermark while its peer's
// successful read advances; the result adapter must mark groups independently.
func TestMonitorBootstrapScopedFailurePreservesWatermarkAndSuccessfulPeer(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	var failedGroupReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		groupID, _ := strconv.ParseInt(r.URL.Query().Get("group_id"), 10, 64)
		if groupID == 1 {
			failedGroupReads.Add(1)
			http.Error(w, "fixture failure", http.StatusInternalServerError)
			return
		}
		bootstrapFallbackWriteUsagePage(w, remoteUsagePage{
			Total: 1, Items: []remoteUsage{bootstrapFallbackUsage(3002, 2, now.Add(-time.Minute))},
		})
	}))
	defer server.Close()

	service := &Service{client: server.Client()}
	config, _ := monitorWindowConfigFor("90m")
	previousEnd := now.Add(-time.Minute)
	oldEvent := monitorEvent{rowID: 3001, groupID: 1, requestID: "known-old-group-one", createdAt: now.Add(-10 * time.Minute)}
	service.storeMonitorWindow(monitorWindowCacheKey(server.URL, "test-key", 1, monitorFetchUsage, config.key), monitorWindowSnapshot{
		Start: monitorWindowStart(now, config), End: previousEnd, FullReadAt: previousEnd, Events: []monitorEvent{oldEvent},
	})

	groupIDs := []int64{1, 2}
	err := service.fetchMonitorBootstrapGroups(context.Background(), server.URL, "test-key", groupIDs, monitorFetchUsage, now, config)
	var failures monitorBootstrapGroupErrors
	if !errors.As(err, &failures) || failures[1] == nil || failures[2] != nil {
		t.Fatalf("fallback did not retain independent group outcomes: err=%v failures=%v", err, failures)
	}
	if failedGroupReads.Load() != 2 {
		t.Fatalf("retryable failed group requests=%d, want one initial plus one bounded retry", failedGroupReads.Load())
	}

	results := service.monitorBootstrapResults(server.URL, "test-key", groupIDs, monitorFetchUsage, now, config, err)
	if len(results) != 2 {
		t.Fatalf("result count=%d, want 2", len(results))
	}
	if results[0].err == nil || len(results[0].usage) != 1 || results[0].usage[0].rowID != oldEvent.rowID {
		t.Fatalf("failed group lost old rows or claimed complete: %+v", results[0])
	}
	if results[1].err != nil || len(results[1].usage) != 1 || results[1].usage[0].rowID != 3002 {
		t.Fatalf("successful peer was discarded with failed group: %+v", results[1])
	}
	failed, _ := service.cachedMonitorWindow(monitorWindowCacheKey(server.URL, "test-key", 1, monitorFetchUsage, config.key), monitorWindowStart(now, config), now)
	succeeded, reusable := service.cachedMonitorWindow(monitorWindowCacheKey(server.URL, "test-key", 2, monitorFetchUsage, config.key), monitorWindowStart(now, config), now)
	if !failed.End.Equal(previousEnd) || !failed.FullReadAt.Equal(previousEnd) || len(failed.Events) != 1 {
		t.Fatalf("failed group's watermarks advanced or rows were lost: %+v", failed)
	}
	if !reusable || !succeeded.End.Equal(now) || !succeeded.FullReadAt.Equal(now) {
		t.Fatalf("successful peer did not advance coverage: reusable=%t snapshot=%+v", reusable, succeeded)
	}
}

func TestMonitorBootstrapShutdownCancelsAndJoinsScopedFallback(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	started := make(chan struct{}, 2)
	requestCanceled := make(chan struct{}, 2)
	var cancelOnce atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if group := r.URL.Query().Get("group_id"); group != "" {
			started <- struct{}{}
			<-r.Context().Done()
			if cancelOnce.CompareAndSwap(false, true) {
				requestCanceled <- struct{}{}
			}
			return
		}
		pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
		bootstrapFallbackWriteUsagePage(w, remoteUsagePage{
			Page: pageNumber, PageSize: 1, Total: 200_000,
			Items: []remoteUsage{bootstrapFallbackUsage(int64(pageNumber), 1, now.Add(-time.Duration(pageNumber)*time.Second))},
		})
	}))
	defer server.Close()

	// Reach the scoped fallback before testing shutdown rather than spending the
	// fixture deadline on send pacing (covered by real-HTTP budget tests).
	service := &Service{client: server.Client(), adminReadInterval: time.Nanosecond}
	config, _ := monitorWindowConfigFor("90m")
	groupIDs := []int64{1, 2}
	job := service.monitorBootstrapFor(server.URL, "test-key", groupIDs, monitorFetchUsage, now, config)
	for range groupIDs {
		select {
		case <-started:
		case <-time.After(15 * time.Second):
			service.StopMonitorBackgroundWork()
			t.Fatal("scoped fallback did not start for every group")
		}
	}

	stopped := make(chan struct{})
	go func() {
		service.StopMonitorBackgroundWork()
		close(stopped)
	}()
	select {
	case <-requestCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("service shutdown did not cancel scoped HTTP requests")
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("service shutdown did not join the bootstrap worker")
	}
	awaitMonitorBootstrapJob(t, job)
	if job.err == nil {
		t.Fatal("canceled fallback reported complete success")
	}
	if replacement := service.monitorBootstrapFor(server.URL, "different-test-key", groupIDs, monitorFetchUsage, now, config); replacement != nil {
		t.Fatal("new bootstrap task was admitted after monitor shutdown")
	}
}

func TestMonitorBootstrapDoesNotFallBackAfterRateLimitOrUnauthorized(t *testing.T) {
	for _, test := range []struct {
		name       string
		statusCode int
		wantIssue  string
	}{
		{name: "rate limited", statusCode: http.StatusTooManyRequests, wantIssue: "rate_limited"},
		{name: "unauthorized", statusCode: http.StatusUnauthorized, wantIssue: "upstream_error"},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			var globalReads, groupReads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("group_id") != "" {
					groupReads.Add(1)
					bootstrapFallbackWriteUsagePage(w, remoteUsagePage{Total: 0})
					return
				}
				globalReads.Add(1)
				if test.statusCode == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "300")
				}
				w.WriteHeader(test.statusCode)
			}))
			defer server.Close()

			service := &Service{client: server.Client()}
			t.Cleanup(service.StopMonitorBackgroundWork)
			config, _ := monitorWindowConfigFor("90m")
			job := service.monitorBootstrapFor(server.URL, "test-key", []int64{1, 2}, monitorFetchUsage, now, config)
			awaitMonitorBootstrapJob(t, job)
			if job.err == nil || monitorCollectionIssue(job.err) != test.wantIssue {
				t.Fatalf("global failure=%v issue=%q, want %q", job.err, monitorCollectionIssue(job.err), test.wantIssue)
			}
			if globalReads.Load() != 1 || groupReads.Load() != 0 {
				t.Fatalf("non-fallback error triggered more work: global=%d scoped=%d", globalReads.Load(), groupReads.Load())
			}
		})
	}
}
