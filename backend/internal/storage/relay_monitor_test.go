package storage

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// These tests inspect the real GORM queries through the existing scripted SQL
// driver. They never open a live database, load real credentials, or use HTTP.
func relayMonitorCheckProjection(t *testing.T, query, columns string) {
	t.Helper()
	end := strings.Index(query, " FROM ")
	if end < 0 || !strings.HasPrefix(query, "SELECT ") {
		t.Fatalf("monitor read was not a SELECT: %s", query)
	}
	normalize := func(text string) string {
		return strings.NewReplacer(" ", "", "\"", "").Replace(text)
	}
	if normalize(query[:end]) != normalize("SELECT "+columns) {
		t.Fatalf("unexpected monitor projection: %s", query)
	}
}

func relayMonitorCheckArgs(t *testing.T, args []driver.NamedValue, want ...any) {
	t.Helper()
	got := make([]any, len(args))
	for i, arg := range args {
		got[i] = arg.Value
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("monitor query args=%v, want=%v", got, want)
	}
}

func relayMonitorStationRead() degradationSQLStep {
	return degradationSQLStep{
		contains: `FROM "relay_stations"`,
		columns:  []string{"id", "name", "base_url", "api_key_cipher"},
		rows:     [][]driver.Value{{int64(7), "fixture station", "https://station.invalid", "fixture-encrypted-admin-key"}},
	}
}

func TestRelayMonitorInputsUsesReadOnlyProjection(t *testing.T) {
	stationStep := relayMonitorStationRead()
	stationStep.check = func(query string, args []driver.NamedValue) {
		relayMonitorCheckProjection(t, query, "id, name, base_url, api_key_cipher")
		relayMonitorCheckArgs(t, args, int64(7), int64(1))
		if !strings.Contains(query, `"relay_stations"."id" = $1`) || !strings.Contains(query, `"relay_stations"."deleted_at" IS NULL`) {
			t.Fatalf("station scope or soft-delete filter missing: %s", query)
		}
	}
	repo, state := newDegradationSQL(t, stationStep, degradationSQLStep{
		contains: `FROM "relay_groups"`,
		columns:  []string{"external_id", "name", "description", "platform", "status", "rate_multiplier", "monitor_enabled", "sort_order"},
		rows: [][]driver.Value{
			{int64(9), "first", "fixture description", "claude", "active", 0.75, true, int64(2)},
			{int64(12), "second", "", "openai", "disabled", 1.25, true, int64(3)},
		},
		check: func(query string, args []driver.NamedValue) {
			relayMonitorCheckProjection(t, query, "external_id, name, description, platform, status, rate_multiplier, monitor_enabled, sort_order")
			relayMonitorCheckArgs(t, args, int64(7), true)
			if !strings.Contains(query, "relay_station_id = $1 AND monitor_enabled = $2") || !strings.Contains(strings.ReplaceAll(query, " ", ""), "ORDERBYsort_orderASC,external_idASC") {
				t.Fatalf("group opt-in/order missing: %s", query)
			}
		},
	})
	station, groups, err := repo.MonitorInputs(context.Background(), 7)
	if err != nil || station == nil || station.ID != 7 || station.Name != "fixture station" || station.BaseURL != "https://station.invalid" || station.APIKeyCipher != "fixture-encrypted-admin-key" {
		t.Fatalf("station input projection: %+v, %v", station, err)
	}
	if station.DynamicMonitorConfig != "" || station.DynamicMonitorState != "" || station.UserRiskConfigJSON != "" || station.LastSyncedAt != nil || station.LastError != "" {
		t.Fatal("monitor loaded unused station runtime state")
	}
	if len(groups) != 2 || groups[0].ExternalID != 9 || groups[1].ExternalID != 12 || groups[0].Description != "fixture description" || groups[0].Platform != "claude" || groups[1].Status != "disabled" || groups[0].RateMultiplier != 0.75 || !groups[0].MonitorEnabled || groups[0].SortOrder != 2 {
		t.Fatalf("group input projection/order: %+v", groups)
	}
	if groups[0].ID != 0 || groups[0].RelayStationID != 0 || groups[0].ModelTypesJSON != "" {
		t.Fatal("monitor fetched unselected group state")
	}
	encoded, err := json.Marshal(station)
	if err != nil || strings.Contains(string(encoded), "api_key_cipher") || strings.Contains(string(encoded), "fixture-encrypted-admin-key") {
		t.Fatal("encrypted credential became JSON-visible")
	}
	if state.commits != 0 || state.rollbacks != 0 {
		t.Fatal("monitor read opened a transaction")
	}
}

