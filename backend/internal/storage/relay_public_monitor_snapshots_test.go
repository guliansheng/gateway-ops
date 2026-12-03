package storage

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// All persistence checks use the scripted SQL driver, not PostgreSQL or an
// upstream service. Inspect individual predicates rather than a complete SQL
// string so equivalent GORM projections and conflict-update forms remain valid.
func publicMonitorSnapshotFixture() RelayPublicMonitorSnapshot {
	return RelayPublicMonitorSnapshot{
		RelayStationID:  7,
		RangeKey:        "90m",
		ScopeHash:       strings.Repeat("a1", 32),
		SnapshotVersion: 1,
		SnapshotJSON:    `{"groups":[{"id":9,"request_count":17}],"data_complete":true}`,
		SnapshotAt:      time.Date(2026, time.May, 4, 12, 30, 0, 123000000, time.UTC),
	}
}

func publicMonitorSnapshotSQL(query string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.ReplaceAll(query, `"`, ""))), " ")
}

func publicMonitorSnapshotCheckBound(t *testing.T, query string, args []driver.NamedValue, expression string, want any) {
	t.Helper()
	match := regexp.MustCompile(`\b` + expression + `\s*\$(\d+)\b`).FindStringSubmatch(publicMonitorSnapshotSQL(query))
	if len(match) != 2 {
		t.Fatalf("missing snapshot SQL predicate %q: %s", expression, query)
	}
	position, err := strconv.Atoi(match[1])
	if err != nil || position < 1 || position > len(args) {
		t.Fatalf("invalid snapshot SQL placeholder %q: %s", match[1], query)
	}
	got := args[position-1].Value
	if wantTime, ok := want.(time.Time); ok {
		gotTime, ok := got.(time.Time)
		if !ok || !gotTime.Equal(wantTime) {
			t.Fatalf("snapshot %s argument=%v, want=%v", expression, got, want)
		}
	} else if !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot %s argument=%v, want=%v", expression, got, want)
	}
}

func publicMonitorSnapshotRow(snapshot RelayPublicMonitorSnapshot) degradationSQLStep {
	return degradationSQLStep{
		contains: `FROM "relay_public_monitor_snapshots"`,
		columns:  []string{"id", "relay_station_id", "range_key", "scope_hash", "snapshot_version", "snapshot_json", "snapshot_at"},
		rows: [][]driver.Value{{
			int64(snapshot.ID), int64(snapshot.RelayStationID), snapshot.RangeKey, snapshot.ScopeHash,
			int64(snapshot.SnapshotVersion), snapshot.SnapshotJSON, snapshot.SnapshotAt,
		}},
	}
}

func TestRelayPublicMonitorSnapshotLoadRejectsInvalidKeyBeforeSQL(t *testing.T) {
	for _, tc := range []struct {
		name    string
		station uint
		rangeID string
		scope   string
		now     time.Time
	}{
		{"zero station", 0, "90m", strings.Repeat("ab", 32), time.Now()},
		{"empty range", 7, "", strings.Repeat("ab", 32), time.Now()},
		{"unsupported range", 7, "1h", strings.Repeat("ab", 32), time.Now()},
		{"range whitespace", 7, "90m ", strings.Repeat("ab", 32), time.Now()},
		{"range case", 7, "24H", strings.Repeat("ab", 32), time.Now()},
		{"empty scope", 7, "90m", "", time.Now()},
		{"short scope", 7, "90m", strings.Repeat("a", 63), time.Now()},
		{"long scope", 7, "90m", strings.Repeat("a", 66), time.Now()},
		{"nonhex scope", 7, "90m", strings.Repeat("g", 64), time.Now()},
		{"scope whitespace", 7, "90m", " " + strings.Repeat("a", 63), time.Now()},
		{"raw sha bytes", 7, "90m", strings.Repeat("a", 32), time.Now()},
		{"zero clock", 7, "90m", strings.Repeat("ab", 32), time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := newDegradationSQL(t)
			got, err := repo.LoadPublicMonitorSnapshot(context.Background(), tc.station, tc.rangeID, tc.scope, tc.now)
			if err == nil || got != nil {
				t.Fatalf("invalid snapshot key accepted: snapshot=%+v err=%v", got, err)
			}
		})
	}
}

