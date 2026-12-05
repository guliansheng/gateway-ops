package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// This opt-in test only uses GATEWAYOPS_TEST_DATABASE_URL, creating an isolated
// schema in that explicitly disposable database. It never reads app settings or
// contacts a real upstream, and is skipped when the test URL is absent.
func TestRelayPublicPricingSnapshotsPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	for _, statement := range []string{
		"CREATE TABLE relay_stations (id BIGINT PRIMARY KEY, api_key_cipher TEXT NOT NULL DEFAULT '', deleted_at TIMESTAMPTZ)",
		"CREATE TABLE relay_groups (id BIGINT PRIMARY KEY, relay_station_id BIGINT NOT NULL, status TEXT, is_exclusive BOOLEAN, model_pricing_enabled BOOLEAN NOT NULL DEFAULT false)",
		"INSERT INTO relay_stations (id, api_key_cipher, deleted_at) VALUES (1,'fixture',NULL),(2,'fixture',NULL),(3,'fixture',now()),(4,'',NULL),(5,'fixture',NULL),(6,'fixture',NULL),(7,'fixture',NULL),(8,'fixture',NULL)",
		"INSERT INTO relay_groups (id,relay_station_id,status,is_exclusive,model_pricing_enabled) VALUES (11,1,'active',false,true),(12,1,'active',true,true),(21,2,'enabled',false,true),(31,3,'active',false,true),(41,4,'active',false,true),(51,5,'disabled',false,true),(61,6,'active',false,false),(71,7,'  EnAbLeD  ',NULL,true),(81,8,'active',true,true)",
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	migration, err := os.ReadFile("../../migrations/0027_relay_public_pricing_snapshots.sql")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := db.Exec(string(migration)).Error; err != nil {
			t.Fatalf("SQL migration attempt %d: %v", attempt, err)
		}
		if err := db.AutoMigrate(&RelayPublicPricingSnapshot{}); err != nil {
			t.Fatalf("AutoMigrate after SQL attempt %d: %v", attempt, err)
		}
	}
	var payloadType string
	if err := db.Raw("SELECT data_type FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'relay_public_pricing_snapshots' AND column_name = 'payload'").Scan(&payloadType).Error; err != nil || payloadType != "jsonb" {
		t.Fatalf("payload type=%q, %v", payloadType, err)
	}
	repo := NewRelayStations(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	scope := func(n int) string { return fmt.Sprintf("%064x", n) }
	row := func(stationID, groupID uint, n int, captured time.Time, marker string) RelayPublicPricingSnapshot {
		payload, err := json.Marshal(map[string]any{"marker": marker, "models": []string{"fixture-model"}})
		if err != nil {
			t.Fatal(err)
		}
		return RelayPublicPricingSnapshot{RelayStationID: stationID, GroupID: groupID, ScopeHash: scope(n), Version: 1, SnapshotAt: captured, Payload: string(payload)}
	}
	save := func(snapshot RelayPublicPricingSnapshot) {
		t.Helper()
		if err := repo.SavePublicPricingSnapshot(ctx, snapshot); err != nil {
			t.Fatal(err)
		}
	}
	load := func(stationID, groupID uint, n int) *RelayPublicPricingSnapshot {
		t.Helper()
		got, err := NewRelayStations(db).LoadPublicPricingSnapshot(ctx, stationID, groupID, scope(n), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	marker := func(snapshot *RelayPublicPricingSnapshot) string {
		t.Helper()
		if snapshot == nil {
			return ""
		}
		var body struct{ Marker string }
		if err := json.Unmarshal([]byte(snapshot.Payload), &body); err != nil {
			t.Fatal(err)
		}
		return body.Marker
	}

	// Long outages/restarts retain the original completed time for both station
	// views and positive local group IDs, with exact station/group/scope reads.
	originalAt := now.Add(-45 * 24 * time.Hour)
	for _, groupID := range []uint{0, 11} {
		save(row(1, groupID, 1, originalAt, "original"))
		original := load(1, groupID, 1)
		if original == nil || marker(original) != "original" || !original.SnapshotAt.Equal(originalAt) {
			t.Fatalf("restart history lost: %+v", original)
		}
		save(row(1, groupID, 1, originalAt.Add(-time.Second), "older"))
		save(row(1, groupID, 1, originalAt, "equal"))
		unchanged := load(1, groupID, 1)
		if unchanged == nil || unchanged.ID != original.ID || marker(unchanged) != "original" || !unchanged.SnapshotAt.Equal(originalAt) {
			t.Fatalf("old/equal completion replaced original: %+v", unchanged)
		}
		save(row(1, groupID, 2, now.Add(-time.Hour), "other-scope"))
		if marker(load(1, groupID, 1)) != "original" || marker(load(1, groupID, 2)) != "other-scope" {
			t.Fatal("private scopes are not isolated")
		}
		if got := load(1, groupID, 99); got != nil {
			t.Fatalf("unknown scope restored: %+v", got)
		}
	}
	for _, invalid := range []RelayPublicPricingSnapshot{
		row(1, 21, 1, now, "wrong-station"), row(1, 999, 1, now, "missing-group"),
		row(3, 0, 1, now, "deleted-station"), row(999, 0, 1, now, "missing-station"),
	} {
		if err := repo.SavePublicPricingSnapshot(ctx, invalid); !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("invalid ownership accepted: %+v, %v", invalid, err)
		}
	}
	future := row(1, 11, 3, now.Add(time.Hour), "future")
	if err := repo.SavePublicPricingSnapshot(ctx, future); err == nil {
		t.Fatal("future completion accepted")
	}
	if err := db.Create(&future).Error; err != nil {
		t.Fatal(err)
	}
	if got := load(1, 11, 3); got != nil {
		t.Fatalf("future stored completion restored: %+v", got)
	}

	// All goroutines write the same scope, and the latest completion must win
	// regardless of arrival order, preserving the original row identity.
	before := load(1, 11, 1)
	var wg sync.WaitGroup
	errorsOut := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errorsOut <- repo.SavePublicPricingSnapshot(ctx, row(1, 11, 1, now.Add(time.Duration(i-12)*time.Second), fmt.Sprintf("concurrent-%d", i)))
		}(i)
	}
	wg.Wait()
	close(errorsOut)
	for err := range errorsOut {
		if err != nil {
			t.Fatal(err)
		}
	}
	latest := load(1, 11, 1)
	if latest == nil || latest.ID != before.ID || marker(latest) != "concurrent-11" || !latest.SnapshotAt.Equal(now.Add(-time.Second)) {
		t.Fatalf("concurrent newest completion did not win: %+v", latest)
	}

	// JSONB validation is enforced in SQL as well as the repository. Use the
	// canonical JSONB text shape so the 1 MiB boundary is exact after conversion.
	boundary := row(1, 11, 4, now, "")
	prefix, suffix := `{"value": "`, `"}`
	boundary.Payload = prefix + strings.Repeat("a", MaxRelayPublicPricingSnapshotBytes-len(prefix)-len(suffix)) + suffix
	save(boundary)
	if got := load(1, 11, 4); got == nil || len(got.Payload) != MaxRelayPublicPricingSnapshotBytes {
		t.Fatalf("exact JSONB byte boundary not restored: %v", got != nil)
	}
	for i, payload := range []string{"[]", "null", `{"value": "` + strings.Repeat("a", MaxRelayPublicPricingSnapshotBytes) + `"}`} {
		invalid := row(1, 11, 100+i, now, "invalid")
		invalid.Payload = payload
		if err := db.Create(&invalid).Error; err == nil {
			t.Fatalf("DB accepted invalid JSONB payload %d", i)
		}
	}

	ids, err := repo.PricingWarmStationIDs(ctx, 0, 64)
	if err != nil || fmt.Sprint(ids) != "[1 2 7]" {
		t.Fatalf("eligible warm stations=%v, %v", ids, err)
	}
	ids, err = repo.PricingWarmStationIDs(ctx, 1, 1)
	if err != nil || fmt.Sprint(ids) != "[2]" {
		t.Fatalf("keyset boundary=%v, %v", ids, err)
	}

	// Prune scopes and orphans without imposing an absolute age floor or a global
	// capacity that would evict the sole projection of an infrequently read group.
	for _, statement := range []string{
		"INSERT INTO relay_groups (id,relay_station_id,status,is_exclusive,model_pricing_enabled) SELECT n,1,'active',false,true FROM generate_series(1000,2030) AS n",
		"INSERT INTO relay_public_pricing_snapshots(relay_station_id,group_id,scope_hash,version,payload,snapshot_at) SELECT 1,n,repeat('a',64),1,'{}'::jsonb,now()-interval '45 days' FROM generate_series(1000,2030) AS n",
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	save(row(2, 21, 1, originalAt, "to-delete"))
	save(row(2, 0, 1, originalAt, "station-to-delete"))
	for _, invalid := range []RelayPublicPricingSnapshot{row(1, 9999, 1, originalAt, "orphan-group"), row(999, 0, 1, originalAt, "orphan-station")} {
		if err := db.Create(&invalid).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec("DELETE FROM relay_groups WHERE id = 21").Error; err != nil {
		t.Fatal(err)
	}
	if got := load(2, 21, 1); got != nil {
		t.Fatalf("removed group restored before prune: %+v", got)
	}
	if err := db.Exec("UPDATE relay_stations SET deleted_at = now() WHERE id = 2").Error; err != nil {
		t.Fatal(err)
	}
	if got := load(2, 0, 1); got != nil {
		t.Fatalf("deleted station restored before prune: %+v", got)
	}
	// The future row inserted above must be pruned before scope retention, so an
	// invalid capture cannot displace the latest valid history of the same group.
	for i := 0; i < 2; i++ {
		if err := repo.PrunePublicPricingSnapshots(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var groupCount, invalidCount, stationCount int64
	if err := db.Model(&RelayPublicPricingSnapshot{}).Where("relay_station_id = 1 AND group_id BETWEEN 1000 AND 2030").Count(&groupCount).Error; err != nil || groupCount != 1031 {
		t.Fatalf("sole old group projections removed: %d, %v", groupCount, err)
	}
	if err := db.Model(&RelayPublicPricingSnapshot{}).Where("relay_station_id <> 1 OR group_id = 9999").Count(&invalidCount).Error; err != nil || invalidCount != 0 {
		t.Fatalf("orphan projections survive: %d, %v", invalidCount, err)
	}
	if err := db.Model(&RelayPublicPricingSnapshot{}).Where("relay_station_id = 1 AND group_id = 0").Count(&stationCount).Error; err != nil || stationCount != 1 || marker(load(1, 0, 2)) != "other-scope" {
		t.Fatalf("station latest scope retention failed: %d, %v", stationCount, err)
	}
	if latestValid := load(1, 11, 4); latestValid == nil || len(latestValid.Payload) != MaxRelayPublicPricingSnapshotBytes {
		t.Fatal("invalid future snapshot displaced the newest valid group history")
	}
	var futureCount int64
	if err := db.Model(&RelayPublicPricingSnapshot{}).Where("snapshot_at > ?", time.Now()).Count(&futureCount).Error; err != nil || futureCount != 0 {
		t.Fatalf("future snapshots survive pruning: %d, %v", futureCount, err)
	}
	var duplicates int64
	if err := db.Raw("SELECT count(*) FROM (SELECT relay_station_id,group_id FROM relay_public_pricing_snapshots GROUP BY relay_station_id,group_id HAVING count(*) > 1) AS duplicates").Scan(&duplicates).Error; err != nil || duplicates != 0 {
		t.Fatalf("obsolete private scopes survive: %d, %v", duplicates, err)
	}
}
