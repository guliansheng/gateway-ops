package relay

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// All writes and HTTP requests belong to a disposable schema and local fixture.
// No application DSN, production configuration or paid model probe is consulted.
func monitorReconfigurePostgresFixture(t *testing.T, handler http.HandlerFunc) (*stationWorkPGFixture, publicMonitorInputs) {
	t.Helper()
	f := newStationWorkPGFixture(t, handler)
	groups := []storage.RelayGroup{
		{RelayStationID: f.station.ID, ExternalID: 42, Name: "A", Status: "active", Platform: "openai", RateMultiplier: 1, MonitorEnabled: true, ModelPricingEnabled: false},
		{RelayStationID: f.station.ID, ExternalID: 43, Name: "B", Status: "active", Platform: "openai", RateMultiplier: 1, MonitorEnabled: true, ModelPricingEnabled: false},
		{RelayStationID: f.station.ID, ExternalID: 44, Name: "C", Status: "active", Platform: "openai", RateMultiplier: 1, MonitorEnabled: false, ModelPricingEnabled: false},
	}
	for i := range groups {
		if err := f.db.Create(&groups[i]).Error; err != nil {
			t.Fatal(err)
		}
		// GORM's defaults apply on insert; use an explicit local fixture update.
		if err := f.db.Model(&groups[i]).Updates(map[string]any{"monitor_enabled": i < 2, "model_pricing_enabled": false}).Error; err != nil {
			t.Fatal(err)
		}
	}
	inputs, revision, err := f.svc.monitorInputs(context.Background(), f.station.ID)
	if err != nil || revision != 0 || len(inputs.groups) != 2 {
		t.Fatalf("fixture monitor configuration failed: groups=%d revision=%d error=%v", len(inputs.groups), revision, err)
	}
	return f, inputs
}

