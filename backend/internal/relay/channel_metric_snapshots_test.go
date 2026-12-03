package relay

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestChannelLatencyTrendsBatchReadKeepsRemoteIDsStationScoped(t *testing.T) {
	checkScope := func(_ context.Context, query string, args []driver.NamedValue) {
		if !strings.Contains(query, "relay_station_id IN ($1,$2)") || len(args) != 2 || args[0].Value != int64(1) || args[1].Value != int64(2) {
			t.Fatalf("metric snapshot was not scoped to both stations: %s %v", query, args)
		}
	}
	repo, _ := newDegradationRunSQL(t,
		degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}, {int64(2)}}},
		degradationRunSQLStep{contains: `FROM "relay_account_cost_overrides"`, columns: []string{"relay_station_id", "relay_account_external_id", "mode", "monitor_channel_id", "upstream_group"}, rows: [][]driver.Value{{int64(1), int64(11), "channel_group", int64(7), "fixture"}}, check: checkScope},
		degradationRunSQLStep{contains: `FROM "relay_accounts"`, columns: []string{"relay_station_id", "external_id", "base_url", "platform", "latency_samples_json"}, rows: [][]driver.Value{
			{int64(1), int64(11), "https://unmatched.invalid", "openai", `[{"model":"fixture-a","created_at":"2026-11-30T03:00:00Z","first_token_ms":12}]`},
			{int64(2), int64(11), "https://channel-b.invalid/api", "anthropic", `[{"model":"fixture-b","created_at":"2026-11-30T03:01:00Z","first_token_ms":34}]`},
		}, check: checkScope},
	)
	s := NewService(repo, nil)
	got, err := s.ChannelLatencyTrends([]storage.Channel{{ID: 7, BalanceMode: storage.BalanceModeManual}, {ID: 8, BalanceMode: storage.BalanceModeAuto, SiteURL: "https://channel-b.invalid"}}, 60)
	if err != nil || len(got[7]) != 1 || len(got[8]) != 1 || got[7][0].FirstTokenMS != 12 || got[8][0].FirstTokenMS != 34 || got[7][0].Platform != "openai" || got[8][0].Platform != "anthropic" {
		t.Fatalf("batched latency attribution changed: %+v err=%v", got, err)
	}
}

func TestChannelMetricEmptyListsDoNotReadDatabase(t *testing.T) {
	s := NewService(nil, nil)
	if got, err := s.ChannelLatencyTrends(nil, 60); err != nil || len(got) != 0 {
		t.Fatalf("empty latency metrics: %v %v", got, err)
	}
	if got, err := s.ChannelUsageTotals(context.Background(), nil, "today", time.Now()); err != nil || len(got) != 0 {
		t.Fatalf("empty usage metrics: %v %v", got, err)
	}
}
