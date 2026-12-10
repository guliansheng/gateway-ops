package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

type persistenceLoadCall struct {
	stationID uint
	rangeKey  string
	scope     string
	now       time.Time
	deadline  time.Time
}

// This store deliberately survives Service instances. It never uses a database
// and can return an invalid row so the service's independent validation is tested.
type publicMonitorDurableFixture struct {
	mu        sync.Mutex
	row       *storage.RelayPublicMonitorSnapshot
	rows      map[string]storage.RelayPublicMonitorSnapshot
	loads     []persistenceLoadCall
	writes    []storage.RelayPublicMonitorSnapshot
	prunes    []time.Time
	loadHook  func(context.Context) error
	saveHook  func(context.Context, storage.RelayPublicMonitorSnapshot) error
	pruneHook func(context.Context, time.Time) error
}

func (store *publicMonitorDurableFixture) LoadPublicMonitorSnapshot(ctx context.Context, stationID uint, rangeKey, scope string, now time.Time) (*storage.RelayPublicMonitorSnapshot, error) {
	deadline, _ := ctx.Deadline()
	store.mu.Lock()
	store.loads = append(store.loads, persistenceLoadCall{stationID, rangeKey, scope, now, deadline})
	store.mu.Unlock()
	if store.loadHook != nil {
		if err := store.loadHook(ctx); err != nil {
			return nil, err
		}
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.rows != nil {
		row, ok := store.rows[publicMonitorSnapshotCacheKey(stationID, rangeKey, scope)]
		if !ok {
			return nil, nil
		}
		copy := row
		return &copy, nil
	}
	if store.row == nil {
		return nil, nil
	}
	// The initial row deliberately bypasses key filtering so decode tests can
	// return corrupt/mis-scoped data and verify the service rejects it itself.
	row := *store.row
	return &row, nil
}

func (store *publicMonitorDurableFixture) SavePublicMonitorSnapshot(ctx context.Context, row storage.RelayPublicMonitorSnapshot) error {
	store.mu.Lock()
	store.writes = append(store.writes, row)
	store.mu.Unlock()
	if store.saveHook != nil {
		if err := store.saveHook(ctx, row); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.rows == nil {
		store.rows = make(map[string]storage.RelayPublicMonitorSnapshot)
		if store.row != nil {
			current := *store.row
			store.rows[publicMonitorSnapshotCacheKey(current.RelayStationID, current.RangeKey, current.ScopeHash)] = current
		}
	}
	key := publicMonitorSnapshotCacheKey(row.RelayStationID, row.RangeKey, row.ScopeHash)
	if current, ok := store.rows[key]; !ok || row.SnapshotAt.After(current.SnapshotAt) {
		store.rows[key] = row
	}
	// Preserve the legacy single-row observation for tests that save only one
	// scope; scoped rows above model production's strictly newer upserts.
	if store.row == nil || row.SnapshotAt.After(store.row.SnapshotAt) {
		copy := row
		store.row = &copy
	}
	return nil
}

func (store *publicMonitorDurableFixture) storedSnapshot(stationID uint, rangeKey, scope string) (storage.RelayPublicMonitorSnapshot, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	row, ok := store.rows[publicMonitorSnapshotCacheKey(stationID, rangeKey, scope)]
	return row, ok
}

func (store *publicMonitorDurableFixture) PrunePublicMonitorSnapshots(ctx context.Context, now time.Time) error {
	store.mu.Lock()
	store.prunes = append(store.prunes, now)
	store.mu.Unlock()
	if store.pruneHook != nil {
		return store.pruneHook(ctx, now)
	}
	return ctx.Err()
}

func (store *publicMonitorDurableFixture) observations() ([]persistenceLoadCall, []storage.RelayPublicMonitorSnapshot, []time.Time) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]persistenceLoadCall(nil), store.loads...), append([]storage.RelayPublicMonitorSnapshot(nil), store.writes...), append([]time.Time(nil), store.prunes...)
}

func persistenceCompleteView(inputs publicMonitorInputs, at time.Time) PublicGroupMonitor {
	config, _ := monitorWindowConfigFor("90m")
	view := coldPublicMonitor(inputs, config)
	view.UpdatedAt, view.Refreshing, view.SummaryComplete = at, false, true
	view.Summary = PublicGroupMonitorSummary{Total: len(inputs.groups), Available: len(inputs.groups)}
	for index := range view.Groups {
		group := &view.Groups[index]
		percentage, availability := 75.0, 87.5
		first, duration := int64(123), int64(456)
		latest := at.Add(-time.Second)
		group.Status, group.DataComplete, group.CollectionIssue = "available", true, ""
		group.UpdatedAt, group.LatestCallAt, group.collectedAt = at, &latest, at
		group.SuccessCount, group.FailureCount = 7, 1
		group.CacheRate, group.FirstTokenMS = &percentage, &first
		group.CacheSampleStatus, group.CacheSampleCount = "ready", 8
		group.CachePromptTokens, group.CacheReadTokens = 800, 600
		group.CacheRatePromptTokens, group.CacheRateReadTokens = 800, 600
		group.FailureSummary = "private-upstream-error-fixture"
		group.Calls = []PublicGroupMonitorCall{{Success: true, CreatedAt: latest, Model: "fixture-model", FirstTokenMS: &first, DurationMS: &duration}}
		group.Buckets = []PublicGroupMonitorBucket{{StartAt: at.Add(-time.Minute), EndAt: at, Total: 8, SuccessCount: 7, FailureCount: 1, Availability: &availability, FirstTokenMS: &first, DurationMS: &duration, DataComplete: true}}
	}
	return view
}