func TestRelayMonitorInputsEmptyAndErrors(t *testing.T) {
	t.Run("empty groups", func(t *testing.T) {
		repo, _ := newDegradationSQL(t, relayMonitorStationRead(), degradationSQLStep{contains: `FROM "relay_groups"`, columns: []string{"external_id"}})
		station, groups, err := repo.MonitorInputs(context.Background(), 7)
		if err != nil || station == nil || station.ID != 7 || len(groups) != 0 {
			t.Fatalf("empty monitored groups: %+v, %+v, %v", station, groups, err)
		}
	})
	t.Run("missing station stops before groups", func(t *testing.T) {
		repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}})
		station, groups, err := repo.MonitorInputs(context.Background(), 7)
		if !errors.Is(err, gorm.ErrRecordNotFound) || station != nil || groups != nil {
			t.Fatalf("missing station: %+v, %+v, %v", station, groups, err)
		}
	})
	t.Run("station failure stops before groups", func(t *testing.T) {
		queryErr := errors.New("isolated station read failure")
		repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `FROM "relay_stations"`, err: queryErr})
		station, groups, err := repo.MonitorInputs(context.Background(), 7)
		if !errors.Is(err, queryErr) || station != nil || groups != nil {
			t.Fatalf("station failure: %+v, %+v, %v", station, groups, err)
		}
	})
	t.Run("group failure is not an empty success", func(t *testing.T) {
		queryErr := errors.New("isolated group read failure")
		repo, _ := newDegradationSQL(t, relayMonitorStationRead(), degradationSQLStep{contains: `FROM "relay_groups"`, err: queryErr})
		_, groups, err := repo.MonitorInputs(context.Background(), 7)
		if !errors.Is(err, queryErr) || len(groups) != 0 {
			t.Fatalf("group failure: %+v, %v", groups, err)
		}
	})
}

func TestRelayMonitorStationIDsUsesBoundedOptInKeyset(t *testing.T) {
	for _, limit := range []int{-1, 0, 1, 16, 64, 65, 5000} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			wantLimit := limit
			if wantLimit <= 0 || wantLimit > 64 {
				wantLimit = 64
			}
			repo, state := newDegradationSQL(t, degradationSQLStep{
				contains: `FROM "relay_stations"`,
				columns:  []string{"id"},
				rows:     [][]driver.Value{{int64(42)}},
				check: func(query string, args []driver.NamedValue) {
					relayMonitorCheckProjection(t, query, "id")
					relayMonitorCheckArgs(t, args, int64(17), true, int64(wantLimit))
					for _, clause := range []string{"id > $1 AND api_key_cipher <> ''", "EXISTS (SELECT 1 FROM relay_groups WHERE relay_groups.relay_station_id = relay_stations.id AND relay_groups.monitor_enabled = $2)", `"relay_stations"."deleted_at" IS NULL`, "ORDER BY id ASC", "LIMIT $3"} {
						if !strings.Contains(query, clause) {
							t.Fatalf("missing bounded opt-in clause %q: %s", clause, query)
						}
					}
					if strings.Contains(query, "OFFSET") || strings.Contains(query, "JOIN ") || strings.Contains(query, "relay_accounts") || strings.Contains(query, "relay_channels") {
						t.Fatalf("candidate query loaded unrelated/duplicated state: %s", query)
					}
				},
			})
			ids, err := repo.MonitorStationIDs(context.Background(), 17, limit)
			if err != nil || !reflect.DeepEqual(ids, []uint{42}) {
				t.Fatalf("candidate ids: %v, %v", ids, err)
			}
			if state.commits != 0 || state.rollbacks != 0 {
				t.Fatal("candidate read opened a transaction")
			}
		})
	}
}

