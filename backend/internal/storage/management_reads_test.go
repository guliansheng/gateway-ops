package storage

import (
	"context"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm/schema"
)

func TestManagementRatesBatchOneQueryAndOrderedGroups(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	repo, state := newDegradationSQL(t, degradationSQLStep{
		contains: `FROM "rate_snapshots" WHERE channel_id IN`,
		columns:  []string{"id", "channel_id", "model_name", "ratio", "source", "relay_station_id", "relay_account_external_id", "last_seen_at"},
		rows: [][]driver.Value{
			{int64(1), int64(2), "a", 0.5, RateSnapshotSourceManual, nil, nil, at},
			{int64(2), int64(2), "z", 0.7, RateSnapshotSourceRelayAccount, int64(8), int64(19), at},
			{int64(3), int64(9), "a", 1.5, RateSnapshotSourceUpstream, nil, nil, at},
		},
		check: func(query string, args []driver.NamedValue) {
			if !strings.Contains(query, "ORDER BY channel_id ASC, model_name ASC") || len(args) != 2 || args[0].Value != int64(9) || args[1].Value != int64(2) {
				t.Fatalf("batch query order/scope: %s (%v)", query, args)
			}
		},
	})
	got, err := NewRates(repo.db).ListByChannels([]uint{9, 2})
	if err != nil || len(got) != 2 || len(got[2]) != 2 || got[2][0].ModelName != "a" || got[2][1].ModelName != "z" || got[9][0].Ratio != 1.5 {
		t.Fatalf("batch rates shape/order: %v, %v", got, err)
	}
	linked := got[2][1]
	if linked.RelayStationID == nil || *linked.RelayStationID != 8 || linked.RelayAccountExternalID == nil || *linked.RelayAccountExternalID != 19 || !linked.LastSeenAt.Equal(at) || linked.Source != RateSnapshotSourceRelayAccount {
		t.Fatal("batch lost relay attribution or observation time")
	}
	if state.commits != 0 || state.rollbacks != 0 {
		t.Fatal("read opened a transaction")
	}
}

func TestManagementRatesBatchEmptyAndFailures(t *testing.T) {
	repo, _ := newDegradationSQL(t)
	got, err := NewRates(repo.db).ListByChannels(nil)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty batch: %v, %v", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewRates(repo.db).ListByChannelsContext(ctx, []uint{1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation not propagated: %v", err)
	}
	queryErr := errors.New("isolated read failure")
	repo, _ = newDegradationSQL(t, degradationSQLStep{contains: `FROM "rate_snapshots"`, err: queryErr})
	if got, err := NewRates(repo.db).ListByChannels([]uint{1}); got != nil || !errors.Is(err, queryErr) {
		t.Fatalf("read error masked: %v, %v", got, err)
	}
}

func TestManagementStationListUsesSummaryProjection(t *testing.T) {
	repo, _ := newDegradationSQL(t, degradationSQLStep{
		contains: `FROM "relay_stations"`,
		columns:  []string{"id", "name", "api_key_configured", "new_account_model_type_match_mode", "new_account_model_type_match_pattern", "auto_priority_recall_minutes"},
		rows:     [][]driver.Value{{int64(7), "fixture", true, "regex", "^test$", int64(180)}},
		check: func(query string, _ []driver.NamedValue) {
			for _, forbidden := range []string{"SELECT *", "dynamic_monitor_config", "dynamic_monitor_state", "user_risk_config_json"} {
				if strings.Contains(query, forbidden) {
					t.Fatalf("list fetched unused state: %s", query)
				}
			}
			if !strings.Contains(query, "(api_key_cipher <> '') AS api_key_configured") || !strings.Contains(query, `"relay_stations"."deleted_at" IS NULL`) || !strings.Contains(query, "ORDER BY id ASC") {
				t.Fatalf("summary lost configured/deleted/order semantics: %s", query)
			}
		},
	})
	got, err := repo.ListForManagement(context.Background())
	if err != nil || len(got) != 1 || got[0].ID != 7 || !got[0].APIKeyConfigured || got[0].APIKeyCipher != "" || got[0].DynamicMonitorState != "" || got[0].NewAccountModelTypeMatchPattern != "^test$" || got[0].AutoPriorityRecallMinutes != 180 {
		t.Fatal("summary projection changed fields or loaded omitted state")
	}
}

func TestManagementLatestRatesQueryUsesCurrentGroupBoundedLookup(t *testing.T) {
	for _, id := range []uint{0, 3} {
		t.Run(string(rune('0'+id)), func(t *testing.T) {
			repo, _ := newDegradationSQL(t, degradationSQLStep{
				contains: "JOIN LATERAL",
				columns:  []string{"id"},
				check: func(query string, args []driver.NamedValue) {
					for _, want := range []string{"changes.channel_id = snapshots.channel_id", "changes.model_name = snapshots.model_name", "changes.old_ratio IS NOT NULL", "changes.old_ratio <> changes.new_ratio", "ABS(changes.new_ratio - snapshots.ratio) <= 0.000000001", "ORDER BY changes.changed_at DESC, changes.id DESC", "LIMIT 1"} {
						if !strings.Contains(query, want) {
							t.Fatalf("missing %q: %s", want, query)
						}
					}
					if (id == 0 && len(args) != 0) || (id != 0 && (len(args) != 1 || args[0].Value != int64(id) || !strings.Contains(query, "WHERE snapshots.channel_id ="))) {
						t.Fatalf("latest rates scope: %s (%v)", query, args)
					}
				},
			})
			if got, err := NewRates(repo.db).ListLatestRatioChanges(id); err != nil || len(got) != 0 {
				t.Fatalf("empty latest changes: %v, %v", got, err)
			}
		})
	}
}

func TestManagementRateIndexMatchesLookup(t *testing.T) {
	parsed, err := schema.Parse(&RateChangeLog{}, &sync.Map{}, schema.NamingStrategy{})
	if err != nil {
		t.Fatal(err)
	}
	index := parsed.LookIndex("idx_rate_change_latest_ratio")
	if index == nil || index.Where != "old_ratio IS NOT NULL AND old_ratio <> new_ratio" {
		t.Fatal("missing partial index predicate")
	}
	var fields, sorts []string
	for _, field := range index.Fields {
		fields = append(fields, field.Field.DBName)
		sorts = append(sorts, field.Sort)
	}
	if !reflect.DeepEqual(fields, []string{"channel_id", "model_name", "changed_at", "id"}) || !reflect.DeepEqual(sorts, []string{"", "", "desc", "desc"}) {
		t.Fatalf("wrong index lookup order: %v/%v", fields, sorts)
	}
}