func persistenceSnapshot(t *testing.T, inputs publicMonitorInputs, view PublicGroupMonitor) storage.RelayPublicMonitorSnapshot {
	t.Helper()
	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	return storage.RelayPublicMonitorSnapshot{RelayStationID: inputs.station.ID, RangeKey: view.Range, ScopeHash: inputs.scope, SnapshotVersion: 1, SnapshotJSON: string(encoded), SnapshotAt: view.UpdatedAt}
}

func persistenceService(t *testing.T, inputs publicMonitorInputs, store *publicMonitorDurableFixture) *Service {
	t.Helper()
	service := NewService(nil, nil)
	service.publicMonitorSnapshotStore = store
	service.publicMonitorScopes = map[uint]string{inputs.station.ID: inputs.scope}
	t.Cleanup(service.StopMonitorBackgroundWork)
	return service
}

func persistenceAssertHistorical(t *testing.T, got, original PublicGroupMonitor) {
	t.Helper()
	want := clonePublicGroupMonitor(original)
	want.Stale, want.Refreshing = true, got.Refreshing
	for index := range want.Groups {
		want.Groups[index].Stale = want.Groups[index].DataComplete
	}
	// JSON is the public contract. Private capture times are reconstructed from
	// the stored frame rather than serialized with the public group projection.
	gotJSON, gotErr := json.Marshal(got)
	wantJSON, wantErr := json.Marshal(want)
	if gotErr != nil || wantErr != nil {
		t.Fatalf("encode historical projection: got=%v want=%v", gotErr, wantErr)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("historical projection changed completed metrics or collection time:\ngot  %s\nwant %s", gotJSON, wantJSON)
	}
	for index, group := range got.Groups {
		if group.FailureSummary != "" || !group.collectedAt.Equal(original.UpdatedAt) {
			t.Fatalf("group %d lost its original private capture time or restored private errors: captured=%s want=%s private=%q", index, group.collectedAt, original.UpdatedAt, group.FailureSummary)
		}
	}
}

func persistenceAssertLoads(t *testing.T, loads []persistenceLoadCall, inputs publicMonitorInputs, rangeKey string, rounds int, legacyMissFallback ...bool) {
	t.Helper()
	// Try the exact station frame, then each group's source/credential scope.
	// Only a missing new row permits one exact-set compatibility lookup. Invalid
	// non-nil rows must not widen identity or trigger another legacy read.
	scopes := []string{inputs.scope}
	for _, group := range inputs.groups {
		scopes = append(scopes, publicMonitorGroupScope(publicMonitorSourceScope(inputs.station), group.ExternalID))
		if len(legacyMissFallback) > 0 && legacyMissFallback[0] {
			scopes = append(scopes, publicMonitorGroupScope(inputs.scope, group.ExternalID))
		}
	}
	if len(loads) != rounds*len(scopes) {
		t.Fatalf("restore reads=%d, want %d bounded exact/source-group/legacy reads", len(loads), rounds*len(scopes))
	}
	for index, call := range loads {
		wantScope := scopes[index%len(scopes)]
		if call.stationID != inputs.station.ID || call.rangeKey != rangeKey || call.scope != wantScope || call.now.IsZero() || call.deadline.IsZero() || !call.deadline.After(call.now) || call.deadline.Sub(call.now) > time.Second+10*time.Millisecond {
			t.Fatalf("restore lookup %d is not independently scoped and bounded: %+v want scope=%s", index, call, wantScope)
		}
	}
}

func persistenceAssertGroupWrite(t *testing.T, row storage.RelayPublicMonitorSnapshot, inputs publicMonitorInputs, rangeKey string, id int64, collectedAt time.Time) persistedPublicMonitorGroup {
	t.Helper()
	scope := publicMonitorGroupScope(publicMonitorSourceScope(inputs.station), id)
	var payload persistedPublicMonitorGroup
	if err := json.Unmarshal([]byte(row.SnapshotJSON), &payload); err != nil {
		t.Fatal(err)
	}
	group := payload.Group
	if row.RelayStationID != inputs.station.ID || row.RangeKey != rangeKey || row.ScopeHash != scope || row.SnapshotVersion != 1 || !row.SnapshotAt.Equal(collectedAt) ||
		payload.StationID != inputs.station.ID || payload.Range != rangeKey || payload.ConfigurationKey != publicMonitorConfigurationKey(scope) || !payload.CollectedAt.Equal(collectedAt) ||
		group.ExternalID != id || !group.Enabled || !group.DataComplete || group.Stale || group.UpdatedAt.IsZero() || group.UpdatedAt.After(collectedAt) || !monitorGroupBucketsComplete(group) {
		t.Fatalf("invalid completed source-scoped group projection: row=%+v payload=%+v", row, payload)
	}
	for _, private := range []string{"fake-admin-key", inputs.station.APIKeyCipher, inputs.station.BaseURL, inputs.scope, "private-upstream-error-fixture"} {
		if strings.Contains(row.SnapshotJSON, private) {
			t.Fatalf("durable group projection contains private fixture field %q", private)
		}
	}
	return payload
}

func persistenceAssertPublic(t *testing.T, view PublicGroupMonitor, inputs publicMonitorInputs) {
	t.Helper()
	body, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"fake-admin-key", inputs.station.APIKeyCipher, inputs.station.BaseURL, inputs.scope, "private-upstream-error-fixture"} {
		if strings.Contains(string(body), private) {
			t.Fatalf("public projection contains private fixture field %q", private)
		}
	}
	if view.ConfigurationKey == "" || view.ConfigurationKey != publicMonitorConfigurationKey(inputs.scope) {
		t.Fatal("restored view has no current opaque configuration identity")
	}
}