func TestRelayMonitorStationIDsPagesEmptyAndErrors(t *testing.T) {
	page := func(after int64, rows [][]driver.Value) degradationSQLStep {
		return degradationSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: rows, check: func(_ string, args []driver.NamedValue) {
			relayMonitorCheckArgs(t, args, after, true, int64(2))
		}}
	}
	repo, _ := newDegradationSQL(t, page(0, [][]driver.Value{{int64(3)}, {int64(7)}}), page(7, [][]driver.Value{{int64(19)}}), page(19, nil))
	first, err := repo.MonitorStationIDs(context.Background(), 0, 2)
	if err != nil || !reflect.DeepEqual(first, []uint{3, 7}) {
		t.Fatalf("first keyset page: %v, %v", first, err)
	}
	second, err := repo.MonitorStationIDs(context.Background(), first[len(first)-1], 2)
	if err != nil || !reflect.DeepEqual(second, []uint{19}) {
		t.Fatalf("second keyset page: %v, %v", second, err)
	}
	last, err := repo.MonitorStationIDs(context.Background(), second[len(second)-1], 2)
	if err != nil || len(last) != 0 {
		t.Fatalf("empty keyset tail: %v, %v", last, err)
	}
	queryErr := errors.New("isolated candidate read failure")
	repo, _ = newDegradationSQL(t, degradationSQLStep{contains: `FROM "relay_stations"`, err: queryErr})
	if ids, err := repo.MonitorStationIDs(context.Background(), 0, 2); !errors.Is(err, queryErr) || len(ids) != 0 {
		t.Fatalf("candidate failure masked: %v, %v", ids, err)
	}
}

func TestRelayMonitorQueriesPropagateContext(t *testing.T) {
	type contextKey struct{}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), contextKey{}, "monitor-fixture"), time.Minute)
	defer cancel()
	repo, _ := newDegradationSQL(t, relayMonitorStationRead(), degradationSQLStep{contains: `FROM "relay_groups"`, columns: []string{"external_id"}}, degradationSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}})
	calls := 0
	if err := repo.db.Callback().Query().Before("gorm:query").Register("test:monitor_context", func(tx *gorm.DB) {
		calls++
		deadline, bounded := tx.Statement.Context.Deadline()
		wantDeadline, _ := ctx.Deadline()
		if tx.Statement.Context.Value(contextKey{}) != "monitor-fixture" || tx.Statement.Context.Done() != ctx.Done() || !bounded || !deadline.Equal(wantDeadline) {
			t.Fatal("monitor query lost caller context/deadline")
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.MonitorInputs(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.MonitorStationIDs(ctx, 0, 64); err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Fatalf("context checked on %d queries, want 3", calls)
	}
}

func TestRelayMonitorQueriesHonorCancellation(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%v", expired), func(t *testing.T) {
			var ctx context.Context
			var cancel context.CancelFunc
			wantErr := context.Canceled
			if expired {
				ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				wantErr = context.DeadlineExceeded
			} else {
				ctx, cancel = context.WithCancel(context.Background())
				cancel()
			}
			defer cancel()
			repo, _ := newDegradationSQL(t)
			if station, groups, err := repo.MonitorInputs(ctx, 7); !errors.Is(err, wantErr) || station != nil || groups != nil {
				t.Fatalf("canceled input read: %+v, %+v, %v", station, groups, err)
			}
			if ids, err := repo.MonitorStationIDs(ctx, 0, 64); !errors.Is(err, wantErr) || len(ids) != 0 {
				t.Fatalf("canceled candidate read: %v, %v", ids, err)
			}
		})
	}
	t.Run("cancel between station and group queries", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		repo, _ := newDegradationSQL(t, relayMonitorStationRead())
		if err := repo.db.Callback().Query().After("gorm:query").Register("test:monitor_cancel_after_station", func(tx *gorm.DB) {
			if tx.Statement.Table == "relay_stations" {
				cancel()
			}
		}); err != nil {
			t.Fatal(err)
		}
		if _, groups, err := repo.MonitorInputs(ctx, 7); !errors.Is(err, context.Canceled) || len(groups) != 0 {
			t.Fatalf("group read ignored cancellation after station: %+v, %v", groups, err)
		}
	})
}