func TestRelayPublicMonitorSnapshotLoadExactHistoricalScopeReadOnly(t *testing.T) {
	if MaxRelayPublicMonitorSnapshotBytes != 1<<20 {
		t.Fatal("display snapshot byte budget changed")
	}
	for _, rangeKey := range []string{"90m", "yesterday", "24h", "7d", "30d"} {
		t.Run(rangeKey, func(t *testing.T) {
			want := publicMonitorSnapshotFixture()
			want.ID, want.RangeKey = 42, rangeKey
			if rangeKey == "30d" {
				want.ScopeHash = strings.ToUpper(want.ScopeHash)
			}
			now := want.SnapshotAt.Add(45 * 24 * time.Hour)
			step := publicMonitorSnapshotRow(want)
			step.check = func(query string, args []driver.NamedValue) {
				sql := publicMonitorSnapshotSQL(query)
				if !strings.HasPrefix(sql, "select ") || strings.Contains(sql, " for update") || strings.Contains(sql, " or ") || strings.Contains(sql, " join ") {
					t.Fatalf("snapshot load is not a single exact read: %s", query)
				}
				publicMonitorSnapshotCheckBound(t, query, args, `relay_station_id\s*=`, int64(want.RelayStationID))
				publicMonitorSnapshotCheckBound(t, query, args, `range_key\s*=`, want.RangeKey)
				publicMonitorSnapshotCheckBound(t, query, args, `scope_hash\s*=`, want.ScopeHash)
				publicMonitorSnapshotCheckBound(t, query, args, `snapshot_version\s*=`, int64(1))
				if regexp.MustCompile(`\bsnapshot_at\s*(?:>|>=|between)`).MatchString(sql) {
					t.Fatalf("snapshot display read must not discard history by capture age: %s", query)
				}
				publicMonitorSnapshotCheckBound(t, query, args, `snapshot_at\s*<=`, now)
				publicMonitorSnapshotCheckBound(t, query, args, `octet_length\(snapshot_json\)\s+between\s+1\s+and`, int64(MaxRelayPublicMonitorSnapshotBytes))
			}
			repo, state := newDegradationSQL(t, step, step)
			for i := 0; i < 2; i++ {
				got, err := repo.LoadPublicMonitorSnapshot(context.Background(), want.RelayStationID, want.RangeKey, want.ScopeHash, now)
				if err != nil || got == nil || !reflect.DeepEqual(*got, want) {
					t.Fatalf("exact snapshot read=%+v err=%v, want=%+v", got, err, want)
				}
				if got.SnapshotAt.Equal(now) {
					t.Fatal("snapshot read extended original collection timestamp")
				}
			}
			if state.commits != 0 || state.rollbacks != 0 {
				t.Fatal("snapshot read opened a transaction")
			}
		})
	}
}

func TestRelayPublicMonitorSnapshotCandidatesKeepBoundedHistoricalReads(t *testing.T) {
	for _, rangeKey := range []string{"90m", "yesterday", "24h", "7d", "30d"} {
		t.Run(rangeKey, func(t *testing.T) {
			newer := publicMonitorSnapshotFixture()
			newer.ID, newer.RangeKey = 43, rangeKey
			older := newer
			older.ID, older.ScopeHash = 42, strings.Repeat("b2", 32)
			older.SnapshotAt = newer.SnapshotAt.Add(-24 * time.Hour)
			now := newer.SnapshotAt.Add(45 * 24 * time.Hour)
			step := publicMonitorSnapshotRow(newer)
			step.rows = append(step.rows, publicMonitorSnapshotRow(older).rows...)
			step.check = func(query string, args []driver.NamedValue) {
				sql := publicMonitorSnapshotSQL(query)
				if !strings.HasPrefix(sql, "select ") || strings.Contains(sql, " for update") || strings.Contains(sql, " join ") || regexp.MustCompile(`\bsnapshot_at\s*(?:>|>=|between)`).MatchString(sql) {
					t.Fatalf("history candidates must be a local age-independent read: %s", query)
				}
				publicMonitorSnapshotCheckBound(t, query, args, `relay_station_id\s*=`, int64(newer.RelayStationID))
				publicMonitorSnapshotCheckBound(t, query, args, `range_key\s*=`, rangeKey)
				publicMonitorSnapshotCheckBound(t, query, args, `snapshot_version\s*=`, int64(1))
				publicMonitorSnapshotCheckBound(t, query, args, `snapshot_at\s*<=`, now)
				publicMonitorSnapshotCheckBound(t, query, args, `octet_length\(snapshot_json\)\s+between\s+1\s+and`, int64(MaxRelayPublicMonitorSnapshotBytes))
				publicMonitorSnapshotCheckBound(t, query, args, `limit`, int64(128))
				if !strings.Contains(sql, "order by snapshot_at desc, id desc") {
					t.Fatalf("history candidates lost latest-first deterministic ordering: %s", query)
				}
			}
			repo, state := newDegradationSQL(t, step)
			got, err := repo.PublicMonitorSnapshotCandidates(context.Background(), newer.RelayStationID, rangeKey, now)
			if err != nil || !reflect.DeepEqual(got, []RelayPublicMonitorSnapshot{newer, older}) {
				t.Fatalf("history candidates changed capture values/times: got=%+v err=%v", got, err)
			}
			if state.commits != 0 || state.rollbacks != 0 {
				t.Fatal("history candidates opened a transaction")
			}
		})
	}
}