func TestPublicMonitorPersistenceColdGETAndRestartKeepOriginalMetrics(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 1)
	original := persistenceCompleteView(inputs, time.Now().UTC().Add(-5*time.Minute).Truncate(time.Millisecond))
	row := persistenceSnapshot(t, inputs, original)
	store := &publicMonitorDurableFixture{row: &row}
	for restart := 0; restart < 2; restart++ {
		t.Run(fmt.Sprintf("service=%d", restart), func(t *testing.T) {
			steps := append(snapshotInputSteps(inputs), snapshotInputSteps(inputs)...)
			repo, _ := newDegradationRunSQL(t, steps...)
			service := NewService(repo, cipher)
			service.publicMonitorSnapshotStore = store
			t.Cleanup(service.StopMonitorBackgroundWork)
			arrived := make(chan struct{}, 4)
			service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
				arrived <- struct{}{}
				<-request.Context().Done()
				return nil, request.Context().Err()
			})}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			got, err := service.PublicGroupMonitorSnapshotForRange(ctx, inputs.station.ID, "90m")
			if err != nil {
				t.Fatal(err)
			}
			persistenceAssertHistorical(t, got, original)
			persistenceAssertPublic(t, got, inputs)
			if !got.Refreshing {
				t.Fatal("restored result did not start its silent refresh")
			}
			awaitSnapshotSignal(t, arrived)
			awaitSnapshotSignal(t, arrived)
			got.Groups[0].Name = "caller mutation"
			got.Groups[0].Calls[0].Model = "changed"
			*got.Groups[0].Calls[0].FirstTokenMS = 999
			*got.Groups[0].CacheRate = 0
			*got.Groups[0].LatestCallAt = time.Time{}
			got.Groups[0].Buckets[0].Total = 999
			*got.Groups[0].Buckets[0].Availability = 0
			second, err := service.PublicGroupMonitorSnapshotForRange(ctx, inputs.station.ID, "90m")
			if err != nil {
				t.Fatal(err)
			}
			persistenceAssertHistorical(t, second, original)
			for _, wrong := range []struct {
				key, scope string
				revision   uint64
			}{{"1:24h", inputs.scope, 0}, {"2:90m", inputs.scope, 0}, {"1:90m", "another-scope", 0}, {"1:90m", inputs.scope, 1}} {
				if _, ok := service.cachedPublicMonitorSnapshot(wrong.key, wrong.scope, wrong.revision, time.Now()); ok {
					t.Fatal("restored metrics crossed station/range/scope/revision")
				}
			}
			if len(service.monitorWindows) != 0 || len(service.usageCache) != 0 {
				t.Fatal("display-only restore fabricated private upstream coverage")
			}
		})
	}
	loads, writes, _ := store.observations()
	persistenceAssertLoads(t, loads, inputs, "90m", 2)
	if len(writes) != 0 {
		t.Fatalf("restart restored through a write: writes=%d", len(writes))
	}
}

func TestPublicMonitorPersistencePartialAttemptsKeepCompleteDiskAndRetention(t *testing.T) {
	_, inputs := snapshotFixtureInputs(t, 1)
	original := persistenceCompleteView(inputs, time.Now().UTC().Add(-5*time.Minute).Truncate(time.Millisecond))
	row := persistenceSnapshot(t, inputs, original)
	store := &publicMonitorDurableFixture{row: &row}
	service := persistenceService(t, inputs, store)
	config, _ := monitorWindowConfigFor("90m")
	beforeRestore := time.Now()
	if _, ok := service.restorePublicMonitorSnapshot(context.Background(), inputs, config, 0); !ok {
		t.Fatal("initial restore")
	}
	first := service.publicMonitorCache["1:90m"]
	if first.RetainUntil.Before(beforeRestore.Add(publicMonitorRetainTTL)) || first.RetainUntil.After(time.Now().Add(publicMonitorRetainTTL)) || !first.LastKnownUntil.Equal(first.RetainUntil) || !first.ExpiresAt.Equal(original.UpdatedAt) {
		t.Fatal("restored retention must start at insertion without renewing collection freshness")
	}
	if restored, ok := service.cachedPublicMonitorSnapshot("1:90m", inputs.scope, 0, first.ExpiresAt); !ok || !restored.Stale {
		t.Fatal("restored historical frame acquired fresh coverage")
	}
	for attempt := 0; attempt < 3; attempt++ {
		partial := clonePublicGroupMonitor(original)
		partial.UpdatedAt = time.Now().UTC().Add(time.Duration(attempt) * time.Millisecond)
		partial.Groups[0].DataComplete, partial.Groups[0].SuccessCount = false, attempt
		partial.Groups[0].CollectionIssue = "upstream_error"
		partial.Groups[0].Buckets[0].DataComplete = false
		if !service.storePublicMonitorRevision(1, "90m", partial, 0, inputs.scope) {
			t.Fatal("partial attempt rejected before retention could be tested")
		}
		service.persistPublicMonitorSnapshot(context.Background(), inputs, config, 0, partial)
		got, ok := service.cachedPublicMonitorSnapshot("1:90m", inputs.scope, 0, time.Now())
		if !ok {
			t.Fatal("complete retained projection disappeared")
		}
		persistenceAssertHistorical(t, got, original)
		entry := service.publicMonitorCache["1:90m"]
		if !entry.LastKnownUntil.Equal(first.LastKnownUntil) || !entry.LastKnownExpiresAt.Equal(first.LastKnownExpiresAt) {
			t.Fatal("partial attempt renewed the restored complete result")
		}
	}
	_, writes, _ := store.observations()
	if len(writes) != 0 || store.row.SnapshotJSON != row.SnapshotJSON || !store.row.SnapshotAt.Equal(row.SnapshotAt) {
		t.Fatal("partial collection replaced durable completed data")
	}
}

