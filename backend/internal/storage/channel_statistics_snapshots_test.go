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

func channelStatisticsPaddingJSON(size int) string {
	const prefix, suffix = `{"padding":"`, `"}`
	if size < len(prefix)+len(suffix) {
		panic("requested JSON size is too small")
	}
	return prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix
}

func channelStatisticsSnapshotFixture() ChannelStatisticsSnapshot {
	return ChannelStatisticsSnapshot{
		RangeKey:        "24h",
		ScopeHash:       strings.Repeat("ab", 32),
		SnapshotVersion: 1,
		SnapshotJSON:    `{"metrics":[],"summary":{"consumption_amount":12.5}}`,
		SnapshotAt:      time.Date(2026, time.December, 1, 12, 30, 0, 123000000, time.UTC),
	}
}

func channelStatisticsSnapshotSQL(query string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.ReplaceAll(query, `"`, ""))), " ")
}

func channelStatisticsSnapshotCheckBound(t *testing.T, query string, args []driver.NamedValue, expression string, want any) {
	t.Helper()
	match := regexp.MustCompile(`\b` + expression + `\s*\$(\d+)\b`).FindStringSubmatch(channelStatisticsSnapshotSQL(query))
	if len(match) != 2 {
		t.Fatalf("missing channel statistics SQL predicate %q: %s", expression, query)
	}
	position, err := strconv.Atoi(match[1])
	if err != nil || position < 1 || position > len(args) {
		t.Fatalf("invalid channel statistics placeholder %q: %s", match[1], query)
	}
	got := args[position-1].Value
	if expectedTime, ok := want.(time.Time); ok {
		actualTime, timeOK := got.(time.Time)
		if !timeOK || !actualTime.Equal(expectedTime) {
			t.Fatalf("channel statistics predicate %s value=%v want=%v", expression, got, want)
		}
	} else if !reflect.DeepEqual(got, want) {
		t.Fatalf("channel statistics predicate %s value=%v want=%v", expression, got, want)
	}
}

func channelStatisticsSnapshotRow(snapshot ChannelStatisticsSnapshot) degradationSQLStep {
	return degradationSQLStep{
		contains: `FROM "channel_statistics_snapshots"`,
		columns:  []string{"id", "range_key", "scope_hash", "configuration_hash", "snapshot_version", "snapshot_json", "snapshot_at"},
		rows: [][]driver.Value{{
			int64(snapshot.ID), snapshot.RangeKey, snapshot.ScopeHash, snapshot.ConfigurationHash,
			int64(snapshot.SnapshotVersion), snapshot.SnapshotJSON, snapshot.SnapshotAt,
		}},
	}
}