func TestRelayPublicMonitorSnapshotCandidatesValidationAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		station uint
		rangeID string
		now     time.Time
	}{
		{"zero station", 0, "90m", time.Now()},
		{"empty range", 7, "", time.Now()},
		{"unsupported range", 7, "1h", time.Now()},
		{"range whitespace", 7, "90m ", time.Now()},
		{"zero clock", 7, "90m", time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := newDegradationSQL(t)
			got, err := repo.PublicMonitorSnapshotCandidates(context.Background(), tc.station, tc.rangeID, tc.now)
			if err == nil || got != nil {
				t.Fatalf("invalid candidate key accepted: got=%+v err=%v", got, err)
			}
		})
	}
	queryErr := errors.New("isolated public history candidate query failure")
	repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `FROM "relay_public_monitor_snapshots"`, err: queryErr})
	key := publicMonitorSnapshotFixture()
	if got, err := repo.PublicMonitorSnapshotCandidates(context.Background(), key.RelayStationID, key.RangeKey, key.SnapshotAt); !errors.Is(err, queryErr) || len(got) != 0 {
		t.Fatalf("history candidate query error hidden: got=%+v err=%v", got, err)
	}
}

func TestRelayPublicMonitorSnapshotLoadMissingAndErrors(t *testing.T) {
	queryErr := errors.New("isolated public snapshot query failure")
	for _, tc := range []struct {
		name string
		step degradationSQLStep
		want error
	}{
		{"missing", degradationSQLStep{contains: `FROM "relay_public_monitor_snapshots"`, columns: []string{"id"}}, nil},
		{"record not found", degradationSQLStep{contains: `FROM "relay_public_monitor_snapshots"`, err: gorm.ErrRecordNotFound}, nil},
		{"database failure", degradationSQLStep{contains: `FROM "relay_public_monitor_snapshots"`, err: queryErr}, queryErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := newDegradationSQL(t, tc.step)
			key := publicMonitorSnapshotFixture()
			got, err := repo.LoadPublicMonitorSnapshot(context.Background(), key.RelayStationID, key.RangeKey, key.ScopeHash, key.SnapshotAt)
			if got != nil || !errors.Is(err, tc.want) {
				t.Fatalf("missing/error snapshot=%+v err=%v, want=%v", got, err, tc.want)
			}
		})
	}
}

