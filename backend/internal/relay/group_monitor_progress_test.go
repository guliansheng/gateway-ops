package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestPublicMonitorProgressPublishesPeersBeforeColdGroupCompletes(t *testing.T) {
	service, inputs, config := backgroundMonitorFixture(t, 3)
	oldInputs := publicMonitorInputs{station: inputs.station, groups: inputs.groups[:2]}
	oldInputs.scope = publicMonitorScope(oldInputs.station, oldInputs.groups)
	service.publicMonitorScopes = nil
	observeMonitorFixture(service, oldInputs)
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	old := persistenceCompleteView(oldInputs, at)
	service.storePublicMonitorRevision(inputs.station.ID, config.key, old, 0, oldInputs.scope)
	observeMonitorFixture(service, inputs)
	store := &publicMonitorDurableFixture{}
	service.publicMonitorSnapshotStore = store
	blocked, persisted := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	var blockOnce, saveOnce, releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	store.saveHook = func(_ context.Context, row storage.RelayPublicMonitorSnapshot) error {
		if row.ScopeHash == publicMonitorGroupScope(publicMonitorSourceScope(inputs.station), 1) {
			saveOnce.Do(func() { close(persisted) })
		}
		return nil
	}
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		id, _ := strconv.ParseInt(request.URL.Query().Get("group_id"), 10, 64)
		if request.URL.Path == "/api/v1/admin/ops/request-errors" {
			return backgroundMonitorResponse(remoteRequestErrorPage{Page: 1, Pages: 1, Items: []remoteRequestError{}})
		}
		if request.URL.Path != "/api/v1/admin/usage" || id < 1 || id > 3 {
			return nil, fmt.Errorf("unmocked monitor path")
		}
		if id == 3 {
			blockOnce.Do(func() { close(blocked) })
			select {
			case <-release:
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
		}
		return backgroundMonitorResponse(remoteUsagePage{Page: 1, Pages: 1, Total: 1, Items: []remoteUsage{{ID: id, GroupID: id, CreatedAt: at.Format(time.RFC3339Nano), InputTokens: 1000, CacheReadTokens: 9000}}})
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type result struct {
		view PublicGroupMonitor
		err  error
	}
	finished := make(chan result, 1)
	go func() {
		view, err := service.loadPublicGroupMonitor(ctx, inputs.station.ID, config, 1, &inputs, true)
		finished <- result{view, err}
	}()
	awaitSnapshotSignal(t, blocked)
	awaitSnapshotSignal(t, persisted)
	view, found := service.cachedPublicMonitorSnapshot(fmt.Sprintf("%d:90m", inputs.station.ID), inputs.scope, 1, time.Now())
	if !found || !view.Groups[0].DataComplete || !view.Groups[0].collectedAt.After(at) || view.Groups[2].DataComplete || !view.Groups[2].UpdatedAt.IsZero() || view.SummaryComplete || view.LastCompleteSummary != nil {
		t.Fatalf("successful peer was hidden behind cold group or borrowed old summary: %+v found=%v", view, found)
	}
	select {
	case <-finished:
		t.Fatal("blocked cold group was skipped or claimed complete")
	default:
	}
	_, writes, _ := store.observations()
	var durable persistedPublicMonitorGroup
	if len(writes) == 0 || json.Unmarshal([]byte(writes[0].SnapshotJSON), &durable) != nil || !durable.Group.DataComplete || !durable.CollectedAt.After(at) {
		t.Fatal("completed peer was not durably saved before cold group finished")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case done := <-finished:
		if done.err != nil || !publicMonitorComplete(done.view) || !done.view.SummaryComplete || len(done.view.Groups) != 3 {
			t.Fatalf("real complete frame failed to replace provisional progress: %+v error=%v", done.view, done.err)
		}
		for _, group := range done.view.Groups {
			if group.Stale || !group.collectedAt.Equal(done.view.UpdatedAt) || !group.UpdatedAt.Equal(done.view.UpdatedAt) {
				t.Fatal("final coherent frame retained stale or independently sampled metrics")
			}
		}
	case <-ctx.Done():
		t.Fatal("completed cold group did not join the original worker")
	}
}

func TestPublicMonitorProgressWarmMajorityDoesNotWaitForSharedColdKind(t *testing.T) {
	service, inputs, config := backgroundMonitorFixture(t, 8)
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	for _, group := range inputs.groups[:7] {
		for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
			service.storeMonitorWindow(monitorWindowCacheKey(inputs.station.BaseURL, "fake-admin-key", group.ExternalID, kind, config.key), monitorWindowSnapshot{
				Start: monitorWindowStart(at, config), End: at, FullReadAt: at, FullReadCompletedAt: time.Now(),
				Events: []monitorEvent{{groupID: group.ExternalID, rowID: group.ExternalID, createdAt: at.Add(-time.Second), success: kind == monitorFetchUsage}},
			})
		}
	}
	blocked, persisted := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	var blockOnce, saveOnce, releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	store := &publicMonitorDurableFixture{}
	store.saveHook = func(_ context.Context, row storage.RelayPublicMonitorSnapshot) error {
		if row.ScopeHash == publicMonitorGroupScope(publicMonitorSourceScope(inputs.station), 8) {
			saveOnce.Do(func() { close(persisted) })
		}
		return nil
	}
	service.publicMonitorSnapshotStore = store
	var sharedUsage, sharedErrors, scopedUsage, scopedErrors atomic.Int32
	sharedUsageStarted := make(chan struct{})
	var sharedUsageOnce sync.Once
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		query := request.URL.Query()
		id, _ := strconv.ParseInt(query.Get("group_id"), 10, 64)
		if query.Has("group_id") && id != 8 {
			return nil, fmt.Errorf("warm peer unexpectedly used scoped history")
		}
		if request.URL.Path == "/api/v1/admin/ops/request-errors" {
			if query.Has("group_id") {
				scopedErrors.Add(1)
			} else {
				sharedErrors.Add(1)
				if query.Get("start_time") != at.Add(-monitorWindowOverlap).Format(time.RFC3339Nano) {
					return nil, fmt.Errorf("one cold group forced a full shared read")
				}
				blockOnce.Do(func() { close(blocked) })
				select {
				case <-release:
				case <-request.Context().Done():
					return nil, request.Context().Err()
				}
			}
			return backgroundMonitorResponse(remoteRequestErrorPage{Page: 1, Pages: 1, Items: []remoteRequestError{}})
		}
		if request.URL.Path != "/api/v1/admin/usage" {
			return nil, fmt.Errorf("unmocked monitor path")
		}
		if query.Has("group_id") {
			scopedUsage.Add(1)
			return backgroundMonitorResponse(remoteUsagePage{Page: 1, Pages: 1, Total: 1, Items: []remoteUsage{{ID: 8, GroupID: 8, CreatedAt: at.Format(time.RFC3339Nano)}}})
		}
		sharedUsage.Add(1)
		sharedUsageOnce.Do(func() { close(sharedUsageStarted) })
		return backgroundMonitorResponse(remoteUsagePage{Page: 1, Pages: 1, Items: []remoteUsage{}})
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		view, err := service.loadPublicGroupMonitor(ctx, inputs.station.ID, config, 0, &inputs, true)
		if err == nil && !publicMonitorComplete(view) {
			err = fmt.Errorf("final warm/cold frame was not coherent")
		}
		finished <- err
	}()
	awaitSnapshotSignal(t, blocked)
	awaitSnapshotSignal(t, persisted)
	awaitSnapshotSignal(t, sharedUsageStarted)
	view, found := service.cachedPublicMonitorSnapshot(fmt.Sprintf("%d:90m", inputs.station.ID), inputs.scope, 0, time.Now())
	if !found || !view.Groups[7].DataComplete || view.SummaryComplete || view.LastCompleteSummary != nil {
		t.Fatal("cold group could not complete independently of a slow warm shared kind")
	}
	if scopedUsage.Load() != 1 || scopedErrors.Load() != 1 || sharedUsage.Load() != 1 || sharedErrors.Load() != 1 {
		t.Fatalf("warm/cold split duplicated history work: shared=%d/%d scoped=%d/%d", sharedUsage.Load(), sharedErrors.Load(), scopedUsage.Load(), scopedErrors.Load())
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("warm/cold split did not finish within original worker lifetime")
	}
	if len(service.monitorWindows) != 16 {
		t.Fatal("warm/cold split duplicated full station raw history")
	}
}