func TestChannelStatisticsSnapshotKeyValidation(t *testing.T) {
	now := time.Now().UTC()
	for _, rangeKey := range []string{"today", "yesterday", "24h", "7d", "30d", "all"} {
		t.Run(rangeKey, func(t *testing.T) {
			snapshot := channelStatisticsSnapshotFixture()
			snapshot.RangeKey = rangeKey
			if rangeKey == "all" {
				snapshot.ScopeHash = strings.ToUpper(snapshot.ScopeHash)
			}
			repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `INSERT INTO "channel_statistics_snapshots"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}})
			if err := NewChannelStatisticsSnapshots(repo.db).Save(context.Background(), snapshot); err != nil {
				t.Fatalf("valid key rejected: %v", err)
			}
			loadRepo, _ := newDegradationSQL(t, channelStatisticsSnapshotRow(snapshot))
			if got, err := NewChannelStatisticsSnapshots(loadRepo.db).Load(context.Background(), rangeKey, snapshot.ScopeHash, now); err != nil || got == nil {
				t.Fatalf("valid load key rejected: %+v %v", got, err)
			}
		})
	}
	for _, tc := range []struct {
		name, rangeKey, scope string
		now                   time.Time
	}{
		{"empty range", "", strings.Repeat("ab", 32), now},
		{"unsupported range", "90d", strings.Repeat("ab", 32), now},
		{"range whitespace", "24h ", strings.Repeat("ab", 32), now},
		{"range case", "Today", strings.Repeat("ab", 32), now},
		{"empty scope", "24h", "", now},
		{"short scope", "24h", strings.Repeat("a", 63), now},
		{"long scope", "24h", strings.Repeat("a", 66), now},
		{"nonhex scope", "24h", strings.Repeat("g", 64), now},
		{"scope whitespace", "24h", strings.Repeat("a", 63) + " ", now},
		{"raw digest bytes", "24h", strings.Repeat("a", 32), now},
		{"zero clock", "24h", strings.Repeat("ab", 32), time.Time{}},
	} {
		t.Run("invalid-load-"+tc.name, func(t *testing.T) {
			repo, _ := newDegradationSQL(t)
			got, err := NewChannelStatisticsSnapshots(repo.db).Load(context.Background(), tc.rangeKey, tc.scope, tc.now)
			if got != nil || err == nil {
				t.Fatalf("invalid key accepted: snapshot=%+v err=%v", got, err)
			}
		})
	}
}

func TestChannelStatisticsSnapshotLoadUsesExactScopeWithoutFreshnessLimit(t *testing.T) {
	if ChannelStatisticsSnapshotMaxAge != 24*time.Hour || MaxChannelStatisticsSnapshotBytes != 1<<20 {
		t.Fatal("channel statistics snapshot freshness or byte budget changed")
	}
	want := channelStatisticsSnapshotFixture()
	want.ID = 17
	now := want.SnapshotAt.Add(6 * time.Hour)
	step := channelStatisticsSnapshotRow(want)
	step.check = func(query string, args []driver.NamedValue) {
		sql := channelStatisticsSnapshotSQL(query)
		if !strings.HasPrefix(sql, "select ") || strings.Contains(sql, " for update") || strings.Contains(sql, " join ") {
			t.Fatalf("snapshot read is not a single read: %s", query)
		}
		channelStatisticsSnapshotCheckBound(t, query, args, `range_key\s*=`, want.RangeKey)
		channelStatisticsSnapshotCheckBound(t, query, args, `scope_hash\s*=`, want.ScopeHash)
		if !regexp.MustCompile(`\bsnapshot_version\s*=\s*1\b`).MatchString(sql) {
			channelStatisticsSnapshotCheckBound(t, query, args, `snapshot_version\s*=`, int64(1))
		}
		if regexp.MustCompile(`\bsnapshot_at\s*>\s*\$`).MatchString(channelStatisticsSnapshotSQL(query)) {
			t.Fatal("display load applies a freshness age limit")
		}
		channelStatisticsSnapshotCheckBound(t, query, args, `snapshot_at\s*<=`, now)
		channelStatisticsSnapshotCheckBound(t, query, args, `octet_length\(snapshot_json\)\s+between\s+1\s+and`, int64(MaxChannelStatisticsSnapshotBytes))
	}
	repo, state := newDegradationSQL(t, step, step)
	for repeat := 0; repeat < 2; repeat++ {
		got, err := NewChannelStatisticsSnapshots(repo.db).Load(context.Background(), want.RangeKey, want.ScopeHash, now)
		if err != nil || got == nil || !reflect.DeepEqual(*got, want) {
			t.Fatalf("load=%+v err=%v want=%+v", got, err, want)
		}
		if !got.SnapshotAt.Equal(want.SnapshotAt) {
			t.Fatal("read modified original capture time")
		}
	}
	if state.commits != 0 || state.rollbacks != 0 {
		t.Fatal("snapshot read opened a transaction")
	}
}

func TestChannelStatisticsSnapshotLoadMissingAndErrors(t *testing.T) {
	queryErr := errors.New("isolated channel statistics lookup error")
	for _, tc := range []struct {
		name string
		step degradationSQLStep
		want error
	}{
		{"missing", degradationSQLStep{contains: `FROM "channel_statistics_snapshots"`, columns: []string{"id"}}, nil},
		{"record not found", degradationSQLStep{contains: `FROM "channel_statistics_snapshots"`, err: gorm.ErrRecordNotFound}, nil},
		{"database error", degradationSQLStep{contains: `FROM "channel_statistics_snapshots"`, err: queryErr}, queryErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := newDegradationSQL(t, tc.step)
			key := channelStatisticsSnapshotFixture()
			got, err := NewChannelStatisticsSnapshots(repo.db).Load(context.Background(), key.RangeKey, key.ScopeHash, key.SnapshotAt)
			if got != nil || !errors.Is(err, tc.want) {
				t.Fatalf("load=%+v err=%v want=%v", got, err, tc.want)
			}
		})
	}
}

func TestChannelStatisticsSnapshotLoadDefendsScannedByteSize(t *testing.T) {
	for _, size := range []int{0, MaxChannelStatisticsSnapshotBytes, MaxChannelStatisticsSnapshotBytes + 1} {
		t.Run(fmt.Sprintf("bytes=%d", size), func(t *testing.T) {
			row := channelStatisticsSnapshotFixture()
			row.SnapshotJSON = strings.Repeat("x", size)
			repo, _ := newDegradationSQL(t, channelStatisticsSnapshotRow(row))
			got, err := NewChannelStatisticsSnapshots(repo.db).Load(context.Background(), row.RangeKey, row.ScopeHash, row.SnapshotAt)
			if size == MaxChannelStatisticsSnapshotBytes {
				if err != nil || got == nil || len(got.SnapshotJSON) != size {
					t.Fatalf("exact byte cap rejected: got=%v err=%v", got != nil, err)
				}
			} else if err == nil || got != nil {
				t.Fatalf("invalid scanned byte count accepted: got=%v err=%v", got != nil, err)
			}
		})
	}
}

func TestChannelStatisticsSnapshotDisplayHistoryIsSameRangeVersionedNonfutureAndBounded(t *testing.T) {
	for _, rangeName := range []string{"today", "yesterday", "24h", "7d", "30d", "all"} {
		for _, limit := range []int{1, 64} {
			t.Run(fmt.Sprintf("%s/limit=%d", rangeName, limit), func(t *testing.T) {
				want := channelStatisticsSnapshotFixture()
				want.ID, want.RangeKey, want.ConfigurationHash = 17, rangeName, strings.Repeat("cd", 32)
				now := want.SnapshotAt.Add(40 * 24 * time.Hour)
				step := channelStatisticsSnapshotRow(want)
				step.check = func(query string, args []driver.NamedValue) {
					sql := channelStatisticsSnapshotSQL(query)
					if !strings.HasPrefix(sql, "select ") || strings.Contains(sql, " join ") || strings.Contains(sql, " for update") || strings.Contains(sql, " offset ") {
						t.Fatalf("display history is not a single bounded local read: %s", query)
					}
					where := strings.SplitN(sql, " where ", 2)
					if len(where) != 2 || strings.Contains(where[1], "configuration_hash") || strings.Contains(where[1], "scope_hash") || regexp.MustCompile(`\bsnapshot_at\s*(>|>=|between)`).MatchString(where[1]) {
						t.Fatalf("display history filtered old configuration/scope/age: %s", query)
					}
					channelStatisticsSnapshotCheckBound(t, query, args, `range_key\s*=`, rangeName)
					channelStatisticsSnapshotCheckBound(t, query, args, `snapshot_at\s*<=`, now)
					channelStatisticsSnapshotCheckBound(t, query, args, `octet_length\(snapshot_json\)\s+between\s+1\s+and`, int64(MaxChannelStatisticsSnapshotBytes))
					channelStatisticsSnapshotCheckBound(t, query, args, `limit`, int64(limit))
					if !regexp.MustCompile(`\bsnapshot_version\s*=\s*1\b`).MatchString(sql) {
						channelStatisticsSnapshotCheckBound(t, query, args, `snapshot_version\s*=`, int64(1))
					}
					if !regexp.MustCompile(`order by snapshot_at desc\s*,\s*id desc`).MatchString(sql) {
						t.Fatalf("display history lost deterministic newest-first ordering: %s", query)
					}
				}
				repo, state := newDegradationSQL(t, step)
				got, err := NewChannelStatisticsSnapshots(repo.db).LoadDisplayHistory(context.Background(), rangeName, now, limit)
				if err != nil || !reflect.DeepEqual(got, []ChannelStatisticsSnapshot{want}) {
					t.Fatalf("display history changed payload, original timestamp, or stored scope: %+v %v", got, err)
				}
				if state.commits != 0 || state.rollbacks != 0 {
					t.Fatal("display history opened a transaction")
				}
			})
		}
	}
}

func TestChannelStatisticsSnapshotDisplayHistoryRejectsInvalidRangeClockAndBudgetBeforeSQL(t *testing.T) {
	key := channelStatisticsSnapshotFixture()
	for _, tc := range []struct {
		name, rangeName string
		now             time.Time
		limit           int
	}{
		{"empty range", "", key.SnapshotAt, 64},
		{"unsupported range", "90d", key.SnapshotAt, 64},
		{"range whitespace", "24h ", key.SnapshotAt, 64},
		{"range case", "Today", key.SnapshotAt, 64},
		{"zero clock", "today", time.Time{}, 64},
		{"negative limit", "today", key.SnapshotAt, -1},
		{"zero limit", "today", key.SnapshotAt, 0},
		{"over budget", "today", key.SnapshotAt, 65},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := newDegradationSQL(t)
			got, err := NewChannelStatisticsSnapshots(repo.db).LoadDisplayHistory(context.Background(), tc.rangeName, tc.now, tc.limit)
			if got != nil || err == nil {
				t.Fatalf("invalid display history key was accepted: %+v %v", got, err)
			}
		})
	}
}

func TestChannelStatisticsSnapshotDisplayHistoryDefendsScannedBytesMissingAndDatabaseErrors(t *testing.T) {
	for _, size := range []int{0, MaxChannelStatisticsSnapshotBytes, MaxChannelStatisticsSnapshotBytes + 1} {
		t.Run(fmt.Sprintf("bytes=%d", size), func(t *testing.T) {
			row := channelStatisticsSnapshotFixture()
			row.SnapshotJSON = strings.Repeat("x", size)
			repo, _ := newDegradationSQL(t, channelStatisticsSnapshotRow(row))
			got, err := NewChannelStatisticsSnapshots(repo.db).LoadDisplayHistory(context.Background(), row.RangeKey, row.SnapshotAt, 64)
			if size == MaxChannelStatisticsSnapshotBytes {
				if err != nil || len(got) != 1 || len(got[0].SnapshotJSON) != size {
					t.Fatalf("exact byte cap was rejected: rows=%d err=%v", len(got), err)
				}
			} else if err == nil || got != nil {
				t.Fatalf("invalid scanned byte size escaped guard: rows=%d err=%v", len(got), err)
			}
		})
	}
	for _, name := range []string{"missing", "database error"} {
		t.Run(name, func(t *testing.T) {
			step := degradationSQLStep{contains: `FROM "channel_statistics_snapshots"`, columns: []string{"id"}}
			var want error
			if name == "database error" {
				want = errors.New("isolated display history database failure")
				step.err = want
			}
			repo, _ := newDegradationSQL(t, step)
			key := channelStatisticsSnapshotFixture()
			got, err := NewChannelStatisticsSnapshots(repo.db).LoadDisplayHistory(context.Background(), key.RangeKey, key.SnapshotAt, 64)
			if len(got) != 0 || !errors.Is(err, want) {
				t.Fatalf("display history missing/error handling: %+v %v want=%v", got, err, want)
			}
		})
	}
	t.Run("invalid later row rejects entire result", func(t *testing.T) {
		valid := channelStatisticsSnapshotFixture()
		step := channelStatisticsSnapshotRow(valid)
		invalid := valid
		invalid.SnapshotJSON = strings.Repeat("x", MaxChannelStatisticsSnapshotBytes+1)
		step.rows = append(step.rows, channelStatisticsSnapshotRow(invalid).rows...)
		repo, _ := newDegradationSQL(t, step)
		got, err := NewChannelStatisticsSnapshots(repo.db).LoadDisplayHistory(context.Background(), valid.RangeKey, valid.SnapshotAt, 64)
		if got != nil || err == nil {
			t.Fatalf("display history leaked a partial result before oversized row: %+v %v", got, err)
		}
	})
}

func TestChannelStatisticsSnapshotSaveValidationBeforeSQL(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*ChannelStatisticsSnapshot)
	}{
		{"empty range", func(row *ChannelStatisticsSnapshot) { row.RangeKey = "" }},
		{"unsupported range", func(row *ChannelStatisticsSnapshot) { row.RangeKey = "90d" }},
		{"range whitespace", func(row *ChannelStatisticsSnapshot) { row.RangeKey = " 24h" }},
		{"empty scope", func(row *ChannelStatisticsSnapshot) { row.ScopeHash = "" }},
		{"short scope", func(row *ChannelStatisticsSnapshot) { row.ScopeHash = strings.Repeat("a", 62) }},
		{"long scope", func(row *ChannelStatisticsSnapshot) { row.ScopeHash = strings.Repeat("a", 66) }},
		{"nonhex scope", func(row *ChannelStatisticsSnapshot) { row.ScopeHash = strings.Repeat("z", 64) }},
		{"version zero", func(row *ChannelStatisticsSnapshot) { row.SnapshotVersion = 0 }},
		{"version future", func(row *ChannelStatisticsSnapshot) { row.SnapshotVersion = 2 }},
		{"version negative", func(row *ChannelStatisticsSnapshot) { row.SnapshotVersion = -1 }},
		{"zero timestamp", func(row *ChannelStatisticsSnapshot) { row.SnapshotAt = time.Time{} }},
		{"empty JSON", func(row *ChannelStatisticsSnapshot) { row.SnapshotJSON = "" }},
		{"malformed JSON", func(row *ChannelStatisticsSnapshot) { row.SnapshotJSON = `{"summary":` }},
		{"trailing JSON", func(row *ChannelStatisticsSnapshot) { row.SnapshotJSON = `{} {}` }},
		{"null JSON", func(row *ChannelStatisticsSnapshot) { row.SnapshotJSON = `null` }},
		{"array JSON", func(row *ChannelStatisticsSnapshot) { row.SnapshotJSON = `[]` }},
		{"scalar JSON", func(row *ChannelStatisticsSnapshot) { row.SnapshotJSON = `"metrics"` }},
		{"oversized JSON bytes", func(row *ChannelStatisticsSnapshot) {
			row.SnapshotJSON = channelStatisticsPaddingJSON(MaxChannelStatisticsSnapshotBytes + 1)
		}},
		{"oversized UTF8 bytes", func(row *ChannelStatisticsSnapshot) {
			row.SnapshotJSON = `{"padding":"` + strings.Repeat("中", MaxChannelStatisticsSnapshotBytes/3) + `"}`
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := newDegradationSQL(t)
			row := channelStatisticsSnapshotFixture()
			tc.mutate(&row)
			if err := NewChannelStatisticsSnapshots(repo.db).Save(context.Background(), row); err == nil {
				t.Fatal("invalid snapshot accepted")
			}
		})
	}
}

func channelStatisticsSnapshotInsertStep(t *testing.T, want ChannelStatisticsSnapshot) degradationSQLStep {
	t.Helper()
	return degradationSQLStep{
		contains: `INSERT INTO "channel_statistics_snapshots"`,
		columns:  []string{"id"},
		rows:     [][]driver.Value{{int64(9)}},
		check: func(query string, args []driver.NamedValue) {
			sql := channelStatisticsSnapshotSQL(query)
			insert := regexp.MustCompile(`^insert into channel_statistics_snapshots\s*\(([^)]+)\)\s*values\s*\(([^)]+)\)`).FindStringSubmatch(sql)
			if len(insert) != 3 {
				t.Fatalf("snapshot write is not insert: %s", query)
			}
			columns, values := strings.Split(insert[1], ","), strings.Split(insert[2], ",")
			wantValues := map[string]any{"range_key": want.RangeKey, "scope_hash": want.ScopeHash, "configuration_hash": want.ConfigurationHash, "snapshot_version": int64(1), "snapshot_json": want.SnapshotJSON, "snapshot_at": want.SnapshotAt}
			if len(columns) != len(values) {
				t.Fatalf("snapshot insert shape mismatch: %s", query)
			}
			for index, column := range columns {
				column = strings.TrimSpace(column)
				expected, ok := wantValues[column]
				if !ok {
					t.Fatalf("write included unexpected key column %q", column)
				}
				placeholder, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(values[index]), "$"))
				if err != nil || placeholder < 1 || placeholder > len(args) {
					t.Fatalf("bad insert placeholder %q", values[index])
				}
				got := args[placeholder-1].Value
				if expectedTime, ok := expected.(time.Time); ok {
					actualTime, ok := got.(time.Time)
					if !ok || !actualTime.Equal(expectedTime) {
						t.Fatalf("insert changed original timestamp: %v want %v", got, expected)
					}
				} else if !reflect.DeepEqual(got, expected) {
					t.Fatalf("insert %s=%v want=%v", column, got, expected)
				}
				delete(wantValues, column)
			}
			if len(wantValues) != 0 {
				t.Fatalf("insert omitted fields %v", wantValues)
			}
			conflict := regexp.MustCompile(`on conflict\s*\(([^)]+)\)\s*do update set\s+(.+)`).FindStringSubmatch(sql)
			if len(conflict) != 3 || strings.ReplaceAll(conflict[1], " ", "") != "range_key,scope_hash" {
				t.Fatalf("upsert conflict key is not range/scope: %s", query)
			}
			updates := conflict[2]
			for _, column := range []string{"range_key", "scope_hash", "id"} {
				if regexp.MustCompile(`(^|,)\s*` + column + `\s*=`).MatchString(updates) {
					t.Fatalf("upsert changes immutable key %q: %s", column, query)
				}
			}
			for _, column := range []string{"snapshot_json", "snapshot_at", "snapshot_version", "configuration_hash"} {
				if !regexp.MustCompile(`(^|,)\s*` + column + `\s*=`).MatchString(updates) {
					t.Fatalf("upsert omits %q: %s", column, query)
				}
			}
			if !regexp.MustCompile(`\bwhere\s+\(?\s*excluded\.snapshot_at\s*>\s*channel_statistics_snapshots\.snapshot_at`).MatchString(updates) {
				t.Fatalf("upsert does not strictly preserve newest snapshot: %s", query)
			}
		},
	}
}

func TestChannelStatisticsSnapshotSaveStrictlyNewerScopedUpsert(t *testing.T) {
	initial := channelStatisticsSnapshotFixture()
	newer := initial
	newer.SnapshotAt = initial.SnapshotAt.Add(time.Minute)
	newer.SnapshotJSON = `{"metrics":[{"channel_id":2}],"summary":{}}`
	equal := newer
	equal.SnapshotJSON = `{"metrics":[{"channel_id":99}],"summary":{}}`
	older := initial
	older.SnapshotAt = initial.SnapshotAt.Add(-time.Minute)
	otherScope := newer
	otherScope.ScopeHash = strings.Repeat("cd", 32)
	otherRange := newer
	otherRange.RangeKey = "7d"
	rows := []ChannelStatisticsSnapshot{initial, newer, equal, older, otherScope, otherRange}
	steps := make([]degradationSQLStep, len(rows))
	for i, row := range rows {
		steps[i] = channelStatisticsSnapshotInsertStep(t, row)
	}
	repo, _ := newDegradationSQL(t, steps...)
	store := NewChannelStatisticsSnapshots(repo.db)
	for _, row := range rows {
		before := row
		if err := store.Save(context.Background(), row); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(row, before) {
			t.Fatal("save mutated caller's snapshot")
		}
	}
}

func TestChannelStatisticsSnapshotSaveJSONBoundariesAndErrors(t *testing.T) {
	for _, body := range []string{
		`{}`,
		" \n\t{\"metrics\":[],\"summary\":{}} \n",
		`{"metrics":[{"nested":true}],"summary":{"count":0}}`,
		channelStatisticsPaddingJSON(MaxChannelStatisticsSnapshotBytes),
	} {
		t.Run(fmt.Sprintf("bytes=%d", len(body)), func(t *testing.T) {
			row := channelStatisticsSnapshotFixture()
			row.SnapshotJSON = body
			repo, _ := newDegradationSQL(t, channelStatisticsSnapshotInsertStep(t, row))
			if err := NewChannelStatisticsSnapshots(repo.db).Save(context.Background(), row); err != nil {
				t.Fatalf("valid object rejected, bytes=%d: %v", len(body), err)
			}
		})
	}
	t.Run("database error", func(t *testing.T) {
		queryErr := errors.New("isolated channel statistics write error")
		repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `INSERT INTO "channel_statistics_snapshots"`, err: queryErr})
		if err := NewChannelStatisticsSnapshots(repo.db).Save(context.Background(), channelStatisticsSnapshotFixture()); !errors.Is(err, queryErr) {
			t.Fatalf("save masked DB error: %v", err)
		}
	})
}

func TestChannelStatisticsSnapshotPruneReservesEachRangeBeforeConfiguration64RowCap(t *testing.T) {
	repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `DELETE FROM channel_statistics_snapshots`, check: func(query string, args []driver.NamedValue) {
		sql := channelStatisticsSnapshotSQL(query)
		if strings.Contains(sql, "snapshot_at <=") || len(args) != 0 {
			t.Fatalf("capacity prune added an age cutoff or unexpected args: %s %v", query, args)
		}
		for _, required := range []string{
			"row_number() over (partition by range_key, configuration_hash order by snapshot_at desc,id desc) as configuration_rank",
			"row_number() over (partition by range_key order by snapshot_at desc,id desc) as range_rank",
			"configuration_hash = '' or configuration_rank = 1",
			"order by (range_rank = 1) desc,snapshot_at desc,id desc limit 64",
			"snapshots.id = ranked.id and snapshots.snapshot_at = ranked.snapshot_at",
			"ranked.id not in (select id from retained)",
		} {
			if !strings.Contains(sql, required) {
				t.Fatalf("prune lost stable-range history/concurrent-writer invariant %q: %s", required, query)
			}
		}
	}})
	if err := NewChannelStatisticsSnapshots(repo.db).Prune(context.Background(), channelStatisticsSnapshotFixture().SnapshotAt); err != nil {
		t.Fatal(err)
	}
}

// This test uses the shared explicit disposable-database fixture. It never reads
// the application's database settings or creates a database on its own.
func TestChannelStatisticsDisplayHistoryPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t)
	if err := db.AutoMigrate(&ChannelStatisticsSnapshot{}); err != nil {
		t.Fatal(err)
	}
	store := NewChannelStatisticsSnapshots(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	row := func(id int, rangeName string, at time.Time) ChannelStatisticsSnapshot {
		return ChannelStatisticsSnapshot{RangeKey: rangeName, ScopeHash: fmt.Sprintf("%064x", id), ConfigurationHash: fmt.Sprintf("%064x", id+1000), SnapshotVersion: 1, SnapshotJSON: fmt.Sprintf(`{"captured":%d}`, id), SnapshotAt: at}
	}
	old := row(1, "7d", now.Add(-40*24*time.Hour))
	old.SnapshotJSON = channelStatisticsPaddingJSON(MaxChannelStatisticsSnapshotBytes)
	firstTie := row(2, "7d", now.Add(-time.Hour))
	lastTie := row(3, "7d", firstTie.SnapshotAt)
	for _, valid := range []ChannelStatisticsSnapshot{old, firstTie, lastTie, row(4, "today", now)} {
		if err := store.Save(ctx, valid); err != nil {
			t.Fatal(err)
		}
	}
	for _, mutation := range []string{"future", "unsupported version", "empty bytes", "oversized bytes"} {
		invalid := row(10+len(mutation), "7d", now.Add(-time.Minute))
		switch mutation {
		case "future":
			invalid.SnapshotAt = now.Add(time.Second)
		case "unsupported version":
			invalid.SnapshotVersion = 2
		case "empty bytes":
			invalid.SnapshotJSON = ""
		case "oversized bytes":
			invalid.SnapshotJSON = channelStatisticsPaddingJSON(MaxChannelStatisticsSnapshotBytes + 1)
		}
		if err := db.Create(&invalid).Error; err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.LoadDisplayHistory(ctx, "7d", now, 64)
	if err != nil || len(got) != 3 {
		t.Fatalf("display history SQL did not enforce range/version/nonfuture/byte guards: rows=%d err=%v", len(got), err)
	}
	for index, want := range []ChannelStatisticsSnapshot{lastTie, firstTie, old} {
		if got[index].ScopeHash != want.ScopeHash || got[index].ConfigurationHash != want.ConfigurationHash || got[index].SnapshotJSON != want.SnapshotJSON || !got[index].SnapshotAt.Equal(want.SnapshotAt) {
			t.Fatalf("display history order or original capture changed at %d: scope=%s at=%s", index, got[index].ScopeHash, got[index].SnapshotAt)
		}
	}
	latest, err := store.LoadDisplayHistory(ctx, "7d", now, 1)
	if err != nil || len(latest) != 1 || latest[0].ScopeHash != lastTie.ScopeHash {
		t.Fatalf("display history SQL limit/tiebreak failed: %+v %v", latest, err)
	}
}

func TestChannelStatisticsSnapshotPrunePostgresReservesEveryColdRangeDuringConfigurationChurn(t *testing.T) {
	db := groupSettingsAcceptanceDB(t)
	if err := db.AutoMigrate(&ChannelStatisticsSnapshot{}); err != nil {
		t.Fatal(err)
	}
	store := NewChannelStatisticsSnapshots(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	row := func(sequence int, rangeName string, at time.Time) ChannelStatisticsSnapshot {
		return ChannelStatisticsSnapshot{RangeKey: rangeName, ScopeHash: fmt.Sprintf("%064x", sequence), ConfigurationHash: fmt.Sprintf("%064x", sequence+1000), SnapshotVersion: 1, SnapshotJSON: fmt.Sprintf(`{"sequence":%d}`, sequence), SnapshotAt: at}
	}
	lastCaptures := make(map[string]ChannelStatisticsSnapshot)
	for index, rangeName := range []string{"yesterday", "24h", "7d", "30d", "all"} {
		capture := row(index+1, rangeName, now.Add(-40*24*time.Hour))
		if err := store.Save(ctx, capture); err != nil {
			t.Fatal(err)
		}
		lastCaptures[rangeName] = capture
	}
	for sequence := 100; sequence < 196; sequence++ {
		capture := row(sequence, "today", now.Add(time.Duration(sequence-200)*time.Minute))
		if err := store.Save(ctx, capture); err != nil {
			t.Fatal(err)
		}
		lastCaptures["today"] = capture
	}
	// Two windows from an identical stable configuration still collapse to the
	// latest one before extra capacity is filled from other configurations.
	olderWindow := row(999, "today", now.Add(-time.Minute))
	latest := lastCaptures["today"]
	olderWindow.ConfigurationHash = latest.ConfigurationHash
	olderWindow.SnapshotAt = latest.SnapshotAt.Add(-time.Second)
	if err := store.Save(ctx, olderWindow); err != nil {
		t.Fatal(err)
	}
	for repeat := 0; repeat < 2; repeat++ {
		if err := store.Prune(ctx, now); err != nil {
			t.Fatal(err)
		}
		var count int64
		if err := db.Model(&ChannelStatisticsSnapshot{}).Count(&count).Error; err != nil || count != 64 {
			t.Fatalf("range reservation exceeded/lost the global capacity: count=%d err=%v", count, err)
		}
		for rangeName, want := range lastCaptures {
			got, err := store.LoadDisplayHistory(ctx, rangeName, now, 64)
			if err != nil || len(got) == 0 || got[0].ScopeHash != want.ScopeHash || got[0].SnapshotJSON != want.SnapshotJSON || !got[0].SnapshotAt.Equal(want.SnapshotAt) {
				t.Fatalf("configuration churn erased %s's last real capture: rows=%d err=%v", rangeName, len(got), err)
			}
		}
	}
	if got, err := store.Load(ctx, olderWindow.RangeKey, olderWindow.ScopeHash, now); err != nil || got != nil {
		t.Fatalf("prune kept an older window of the same stable configuration: %+v %v", got, err)
	}
}

func TestChannelStatisticsSnapshotPrunePropagatesCapacityFailure(t *testing.T) {
	queryErr := errors.New("isolated prune failure")
	repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `DELETE FROM channel_statistics_snapshots`, err: queryErr})
	if err := NewChannelStatisticsSnapshots(repo.db).Prune(context.Background(), time.Now()); !errors.Is(err, queryErr) {
		t.Fatalf("prune masked capacity-delete error: %v", err)
	}
}

func TestChannelStatisticsSnapshotSchemaAndAutoMigrateRegistration(t *testing.T) {
	parsed, err := schema.Parse(&ChannelStatisticsSnapshot{}, &sync.Map{}, schema.NamingStrategy{})
	if err != nil {
		t.Fatal(err)
	}
	index := parsed.LookIndex("idx_channel_statistics_range_scope")
	if index == nil {
		t.Fatal("missing range/scope unique index")
	}
	var fields []string
	for _, field := range index.Fields {
		fields = append(fields, field.Field.DBName)
	}
	if !reflect.DeepEqual(fields, []string{"range_key", "scope_hash"}) || index.Class != "UNIQUE" {
		t.Fatalf("unexpected unique key fields/class: %v %q", fields, index.Class)
	}
	if parsed.Table != "channel_statistics_snapshots" {
		t.Fatalf("table name=%q", parsed.Table)
	}
	if parsed.LookIndex("idx_channel_statistics_snapshots_snapshot_at") == nil {
		t.Fatal("missing snapshot timestamp index")
	}
	for _, name := range []string{"range_key", "scope_hash", "configuration_hash", "snapshot_version", "snapshot_json", "snapshot_at"} {
		field := parsed.FieldsByDBName[name]
		if field == nil || !field.NotNull || field.AutoCreateTime != 0 || field.AutoUpdateTime != 0 {
			t.Fatalf("missing/not-null/automatic timestamp schema invariant for %q: %+v", name, field)
		}
	}
	if parsed.FieldsByDBName["range_key"].Size != 16 || parsed.FieldsByDBName["scope_hash"].Size != 64 || parsed.FieldsByDBName["snapshot_version"].DefaultValue != "1" || parsed.FieldsByDBName["snapshot_json"].DataType != schema.DataType("text") {
		t.Fatal("snapshot column size/type/version default changed")
	}
	if len(parsed.Relationships.Relations) != 0 || len(parsed.Fields) != 7 || len(parsed.PrimaryFields) != 1 || parsed.PrimaryFields[0].DBName != "id" {
		t.Fatal("snapshot schema acquired private relations, extra fields, or a different primary key")
	}
	migration, err := os.ReadFile("../../migrations/0024_channel_statistics_snapshots.sql")
	if err != nil {
		t.Fatal(err)
	}
	migrationSQL := channelStatisticsSnapshotSQL(string(migration))
	for _, required := range []string{"create table if not exists channel_statistics_snapshots", "id bigserial primary key", "range_key varchar(16) not null", "scope_hash varchar(64) not null", "snapshot_version bigint not null default 1", "snapshot_json text not null", "snapshot_at timestamptz not null", "create unique index if not exists idx_channel_statistics_range_scope", "(range_key, scope_hash)", "create index if not exists idx_channel_statistics_snapshots_snapshot_at"} {
		if !strings.Contains(migrationSQL, required) {
			t.Fatalf("migration missing schema invariant %q", required)
		}
	}
	historyMigration, err := os.ReadFile("../../migrations/0026_channel_statistics_snapshot_history.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"alter table channel_statistics_snapshots", "add column if not exists configuration_hash varchar(64) not null default ''", "create index if not exists idx_channel_statistics_range_configuration", "(range_key, configuration_hash, snapshot_at desc)"} {
		if !strings.Contains(channelStatisticsSnapshotSQL(string(historyMigration)), required) {
			t.Fatalf("history migration missing %q", required)
		}
	}
	if index := parsed.LookIndex("idx_channel_statistics_range_configuration"); index == nil || len(index.Fields) < 2 || index.Fields[0].Field.DBName != "range_key" || index.Fields[1].Field.DBName != "configuration_hash" {
		t.Fatal("missing bounded same-configuration history index")
	}
	startup, err := os.ReadFile("storage.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(startup), "&ChannelStatisticsSnapshot{}") {
		t.Fatal("normal AutoMigrate does not register snapshot model")
	}
}

func TestChannelStatisticsListForStatisticsProjectsNoCredentials(t *testing.T) {
	repo, _ := newDegradationSQL(t, degradationSQLStep{
		contains: `FROM "channels"`,
		columns:  []string{"id", "name", "type", "site_url", "balance_mode", "recharge_multiplier", "monitor_enabled", "manual_balance", "last_balance"},
		rows:     [][]driver.Value{{int64(3), "public fixture", string(ChannelTypeNewAPI), "https://fixture.invalid", string(BalanceModeManual), 2.0, true, 4.5, 3.25}},
		check: func(query string, _ []driver.NamedValue) {
			sql := channelStatisticsSnapshotSQL(query)
			if !strings.Contains(sql, "select id,name,type,site_url,site_aliases,balance_mode,recharge_multiplier,monitor_enabled,manual_balance,last_balance") || !strings.Contains(sql, "order by id asc") {
				t.Fatalf("statistics channel projection/order changed: %s", query)
			}
			selected := strings.SplitN(sql, " from ", 2)[0]
			for _, forbidden := range []string{"password_cipher", "username", "login_headers_json", "login_params_json", "last_error", "deleted_at", "credential_mode", "last_balance_at"} {
				if strings.Contains(selected, forbidden) {
					t.Fatalf("statistics lookup selected private/unneeded column %q: %s", forbidden, query)
				}
			}
			if !strings.Contains(sql, "channels.deleted_at is null") {
				t.Fatalf("statistics lookup includes deleted channels: %s", query)
			}
		},
	})
	rows, err := NewChannels(repo.db).ListForStatistics(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("statistics channel read: %+v %v", rows, err)
	}
	got := rows[0]
	if got.ID != 3 || got.Name != "public fixture" || got.LastBalance == nil || *got.LastBalance != 3.25 || got.PasswordCipher != "" || got.Username != "" || got.LastError != "" || got.LastBalanceAt != nil {
		t.Fatalf("projection returned private fields or lost accounting fields: %+v", got)
	}
}

func TestChannelConsumptionTotalsAtUsesFixedInclusiveInterval(t *testing.T) {
	since := time.Date(2026, time.August, 12, 12, 0, 0, 0, time.Local)
	until := since.Add(time.Hour)
	firstAt, lastAt := since.Add(-time.Minute), until
	repo, _ := newDegradationSQL(t,
		degradationSQLStep{
			contains: `FROM "balance_change_logs"`,
			columns:  []string{"id", "channel_id", "balance_snapshot_id", "previous_balance", "new_balance", "delta", "kind", "detected_at"},
			rows: [][]driver.Value{
				{int64(1), int64(7), int64(1), 100.0, 95.0, -5.0, "consumption", since},
				{int64(2), int64(7), int64(2), 95.0, 70.0, -25.0, "consumption", until},
			},
			check: func(query string, args []driver.NamedValue) {
				sql := channelStatisticsSnapshotSQL(query)
				if !strings.Contains(sql, "detected_at <= $") || !strings.Contains(sql, "detected_at >= $") || !strings.Contains(sql, "order by channel_id asc, detected_at asc, id asc") || len(args) != 2 {
					t.Fatalf("consumption query did not use fixed inclusive bounds: %s %v", query, args)
				}
				if args[0].Value != until || args[1].Value != since {
					t.Fatalf("consumption bounds=%v want until=%v since=%v", args, until, since)
				}
			},
		},
		degradationSQLStep{
			contains: "WITH bounds AS",
			columns:  []string{"channel_id", "start", "end", "start_at", "end_at", "reliable_start", "balance_mode", "recharge_multiplier", "recharge_amount"},
			rows:     [][]driver.Value{{int64(7), 100.0, 70.0, firstAt, lastAt, true, string(BalanceModeManual), 1.0, 0.0}},
			check: func(query string, args []driver.NamedValue) {
				sql := channelStatisticsSnapshotSQL(query)
				for _, required := range []string{"e.occurred_at >=", "e.occurred_at <= bounds.end_at", "b.sampled_at <=", "d.captured_at <=", "c.last_balance_at <=", "c.deleted_at is null"} {
					if !strings.Contains(sql, required) {
						t.Fatalf("fixed interval bounds query missing %q: %s", required, query)
					}
				}
				channelStatisticsSnapshotCheckBound(t, query, args, `b\.sampled_at\s*<`, since)
				channelStatisticsSnapshotCheckBound(t, query, args, `b\.sampled_at\s*>=`, since)
				channelStatisticsSnapshotCheckBound(t, query, args, `b\.sampled_at\s*<=`, until)
				channelStatisticsSnapshotCheckBound(t, query, args, `d\.captured_at\s*<=`, until)
				channelStatisticsSnapshotCheckBound(t, query, args, `c\.last_balance_at\s*<=`, until)
				channelStatisticsSnapshotCheckBound(t, query, args, `e\.occurred_at\s*>=`, since)
			},
		},
	)
	totals, err := NewRates(repo.db).ChannelConsumptionTotalsAt(context.Background(), since, until)
	if err != nil || totals[7] != 30 {
		t.Fatalf("fixed consumption totals=%v err=%v", totals, err)
	}
}

func TestChannelRechargeTotalsAtProjectsOnlyBoundedUpstreamExpenses(t *testing.T) {
	until := time.Date(2026, time.September, 2, 11, 12, 13, 0, time.UTC)
	repo, _ := newDegradationSQL(t, degradationSQLStep{
		contains: `FROM "operation_ledger_entries"`,
		columns:  []string{"channel_id", "amount"},
		rows:     [][]driver.Value{{int64(2), 15.5}, {int64(8), 25.0}},
		check: func(query string, args []driver.NamedValue) {
			sql := channelStatisticsSnapshotSQL(query)
			for _, required := range []string{"channel_id is not null", "direction =", "category =", "occurred_at <=", "group by channel_id"} {
				if !strings.Contains(sql, required) {
					t.Fatalf("recharge aggregate missing %q: %s", required, query)
				}
			}
			if len(args) != 3 || args[0].Value != "expense" || args[1].Value != "upstream_recharge" {
				t.Fatalf("recharge filters=%v", args)
			}
			if argTime, ok := args[2].Value.(time.Time); !ok || !argTime.Equal(until) {
				t.Fatalf("recharge cutoff=%v want=%v", args[2].Value, until)
			}
		},
	})
	got, err := NewOperations(repo.db).ChannelRechargeTotalsAt(context.Background(), until)
	if err != nil || !reflect.DeepEqual(got, map[uint]float64{2: 15.5, 8: 25}) {
		t.Fatalf("recharge totals=%v err=%v", got, err)
	}
}

func TestChannelStatisticsSnapshotCanceledContext(t *testing.T) {
	repo, _ := newDegradationSQL(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	key := channelStatisticsSnapshotFixture()
	if got, err := NewChannelStatisticsSnapshots(repo.db).Load(ctx, key.RangeKey, key.ScopeHash, key.SnapshotAt); got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled load=%+v err=%v", got, err)
	}
	if got, err := NewChannelStatisticsSnapshots(repo.db).LoadDisplayHistory(ctx, key.RangeKey, key.SnapshotAt, 64); got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled display history=%+v err=%v", got, err)
	}
	if err := NewChannelStatisticsSnapshots(repo.db).Save(ctx, key); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled save err=%v", err)
	}
	if err := NewChannelStatisticsSnapshots(repo.db).Prune(ctx, key.SnapshotAt); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled prune err=%v", err)
	}
	if _, err := NewChannels(repo.db).ListForStatistics(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled statistics projection err=%v", err)
	}
	if _, err := NewRates(repo.db).ChannelConsumptionTotalsAt(ctx, key.SnapshotAt.Add(-time.Hour), key.SnapshotAt); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled consumption err=%v", err)
	}
	if _, err := NewOperations(repo.db).ChannelRechargeTotalsAt(ctx, key.SnapshotAt); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled recharge err=%v", err)
	}
}
