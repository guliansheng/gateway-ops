package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func monitorReconfigureInputs(inputs publicMonitorInputs, ids ...int64) publicMonitorInputs {
	changed := publicMonitorInputs{station: inputs.station}
	for _, id := range ids {
		group := inputs.groups[0]
		group.ExternalID, group.Name = id, fmt.Sprintf("Group %d", id)
		changed.groups = append(changed.groups, group)
	}
	changed.scope = publicMonitorScope(changed.station, changed.groups)
	return changed
}

func observeMonitorFixture(service *Service, inputs publicMonitorInputs) {
	service.publicMonitorConfigMu.Lock()
	defer service.publicMonitorConfigMu.Unlock()
	service.publicMonitorMu.Lock()
	defer service.publicMonitorMu.Unlock()
	service.observePublicMonitorInputsLocked(inputs)
}

func TestPublicMonitorReconfigurePreservesPeersAndPrivateCoverage(t *testing.T) {
	for _, ids := range [][]int64{{42, 44}, {42, 43, 44}, {42}} {
		t.Run(fmt.Sprint(ids), func(t *testing.T) {
			inputs := summarySnapshotInputs(t, 2)
			service := &Service{}
			observeMonitorFixture(service, inputs)
			at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
			original := summarySnapshotCompleteView(inputs, at)
			if !service.storePublicMonitorRevision(inputs.station.ID, "90m", original, 0, inputs.scope) {
				t.Fatal("publish original")
			}
			config, _ := monitorWindowConfigFor("90m")
			window := monitorWindowSnapshot{Start: monitorWindowStart(at, config), End: at, FullReadAt: at, FullReadCompletedAt: at,
				Events: []monitorEvent{{groupID: 42, rowID: 11, createdAt: at.Add(-time.Second), success: true}}}
			key := monitorWindowCacheKey(inputs.station.BaseURL, "fake-admin-key", 42, monitorFetchUsage, config.key)
			service.storeMonitorWindow(key, window)
			beforeWindow := service.monitorWindows[key]
			beforeEntry := service.publicMonitorCache["1:90m"]
			worker, cancel := context.WithCancel(context.Background())
			defer cancel()
			refreshKey := fmt.Sprintf("1:90m:0:%s", inputs.scope)
			refresh := &publicMonitorRefresh{running: true, revision: 0, scope: inputs.scope, cancel: cancel}
			service.publicMonitorRefreshes = map[string]*publicMonitorRefresh{refreshKey: refresh, "1:24h:idle": {nextAttempt: time.Now().Add(time.Hour)}}
			changed := monitorReconfigureInputs(inputs, ids...)
			observeMonitorFixture(service, changed)
			if service.monitorRevision(1) != 1 || worker.Err() == nil || service.publicMonitorRefreshes[refreshKey] != refresh || len(service.publicMonitorRefreshes) != 1 {
				t.Fatal("new set did not cancel obsolete work or released its running capacity before cleanup")
			}
			view, found := service.cachedPublicMonitorSnapshot("1:90m", changed.scope, 1, time.Now())
			if !found || !view.Stale || view.SummaryComplete || view.LastCompleteSummary != nil || view.Summary.Unknown != len(ids) || !view.UpdatedAt.Equal(at) || view.ConfigurationKey != publicMonitorConfigurationKey(changed.scope) || len(view.Groups) != len(ids) {
				t.Fatalf("invalid new set projection: found=%v view=%+v", found, view)
			}
			for i, group := range view.Groups {
				if group.ExternalID != ids[i] {
					t.Fatal("deleted group remained visible or new order was lost")
				}
				if group.ExternalID == 44 {
					if group.DataComplete || !group.UpdatedAt.IsZero() || group.CacheRate != nil {
						t.Fatal("new group borrowed history")
					}
				} else if !group.DataComplete || !group.Stale || !group.UpdatedAt.Equal(at) || !group.collectedAt.Equal(at) || group.SuccessCount != original.Groups[i].SuccessCount {
					t.Fatal("unchanged peer lost original metrics/capture time")
				}
			}
			entry := service.publicMonitorCache["1:90m"]
			if !entry.ExpiresAt.IsZero() || !entry.RetainUntil.Equal(beforeEntry.RetainUntil) || entry.LastKnown != nil || !reflect.DeepEqual(service.monitorWindows[key], beforeWindow) {
				t.Fatal("reconfigure changed original retention/watermark or retained an old-set summary")
			}
			if service.storePublicMonitorRevision(1, "90m", original, 0, inputs.scope) {
				t.Fatal("old worker published into new set")
			}
			// Mutating a response must not mutate either the original or current cache.
			view.Groups[0].Buckets[0].Total = 999
			if original.Groups[0].Buckets[0].Total == 999 || service.publicMonitorCache["1:90m"].View.Groups[0].Buckets[0].Total == 999 {
				t.Fatal("reprojection borrowed mutable backing arrays")
			}
			observeMonitorFixture(service, inputs)
			if service.monitorRevision(1) != 2 || service.storePublicMonitorRevision(1, "90m", original, 0, inputs.scope) {
				t.Fatal("A -> B -> A admitted an obsolete generation")
			}
		})
	}
}