func TestPublicMonitorProgressSharedFailureSchedulesFallbackBeforeOtherKindEnds(t *testing.T) {
	service, inputs, config := backgroundMonitorFixture(t, 8)
	at := time.Now().UTC().Add(-time.Minute)
	blocked, scoped := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	var blockOnce, scopedOnce, releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	var sharedUsage, sharedErrors, scopedUsage, scopedErrors atomic.Int32
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		query := request.URL.Query()
		if request.URL.Path == "/api/v1/admin/ops/request-errors" {
			if query.Has("group_id") {
				scopedErrors.Add(1)
			} else {
				sharedErrors.Add(1)
				blockOnce.Do(func() { close(blocked) })
				select {
				case <-release:
				case <-request.Context().Done():
					return nil, request.Context().Err()
				}
			}
			return backgroundMonitorResponse(remoteRequestErrorPage{Page: 1, Pages: 1, Items: []remoteRequestError{}})
		}
		if !query.Has("group_id") {
			sharedUsage.Add(1)
			// Missing attribution must trigger scoped reads, never broadcast a row.
			return backgroundMonitorResponse(remoteUsagePage{Page: 1, Pages: 1, Total: 1, Items: []remoteUsage{{ID: 99, CreatedAt: at.Format(time.RFC3339Nano)}}})
		}
		scopedUsage.Add(1)
		scopedOnce.Do(func() { close(scoped) })
		return backgroundMonitorResponse(remoteUsagePage{Page: 1, Pages: 1, Items: []remoteUsage{}})
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		view, err := service.loadPublicGroupMonitor(ctx, inputs.station.ID, config, 0, &inputs, true)
		if err == nil {
			if publicMonitorComplete(view) || view.SummaryComplete || !view.Groups[0].DataComplete || !view.Groups[1].DataComplete || view.Groups[2].DataComplete {
				err = fmt.Errorf("bounded fallback did not preserve the selected groups or overclaimed a full frame")
			}
		}
		finished <- err
	}()
	awaitSnapshotSignal(t, blocked)
	awaitSnapshotSignal(t, scoped)
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("shared kind failure could not use independent fallback")
	}
	if sharedUsage.Load() != 1 || sharedErrors.Load() != 1 || scopedUsage.Load() != monitorRecoveryBatchSize || scopedErrors.Load() != 0 {
		t.Fatalf("fallback exceeded its bounded rotation: shared=%d/%d scoped=%d/%d", sharedUsage.Load(), sharedErrors.Load(), scopedUsage.Load(), scopedErrors.Load())
	}
}

