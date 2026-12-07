package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A canceled transport deliberately stays alive until released. Cancellation
// must not free a projection slot before its paging workers and HTTP slots exit.
func TestMonitorBackgroundInvalidationJoinsOwnedRefreshBeforeReusingCapacity(t *testing.T) {
	for _, locked := range []bool{false, true} {
		t.Run(fmt.Sprintf("scope_change=%t", locked), func(t *testing.T) {
			service, first, config := backgroundMonitorFixture(t, 1)
			second := first
			second.station.ID++
			service.publicMonitorScopes[second.station.ID] = second.scope
			inputs := []publicMonitorInputs{first, second}
			arrived, canceled := make(chan struct{}, 4), make(chan struct{}, 4)
			release := make(chan struct{})
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
			var allowSuccess atomic.Bool
			service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
				if allowSuccess.Load() {
					return backgroundMonitorResponse(remoteUsagePage{Items: []remoteUsage{}, Page: 1, Pages: 1})
				}
				arrived <- struct{}{}
				<-request.Context().Done()
				canceled <- struct{}{}
				<-release
				return nil, request.Context().Err()
			})}
			refreshKey := func(input publicMonitorInputs, revision uint64) string {
				return fmt.Sprintf("%d:%s:%d:%s", input.station.ID, config.key, revision, input.scope)
			}
			for _, input := range inputs {
				if !service.queuePublicMonitorRefresh(input, config, 0) {
					t.Fatal("could not start fixture refresh")
				}
			}
			for range 4 {
				awaitSnapshotSignal(t, arrived)
			}
			for _, input := range inputs {
				if locked {
					service.publicMonitorMu.Lock()
					service.invalidatePublicMonitorLocked(input.station.ID)
					service.publicMonitorMu.Unlock()
				} else {
					service.invalidatePublicMonitor(input.station.ID)
				}
			}
			for range 4 {
				awaitSnapshotSignal(t, canceled)
			}
			service.publicMonitorMu.Lock()
			retained := 0
			for _, input := range inputs {
				refresh := service.publicMonitorRefreshes[refreshKey(input, 0)]
				if refresh != nil && refresh.running && refresh.cancel != nil {
					retained++
				}
			}
			service.publicMonitorMu.Unlock()
			if retained != 2 || len(service.monitorPageSlots) != 4 {
				t.Fatalf("canceled transports lost owned capacity: refreshes=%d slots=%d", retained, len(service.monitorPageSlots))
			}
			if service.queuePublicMonitorRefresh(first, config, 1) {
				t.Fatal("new generation entered before canceled workers exited")
			}
			releaseOnce.Do(func() { close(release) })
			for _, input := range inputs {
				awaitSnapshotRefreshFinished(t, service, refreshKey(input, 0))
			}
			if len(service.monitorPageSlots) != 0 {
				t.Fatal("canceled refresh retained an HTTP slot after joining")
			}
			service.publicMonitorMu.Lock()
			published := len(service.publicMonitorCache)
			service.publicMonitorMu.Unlock()
			service.monitorWindowMu.Lock()
			windows := len(service.monitorWindows)
			service.monitorWindowMu.Unlock()
			if published != 0 || windows != 0 {
				t.Fatalf("canceled old generation published coverage: public=%d windows=%d", published, windows)
			}
			allowSuccess.Store(true)
			if !service.queuePublicMonitorRefresh(first, config, 1) {
				t.Fatal("completed cancellation failed to release projection capacity")
			}
			awaitSnapshotRefreshFinished(t, service, refreshKey(first, 1))
			view, ok := service.cachedPublicMonitorSnapshot(fmt.Sprintf("%d:%s", first.station.ID, config.key), first.scope, 1, time.Now())
			if !ok || !publicMonitorComplete(view) {
				t.Fatalf("new generation did not publish its own complete frame: found=%t view=%+v", ok, view)
			}
			service.StopMonitorBackgroundWork()
			if service.queuePublicMonitorRefresh(second, config, 1) {
				t.Fatal("queued a replacement generation after service stop")
			}
		})
	}
}