func TestPublicMonitorReconfigurePostgresDisplayEditsDoNotCancelRealCollection(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var startOnce, releaseOnce sync.Once
	var canceled atomic.Int32
	f, inputs := monitorReconfigurePostgresFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/admin/groups/") {
			stationWorkRespond(w, map[string]any{})
			return
		}
		if r.URL.Path == "/api/v1/admin/usage" {
			startOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-r.Context().Done():
				canceled.Add(1)
				return
			}
			stationWorkRespond(w, remoteUsagePage{Page: 1, Pages: 1, Items: []remoteUsage{}})
			return
		}
		if r.URL.Path == "/api/v1/admin/ops/request-errors" {
			stationWorkRespond(w, remoteRequestErrorPage{Page: 1, Pages: 1, Items: []remoteRequestError{}})
			return
		}
		t.Errorf("unexpected fixture route %s %s", r.Method, r.URL.Path)
		w.WriteHeader(400)
	})
	defer releaseOnce.Do(func() { close(release) })
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	f.svc.storePublicMonitorRevision(f.station.ID, "90m", persistenceCompleteView(inputs, at), 0, inputs.scope)
	config, _ := monitorWindowConfigFor("90m")
	if !f.svc.queuePublicMonitorRefresh(inputs, config, 0) {
		t.Fatal("real background collection did not start")
	}
	awaitSnapshotSignal(t, started)
	name, description, rate, pricing := "Renamed", "Description", .3, true
	for _, update := range []GroupUpdateInput{{Name: &name}, {Description: &description}, {RateMultiplier: &rate}, {ModelPricingEnabled: &pricing}, {ModelTypes: &[]string{"gpt"}}} {
		if _, err := f.svc.UpdateGroup(context.Background(), f.station.ID, 42, update); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.svc.UpdateGroupSortOrders(context.Background(), f.station.ID, []GroupSortOrderUpdate{{ID: 42, SortOrder: 2}, {ID: 43, SortOrder: 1}, {ID: 44, SortOrder: 0}}); err != nil {
		t.Fatal(err)
	}
	stationName := "Renamed station"
	if _, err := f.svc.Update(f.station.ID, UpdateInput{Name: &stationName}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.UpdateGroupDegradation(context.Background(), f.station.ID, 42, storage.DefaultGroupDegradationConfig()); err != nil {
		t.Fatal(err)
	}
	current, revision, err := f.svc.monitorInputs(context.Background(), f.station.ID)
	if err != nil || revision != 0 || canceled.Load() != 0 || current.scope != inputs.scope || !f.svc.publicMonitorWorkRunning(current, config, revision) {
		t.Fatal("display-only edits canceled/restarted the real in-flight collection")
	}
	view, err := f.svc.PublicGroupMonitorSnapshotForRange(context.Background(), f.station.ID, "90m")
	if err != nil || len(view.Groups) != 2 || view.Groups[1].Name != name || !view.Groups[1].UpdatedAt.Equal(at) || !view.Groups[0].DataComplete {
		t.Fatalf("display edits lost original peer metrics or current metadata: %+v error=%v", view, err)
	}
	releaseOnce.Do(func() { close(release) })
	awaitSnapshotRefreshFinished(t, f.svc, fmt.Sprintf("%d:90m:0:%s", f.station.ID, inputs.scope))
	fresh, ok := f.svc.cachedPublicMonitorSnapshot(fmt.Sprintf("%d:90m", f.station.ID), inputs.scope, 0, time.Now())
	if !ok || !publicMonitorComplete(fresh) || !fresh.UpdatedAt.After(at) || canceled.Load() != 0 {
		t.Fatal("uninterrupted worker failed to publish after display edits")
	}
}

func TestPublicMonitorReconfigurePostgresTogglePreservesPeersAndRejectsABA(t *testing.T) {
	f, inputs := monitorReconfigurePostgresFixture(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("local monitor toggle issued an upstream request %s", r.URL.Path)
		w.WriteHeader(400)
	})
	f.svc.StopMonitorBackgroundWork()
	f.svc.EnablePublicMonitorSnapshotPersistence()
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	original := persistenceCompleteView(inputs, at)
	f.svc.storePublicMonitorRevision(f.station.ID, "90m", original, 0, inputs.scope)
	config, _ := monitorWindowConfigFor("90m")
	f.svc.persistPublicMonitorGroups(context.Background(), inputs, config, 0, original)
	enabled, disabled := true, false
	if _, err := f.svc.UpdateGroup(context.Background(), f.station.ID, 44, GroupUpdateInput{MonitorEnabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	changed, revision, err := f.svc.monitorInputs(context.Background(), f.station.ID)
	if err != nil || revision != 1 || len(changed.groups) != 3 {
		t.Fatal("new monitored group did not advance the committed generation")
	}
	view, err := f.svc.PublicGroupMonitorSnapshotForRange(context.Background(), f.station.ID, "90m")
	if err != nil || len(view.Groups) != 3 || !view.Groups[0].DataComplete || !view.Groups[0].Stale || !view.Groups[0].UpdatedAt.Equal(at) || view.Groups[2].DataComplete || view.SummaryComplete || view.LastCompleteSummary != nil {
		t.Fatal("committed toggle erased peer history or invented new-set data")
	}
	// Saving with the old generation must not create an old-set whole row.
	f.svc.persistPublicMonitorSnapshot(context.Background(), inputs, config, 0, original)
	if row, err := f.svc.stations.LoadPublicMonitorSnapshot(context.Background(), f.station.ID, config.key, inputs.scope, time.Now()); err != nil || row != nil {
		t.Fatal("old worker persisted after committed toggle")
	}
	if _, err := f.svc.UpdateGroup(context.Background(), f.station.ID, 44, GroupUpdateInput{MonitorEnabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	if f.svc.monitorRevision(f.station.ID) != 2 || f.svc.storePublicMonitorRevision(f.station.ID, "90m", original, 0, inputs.scope) {
		t.Fatal("real committed A -> B -> A admitted an obsolete worker")
	}
	// Restore current peers from the source/group rows using a new process state.
	reopened := NewService(f.svc.stations, f.svc.cipher)
	t.Cleanup(reopened.StopMonitorBackgroundWork)
	reopened.EnablePublicMonitorSnapshotPersistence()
	current, currentRevision, err := reopened.monitorInputs(context.Background(), f.station.ID)
	if err != nil {
		t.Fatal(err)
	}
	restored, found := reopened.restorePublicMonitorSnapshot(context.Background(), current, config, currentRevision)
	if !found || restored.SummaryComplete || restored.LastCompleteSummary != nil || !restored.Groups[0].UpdatedAt.Equal(at) || !restored.Groups[0].DataComplete {
		t.Fatal("durable peer rows failed to restore after a real toggle/reopen")
	}
}

func TestPublicMonitorReconfigurePostgresInventoryPreservesAndDeletesOnlyRemovedGroup(t *testing.T) {
	var removed atomic.Bool
	f, inputs := monitorReconfigurePostgresFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/admin/groups/all":
			groups := []remoteGroup{{ID: 42, Name: "A", Status: "active", Platform: "openai", RateMultiplier: .5}}
			if !removed.Load() {
				groups = append(groups, remoteGroup{ID: 43, Name: "B", Status: "active", Platform: "openai", RateMultiplier: 1})
			}
			stationWorkRespond(w, groups)
		case "/api/v1/admin/accounts", "/api/v1/admin/channels":
			stationWorkRespond(w, map[string]any{"items": []any{}, "pages": 1})
		default:
			t.Errorf("unexpected inventory fixture request %s", r.URL.Path)
			w.WriteHeader(400)
		}
	})
	f.svc.StopMonitorBackgroundWork() // Only test the real mirror commit, not optional telemetry.
	at := time.Now().UTC().Add(-time.Minute)
	original := persistenceCompleteView(inputs, at)
	f.svc.storePublicMonitorRevision(f.station.ID, "90m", original, 0, inputs.scope)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for count := 0; count < 2; count++ {
		if err := f.svc.SyncSnapshot(ctx, f.station.ID); err != nil {
			t.Fatal(err)
		}
		if f.svc.monitorRevision(f.station.ID) != 0 {
			t.Fatal("routine mirror synchronization changed monitor generation")
		}
	}
	removed.Store(true)
	if err := f.svc.SyncSnapshot(ctx, f.station.ID); err != nil {
		t.Fatal(err)
	}
	view, err := f.svc.PublicGroupMonitorSnapshotForRange(ctx, f.station.ID, "90m")
	if err != nil || f.svc.monitorRevision(f.station.ID) != 1 || len(view.Groups) != 1 || view.Groups[0].ExternalID != 42 || !view.Groups[0].DataComplete || !view.Groups[0].UpdatedAt.Equal(at) || view.SummaryComplete || view.LastCompleteSummary != nil {
		t.Fatalf("inventory deletion cleared an unrelated peer or retained the old summary: %+v error=%v", view, err)
	}
}
