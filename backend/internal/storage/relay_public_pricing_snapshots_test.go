package storage

import (
	"context"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func publicPricingSnapshotFixture() RelayPublicPricingSnapshot {
	return RelayPublicPricingSnapshot{
		ID: 13, RelayStationID: 7, GroupID: 19, ScopeHash: strings.Repeat("ab", 32), Version: 1,
		Payload:    `{"models":["model-a"],"updated_at":"2026-05-04T12:00:00Z"}`,
		SnapshotAt: time.Now().UTC().Add(-45 * 24 * time.Hour).Truncate(time.Microsecond),
	}
}

func publicPricingSnapshotRow(snapshot RelayPublicPricingSnapshot) degradationSQLStep {
	return degradationSQLStep{
		contains: `FROM "relay_public_pricing_snapshots"`,
		columns:  []string{"id", "relay_station_id", "group_id", "scope_hash", "version", "payload", "snapshot_at"},
		rows: [][]driver.Value{{int64(snapshot.ID), int64(snapshot.RelayStationID), int64(snapshot.GroupID), snapshot.ScopeHash,
			int64(snapshot.Version), snapshot.Payload, snapshot.SnapshotAt}},
	}
}

func TestRelayPublicPricingSnapshotValidation(t *testing.T) {
	valid := publicPricingSnapshotFixture()
	for _, tc := range []struct {
		name string
		edit func(*RelayPublicPricingSnapshot)
	}{
		{"zero station", func(s *RelayPublicPricingSnapshot) { s.RelayStationID = 0 }},
		{"empty scope", func(s *RelayPublicPricingSnapshot) { s.ScopeHash = "" }},
		{"short scope", func(s *RelayPublicPricingSnapshot) { s.ScopeHash = strings.Repeat("a", 63) }},
		{"nonhex scope", func(s *RelayPublicPricingSnapshot) { s.ScopeHash = strings.Repeat("g", 64) }},
		{"wrong version", func(s *RelayPublicPricingSnapshot) { s.Version = 2 }},
		{"zero time", func(s *RelayPublicPricingSnapshot) { s.SnapshotAt = time.Time{} }},
		{"future time", func(s *RelayPublicPricingSnapshot) { s.SnapshotAt = time.Now().Add(time.Hour) }},
		{"empty payload", func(s *RelayPublicPricingSnapshot) { s.Payload = "" }},
		{"null", func(s *RelayPublicPricingSnapshot) { s.Payload = "null" }},
		{"array", func(s *RelayPublicPricingSnapshot) { s.Payload = "[]" }},
		{"scalar", func(s *RelayPublicPricingSnapshot) { s.Payload = "true" }},
		{"invalid JSON", func(s *RelayPublicPricingSnapshot) { s.Payload = "{broken}" }},
		{"trailing JSON", func(s *RelayPublicPricingSnapshot) { s.Payload = "{} {}" }},
		{"oversized", func(s *RelayPublicPricingSnapshot) {
			s.Payload = `{"value":"` + strings.Repeat("a", MaxRelayPublicPricingSnapshotBytes) + `"}`
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := valid
			tc.edit(&snapshot)
			repo, _ := newDegradationSQL(t)
			if err := repo.SavePublicPricingSnapshot(context.Background(), snapshot); err == nil {
				t.Fatalf("invalid snapshot accepted: %+v", snapshot)
			}
		})
	}
	for _, tc := range []struct {
		station uint
		scope   string
		now     time.Time
	}{
		{0, valid.ScopeHash, time.Now()}, {7, "", time.Now()},
		{7, strings.Repeat("g", 64), time.Now()}, {7, valid.ScopeHash, time.Time{}},
	} {
		repo, _ := newDegradationSQL(t)
		if got, err := repo.LoadPublicPricingSnapshot(context.Background(), tc.station, 0, tc.scope, tc.now); err == nil || got != nil {
			t.Fatalf("invalid load key accepted: %+v, %v", got, err)
		}
	}
}

func TestRelayPublicPricingSnapshotExactHistoricalRead(t *testing.T) {
	for _, groupID := range []uint{0, 19} {
		want := publicPricingSnapshotFixture()
		want.GroupID = groupID
		now := time.Now().Add(-time.Minute)
		step := publicPricingSnapshotRow(want)
		step.check = func(query string, args []driver.NamedValue) {
			sql := publicMonitorSnapshotSQL(query)
			publicMonitorSnapshotCheckBound(t, query, args, `relay_station_id\s*=`, int64(want.RelayStationID))
			publicMonitorSnapshotCheckBound(t, query, args, `group_id\s*=`, int64(want.GroupID))
			publicMonitorSnapshotCheckBound(t, query, args, `scope_hash\s*=`, want.ScopeHash)
			publicMonitorSnapshotCheckBound(t, query, args, `version\s*=`, int64(1))
			publicMonitorSnapshotCheckBound(t, query, args, `snapshot_at\s*<=`, now)
			publicMonitorSnapshotCheckBound(t, query, args, `octet_length\(payload::text\)\s+between\s+1\s+and`, int64(MaxRelayPublicPricingSnapshotBytes))
			for _, expression := range []string{"relay_stations.deleted_at is null", "jsonb_typeof(payload) = 'object'"} {
				if !strings.Contains(sql, expression) {
					t.Fatalf("missing read guard %q: %s", expression, query)
				}
			}
			if strings.Contains(sql, "snapshot_at >=") || strings.Contains(sql, "snapshot_at > ") {
				t.Fatalf("historical read has age floor: %s", query)
			}
			if (groupID > 0) != strings.Contains(sql, "relay_groups.id = relay_public_pricing_snapshots.group_id") {
				t.Fatalf("wrong local group ownership check: %s", query)
			}
		}
		repo, state := newDegradationSQL(t, step)
		got, err := repo.LoadPublicPricingSnapshot(context.Background(), want.RelayStationID, want.GroupID, want.ScopeHash, now)
		if err != nil || got == nil || !reflect.DeepEqual(*got, want) || state.commits != 0 || state.rollbacks != 0 {
			t.Fatalf("historical read changed projection/time or wrote data: %+v, %v", got, err)
		}
	}
}

func TestRelayPublicPricingSnapshotRejectsInvalidRestoredRow(t *testing.T) {
	for _, edit := range []func(*RelayPublicPricingSnapshot){
		func(s *RelayPublicPricingSnapshot) { s.GroupID++ },
		func(s *RelayPublicPricingSnapshot) { s.RelayStationID++ },
		func(s *RelayPublicPricingSnapshot) { s.ScopeHash = strings.Repeat("cd", 32) },
		func(s *RelayPublicPricingSnapshot) { s.Version++ },
		func(s *RelayPublicPricingSnapshot) { s.SnapshotAt = time.Time{} },
		func(s *RelayPublicPricingSnapshot) { s.SnapshotAt = time.Now().Add(time.Hour) },
		func(s *RelayPublicPricingSnapshot) { s.Payload = "[]" },
		func(s *RelayPublicPricingSnapshot) {
			s.Payload = `{"value":"` + strings.Repeat("a", MaxRelayPublicPricingSnapshotBytes) + `"}`
		},
	} {
		key := publicPricingSnapshotFixture()
		invalid := key
		edit(&invalid)
		repo, _ := newDegradationSQL(t, publicPricingSnapshotRow(invalid))
		if got, err := repo.LoadPublicPricingSnapshot(context.Background(), key.RelayStationID, key.GroupID, key.ScopeHash, time.Now()); err == nil || got != nil {
			t.Fatalf("invalid stored row accepted: %+v, %v", got, err)
		}
	}
}

func TestRelayPublicPricingSnapshotSaveOwnershipAndStrictlyNewer(t *testing.T) {
	for _, groupID := range []uint{0, 19} {
		for _, validOwner := range []bool{false, true} {
			snapshot := publicPricingSnapshotFixture()
			snapshot.GroupID = groupID
			step := degradationSQLStep{contains: "WITH owner AS", columns: []string{"valid"}, rows: [][]driver.Value{{validOwner}}}
			step.check = func(query string, args []driver.NamedValue) {
				sql := publicMonitorSnapshotSQL(query)
				for _, expression := range []string{
					"deleted_at is null", "select 1 from relay_groups where id =", "and relay_station_id =",
					"cast(", "as jsonb)", "from owner where valid", "on conflict (relay_station_id, group_id, scope_hash)",
					"excluded.snapshot_at > relay_public_pricing_snapshots.snapshot_at",
				} {
					if !strings.Contains(sql, expression) {
						t.Fatalf("missing save guard %q: %s", expression, query)
					}
				}
				want := []any{int64(7), int64(groupID), int64(groupID), int64(7), int64(7), int64(groupID), snapshot.ScopeHash, int64(1), snapshot.Payload, snapshot.SnapshotAt}
				if len(args) != len(want) {
					t.Fatalf("save bindings=%+v", args)
				}
				for i := range want {
					if !reflect.DeepEqual(args[i].Value, want[i]) {
						t.Fatalf("save argument %d=%v, want=%v", i, args[i].Value, want[i])
					}
				}
			}
			repo, _ := newDegradationSQL(t, step)
			err := repo.SavePublicPricingSnapshot(context.Background(), snapshot)
			if validOwner && err != nil || !validOwner && !errors.Is(err, gorm.ErrRecordNotFound) {
				t.Fatalf("ownership=%v, save error=%v", validOwner, err)
			}
		}
	}
}

func TestRelayPublicPricingSnapshotPruneKeepsEveryLatestWithoutAgeCutoff(t *testing.T) {
	first := degradationSQLStep{contains: `DELETE FROM "relay_public_pricing_snapshots"`}
	first.check = func(query string, args []driver.NamedValue) {
		sql := publicMonitorSnapshotSQL(query)
		for _, expression := range []string{"version <> 1", "snapshot_at >", "deleted_at is null", "group_id > 0", "relay_groups.id = relay_public_pricing_snapshots.group_id", "relay_groups.relay_station_id = relay_public_pricing_snapshots.relay_station_id"} {
			if !strings.Contains(sql, expression) {
				t.Fatalf("missing orphan/version guard %q: %s", expression, query)
			}
		}
	}
	second := degradationSQLStep{contains: "DELETE FROM relay_public_pricing_snapshots AS stale"}
	second.check = func(query string, args []driver.NamedValue) {
		sql := publicMonitorSnapshotSQL(query)
		for _, expression := range []string{"partition by relay_station_id, group_id order by snapshot_at desc, id desc", "ranked.position > 1", "stale.id = ranked.id", "stale.snapshot_at = ranked.snapshot_at"} {
			if !strings.Contains(sql, expression) {
				t.Fatalf("unsafe retention SQL without %q: %s", expression, query)
			}
		}
		if len(args) != 0 || strings.Contains(sql, "interval") || strings.Contains(sql, "limit") || strings.Contains(sql, "offset") {
			t.Fatalf("latest group can be removed by age/global capacity: %s", query)
		}
	}
	repo, _ := newDegradationSQL(t, first, second)
	if err := repo.PrunePublicPricingSnapshots(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestPricingWarmStationIDsBoundedEligibleKeyset(t *testing.T) {
	for _, limit := range []int{-1, 0, 2, 65} {
		wantLimit := limit
		if wantLimit <= 0 || wantLimit > 64 {
			wantLimit = 64
		}
		step := degradationSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(8)}, {int64(11)}}}
		step.check = func(query string, args []driver.NamedValue) {
			sql := publicMonitorSnapshotSQL(query)
			for _, expression := range []string{"select id from relay_stations", "id >", "api_key_cipher <> ''", "exists (select 1 from relay_groups", "model_pricing_enabled =", "coalesce(relay_groups.is_exclusive, false)", "lower(btrim(coalesce(relay_groups.status, ''))) in ('', 'active', 'enabled')", "deleted_at is null", "order by id asc"} {
				if !strings.Contains(sql, expression) {
					t.Fatalf("missing lightweight eligibility guard %q: %s", expression, query)
				}
			}
			if strings.Contains(sql, "offset") || strings.Contains(sql, "relay_accounts") || strings.Contains(sql, "join") {
				t.Fatalf("warmup scan loads unrelated data or skips by offset: %s", query)
			}
			publicMonitorSnapshotCheckBound(t, query, args, `id\s*>`, int64(7))
			publicMonitorSnapshotCheckBound(t, query, args, `limit`, int64(wantLimit))
		}
		repo, _ := newDegradationSQL(t, step)
		got, err := repo.PricingWarmStationIDs(context.Background(), 7, limit)
		if err != nil || !reflect.DeepEqual(got, []uint{8, 11}) {
			t.Fatalf("station scan=%v, %v", got, err)
		}
	}
}