func TestMonitorBackgroundDisplayExpiryPreservesOwnedRefreshGeneration(t *testing.T) {
	service, inputs, config := backgroundMonitorFixture(t, 1)
	cacheKey := fmt.Sprintf("%d:%s", inputs.station.ID, config.key)
	refreshKey := fmt.Sprintf("%d:%s:0:%s", inputs.station.ID, config.key, inputs.scope)
	oldAt := time.Now().UTC().Add(-time.Minute)
	oldView := PublicGroupMonitor{StationID: inputs.station.ID, Range: config.key, UpdatedAt: oldAt,
		SummaryComplete: true, Summary: PublicGroupMonitorSummary{Total: 1, Idle: 1},
		Groups: []PublicGroupMonitorGroup{{ExternalID: 1, Status: "idle", GroupStatus: "active", DataComplete: true, UpdatedAt: oldAt, CacheSampleStatus: "insufficient"}}}
	if !service.storePublicMonitorRevision(inputs.station.ID, config.key, oldView, 0, inputs.scope) {
		t.Fatal("could not seed old complete projection")
	}
	failedAttempt := clonePublicGroupMonitor(oldView)
	failedAttempt.UpdatedAt = oldAt.Add(time.Second)
	failedAttempt.SummaryComplete = false
	failedAttempt.Groups[0].DataComplete = false
	if !service.storePublicMonitorRevision(inputs.station.ID, config.key, failedAttempt, 0, inputs.scope) {
		t.Fatal("could not seed latest attempt alongside last complete projection")
	}
	service.publicMonitorMu.Lock()
	original := service.publicMonitorCache[cacheKey]
	service.publicMonitorMu.Unlock()
	arrived := make(chan context.Context, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	var requests atomic.Int32
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		requests.Add(1)
		arrived <- request.Context()
		select {
		case <-release:
			return backgroundMonitorResponse(remoteUsagePage{Items: []remoteUsage{}, Page: 1, Pages: 1})
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
	})}
	if !service.queuePublicMonitorRefresh(inputs, config, 0) {
		t.Fatal("could not start refresh over a complete projection")
	}
	contexts := make([]context.Context, 0, 2)
	for range 2 {
		select {
		case ctx := <-arrived:
			contexts = append(contexts, ctx)
		case <-time.After(3 * time.Second):
			t.Fatal("owned refresh did not start both log reads")
		}
	}
	for range 10 {
		service.expirePublicMonitorDisplay(inputs.station.ID)
		if service.queuePublicMonitorRefresh(inputs, config, 0) {
			t.Fatal("display-only expiry started duplicate collection")
		}
	}
	for _, ctx := range contexts {
		if err := ctx.Err(); err != nil {
			t.Fatalf("display-only expiry canceled its active HTTP request: %v", err)
		}
	}
	service.publicMonitorMu.Lock()
	entry := service.publicMonitorCache[cacheKey]
	refresh := service.publicMonitorRefreshes[refreshKey]
	intact := service.publicMonitorRevisions[inputs.station.ID] == 0 && service.publicMonitorScopes[inputs.station.ID] == inputs.scope &&
		refresh != nil && refresh.running && refresh.revision == 0 && refresh.scope == inputs.scope &&
		entry.Revision == 0 && entry.View.UpdatedAt.Equal(oldAt) && entry.LastKnown != nil && entry.LastKnown.UpdatedAt.Equal(oldAt) &&
		entry.ExpiresAt.IsZero() && entry.LastKnownExpiresAt.IsZero() && entry.RetainUntil.Equal(original.RetainUntil) && entry.LastKnownUntil.Equal(original.LastKnownUntil)
	service.publicMonitorMu.Unlock()
	if !intact {
		t.Fatal("display-only expiry changed generation, historical frame, retention, or owned refresh")
	}
	releaseOnce.Do(func() { close(release) })
	awaitSnapshotRefreshFinished(t, service, refreshKey)
	view, ok := service.cachedPublicMonitorSnapshot(cacheKey, inputs.scope, 0, time.Now())
	if !ok || !publicMonitorComplete(view) || !view.UpdatedAt.After(oldAt) || requests.Load() != 2 {
		t.Fatalf("same-generation refresh did not publish after display expiry: found=%t requests=%d view=%+v", ok, requests.Load(), view)
	}
}