func TestRelayPublicMonitorSnapshotLoadDefensiveByteLimit(t *testing.T) {
	// The SQL predicate prevents oversized rows from crossing the DB boundary;
	// the post-scan guard must still reject malformed fixture/driver results.
	for _, size := range []int{0, MaxRelayPublicMonitorSnapshotBytes, MaxRelayPublicMonitorSnapshotBytes + 1} {
		t.Run(fmt.Sprintf("bytes=%d", size), func(t *testing.T) {
			row := publicMonitorSnapshotFixture()
			row.SnapshotJSON = ""
			if size > 0 {
				row.SnapshotJSON = `{"pad":"` + strings.Repeat("x", size-10) + `"}`
			}
			repo, _ := newDegradationSQL(t, publicMonitorSnapshotRow(row))
			got, err := repo.LoadPublicMonitorSnapshot(context.Background(), row.RelayStationID, row.RangeKey, row.ScopeHash, row.SnapshotAt)
			if size == MaxRelayPublicMonitorSnapshotBytes {
				if err != nil || got == nil || got.SnapshotJSON != row.SnapshotJSON {
					t.Fatalf("exact byte limit rejected: snapshot present=%v err=%v", got != nil, err)
				}
			} else if err == nil || got != nil {
				t.Fatalf("invalid stored byte size accepted: bytes=%d snapshot present=%v err=%v", size, got != nil, err)
			}
		})
	}
}

func TestRelayPublicMonitorSnapshotSaveValidationBeforeSQL(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*RelayPublicMonitorSnapshot)
	}{
		{"zero station", func(s *RelayPublicMonitorSnapshot) { s.RelayStationID = 0 }},
		{"empty range", func(s *RelayPublicMonitorSnapshot) { s.RangeKey = "" }},
		{"unsupported range", func(s *RelayPublicMonitorSnapshot) { s.RangeKey = "1h" }},
		{"range whitespace", func(s *RelayPublicMonitorSnapshot) { s.RangeKey = " 90m" }},
		{"empty scope", func(s *RelayPublicMonitorSnapshot) { s.ScopeHash = "" }},
		{"short scope", func(s *RelayPublicMonitorSnapshot) { s.ScopeHash = strings.Repeat("a", 63) }},
		{"long scope", func(s *RelayPublicMonitorSnapshot) { s.ScopeHash = strings.Repeat("a", 66) }},
		{"nonhex scope", func(s *RelayPublicMonitorSnapshot) { s.ScopeHash = strings.Repeat("g", 64) }},
		{"scope whitespace", func(s *RelayPublicMonitorSnapshot) { s.ScopeHash = strings.Repeat("a", 63) + " " }},
		{"zero version", func(s *RelayPublicMonitorSnapshot) { s.SnapshotVersion = 0 }},
		{"future version", func(s *RelayPublicMonitorSnapshot) { s.SnapshotVersion = 2 }},
		{"negative version", func(s *RelayPublicMonitorSnapshot) { s.SnapshotVersion = -1 }},
		{"zero collection time", func(s *RelayPublicMonitorSnapshot) { s.SnapshotAt = time.Time{} }},
		{"empty JSON", func(s *RelayPublicMonitorSnapshot) { s.SnapshotJSON = "" }},
		{"oversized JSON", func(s *RelayPublicMonitorSnapshot) {
			s.SnapshotJSON = `{"pad":"` + strings.Repeat("a", MaxRelayPublicMonitorSnapshotBytes-9) + `"}`
		}},
		{"multibyte byte limit", func(s *RelayPublicMonitorSnapshot) {
			s.SnapshotJSON = `{"pad":"` + strings.Repeat("中", MaxRelayPublicMonitorSnapshotBytes/3) + `"}`
		}},
		{"malformed JSON", func(s *RelayPublicMonitorSnapshot) { s.SnapshotJSON = `{"groups":` }},
		{"trailing document", func(s *RelayPublicMonitorSnapshot) { s.SnapshotJSON = `{} {}` }},
		{"trailing garbage", func(s *RelayPublicMonitorSnapshot) { s.SnapshotJSON = `{}junk` }},
		{"whitespace JSON", func(s *RelayPublicMonitorSnapshot) { s.SnapshotJSON = " \n\t " }},
		{"null JSON", func(s *RelayPublicMonitorSnapshot) { s.SnapshotJSON = `null` }},
		{"array JSON", func(s *RelayPublicMonitorSnapshot) { s.SnapshotJSON = `[{"groups":[]}]` }},
		{"string JSON", func(s *RelayPublicMonitorSnapshot) { s.SnapshotJSON = `"{}"` }},
		{"boolean JSON", func(s *RelayPublicMonitorSnapshot) { s.SnapshotJSON = `true` }},
		{"number JSON", func(s *RelayPublicMonitorSnapshot) { s.SnapshotJSON = `42` }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := newDegradationSQL(t)
			snapshot := publicMonitorSnapshotFixture()
			tc.mutate(&snapshot)
			if err := repo.SavePublicMonitorSnapshot(context.Background(), snapshot); err == nil {
				t.Fatal("invalid public snapshot accepted")
			}
		})
	}
}