func TestPublicMonitorPersistencePublicGETChoosesCompleteOverNewerPartial(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 1)
	original := persistenceCompleteView(inputs, time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond))
	row := persistenceSnapshot(t, inputs, original)
	store := &publicMonitorDurableFixture{row: &row}
	repo, _ := newDegradationRunSQL(t, snapshotInputSteps(inputs)...)
	service := NewService(repo, cipher)
	service.publicMonitorSnapshotStore = store
	t.Cleanup(service.StopMonitorBackgroundWork)
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		<-request.Context().Done()
		return nil, request.Context().Err()
	})}
	partial := clonePublicGroupMonitor(original)
	partial.UpdatedAt, partial.Groups[0].DataComplete, partial.Groups[0].SuccessCount = time.Now().UTC(), false, 1
	service.storePublicMonitorRevision(1, "90m", partial, 0, inputs.scope)
	got, err := service.PublicGroupMonitorSnapshotForRange(context.Background(), 1, "90m")
	if err != nil {
		t.Fatal(err)
	}
	persistenceAssertHistorical(t, got, original)
	loads, _, _ := store.observations()
	persistenceAssertLoads(t, loads, inputs, "90m", 1)
}

func TestPublicMonitorPersistenceCompleteMemoryBeatsOlderDisk(t *testing.T) {
	_, inputs := snapshotFixtureInputs(t, 1)
	older := persistenceCompleteView(inputs, time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond))
	row := persistenceSnapshot(t, inputs, older)
	store := &publicMonitorDurableFixture{row: &row}
	service := persistenceService(t, inputs, store)
	newer := clonePublicGroupMonitor(older)
	newer.UpdatedAt = time.Now().UTC()
	newer.Groups[0].UpdatedAt, newer.Groups[0].collectedAt, newer.Groups[0].SuccessCount = newer.UpdatedAt, newer.UpdatedAt, 19
	service.storePublicMonitorRevision(1, "90m", newer, 0, inputs.scope)
	config, _ := monitorWindowConfigFor("90m")
	got, ok := service.restorePublicMonitorSnapshot(context.Background(), inputs, config, 0)
	if !ok || got.Stale || !got.UpdatedAt.Equal(newer.UpdatedAt) || got.Groups[0].SuccessCount != 19 {
		t.Fatalf("older disk displaced completed memory: %+v", got)
	}
	loads, _, _ := store.observations()
	if len(loads) != 0 {
		t.Fatal("fresh complete memory required a disk lookup")
	}
}

func TestPublicMonitorPersistenceRestoreRechecksConcurrentPublishAndRevision(t *testing.T) {
	for _, publish := range []string{"complete", "partial", "new_revision", "new_scope"} {
		t.Run(publish, func(t *testing.T) {
			_, inputs := snapshotFixtureInputs(t, 1)
			original := persistenceCompleteView(inputs, time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond))
			row := persistenceSnapshot(t, inputs, original)
			entered, release := make(chan struct{}), make(chan struct{})
			var once, enteredOnce sync.Once
			store := &publicMonitorDurableFixture{row: &row, loadHook: func(ctx context.Context) error {
				enteredOnce.Do(func() { close(entered) })
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}
			service := persistenceService(t, inputs, store)
			t.Cleanup(func() { once.Do(func() { close(release) }) })
			config, _ := monitorWindowConfigFor("90m")
			result := make(chan persistenceRestoreResult, 1)
			go func() {
				view, ok := service.restorePublicMonitorSnapshot(context.Background(), inputs, config, 0)
				result <- persistenceRestoreResult{view, ok}
			}()
			awaitSnapshotSignal(t, entered)
			newer := clonePublicGroupMonitor(original)
			newer.UpdatedAt = time.Now().UTC()
			newer.Groups[0].UpdatedAt, newer.Groups[0].collectedAt, newer.Groups[0].SuccessCount = newer.UpdatedAt, newer.UpdatedAt, 19
			switch publish {
			case "complete":
				service.storePublicMonitorRevision(1, "90m", newer, 0, inputs.scope)
			case "partial":
				newer.Groups[0].DataComplete = false
				service.storePublicMonitorRevision(1, "90m", newer, 0, inputs.scope)
			case "new_revision":
				service.invalidatePublicMonitor(1)
			case "new_scope":
				service.publicMonitorMu.Lock()
				service.publicMonitorScopes[1] = "new-source-scope"
				service.publicMonitorMu.Unlock()
			}
			once.Do(func() { close(release) })
			got := persistenceAwaitRestore(t, result)
			if publish == "new_revision" || publish == "new_scope" {
				if got.ok || len(service.publicMonitorCache) != 0 {
					t.Fatal("old restore published into changed configuration")
				}
			} else if publish == "complete" {
				if !got.ok || !got.view.UpdatedAt.Equal(newer.UpdatedAt) || got.view.Groups[0].SuccessCount != 19 {
					t.Fatalf("disk displaced concurrent complete: %+v", got)
				}
			} else {
				if !got.ok {
					t.Fatal("newer partial blocked complete restore")
				}
				persistenceAssertHistorical(t, got.view, original)
			}
		})
	}
}