func TestPublicMonitorReconfigureMetadataKeepsRunningWorkAndRetry(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	service := &Service{}
	observeMonitorFixture(service, inputs)
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	original := summarySnapshotCompleteView(inputs, at)
	service.storePublicMonitorRevision(1, "90m", original, 0, inputs.scope)
	before := service.publicMonitorCache["1:90m"]
	worker, cancel := context.WithCancel(context.Background())
	defer cancel()
	refreshKey := fmt.Sprintf("1:90m:0:%s", inputs.scope)
	deadline := time.Now().Add(time.Minute)
	refresh := &publicMonitorRefresh{running: true, revision: 0, scope: inputs.scope, cancel: cancel, nextAttempt: deadline}
	service.publicMonitorRefreshes = map[string]*publicMonitorRefresh{refreshKey: refresh}
	changed := inputs
	changed.groups = append([]storage.RelayGroup(nil), inputs.groups...)
	changed.station.Name = "Renamed station"
	changed.groups[0].Name, changed.groups[0].Description = "New name", "new description"
	changed.groups[0].Platform, changed.groups[0].Status = "anthropic", "disabled"
	changed.groups[0].RateMultiplier, changed.groups[0].SortOrder = .2, 9
	changed.scope = publicMonitorScope(changed.station, changed.groups)
	observeMonitorFixture(service, changed)
	if service.monitorRevision(1) != 0 || worker.Err() != nil || !reflect.DeepEqual(service.publicMonitorCache["1:90m"], before) || !refresh.nextAttempt.Equal(deadline) {
		t.Fatal("display-only edit expired/canceled completed or running collection")
	}
	projected, found := projectPublicMonitorMetadata(original, changed)
	if !found || projected.Groups[0].Name != "New name" || projected.Groups[0].Status != "disabled" || !projected.Groups[0].UpdatedAt.Equal(at) || projected.Groups[0].Buckets[0].Total != original.Groups[0].Buckets[0].Total {
		t.Fatal("display edit did not immediately project metadata onto original metrics")
	}
}

func TestPublicMonitorReconfigureSourceChangeCannotBorrowHistory(t *testing.T) {
	for _, field := range []string{"station", "endpoint", "credential"} {
		t.Run(field, func(t *testing.T) {
			inputs := summarySnapshotInputs(t, 2)
			service := &Service{}
			observeMonitorFixture(service, inputs)
			service.storePublicMonitorRevision(1, "90m", summarySnapshotCompleteView(inputs, time.Now().Add(-time.Minute)), 0, inputs.scope)
			changed := inputs
			switch field {
			case "station":
				changed.station.ID = 2
			case "endpoint":
				changed.station.BaseURL = "https://other-offline.invalid"
			case "credential":
				changed.station.APIKeyCipher = "other-ciphertext"
			}
			changed.scope = publicMonitorScope(changed.station, changed.groups)
			observeMonitorFixture(service, changed)
			if _, found := service.cachedPublicMonitorSnapshot(fmt.Sprintf("%d:90m", changed.station.ID), changed.scope, service.monitorRevision(changed.station.ID), time.Now()); found {
				t.Fatal("new private source borrowed old group metrics")
			}
		})
	}
}