func publicMonitorSnapshotInsertStep(t *testing.T, want RelayPublicMonitorSnapshot) degradationSQLStep {
	t.Helper()
	return degradationSQLStep{
		contains: `INSERT INTO "relay_public_monitor_snapshots"`,
		columns:  []string{"id"},
		rows:     [][]driver.Value{{int64(42)}},
		check: func(query string, args []driver.NamedValue) {
			sql := publicMonitorSnapshotSQL(query)
			insert := regexp.MustCompile(`^insert into relay_public_monitor_snapshots\s*\(([^)]+)\)\s*values\s*\(([^)]+)\)`).FindStringSubmatch(sql)
			if len(insert) != 3 {
				t.Fatalf("snapshot write is not an insert: %s", query)
			}
			columns, values := strings.Split(insert[1], ","), strings.Split(insert[2], ",")
			if len(columns) != len(values) {
				t.Fatalf("snapshot insert columns/value mismatch: %s", query)
			}
			wantValues := map[string]any{
				"relay_station_id": int64(want.RelayStationID), "range_key": want.RangeKey, "scope_hash": want.ScopeHash,
				"snapshot_version": int64(want.SnapshotVersion), "snapshot_json": want.SnapshotJSON, "snapshot_at": want.SnapshotAt,
			}
			for i, column := range columns {
				column = strings.TrimSpace(column)
				expected, ok := wantValues[column]
				if !ok {
					t.Fatalf("snapshot wrote unrelated column %q", column)
				}
				position, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(values[i]), "$"))
				if err != nil || position < 1 || position > len(args) {
					t.Fatalf("snapshot value placeholder %q invalid", values[i])
				}
				got := args[position-1].Value
				if expectedTime, ok := expected.(time.Time); ok {
					if actualTime, ok := got.(time.Time); !ok || !actualTime.Equal(expectedTime) {
						t.Fatalf("snapshot write changed original collection time: %v, want=%v", got, expected)
					}
				} else if !reflect.DeepEqual(got, expected) {
					t.Fatalf("snapshot insert %s changed input (got %T, want %T)", column, got, expected)
				}
				delete(wantValues, column)
			}
			if len(wantValues) != 0 {
				t.Fatalf("snapshot insert omitted required columns: %v", wantValues)
			}
			conflict := regexp.MustCompile(`on conflict\s*\(([^)]+)\)\s*do update set\s+(.+)`).FindStringSubmatch(sql)
			if len(conflict) != 3 || strings.ReplaceAll(conflict[1], " ", "") != "relay_station_id,range_key,scope_hash" {
				t.Fatalf("snapshot conflict target is not station/range/scope: %s", query)
			}
			updates := conflict[2]
			for _, key := range []string{"id", "relay_station_id", "range_key", "scope_hash"} {
				if regexp.MustCompile(`(^|,)\s*` + key + `\s*=`).MatchString(updates) {
					t.Fatalf("snapshot upsert changes immutable key %q: %s", key, query)
				}
			}
			for _, column := range []string{"snapshot_json", "snapshot_at", "snapshot_version"} {
				if !regexp.MustCompile(`(^|,)\s*` + column + `\s*=`).MatchString(updates) {
					t.Fatalf("snapshot upsert omits %s: %s", column, query)
				}
			}
			newer := `excluded\.snapshot_at\s*>\s*relay_public_monitor_snapshots\.snapshot_at\b`
			guarded := regexp.MustCompile(`\bwhere\s+\(?\s*` + newer).MatchString(updates)
			if guarded {
				for _, column := range []string{"snapshot_json", "snapshot_at"} {
					if !regexp.MustCompile(`\b` + column + `\s*=\s*excluded\.` + column + `\b`).MatchString(updates) {
						t.Fatalf("guarded upsert does not publish incoming %s: %s", column, query)
					}
				}
			} else {
				payloadGuard := regexp.MustCompile(`snapshot_json\s*=\s*case when\s+` + newer + `\s+then excluded\.snapshot_json\s+else relay_public_monitor_snapshots\.snapshot_json\s+end`)
				timestampGuard := regexp.MustCompile(`snapshot_at\s*=\s*greatest\(relay_public_monitor_snapshots\.snapshot_at\s*,\s*excluded\.snapshot_at\)`)
				if !payloadGuard.MatchString(updates) || !timestampGuard.MatchString(updates) {
					t.Fatalf("equal/older snapshot can replace newer payload or timestamp: %s", query)
				}
			}
		},
	}
}

