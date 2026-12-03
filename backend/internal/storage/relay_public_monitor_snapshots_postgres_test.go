package storage

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// This test only runs with an explicitly supplied disposable PostgreSQL URL.
// Each invocation owns a new schema; no application database settings are used.
func TestRelayPublicMonitorSnapshotsPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t)
	if err := db.Exec("CREATE TABLE relay_stations (id BIGINT PRIMARY KEY, deleted_at TIMESTAMPTZ)").Error; err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("../../migrations/0023_relay_public_monitor_snapshots.sql")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := db.Exec(string(migration)).Error; err != nil {
			t.Fatalf("migration attempt %d: %v", attempt, err)
		}
		if err := db.AutoMigrate(&RelayPublicMonitorSnapshot{}); err != nil {
			t.Fatalf("model after SQL migration: %v", err)
		}
	}
	if err := db.Exec("INSERT INTO relay_stations (id, deleted_at) VALUES (1, NULL), (2, NULL), (3, now())").Error; err != nil {
		t.Fatal(err)
	}
	repo := NewRelayStations(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	scope := func(label string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(label))) }
	row := func(stationID uint, rangeKey, label string, capturedAt time.Time, payload string) RelayPublicMonitorSnapshot {
		return RelayPublicMonitorSnapshot{RelayStationID: stationID, RangeKey: rangeKey, ScopeHash: scope(label), SnapshotVersion: 1, SnapshotJSON: payload, SnapshotAt: capturedAt}
	}
	save := func(snapshot RelayPublicMonitorSnapshot) {
		t.Helper()
		if err := repo.SavePublicMonitorSnapshot(ctx, snapshot); err != nil {
			t.Fatal(err)
		}
	}
	load := func(stationID uint, rangeKey, label string) *RelayPublicMonitorSnapshot {
		t.Helper()
		snapshot, err := repo.LoadPublicMonitorSnapshot(ctx, stationID, rangeKey, scope(label), now)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	originalAt := now.Add(-45 * 24 * time.Hour)
	original := row(1, "90m", "source-a", originalAt, fmt.Sprintf(`{"marker":"original","range_start":%q,"range_end":%q,"updated_at":%q,"groups":[{"id":9,"request_count":17}],"data_complete":true}`, originalAt.Add(-90*time.Minute).Format(time.RFC3339Nano), originalAt.Format(time.RFC3339Nano), originalAt.Format(time.RFC3339Nano)))
	save(original)
	var originalID uint
	for attempt := 0; attempt < 2; attempt++ {
		// A newly constructed repository models the persistence side of restart.
		restarted := NewRelayStations(db)
		got, err := restarted.LoadPublicMonitorSnapshot(ctx, 1, "90m", original.ScopeHash, now)
		if err != nil || got == nil || !got.SnapshotAt.Equal(original.SnapshotAt) || got.SnapshotJSON != original.SnapshotJSON {
			t.Fatalf("45-day restart read must retain original timestamp and values: got=%+v err=%v", got, err)
		}
		originalID = got.ID
	}
	save(row(1, "90m", "source-a", original.SnapshotAt.Add(-time.Second), `{"marker":"older"}`))
	save(row(1, "90m", "source-a", original.SnapshotAt, `{"marker":"equal"}`))
	if got := load(1, "90m", "source-a"); got == nil || got.ID != originalID || got.SnapshotJSON != original.SnapshotJSON || !got.SnapshotAt.Equal(original.SnapshotAt) {
		t.Fatalf("old/equal completion overwrote latest payload, time or identity: %+v", got)
	}
	newer := row(1, "90m", "source-a", now.Add(-5*time.Minute), `{"marker":"newer"}`)
	save(newer)
	save(row(2, "90m", "source-a", newer.SnapshotAt, `{"marker":"other-station"}`))
	save(row(1, "24h", "source-a", newer.SnapshotAt, `{"marker":"other-range"}`))
	save(row(1, "90m", "source-b", newer.SnapshotAt, `{"marker":"other-scope"}`))
	if got := load(1, "90m", "source-a"); got == nil || got.ID != originalID || got.SnapshotJSON != newer.SnapshotJSON || !got.SnapshotAt.Equal(newer.SnapshotAt) {
		t.Fatalf("new completion or scope isolation failed: %+v", got)
	}
	for _, key := range []struct {
		station                  uint
		rangeKey, label, payload string
	}{{2, "90m", "source-a", `{"marker":"other-station"}`}, {1, "24h", "source-a", `{"marker":"other-range"}`}, {1, "90m", "source-b", `{"marker":"other-scope"}`}} {
		if got := load(key.station, key.rangeKey, key.label); got == nil || got.SnapshotJSON != key.payload {
			t.Fatalf("isolated key missing: %+v %+v", key, got)
		}
	}
	if got := load(1, "7d", "missing"); got != nil {
		t.Fatal("unknown exact scope must miss")
	}

	// All supported ranges retain old completed captures until a newer result
	// replaces them or the bounded table capacity is exceeded.
	for _, rangeKey := range []string{"90m", "yesterday", "24h", "7d", "30d"} {
		historical := row(1, rangeKey, "history", now.Add(-45*24*time.Hour), fmt.Sprintf(`{"marker":"history-%s"}`, rangeKey))
		save(historical)
		if got := load(1, rangeKey, "history"); got == nil || got.SnapshotJSON != historical.SnapshotJSON || !got.SnapshotAt.Equal(historical.SnapshotAt) {
			t.Fatalf("range %s discarded or rewrote 45-day capture: %+v", rangeKey, got)
		}
	}

	// Inserts bypassing repository validation model corrupt stored rows. Removal
	// of the display-age cutoff must not relax future/version/byte filtering.
	future := row(1, "90m", "future", now.Add(time.Minute), `{}`)
	oversize := row(1, "90m", "oversize", now.Add(-time.Minute), fmt.Sprintf(`{"padding":"%s"}`, strings.Repeat("x", MaxRelayPublicMonitorSnapshotBytes)))
	empty := row(1, "90m", "empty", now.Add(-time.Minute), "")
	oldVersion := row(1, "90m", "old-version", now.Add(-time.Minute), `{}`)
	oldVersion.SnapshotVersion = 2
	for _, invalid := range []RelayPublicMonitorSnapshot{future, oversize, empty, oldVersion} {
		if err := db.Create(&invalid).Error; err != nil {
			t.Fatal(err)
		}
		got, err := repo.LoadPublicMonitorSnapshot(ctx, invalid.RelayStationID, invalid.RangeKey, invalid.ScopeHash, now)
		if err != nil || got != nil {
			t.Fatalf("query accepted future/unsupported/oversize/empty row: got=%+v err=%v", got, err)
		}
	}
	candidates, err := repo.PublicMonitorSnapshotCandidates(ctx, 1, "90m", now)
	if err != nil {
		t.Fatal(err)
	}
	foundHistory := false
	for index, candidate := range candidates {
		if candidate.RelayStationID != 1 || candidate.RangeKey != "90m" || candidate.SnapshotVersion != 1 || candidate.SnapshotAt.After(now) || len(candidate.SnapshotJSON) == 0 || len(candidate.SnapshotJSON) > MaxRelayPublicMonitorSnapshotBytes {
			t.Fatalf("candidate read leaked wrong station/range or invalid projection: %+v", candidate)
		}
		if candidate.ScopeHash == scope("history") {
			foundHistory = candidate.SnapshotAt.Equal(now.Add(-45*24*time.Hour)) && candidate.SnapshotJSON == `{"marker":"history-90m"}`
		}
		if index > 0 {
			previous := candidates[index-1]
			if previous.SnapshotAt.Before(candidate.SnapshotAt) || (previous.SnapshotAt.Equal(candidate.SnapshotAt) && previous.ID < candidate.ID) {
				t.Fatalf("candidates not ordered newest timestamp then id: %+v then %+v", previous, candidate)
			}
		}
	}
	if !foundHistory {
		t.Fatal("candidate compatibility read discarded or rewrote old capture")
	}
	// Pruning within capacity removes only orphaned/deleted sources, never age.
	save(row(999, "90m", "orphan", now.Add(-time.Second), `{}`))
	save(row(3, "90m", "deleted", now.Add(-time.Second), `{}`))
	if err := repo.PrunePublicMonitorSnapshots(ctx, now); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"orphan", "deleted"} {
		var count int64
		if err := db.Model(&RelayPublicMonitorSnapshot{}).Where("scope_hash = ?", scope(label)).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("deleted/missing source %q retained: count=%d err=%v", label, count, err)
		}
	}
	for _, rangeKey := range []string{"90m", "yesterday", "24h", "7d", "30d"} {
		if got := load(1, rangeKey, "history"); got == nil || !got.SnapshotAt.Equal(now.Add(-45*24*time.Hour)) || got.SnapshotJSON != fmt.Sprintf(`{"marker":"history-%s"}`, rangeKey) {
			t.Fatalf("age-only prune removed valid history for %s: %+v", rangeKey, got)
		}
	}

	var workers sync.WaitGroup
	errors := make(chan error, 12)
	for i := 0; i < 12; i++ {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			snapshot := row(1, "90m", "concurrent", now.Add(time.Duration(index-60)*time.Second), fmt.Sprintf(`{"sequence":%d}`, index))
			errors <- repo.SavePublicMonitorSnapshot(ctx, snapshot)
		}(i)
	}
	workers.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := load(1, "90m", "concurrent"); got == nil || got.SnapshotJSON != `{"sequence":11}` {
		t.Fatalf("concurrent older writes replaced newest: %+v", got)
	}

	// More source generations than the retained table budget, plus rows that
	// must disappear even when their capture timestamp would otherwise be kept.
	for i := 0; i < 1100; i++ {
		save(row(1, "90m", fmt.Sprintf("generation-%d", i), now.Add(-2*time.Hour), fmt.Sprintf(`{"sequence":%d}`, i)))
	}
	save(row(999, "90m", "orphan", now.Add(-time.Second), `{}`))
	save(row(3, "90m", "deleted", now.Add(-time.Second), `{}`))
	// Record the exact ranking before pruning, including deterministic ID ties.
	var expected []RelayPublicMonitorSnapshot
	if err := db.Where("relay_station_id NOT IN (?, ?)", 999, 3).Order("snapshot_at DESC, id DESC").Limit(1024).Find(&expected).Error; err != nil {
		t.Fatal(err)
	}
	if len(expected) != 1024 {
		t.Fatalf("fixture did not exceed the retained-row budget: %d", len(expected))
	}
	if err := repo.PrunePublicMonitorSnapshots(ctx, now); err != nil {
		t.Fatal(err)
	}
	var actual []RelayPublicMonitorSnapshot
	if err := db.Order("snapshot_at DESC, id DESC").Find(&actual).Error; err != nil {
		t.Fatal(err)
	}
	if len(actual) != 1024 {
		t.Fatalf("prune retained %d rows, want 1024", len(actual))
	}
	for index, got := range actual {
		want := expected[index]
		if got.ID != want.ID || got.RelayStationID != want.RelayStationID || got.RangeKey != want.RangeKey || got.ScopeHash != want.ScopeHash || got.SnapshotVersion != want.SnapshotVersion || got.SnapshotJSON != want.SnapshotJSON || !got.SnapshotAt.Equal(want.SnapshotAt) {
			t.Fatalf("capacity prune changed capture or deterministic ranking at %d: got=%+v want=%+v", index, got, want)
		}
	}
	for _, label := range []string{"orphan", "deleted", "generation-0"} {
		var count int64
		if err := db.Model(&RelayPublicMonitorSnapshot{}).Where("scope_hash = ?", scope(label)).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("orphan or excess oldest/tied row %q retained: count=%d err=%v", label, count, err)
		}
	}
	candidates, err = repo.PublicMonitorSnapshotCandidates(ctx, 1, "90m", now)
	if err != nil || len(candidates) != 128 {
		t.Fatalf("candidate reader lost its bounded 128-row budget: count=%d err=%v", len(candidates), err)
	}
	for _, candidate := range candidates {
		if candidate.RelayStationID != 1 || candidate.RangeKey != "90m" || candidate.SnapshotVersion != 1 || candidate.SnapshotAt.After(now) || len(candidate.SnapshotJSON) == 0 || len(candidate.SnapshotJSON) > MaxRelayPublicMonitorSnapshotBytes {
			t.Fatalf("bounded candidate read relaxed validation: %+v", candidate)
		}
	}
}