func TestPublicMonitorPersistenceRejectsInvalidStoredProjection(t *testing.T) {
	_, inputs := snapshotFixtureInputs(t, 1)
	now := time.Now().UTC().Truncate(time.Millisecond)
	original := persistenceCompleteView(inputs, now.Add(-time.Minute))
	tests := []struct {
		name string
		row  func(*storage.RelayPublicMonitorSnapshot)
		view func(*PublicGroupMonitor)
	}{
		{name: "station key", row: func(row *storage.RelayPublicMonitorSnapshot) { row.RelayStationID++ }},
		{name: "range key", row: func(row *storage.RelayPublicMonitorSnapshot) { row.RangeKey = "24h" }},
		{name: "scope key", row: func(row *storage.RelayPublicMonitorSnapshot) { row.ScopeHash = strings.Repeat("a", 64) }},
		{name: "zero version", row: func(row *storage.RelayPublicMonitorSnapshot) { row.SnapshotVersion = 0 }},
		{name: "future version", row: func(row *storage.RelayPublicMonitorSnapshot) { row.SnapshotVersion = 2 }},
		{name: "zero stored time", row: func(row *storage.RelayPublicMonitorSnapshot) { row.SnapshotAt = time.Time{} }},
		{name: "future stored time", row: func(row *storage.RelayPublicMonitorSnapshot) { row.SnapshotAt = now.Add(time.Second) }},
		{name: "historical stored time mismatches collection", row: func(row *storage.RelayPublicMonitorSnapshot) {
			row.SnapshotAt = now.Add(-publicMonitorRetainTTL - time.Second)
		}},
		{name: "mismatched stored time", row: func(row *storage.RelayPublicMonitorSnapshot) { row.SnapshotAt = row.SnapshotAt.Add(time.Second) }},
		{name: "empty JSON", row: func(row *storage.RelayPublicMonitorSnapshot) { row.SnapshotJSON = "" }},
		{name: "corrupt JSON", row: func(row *storage.RelayPublicMonitorSnapshot) { row.SnapshotJSON = "{" }},
		{name: "null JSON", row: func(row *storage.RelayPublicMonitorSnapshot) { row.SnapshotJSON = "null" }},
		{name: "array JSON", row: func(row *storage.RelayPublicMonitorSnapshot) { row.SnapshotJSON = "[]" }},
		{name: "oversized JSON", row: func(row *storage.RelayPublicMonitorSnapshot) {
			row.SnapshotJSON = strings.Repeat(" ", storage.MaxRelayPublicMonitorSnapshotBytes+1)
		}},
		{name: "station identity", view: func(view *PublicGroupMonitor) { view.StationID++ }},
		{name: "view range", view: func(view *PublicGroupMonitor) { view.Range = "7d" }},
		{name: "configuration identity", view: func(view *PublicGroupMonitor) { view.ConfigurationKey = "another-generation" }},
		{name: "zero collection time", view: func(view *PublicGroupMonitor) { view.UpdatedAt = time.Time{} }},
		{name: "future collection time", view: func(view *PublicGroupMonitor) { view.UpdatedAt = now.Add(time.Second) }},
		{name: "historical collection time mismatches stored time", row: func(row *storage.RelayPublicMonitorSnapshot) {
			view := clonePublicGroupMonitor(original)
			view.UpdatedAt = now.Add(-publicMonitorRetainTTL - time.Second)
			row.SnapshotJSON = persistenceSnapshot(t, inputs, view).SnapshotJSON
		}},
		{name: "stale persisted view", view: func(view *PublicGroupMonitor) { view.Stale = true }},
		{name: "refreshing persisted view", view: func(view *PublicGroupMonitor) { view.Refreshing = true }},
		{name: "missing group", view: func(view *PublicGroupMonitor) { view.Groups = nil }},
		{name: "extra group", view: func(view *PublicGroupMonitor) { view.Groups = append(view.Groups, view.Groups[0]) }},
		{name: "group ID", view: func(view *PublicGroupMonitor) { view.Groups[0].ExternalID++ }},
		{name: "group enabled", view: func(view *PublicGroupMonitor) { view.Groups[0].Enabled = false }},
		{name: "partial collection", view: func(view *PublicGroupMonitor) { view.Groups[0].DataComplete = false }},
	}
	config, _ := monitorWindowConfigFor("90m")
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			view := clonePublicGroupMonitor(original)
			if test.view != nil {
				test.view(&view)
			}
			row := persistenceSnapshot(t, inputs, view)
			if test.row != nil {
				test.row(&row)
			}
			if got, ok := decodePersistedPublicMonitorSnapshot(row, inputs, config, now); ok {
				t.Fatalf("invalid persisted projection accepted: %+v", got)
			}
		})
	}
	group := inputs.groups[0]
	group.ExternalID, group.Name = 43, "Second"
	inputs.groups = append(inputs.groups, group)
	inputs.scope = publicMonitorScope(inputs.station, inputs.groups)
	ordered := persistenceCompleteView(inputs, now.Add(-time.Minute))
	ordered.Groups[0], ordered.Groups[1] = ordered.Groups[1], ordered.Groups[0]
	if got, ok := decodePersistedPublicMonitorSnapshot(persistenceSnapshot(t, inputs, ordered), inputs, config, now); !ok || got.Groups[0].ExternalID != inputs.groups[0].ExternalID || got.Groups[1].ExternalID != inputs.groups[1].ExternalID {
		t.Fatal("stored groups were not projected into current display order")
	}
}

type persistenceRestoreResult struct {
	view PublicGroupMonitor
	ok   bool
}

func persistenceAwaitRestore(t *testing.T, result <-chan persistenceRestoreResult) persistenceRestoreResult {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(3 * time.Second):
		t.Fatal("restore did not finish")
		return persistenceRestoreResult{}
	}
}