func TestRelayPublicMonitorSnapshotSaveNewestScopedUpsert(t *testing.T) {
	initial := publicMonitorSnapshotFixture()
	newer := initial
	newer.SnapshotAt = initial.SnapshotAt.Add(time.Minute)
	newer.SnapshotJSON = `{"groups":[{"id":9,"request_count":23}]}`
	equal := newer
	equal.SnapshotJSON = `{"groups":[{"id":9,"request_count":99}]}`
	older := initial
	older.SnapshotAt = initial.SnapshotAt.Add(-time.Minute)
	older.SnapshotJSON = `{"groups":[{"id":9,"request_count":1}]}`
	otherScope := newer
	otherScope.ScopeHash = strings.Repeat("b2", 32)
	otherRange := newer
	otherRange.RangeKey = "7d"
	otherStation := newer
	otherStation.RelayStationID++
	writes := []RelayPublicMonitorSnapshot{initial, newer, equal, older, otherScope, otherRange, otherStation}
	steps := make([]degradationSQLStep, len(writes))
	for i, snapshot := range writes {
		steps[i] = publicMonitorSnapshotInsertStep(t, snapshot)
	}
	repo, _ := newDegradationSQL(t, steps...)
	for _, snapshot := range writes {
		before := snapshot
		if err := repo.SavePublicMonitorSnapshot(context.Background(), snapshot); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(snapshot, before) {
			t.Fatal("save mutated caller's snapshot")
		}
	}
}

func TestRelayPublicMonitorSnapshotSaveValidJSONBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, json, rangeKey, scope string
	}{
		{"empty object", `{}`, "90m", strings.Repeat("ab", 32)},
		{"surrounding whitespace", " \n\t{\"groups\":[]} \n", "24h", strings.Repeat("ab", 32)},
		{"nested object", `{"groups":[],"meta":{"complete":true},"count":0}`, "7d", strings.Repeat("ab", 32)},
		{"maximum bytes and uppercase hex", `{"pad":"` + strings.Repeat("a", MaxRelayPublicMonitorSnapshotBytes-10) + `"}`, "30d", strings.Repeat("AB", 32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := publicMonitorSnapshotFixture()
			snapshot.SnapshotJSON, snapshot.RangeKey, snapshot.ScopeHash = tc.json, tc.rangeKey, tc.scope
			repo, _ := newDegradationSQL(t, publicMonitorSnapshotInsertStep(t, snapshot))
			if err := repo.SavePublicMonitorSnapshot(context.Background(), snapshot); err != nil {
				t.Fatalf("valid JSON object rejected: bytes=%d err=%v", len(snapshot.SnapshotJSON), err)
			}
		})
	}
	t.Run("database error", func(t *testing.T) {
		queryErr := errors.New("isolated public snapshot insert failure")
		repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `INSERT INTO "relay_public_monitor_snapshots"`, err: queryErr})
		if err := repo.SavePublicMonitorSnapshot(context.Background(), publicMonitorSnapshotFixture()); !errors.Is(err, queryErr) {
			t.Fatalf("snapshot save hid database error: %v", err)
		}
	})
}