// Model a long full read with an old fixed cutoff rather than sleeping fifteen
// minutes. Completion controls scheduling only; delta coverage remains End-based.
func TestMonitorBackgroundFullReadCompletionClockDoesNotMoveCoverage(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared=%t", shared), func(t *testing.T) {
			groupCount := 1
			if shared {
				groupCount = monitorStationMinGroups
			}
			service, inputs, config := backgroundMonitorFixture(t, groupCount)
			cutoff := time.Now().UTC().Add(-16 * time.Minute)
			var startsMu sync.Mutex
			var errorStarts []time.Time
			service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
				if request.URL.Path == "/api/v1/admin/ops/request-errors" {
					start, err := time.Parse(time.RFC3339Nano, request.URL.Query().Get("start_time"))
					if err != nil {
						return nil, err
					}
					startsMu.Lock()
					errorStarts = append(errorStarts, start)
					startsMu.Unlock()
					return backgroundMonitorResponse(remoteRequestErrorPage{Items: []remoteRequestError{}, Page: 1, Pages: 1})
				}
				page := remoteUsagePage{Page: 1, Pages: 1, Total: groupCount}
				for _, group := range inputs.groups {
					page.Items = append(page.Items, remoteUsage{ID: group.ExternalID, GroupID: group.ExternalID,
						CreatedAt: cutoff.Add(-30 * time.Minute).Format(time.RFC3339Nano)})
				}
				return backgroundMonitorResponse(page)
			})}
			wall, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			ctx := context.WithValue(wall, monitorBackgroundCollectionKey{}, true)
			collect := func(at time.Time) {
				t.Helper()
				if shared {
					monitored := make([]int, len(inputs.groups))
					for index := range monitored {
						monitored[index] = index
					}
					results, done := service.fetchMonitorStationDeltas(ctx, inputs.station.BaseURL, "fake-admin-key", inputs.groups, monitored, at, config)
					if !done[monitorFetchUsage] || !done[monitorFetchErrors] || len(results) != 2*groupCount {
						t.Fatalf("shared collection incomplete: done=%v results=%d", done, len(results))
					}
					for _, result := range results {
						if result.err != nil {
							t.Fatal(result.err)
						}
					}
				} else {
					for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
						if _, err := service.fetchMonitorWindowForConfig(ctx, inputs.station.BaseURL, "fake-admin-key", 1, kind, at, config); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			before := time.Now()
			collect(cutoff)
			after := time.Now()
			completed := make(map[string]time.Time)
			next := time.Now().UTC()
			for _, group := range inputs.groups {
				for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
					key := monitorWindowCacheKey(inputs.station.BaseURL, "fake-admin-key", group.ExternalID, kind, config.key)
					cached, reusable := service.cachedMonitorWindow(key, monitorWindowStart(next, config), next)
					if !reusable || !cached.End.Equal(cutoff) || !cached.FullReadAt.Equal(cutoff) || cached.FullReadCompletedAt.Before(before) || cached.FullReadCompletedAt.After(after) {
						t.Fatalf("completion was confused with coverage: reusable=%t snapshot=%+v", reusable, cached)
					}
					completed[key] = cached.FullReadCompletedAt
				}
			}
			collect(next)
			for _, group := range inputs.groups {
				for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
					key := monitorWindowCacheKey(inputs.station.BaseURL, "fake-admin-key", group.ExternalID, kind, config.key)
					cached, reusable := service.cachedMonitorWindow(key, monitorWindowStart(next, config), next)
					if !reusable || !cached.End.Equal(next) || !cached.FullReadAt.Equal(cutoff) || !cached.FullReadCompletedAt.Equal(completed[key]) {
						t.Fatalf("delta moved full-read scheduling anchors: reusable=%t snapshot=%+v", reusable, cached)
					}
					if kind == monitorFetchUsage && len(cached.Events) != 1 {
						t.Fatal("delta discarded the original covered event")
					}
					due := completed[key].Add(monitorWindowFullRefresh)
					if _, reusable := service.cachedMonitorWindow(key, monitorWindowStart(due.Add(-time.Nanosecond), config), due.Add(-time.Nanosecond)); !reusable {
						t.Fatal("full read became due before its completion-based boundary")
					}
					atBoundary, reusable := service.cachedMonitorWindow(key, monitorWindowStart(due, config), due)
					if reusable || !atBoundary.End.Equal(next) || !atBoundary.FullReadCompletedAt.Equal(completed[key]) {
						t.Fatal("completion-based full refresh did not become due or changed known coverage")
					}
				}
			}
			startsMu.Lock()
			starts := append([]time.Time(nil), errorStarts...)
			startsMu.Unlock()
			if len(starts) != 2 || !starts[0].Equal(monitorWindowStart(cutoff, config)) || !starts[1].Equal(cutoff.Add(-monitorWindowOverlap)) {
				t.Fatalf("delta start used completion rather than fixed prior coverage: %v", starts)
			}
		})
	}
}