// Done is evaluated after DoChan has registered this waiter. It gives the test
// an exact barrier without sleeps or assumptions about goroutine scheduling.
type persistenceWaitingContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (ctx *persistenceWaitingContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func TestPublicMonitorPersistenceRestoreSingleflightOutlivesCallerAndClonesWaiters(t *testing.T) {
	_, inputs := snapshotFixtureInputs(t, 1)
	original := persistenceCompleteView(inputs, time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond))
	row := persistenceSnapshot(t, inputs, original)
	entered, release := make(chan struct{}), make(chan struct{})
	var once, enteredOnce sync.Once
	store := &publicMonitorDurableFixture{row: &row, loadHook: func(ctx context.Context) error {
		enteredOnce.Do(func() { close(entered) })
		select {
		case <-release:
			return ctx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	service := persistenceService(t, inputs, store)
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	config, _ := monitorWindowConfigFor("90m")
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	first := make(chan persistenceRestoreResult, 1)
	go func() {
		view, ok := service.restorePublicMonitorSnapshot(firstCtx, inputs, config, 0)
		first <- persistenceRestoreResult{view, ok}
	}()
	awaitSnapshotSignal(t, entered)
	cancelFirst()
	if persistenceAwaitRestore(t, first).ok {
		t.Fatal("canceled caller still received a restore")
	}
	results := []chan persistenceRestoreResult{make(chan persistenceRestoreResult, 1), make(chan persistenceRestoreResult, 1)}
	for _, result := range results {
		waitCtx := &persistenceWaitingContext{Context: context.Background(), waiting: make(chan struct{})}
		go func() {
			view, ok := service.restorePublicMonitorSnapshot(waitCtx, inputs, config, 0)
			result <- persistenceRestoreResult{view, ok}
		}()
		awaitSnapshotSignal(t, waitCtx.waiting)
	}
	once.Do(func() { close(release) })
	left, right := persistenceAwaitRestore(t, results[0]), persistenceAwaitRestore(t, results[1])
	if !left.ok || !right.ok {
		t.Fatal("first caller cancellation poisoned service-owned restore")
	}
	persistenceAssertHistorical(t, left.view, original)
	left.view.Groups[0].Calls[0].Model = "caller mutation"
	*left.view.Groups[0].Buckets[0].Availability = 0
	*left.view.Groups[0].CacheRate = 0
	persistenceAssertHistorical(t, right.view, original)
	cached, ok := service.cachedPublicMonitorSnapshot("1:90m", inputs.scope, 0, time.Now())
	if !ok {
		t.Fatal("shared restore did not populate cache")
	}
	persistenceAssertHistorical(t, cached, original)
	loads, _, _ := store.observations()
	persistenceAssertLoads(t, loads, inputs, "90m", 1)
}

func TestPublicMonitorPersistenceStopCancelsAndJoinsRestore(t *testing.T) {
	_, inputs := snapshotFixtureInputs(t, 1)
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	store := &publicMonitorDurableFixture{loadHook: func(ctx context.Context) error {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-release // model driver cleanup that Stop must also join
		return ctx.Err()
	}}
	service := persistenceService(t, inputs, store)
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	config, _ := monitorWindowConfigFor("90m")
	result := make(chan persistenceRestoreResult, 1)
	go func() {
		view, ok := service.restorePublicMonitorSnapshot(context.Background(), inputs, config, 0)
		result <- persistenceRestoreResult{view, ok}
	}()
	awaitSnapshotSignal(t, entered)
	stopped := make(chan struct{})
	go func() { service.StopMonitorBackgroundWork(); close(stopped) }()
	awaitSnapshotSignal(t, canceled)
	select {
	case <-stopped:
		t.Fatal("Stop returned before durable restore exited")
	default:
	}
	once.Do(func() { close(release) })
	awaitSnapshotSignal(t, stopped)
	if persistenceAwaitRestore(t, result).ok {
		t.Fatal("canceled restore published data")
	}
	if _, ok := service.restorePublicMonitorSnapshot(context.Background(), inputs, config, 0); ok {
		t.Fatal("restore started after Stop")
	}
	loads, _, _ := store.observations()
	if len(loads) != 1 {
		t.Fatalf("new database work after Stop: %d loads", len(loads))
	}
}

func TestPublicMonitorPersistenceRestoreMissesAreBoundedAndReadOnly(t *testing.T) {
	_, inputs := snapshotFixtureInputs(t, 1)
	for _, kind := range []string{"missing", "error", "invalid"} {
		t.Run(kind, func(t *testing.T) {
			store := &publicMonitorDurableFixture{}
			if kind == "error" {
				store.loadHook = func(context.Context) error { return errors.New("isolated database failure") }
			}
			if kind == "invalid" {
				row := storage.RelayPublicMonitorSnapshot{SnapshotVersion: 99}
				store.row = &row
			}
			service := persistenceService(t, inputs, store)
			config, _ := monitorWindowConfigFor("90m")
			for attempt := 0; attempt < 2; attempt++ {
				if _, ok := service.restorePublicMonitorSnapshot(context.Background(), inputs, config, 0); ok {
					t.Fatal("invalid/missing store data restored")
				}
			}
			loads, writes, prunes := store.observations()
			if kind == "error" {
				if len(loads) != 1 || loads[0].scope != inputs.scope || loads[0].stationID != inputs.station.ID || loads[0].rangeKey != config.key {
					t.Fatalf("database error should stop scoped restore reads: %+v", loads)
				}
			} else {
				persistenceAssertLoads(t, loads, inputs, config.key, 1, kind == "missing")
			}
			if len(writes) != 0 || len(prunes) != 0 || len(service.publicMonitorCache) != 0 {
				t.Fatalf("miss mutated state: loads=%d writes=%d prunes=%d", len(loads), len(writes), len(prunes))
			}
		})
	}
}

func TestPublicMonitorPersistenceSavesOnlyAcceptedCompleteExactScope(t *testing.T) {
	_, inputs := snapshotFixtureInputs(t, 1)
	config, _ := monitorWindowConfigFor("90m")
	original := persistenceCompleteView(inputs, time.Now().UTC().Add(-time.Second).Truncate(time.Millisecond))
	store := &publicMonitorDurableFixture{}
	service := persistenceService(t, inputs, store)
	view := clonePublicGroupMonitor(original)
	view.Refreshing = true
	if !service.storePublicMonitorRevision(1, "90m", view, 0, inputs.scope) {
		t.Fatal("publish complete")
	}
	before := time.Now()
	var saveDeadline time.Time
	store.saveHook = func(ctx context.Context, row storage.RelayPublicMonitorSnapshot) error {
		var ok bool
		saveDeadline, ok = ctx.Deadline()
		if !ok || !saveDeadline.After(before) || saveDeadline.After(before.Add(2*time.Second+20*time.Millisecond)) {
			t.Error("durable write has no two-second bound")
		}
		return nil
	}
	store.pruneHook = func(ctx context.Context, now time.Time) error {
		deadline, _ := ctx.Deadline()
		if !deadline.Equal(saveDeadline) || now.Before(before) {
			t.Error("prune did not share the bounded write context")
		}
		return nil
	}
	service.persistPublicMonitorSnapshot(context.Background(), inputs, config, 0, view)
	_, writes, prunes := store.observations()
	if len(writes) != 1 || len(prunes) != 1 {
		t.Fatalf("writes=%d prunes=%d", len(writes), len(prunes))
	}
	row := writes[0]
	if row.RelayStationID != 1 || row.RangeKey != "90m" || row.ScopeHash != inputs.scope || row.SnapshotVersion != 1 || !row.SnapshotAt.Equal(original.UpdatedAt) {
		t.Fatalf("bad durable identity/time: %+v", row)
	}
	var saved PublicGroupMonitor
	if err := json.Unmarshal([]byte(row.SnapshotJSON), &saved); err != nil {
		t.Fatal(err)
	}
	want := clonePublicGroupMonitor(original)
	want.Groups[0].FailureSummary, want.Groups[0].collectedAt = "", time.Time{}
	if saved.Stale || saved.Refreshing || !reflect.DeepEqual(saved, want) {
		t.Fatalf("saved view lost complete metrics or kept transient state: %+v", saved)
	}
	persistenceAssertPublic(t, saved, inputs)
	view.StationName = "same-timestamp presentation change"
	service.persistPublicMonitorSnapshot(context.Background(), inputs, config, 0, view)
	_, writes, prunes = store.observations()
	if len(writes) != 2 || len(prunes) != 1 {
		t.Fatal("successful writes did not throttle hourly pruning")
	}
	stored, ok := store.storedSnapshot(inputs.station.ID, config.key, inputs.scope)
	if !ok || stored.SnapshotJSON != row.SnapshotJSON || !stored.SnapshotAt.Equal(row.SnapshotAt) {
		t.Fatal("same-timestamp write changed the original durable projection")
	}
}

func TestPublicMonitorPersistenceRejectsUnacceptedWrites(t *testing.T) {
	_, originalInputs := snapshotFixtureInputs(t, 1)
	for _, kind := range []string{"partial", "stale", "no cache", "revision race", "scope race", "wrong station", "wrong range", "zero timestamp", "superseded complete", "oversized projection", "invalid numeric JSON"} {
		t.Run(kind, func(t *testing.T) {
			inputs := originalInputs
			view := persistenceCompleteView(inputs, time.Now().UTC().Add(-time.Second))
			store := &publicMonitorDurableFixture{}
			service := persistenceService(t, inputs, store)
			service.storePublicMonitorRevision(1, "90m", view, 0, inputs.scope)
			config, _ := monitorWindowConfigFor("90m")
			switch kind {
			case "partial":
				view.Groups[0].DataComplete = false
			case "stale":
				view.Stale = true
			case "no cache":
				delete(service.publicMonitorCache, "1:90m")
			case "revision race":
				service.invalidatePublicMonitor(1)
			case "scope race":
				inputs.scope = strings.Repeat("a", 64)
			case "wrong station":
				view.StationID++
			case "wrong range":
				view.Range = "24h"
			case "zero timestamp":
				view.UpdatedAt = time.Time{}
			case "superseded complete":
				newer := clonePublicGroupMonitor(view)
				newer.UpdatedAt = time.Now().UTC()
				newer.Groups[0].UpdatedAt, newer.Groups[0].collectedAt = newer.UpdatedAt, newer.UpdatedAt
				service.storePublicMonitorRevision(1, "90m", newer, 0, inputs.scope)
			case "oversized projection":
				view.Groups[0].Description = strings.Repeat("x", storage.MaxRelayPublicMonitorSnapshotBytes+1)
			case "invalid numeric JSON":
				view.Groups[0].RateMultiplier = math.NaN()
			}
			service.persistPublicMonitorSnapshot(context.Background(), inputs, config, 0, view)
			_, writes, prunes := store.observations()
			if len(writes) != 0 || len(prunes) != 0 {
				t.Fatalf("unaccepted view wrote durable state: writes=%d prunes=%d", len(writes), len(prunes))
			}
		})
	}
}

func TestPublicMonitorPersistenceWriteErrorsAndDeadline(t *testing.T) {
	_, inputs := snapshotFixtureInputs(t, 1)
	config, _ := monitorWindowConfigFor("90m")
	for _, kind := range []string{"database error", "blocked write", "canceled parent", "prune error"} {
		t.Run(kind, func(t *testing.T) {
			view := persistenceCompleteView(inputs, time.Now().UTC())
			store := &publicMonitorDurableFixture{}
			service := persistenceService(t, inputs, store)
			service.storePublicMonitorRevision(1, "90m", view, 0, inputs.scope)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch kind {
			case "database error":
				store.saveHook = func(context.Context, storage.RelayPublicMonitorSnapshot) error {
					return errors.New("isolated write failure")
				}
			case "blocked write":
				store.saveHook = func(ctx context.Context, _ storage.RelayPublicMonitorSnapshot) error {
					<-ctx.Done()
					if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
						t.Error("write bound did not cancel fixture")
					}
					return ctx.Err()
				}
			case "canceled parent":
				cancel()
			case "prune error":
				store.pruneHook = func(context.Context, time.Time) error { return errors.New("isolated prune failure") }
			}
			started := time.Now()
			service.persistPublicMonitorSnapshot(ctx, inputs, config, 0, view)
			if time.Since(started) > 3*time.Second {
				t.Fatal("durable write exceeded its two-second budget")
			}
			_, writes, prunes := store.observations()
			if len(writes) != 1 {
				t.Fatalf("writes=%d", len(writes))
			}
			if kind == "prune error" {
				if len(prunes) != 1 || !service.publicMonitorSnapshotPrunedAt.IsZero() || store.row == nil {
					t.Fatal("prune failure erased save or suppressed retry")
				}
			} else if len(prunes) != 0 || store.row != nil {
				t.Fatal("failed save pruned or replaced durable state")
			}
		})
	}
}

func TestPublicMonitorPersistenceSuccessfulBackgroundRefreshSavesNewComplete(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 1)
	original := persistenceCompleteView(inputs, time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond))
	row := persistenceSnapshot(t, inputs, original)
	saved, release := make(chan struct{}, 1), make(chan struct{})
	var once sync.Once
	store := &publicMonitorDurableFixture{row: &row, saveHook: func(_ context.Context, snapshot storage.RelayPublicMonitorSnapshot) error {
		if snapshot.ScopeHash == inputs.scope && snapshot.SnapshotAt.After(original.UpdatedAt) {
			select {
			case saved <- struct{}{}:
			default:
			}
		}
		return nil
	}}
	repo, _ := newDegradationRunSQL(t, snapshotInputSteps(inputs)...)
	service := NewService(repo, cipher)
	service.publicMonitorSnapshotStore = store
	t.Cleanup(service.StopMonitorBackgroundWork)
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		select {
		case <-release:
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"items":[],"total":0,"pages":1}}`))}, nil
	})}
	got, err := service.PublicGroupMonitorSnapshotForRange(context.Background(), 1, "90m")
	if err != nil {
		t.Fatal(err)
	}
	persistenceAssertHistorical(t, got, original)
	once.Do(func() { close(release) })
	awaitSnapshotSignal(t, saved)
	awaitSnapshotRefreshFinished(t, service, fmt.Sprintf("1:90m:0:%s", inputs.scope))
	_, writes, _ := store.observations()
	if len(writes) != 3 || writes[1].ScopeHash != inputs.scope || !writes[1].SnapshotAt.After(original.UpdatedAt) {
		t.Fatalf("background refresh did not save peer/complete frame/tail in order: writes=%+v", writes)
	}
	var fresh PublicGroupMonitor
	if err := json.Unmarshal([]byte(writes[1].SnapshotJSON), &fresh); err != nil {
		t.Fatal(err)
	}
	if !publicMonitorComplete(fresh) || fresh.Stale || fresh.Refreshing || fresh.Groups[0].SuccessCount != 0 || !fresh.UpdatedAt.Equal(writes[1].SnapshotAt) {
		t.Fatalf("background persisted a partial/transient projection: %+v", fresh)
	}
	persistenceAssertPublic(t, fresh, inputs)
	id := inputs.groups[0].ExternalID
	first := persistenceAssertGroupWrite(t, writes[0], inputs, "90m", id, fresh.UpdatedAt)
	tail := persistenceAssertGroupWrite(t, writes[2], inputs, "90m", id, fresh.UpdatedAt)
	if !first.Group.UpdatedAt.Equal(fresh.Groups[0].UpdatedAt) || !tail.Group.UpdatedAt.Equal(first.Group.UpdatedAt) || first.Group.SuccessCount != 0 || tail.Group.SuccessCount != 0 {
		t.Fatal("early/tail peer projections changed the actual completed frame or metrics")
	}
	storedWhole, ok := store.storedSnapshot(inputs.station.ID, "90m", inputs.scope)
	if !ok || storedWhole.SnapshotJSON != writes[1].SnapshotJSON || !storedWhole.SnapshotAt.Equal(fresh.UpdatedAt) {
		t.Fatal("source-scoped peer writes displaced the complete exact-set frame")
	}
	storedGroup, ok := store.storedSnapshot(inputs.station.ID, "90m", writes[0].ScopeHash)
	if !ok || storedGroup.SnapshotJSON != writes[0].SnapshotJSON || !storedGroup.SnapshotAt.Equal(fresh.UpdatedAt) {
		t.Fatal("same-timestamp tail write replaced the original completed peer")
	}
}