func TestRelayPublicMonitorSnapshotPruneDeletedAnd1024CapacityWithoutAgeCutoff(t *testing.T) {
	if relayPublicMonitorSnapshotCapacity != 1024 {
		t.Fatalf("whole-view and group-history capacity=%d, want 1024", relayPublicMonitorSnapshotCapacity)
	}
	now := publicMonitorSnapshotFixture().SnapshotAt
	repo, _ := newDegradationSQL(t,
		degradationSQLStep{contains: `DELETE FROM "relay_public_monitor_snapshots"`, check: func(query string, args []driver.NamedValue) {
			sql := publicMonitorSnapshotSQL(query)
			if !regexp.MustCompile(`where\s+relay_station_id\s+not in\s*\(select id from relay_stations where deleted_at is null\)`).MatchString(sql) || strings.Contains(sql, "snapshot_at") || strings.Contains(sql, "scope_hash") || len(args) != 0 {
				t.Fatalf("first prune must remove only deleted/missing stations, not old captures: %s args=%v", query, args)
			}
		}},
		degradationSQLStep{contains: `DELETE FROM relay_public_monitor_snapshots`, check: func(query string, args []driver.NamedValue) {
			sql := publicMonitorSnapshotSQL(query)
			for _, required := range []string{
				"using ( select id, snapshot_at from relay_public_monitor_snapshots order by snapshot_at desc, id desc offset $",
				") as ranked where stale.id = ranked.id and stale.snapshot_at = ranked.snapshot_at",
			} {
				if !strings.Contains(sql, required) {
					t.Fatalf("capacity prune lost deterministic ranking or concurrent newer-write guard %q: %s", required, query)
				}
			}
			if regexp.MustCompile(`\bsnapshot_at\s*(?:<|<=|>|>=|between)`).MatchString(sql) {
				t.Fatalf("capacity prune must not expire captures by age: %s", query)
			}
			publicMonitorSnapshotCheckBound(t, query, args, `offset`, int64(1024))
			if len(args) != 1 {
				t.Fatalf("unexpected capacity prune arguments: %v", args)
			}
		}},
	)
	if err := repo.PrunePublicMonitorSnapshots(context.Background(), now); err != nil {
		t.Fatal(err)
	}
}

func TestRelayPublicMonitorSnapshotPruneErrors(t *testing.T) {
	queryErr := errors.New("isolated public snapshot prune failure")
	for _, failCapacity := range []bool{false, true} {
		t.Run(fmt.Sprintf("capacity=%v", failCapacity), func(t *testing.T) {
			steps := []degradationSQLStep{{contains: `DELETE FROM "relay_public_monitor_snapshots"`, err: queryErr}}
			if failCapacity {
				steps[0].err = nil
				steps = append(steps, degradationSQLStep{contains: `DELETE FROM relay_public_monitor_snapshots`, err: queryErr})
			}
			repo, _ := newDegradationSQL(t, steps...)
			if err := repo.PrunePublicMonitorSnapshots(context.Background(), publicMonitorSnapshotFixture().SnapshotAt); !errors.Is(err, queryErr) {
				t.Fatalf("snapshot prune error hidden: %v", err)
			}
		})
	}
}

func TestRelayPublicMonitorSnapshotOperationsHonorCancellation(t *testing.T) {
	for _, expired := range []bool{false, true} {
		for _, operation := range []string{"load", "candidates", "save", "prune"} {
			t.Run(fmt.Sprintf("%s/expired=%v", operation, expired), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				wantErr := context.Canceled
				if expired {
					cancel()
					ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
					wantErr = context.DeadlineExceeded
				} else {
					cancel()
				}
				defer cancel()
				repo, _ := newDegradationSQL(t)
				snapshot := publicMonitorSnapshotFixture()
				var err error
				switch operation {
				case "load":
					var got *RelayPublicMonitorSnapshot
					got, err = repo.LoadPublicMonitorSnapshot(ctx, snapshot.RelayStationID, snapshot.RangeKey, snapshot.ScopeHash, snapshot.SnapshotAt)
					if got != nil {
						t.Fatal("canceled load returned a snapshot")
					}
				case "candidates":
					var got []RelayPublicMonitorSnapshot
					got, err = repo.PublicMonitorSnapshotCandidates(ctx, snapshot.RelayStationID, snapshot.RangeKey, snapshot.SnapshotAt)
					if len(got) != 0 {
						t.Fatal("canceled candidate read returned snapshots")
					}
				case "save":
					err = repo.SavePublicMonitorSnapshot(ctx, snapshot)
				case "prune":
					err = repo.PrunePublicMonitorSnapshots(ctx, snapshot.SnapshotAt)
				}
				if !errors.Is(err, wantErr) {
					t.Fatalf("snapshot %s ignored context cancellation: %v", operation, err)
				}
			})
		}
	}
	t.Run("cancel between prune statements", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `DELETE FROM "relay_public_monitor_snapshots"`})
		if err := repo.db.Callback().Delete().After("gorm:delete").Register("test:public_snapshot_cancel_prune", func(*gorm.DB) { cancel() }); err != nil {
			t.Fatal(err)
		}
		if err := repo.PrunePublicMonitorSnapshots(ctx, publicMonitorSnapshotFixture().SnapshotAt); !errors.Is(err, context.Canceled) {
			t.Fatalf("capacity prune ignored canceled caller: %v", err)
		}
	})
}

