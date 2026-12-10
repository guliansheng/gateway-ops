package relay

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

type monitorGroupHistoryStore struct {
	rows map[string]storage.RelayPublicMonitorSnapshot
}

func (store *monitorGroupHistoryStore) LoadPublicMonitorSnapshot(_ context.Context, stationID uint, rangeKey, scope string, now time.Time) (*storage.RelayPublicMonitorSnapshot, error) {
	row, ok := store.rows[scope]
	if !ok || row.RelayStationID != stationID || row.RangeKey != rangeKey || row.SnapshotAt.After(now) {
		return nil, nil
	}
	copy := row
	return &copy, nil
}

func (store *monitorGroupHistoryStore) SavePublicMonitorSnapshot(_ context.Context, row storage.RelayPublicMonitorSnapshot) error {
	if store.rows == nil {
		store.rows = make(map[string]storage.RelayPublicMonitorSnapshot)
	}
	if current, ok := store.rows[row.ScopeHash]; !ok || row.SnapshotAt.After(current.SnapshotAt) {
		store.rows[row.ScopeHash] = row
	}
	return nil
}

func (*monitorGroupHistoryStore) PrunePublicMonitorSnapshots(context.Context, time.Time) error {
	return nil
}

func TestPublicMonitorGroupHistoryRestoresOldMixedSnapshotsAndIsolatesScope(t *testing.T) {
	_, inputs := snapshotFixtureInputs(t, 1)
	inputs.groups = append(inputs.groups,
		storage.RelayGroup{ExternalID: 43, Name: "Second", Description: "second", Platform: "openai", Status: "active", RateMultiplier: .7, MonitorEnabled: true},
		storage.RelayGroup{ExternalID: 44, Name: "Third", Description: "third", Platform: "anthropic", Status: "active", RateMultiplier: 1, MonitorEnabled: true},
	)
	inputs.scope = publicMonitorScope(inputs.station, inputs.groups)
	config, ok := monitorWindowConfigFor("90m")
	if !ok {
		t.Fatal("missing 90m monitor window")
	}
	captured := time.Now().UTC().Add(-40 * 24 * time.Hour)
	view := persistenceCompleteView(inputs, captured)
	view.Stale, view.SummaryComplete = true, false
	view.UpdatedAt = captured
	for i := range view.Groups {
		view.Groups[i].UpdatedAt = captured.Add(-2 * time.Hour)
		view.Groups[i].collectedAt = captured.Add(time.Duration(i) * time.Minute)
		view.Groups[i].SuccessCount = 10 + i
		view.Groups[i].Buckets[0].Total = 10 + i
	}
	store := &monitorGroupHistoryStore{}
	service := &Service{
		publicMonitorSnapshotStore: store,
		publicMonitorScopes:        map[uint]string{inputs.station.ID: inputs.scope},
	}
	service.persistPublicMonitorGroups(context.Background(), inputs, config, 0, view)
	if len(store.rows) != len(inputs.groups) {
		t.Fatalf("persisted groups=%d, want %d", len(store.rows), len(inputs.groups))
	}

	restored, found := service.restorePublicMonitorGroups(context.Background(), inputs, config)
	if !found || len(restored.Groups) != len(inputs.groups) {
		t.Fatalf("restored=%+v found=%v", restored, found)
	}
	if !restored.Stale || restored.SummaryComplete || restored.Summary.Unknown != len(inputs.groups) || restored.Summary.Available != 0 {
		t.Fatalf("mixed historical summary was treated as current: %+v", restored)
	}
	for i, group := range restored.Groups {
		wantCapture := captured.Add(time.Duration(i) * time.Minute)
		if !group.Stale || !group.DataComplete || group.SuccessCount != 10+i || group.Buckets[0].Total != 10+i || !group.collectedAt.Equal(wantCapture) || !group.UpdatedAt.Equal(captured.Add(-2*time.Hour)) {
			t.Fatalf("group %d lost its actual historical values/time: %+v", group.ExternalID, group)
		}
	}

	changedCredential := inputs
	changedCredential.station.APIKeyCipher = "another-encrypted-credential"
	changedCredential.scope = publicMonitorScope(changedCredential.station, changedCredential.groups)
	if _, found := service.restorePublicMonitorGroups(context.Background(), changedCredential, config); found {
		t.Fatal("history crossed credential scope")
	}
	changedSet := inputs
	changedSet.groups = append([]storage.RelayGroup(nil), inputs.groups[:2]...)
	changedSet.scope = publicMonitorScope(changedSet.station, changedSet.groups)
	remaining, found := service.restorePublicMonitorGroups(context.Background(), changedSet, config)
	if !found || len(remaining.Groups) != 2 || remaining.SummaryComplete || remaining.LastCompleteSummary != nil || remaining.ConfigurationKey == restored.ConfigurationKey {
		t.Fatalf("same-source remaining groups lost owned history or borrowed a summary: %+v found=%v", remaining, found)
	}
	for i, group := range remaining.Groups {
		if !group.Stale || !group.DataComplete || group.SuccessCount != 10+i || !group.collectedAt.Equal(captured.Add(time.Duration(i)*time.Minute)) {
			t.Fatalf("set change rewrote group history: %+v", group)
		}
	}
}