func TestPublicMonitorProgressRejectsObsoleteGeneration(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	config, _ := monitorWindowConfigFor("90m")
	store := &monitorGroupHistoryStore{}
	service := &Service{publicMonitorSnapshotStore: store}
	observeMonitorFixture(service, inputs)
	callback := service.monitorProgress(context.Background(), inputs, config, 0, time.Now().UTC())
	changed := monitorReconfigureInputs(inputs, 42, 44)
	observeMonitorFixture(service, changed)
	callback(monitorFetchResult{index: 0, kind: monitorFetchUsage})
	callback(monitorFetchResult{index: 0, kind: monitorFetchErrors})
	if len(store.rows) != 0 || len(service.publicMonitorCache) != 0 {
		t.Fatal("old worker progress published or saved through new generation")
	}
}

func TestPublicMonitorProgressSlowPersistenceDoesNotBlockLocalReadCapture(t *testing.T) {
	_, inputs := snapshotFixtureInputs(t, 1)
	config, _ := monitorWindowConfigFor("90m")
	repo, state := newDegradationRunSQL(t, snapshotInputSteps(inputs)...)
	service := NewService(repo, nil)
	t.Cleanup(service.StopMonitorBackgroundWork)
	observeMonitorFixture(service, inputs)
	store := &publicMonitorDurableFixture{}
	service.publicMonitorSnapshotStore = store
	blocked, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	store.saveHook = func(ctx context.Context, _ storage.RelayPublicMonitorSnapshot) error {
		close(blocked)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	finished := make(chan struct{})
	go func() {
		service.persistPublicMonitorGroups(context.Background(), inputs, config, 0, persistenceCompleteView(inputs, time.Now().UTC()))
		close(finished)
	}()
	awaitSnapshotSignal(t, blocked)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	captured, revision, err := service.monitorInputs(ctx, inputs.station.ID)
	if err != nil || revision != 0 || captured.scope != inputs.scope {
		t.Fatalf("slow durable save blocked unrelated local snapshot read: revision=%d error=%v", revision, err)
	}
	releaseOnce.Do(func() { close(release) })
	awaitSnapshotSignal(t, finished)
	if len(state.steps) != 0 {
		t.Fatal("local monitor input query did not complete while save was blocked")
	}
}