func TestMonitorBackgroundFailurePreservesFullReadCompletionClock(t *testing.T) {
	for _, due := range []bool{false, true} {
		t.Run(fmt.Sprintf("full_refresh_due=%t", due), func(t *testing.T) {
			service, inputs, config := backgroundMonitorFixture(t, 1)
			now := time.Now().UTC()
			completed := now.Add(-time.Minute)
			if due {
				completed = now.Add(-monitorWindowFullRefresh)
			}
			key := monitorWindowCacheKey(inputs.station.BaseURL, "fake-admin-key", 1, monitorFetchErrors, config.key)
			original := monitorWindowSnapshot{Start: monitorWindowStart(now.Add(-time.Minute), config), End: now.Add(-time.Minute),
				FullReadAt: now.Add(-20 * time.Minute), FullReadCompletedAt: completed,
				Events: []monitorEvent{{rowID: 1, groupID: 1, createdAt: now.Add(-30 * time.Minute)}}}
			service.storeMonitorWindow(key, original)
			var start time.Time
			service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
				start, _ = time.Parse(time.RFC3339Nano, request.URL.Query().Get("start_time"))
				return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: http.NoBody}, nil
			})}
			ctx := context.WithValue(context.Background(), monitorBackgroundCollectionKey{}, true)
			events, err := service.fetchMonitorWindowForConfig(ctx, inputs.station.BaseURL, "fake-admin-key", 1, monitorFetchErrors, now, config)
			if err == nil || monitorCollectionIssue(err) != "upstream_error" || len(events) != 1 {
				t.Fatalf("failed scan did not retain display-only rows: events=%d err=%v", len(events), err)
			}
			cached, reusable := service.cachedMonitorWindow(key, monitorWindowStart(now, config), now)
			if reusable == due || !cached.End.Equal(original.End) || !cached.FullReadAt.Equal(original.FullReadAt) || !cached.FullReadCompletedAt.Equal(original.FullReadCompletedAt) {
				t.Fatalf("failure moved a coverage/completion clock: reusable=%t snapshot=%+v", reusable, cached)
			}
			wantStart := original.End.Add(-monitorWindowOverlap)
			if due {
				wantStart = monitorWindowStart(now, config)
			}
			if !start.Equal(wantStart) {
				t.Fatalf("wrong full/delta boundary: got=%s want=%s", start, wantStart)
			}
		})
	}
}

func TestMonitorBackgroundEOFAfterCancellationNeverCommitsCoverage(t *testing.T) {
	service, inputs, config := backgroundMonitorFixture(t, 1)
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := context.WithValue(parent, monitorBackgroundCollectionKey{}, true)
	var requests atomic.Int32
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		requests.Add(1)
		cancel()
		// Simulate an already buffered valid EOF arriving with cancellation.
		return backgroundMonitorResponse(remoteUsagePage{Items: []remoteUsage{}, Page: 1, Pages: 1})
	})}
	cutoff := time.Now().UTC()
	_, err := service.fetchMonitorWindowForConfig(ctx, inputs.station.BaseURL, "fake-admin-key", 1, monitorFetchUsage, cutoff, config)
	if !errors.Is(err, context.Canceled) || requests.Load() != 1 || len(service.monitorPageSlots) != 0 {
		t.Fatalf("successful EOF masked cancellation: requests=%d slots=%d err=%v", requests.Load(), len(service.monitorPageSlots), err)
	}
	service.monitorWindowMu.Lock()
	windows := len(service.monitorWindows)
	service.monitorWindowMu.Unlock()
	if windows != 0 {
		t.Fatal("canceled EOF advanced coverage")
	}
}
