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
	original := row(1, "90m", "source-a", now.Add(-10*time.Minute), `{"marker":"original"}`)
	save(original)
	for attempt := 0; attempt < 2; attempt++ {
		got := load(1, "90m", "source-a")
		if got == nil || !got.SnapshotAt.Equal(original.SnapshotAt) || got.SnapshotJSON != original.SnapshotJSON {
			t.Fatalf("read must retain original timestamp and values: %+v", got)
		}
	}
	save(row(1, "90m", "source-a", original.SnapshotAt.Add(-time.Second), `{"marker":"older"}`))
	save(row(1, "90m", "source-a", original.SnapshotAt, `{"marker":"equal"}`))
	if got := load(1, "90m", "source-a"); got == nil || got.SnapshotJSON != original.SnapshotJSON {
		t.Fatalf("old/equal completion overwrote latest: %+v", got)
	}
	newer := row(1, "90m", "source-a", now.Add(-5*time.Minute), `{"marker":"newer"}`)
	save(newer)
	save(row(2, "90m", "source-a", newer.SnapshotAt, `{"marker":"other-station"}`))
	save(row(1, "24h", "source-a", newer.SnapshotAt, `{"marker":"other-range"}`))
	save(row(1, "90m", "source-b", newer.SnapshotAt, `{"marker":"other-scope"}`))
	if got := load(1, "90m", "source-a"); got == nil || got.SnapshotJSON != newer.SnapshotJSON || !got.SnapshotAt.Equal(newer.SnapshotAt) {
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

	// Inserts bypassing repository validation model legacy/corrupt stored rows.
	for _, invalid := range []RelayPublicMonitorSnapshot{
		row(1, "90m", "expired", now.Add(-31*time.Minute), `{}`),
		row(1, "90m", "future", now.Add(time.Minute), `{}`),
		row(1, "90m", "oversize", now.Add(-time.Minute), fmt.Sprintf(`{"padding":"%s"}`, strings.Repeat("x", MaxRelayPublicMonitorSnapshotBytes))),
	} {
		if err := db.Create(&invalid).Error; err != nil {
			t.Fatal(err)
		}
		got, err := repo.LoadPublicMonitorSnapshot(ctx, invalid.RelayStationID, invalid.RangeKey, invalid.ScopeHash, now)
		if err != nil || got != nil {
			t.Fatalf("query must reject expired/future/oversize row: %v %v", got != nil, err)
		}
	}
	oldVersion := row(1, "90m", "old-version", now.Add(-time.Minute), `{}`)
	oldVersion.SnapshotVersion = 2
	if err := db.Create(&oldVersion).Error; err != nil {
		t.Fatal(err)
	}
	if got := load(1, "90m", "old-version"); got != nil {
		t.Fatal("unsupported stored version must miss")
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
	for i := 0; i < 140; i++ {
		save(row(1, "90m", fmt.Sprintf("generation-%d", i), now.Add(time.Duration(i-200)*time.Second), `{}`))
	}
	save(row(999, "90m", "orphan", now.Add(-time.Second), `{}`))
	save(row(3, "90m", "deleted", now.Add(-time.Second), `{}`))
	save(row(1, "90m", "ancient", now.Add(-31*24*time.Hour), `{}`))
	if err := repo.PrunePublicMonitorSnapshots(ctx, now); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := db.Model(&RelayPublicMonitorSnapshot{}).Count(&count).Error; err != nil || count != 128 {
		t.Fatalf("prune count = %d, error = %v", count, err)
	}
	for _, label := range []string{"orphan", "deleted", "ancient"} {
		if err := db.Model(&RelayPublicMonitorSnapshot{}).Where("scope_hash = ?", scope(label)).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("obsolete row %q retained: %d %v", label, count, err)
		}
	}
}