func TestPublicMonitorReconfigureRestoresValidatedPriorSetsAcrossRestart(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	config, _ := monitorWindowConfigFor("90m")
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	original := summarySnapshotCompleteView(inputs, at)
	row := persistenceSnapshot(t, inputs, original)
	changed := monitorReconfigureInputs(inputs, 42, 44)
	store := &summarySnapshotLegacyStore{candidates: []storage.RelayPublicMonitorSnapshot{row}}
	service := &Service{publicMonitorSnapshotStore: store, publicMonitorScopes: map[uint]string{1: changed.scope}}
	for restart := 0; restart < 2; restart++ {
		service = &Service{publicMonitorSnapshotStore: store, publicMonitorScopes: map[uint]string{1: changed.scope}}
		got, found := service.restorePublicMonitorSnapshot(context.Background(), changed, config, 0)
		if !found || len(got.Groups) != 2 || !got.Groups[0].DataComplete || !got.Groups[0].Stale || got.Groups[1].DataComplete || !got.Groups[0].UpdatedAt.Equal(at) || !got.Groups[0].collectedAt.Equal(at) || got.SummaryComplete || got.LastCompleteSummary != nil || got.ConfigurationKey != publicMonitorConfigurationKey(changed.scope) {
			t.Fatalf("restart failed to recover only owned peer history: %+v found=%v", got, found)
		}
		if len(service.monitorWindows) != 0 {
			t.Fatal("display restore manufactured private collection watermarks")
		}
		service.StopMonitorBackgroundWork()
	}
	if !reflect.DeepEqual(store.candidates[0], row) {
		t.Fatal("recovery rewrote original stored configuration or timestamp")
	}
	for _, field := range []string{"station", "endpoint", "credential", "mixed", "duplicate", "future", "scope", "key"} {
		t.Run(field, func(t *testing.T) {
			candidate, requested := row, changed
			view := clonePublicGroupMonitor(original)
			switch field {
			case "station":
				requested.station.ID = 2
			case "endpoint":
				requested.station.BaseURL = "https://other-offline.invalid"
			case "credential":
				requested.station.APIKeyCipher = "other-ciphertext"
			case "mixed":
				view.SummaryComplete = false
			case "duplicate":
				view.Groups[1].ExternalID = view.Groups[0].ExternalID
			case "future":
				candidate.SnapshotAt = time.Now().Add(time.Hour)
			case "scope":
				candidate.ScopeHash = "unverified"
			case "key":
				view.ConfigurationKey = "unverified"
			}
			encoded, err := json.Marshal(view)
			if err != nil {
				t.Fatal(err)
			}
			candidate.SnapshotJSON = string(encoded)
			requested.scope = publicMonitorScope(requested.station, requested.groups)
			badStore := &summarySnapshotLegacyStore{candidates: []storage.RelayPublicMonitorSnapshot{candidate}}
			s := &Service{publicMonitorSnapshotStore: badStore}
			if _, found := s.restoreReconfiguredPublicMonitorSnapshot(context.Background(), requested, config); found {
				t.Fatal("unverified prior-set candidate restored metrics")
			}
		})
	}
}

func TestPublicMonitorReconfigureLegacyGroupRowsStayExactSet(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	config, _ := monitorWindowConfigFor("90m")
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	original := summarySnapshotCompleteView(inputs, at)
	group := original.Groups[0]
	scope := publicMonitorGroupScope(inputs.scope, group.ExternalID)
	payload := persistedPublicMonitorGroup{inputs.station.ID, config.key, publicMonitorConfigurationKey(inputs.scope), at, group}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	store := &monitorGroupHistoryStore{rows: map[string]storage.RelayPublicMonitorSnapshot{scope: {RelayStationID: inputs.station.ID, RangeKey: config.key, ScopeHash: scope, SnapshotVersion: 1, SnapshotJSON: string(encoded), SnapshotAt: at}}}
	s := &Service{publicMonitorSnapshotStore: store}
	if view, found := s.restorePublicMonitorGroups(context.Background(), inputs, config); !found || !view.Groups[0].DataComplete || !view.Groups[0].collectedAt.Equal(at) {
		t.Fatal("exact old per-group row stopped restoring")
	}
	changed := monitorReconfigureInputs(inputs, 42, 44)
	if _, found := s.restorePublicMonitorGroups(context.Background(), changed, config); found {
		t.Fatal("legacy row identity was widened without private source proof")
	}
}