func TestRelayPublicPricingSnapshotErrorsAndCancellation(t *testing.T) {
	failure := errors.New("pricing fixture failure")
	fixture := publicPricingSnapshotFixture()
	for _, operation := range []struct {
		step degradationSQLStep
		run  func(context.Context, *RelayStations) error
	}{
		{degradationSQLStep{contains: `FROM "relay_public_pricing_snapshots"`, err: failure}, func(ctx context.Context, r *RelayStations) error {
			_, err := r.LoadPublicPricingSnapshot(ctx, fixture.RelayStationID, fixture.GroupID, fixture.ScopeHash, time.Now())
			return err
		}},
		{degradationSQLStep{contains: "WITH owner AS", err: failure}, func(ctx context.Context, r *RelayStations) error { return r.SavePublicPricingSnapshot(ctx, fixture) }},
		{degradationSQLStep{contains: `DELETE FROM "relay_public_pricing_snapshots"`, err: failure}, func(ctx context.Context, r *RelayStations) error { return r.PrunePublicPricingSnapshots(ctx) }},
		{degradationSQLStep{contains: `FROM "relay_stations"`, err: failure}, func(ctx context.Context, r *RelayStations) error {
			_, err := r.PricingWarmStationIDs(ctx, 0, 64)
			return err
		}},
	} {
		repo, _ := newDegradationSQL(t, operation.step)
		if err := operation.run(context.Background(), repo); !errors.Is(err, failure) {
			t.Fatalf("database error hidden: %v", err)
		}
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		repo, _ = newDegradationSQL(t)
		if err := operation.run(canceled, repo); !errors.Is(err, context.Canceled) {
			t.Fatalf("operation ignored canceled context: %v", err)
		}
	}
	repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `FROM "relay_public_pricing_snapshots"`, columns: []string{"id"}})
	if got, err := repo.LoadPublicPricingSnapshot(context.Background(), fixture.RelayStationID, fixture.GroupID, fixture.ScopeHash, time.Now()); err != nil || got != nil {
		t.Fatalf("missing snapshot=%+v, %v", got, err)
	}
}