func TestRelayPublicMonitorSnapshotModelMatchesMigration(t *testing.T) {
	parsed, err := schema.Parse(&RelayPublicMonitorSnapshot{}, &sync.Map{}, schema.NamingStrategy{})
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Table != "relay_public_monitor_snapshots" || len(parsed.Relationships.Relations) != 0 {
		t.Fatalf("snapshot model depends on unrelated relational state: table=%s relations=%v", parsed.Table, parsed.Relationships.Relations)
	}
	wantFields := []string{"id", "relay_station_id", "range_key", "scope_hash", "snapshot_version", "snapshot_json", "snapshot_at"}
	if !reflect.DeepEqual(parsed.DBNames, wantFields) || parsed.LookUpField("CreatedAt") != nil || parsed.LookUpField("UpdatedAt") != nil || parsed.LookUpField("DeletedAt") != nil {
		t.Fatalf("snapshot schema includes unexpected state/timestamps: %v", parsed.DBNames)
	}
	if id := parsed.LookUpField("ID"); id == nil || !id.PrimaryKey {
		t.Fatal("snapshot primary key missing")
	}
	for _, name := range wantFields[1:] {
		if field := parsed.LookUpField(name); field == nil || !field.NotNull || field.AutoCreateTime != 0 || field.AutoUpdateTime != 0 {
			t.Fatalf("snapshot %s lacks immutable explicit not-null storage", name)
		}
	}
	if parsed.LookUpField("RangeKey").Size != 16 || parsed.LookUpField("ScopeHash").Size != 64 || parsed.LookUpField("SnapshotVersion").DefaultValue != "1" || parsed.LookUpField("SnapshotJSON").DataType != "text" {
		t.Fatal("snapshot range/scope/version/payload schema changed")
	}
	const indexName = "idx_relay_public_monitor_station_range_scope"
	index := parsed.LookIndex(indexName)
	if index == nil || index.Class != "UNIQUE" || index.Where != "" {
		t.Fatal("snapshot exact-scope conflict index missing or partial")
	}
	var fields []string
	for _, field := range index.Fields {
		fields = append(fields, field.DBName)
	}
	if !reflect.DeepEqual(fields, []string{"relay_station_id", "range_key", "scope_hash"}) {
		t.Fatalf("snapshot conflict index excludes scope or uses wrong order: %v", fields)
	}
	atIndex := parsed.LookIndex("idx_relay_public_monitor_snapshots_snapshot_at")
	if atIndex == nil || len(atIndex.Fields) != 1 || atIndex.Fields[0].DBName != "snapshot_at" {
		t.Fatal("snapshot retention index missing")
	}
	migration, err := os.ReadFile("../../migrations/0023_relay_public_monitor_snapshots.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql := publicMonitorSnapshotSQL(string(migration))
	for _, fragment := range []string{
		"create table if not exists " + parsed.Table,
		"id bigserial primary key", "relay_station_id bigint not null", "range_key varchar(16) not null",
		"scope_hash varchar(64) not null", "snapshot_version integer not null default 1", "snapshot_json text not null", "snapshot_at timestamptz not null",
		"create unique index if not exists " + indexName + " on " + parsed.Table + " (" + strings.Join(fields, ", ") + ")",
		"create index if not exists " + atIndex.Name + " on " + parsed.Table + " (snapshot_at)",
	} {
		if !strings.Contains(sql, fragment) {
			t.Fatalf("snapshot migration/model mismatch, missing %q", fragment)
		}
	}
}