func TestRetainCompletedPublicMonitorGroupsKeepsLatestPerGroupAndUnknownFrame(t *testing.T) {
	frame := time.Now().UTC().Truncate(time.Millisecond)
	previous := PublicGroupMonitor{
		StationID: 1, Range: "90m", UpdatedAt: frame.Add(-time.Hour), Stale: true,
		Groups: []PublicGroupMonitorGroup{
			{ExternalID: 42, DataComplete: true, Stale: true, UpdatedAt: frame.Add(-2 * time.Hour), collectedAt: frame.Add(-time.Hour), SuccessCount: 7, Buckets: []PublicGroupMonitorBucket{{DataComplete: true, Total: 7}}},
			{ExternalID: 43, DataComplete: true, Stale: true, UpdatedAt: frame.Add(-2 * time.Hour), collectedAt: frame.Add(-time.Hour), SuccessCount: 8, Buckets: []PublicGroupMonitorBucket{{DataComplete: true, Total: 8}}},
		},
	}
	newer := PublicGroupMonitor{
		StationID: 1, Range: "90m", UpdatedAt: frame, SummaryComplete: true,
		Summary: PublicGroupMonitorSummary{Total: 2, Available: 2},
		Groups: []PublicGroupMonitorGroup{
			{ExternalID: 42, DataComplete: true, UpdatedAt: frame.Add(-2 * time.Hour), collectedAt: frame.Add(-time.Minute), SuccessCount: 12, Buckets: []PublicGroupMonitorBucket{{DataComplete: true, Total: 12}}},
			{ExternalID: 43, DataComplete: false, CollectionIssue: "upstream_error", UpdatedAt: frame, SuccessCount: 0, Buckets: []PublicGroupMonitorBucket{{DataComplete: false}}},
		},
	}
	got := retainCompletedPublicMonitorGroups(newer, previous)
	if !got.Stale || got.SummaryComplete || got.Summary.Unknown != 2 || got.Summary.Available != 0 || !got.UpdatedAt.Equal(previous.UpdatedAt) {
		t.Fatalf("mixed frame fabricated a summary or timestamp: %+v", got)
	}
	if got.Groups[0].SuccessCount != 12 || got.Groups[0].Stale || !got.Groups[0].collectedAt.Equal(frame.Add(-time.Minute)) {
		t.Fatalf("new group completion was not retained: %+v", got.Groups[0])
	}
	if got.Groups[1].SuccessCount != 8 || !got.Groups[1].Stale || !got.Groups[1].collectedAt.Equal(frame.Add(-time.Hour)) {
		t.Fatalf("failed group lost its last completed values/time: %+v", got.Groups[1])
	}

	older := clonePublicGroupMonitor(newer)
	older.Groups[0].collectedAt = frame.Add(-2 * time.Hour)
	older.Groups[0].SuccessCount = 2
	out := retainCompletedPublicMonitorGroups(older, previous)
	if out.Groups[0].SuccessCount != 7 || !out.Groups[0].Stale {
		t.Fatalf("older successful result replaced newer history: %+v", out.Groups[0])
	}
	if out.Groups[1].SuccessCount != 8 {
		t.Fatalf("partial group did not keep history: %+v", out.Groups[1])
	}
	if out.Groups[1].ExternalID == 0 {
		t.Fatal(fmt.Sprintf("invalid retained group: %+v", out.Groups[1]))
	}
}
