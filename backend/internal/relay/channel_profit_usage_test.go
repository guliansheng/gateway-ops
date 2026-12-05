package relay

import (
	"context"
	"database/sql/driver"
	"errors"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

type profitNoNetworkTransport struct{ t *testing.T }

func (r profitNoNetworkTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.t.Error("profit usage fixture attempted network")
	return nil, errors.New("network forbidden")
}

func TestChannelProfitUsageAggregationPartialAndInvalidAmounts(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		stats                 map[int64]AccountUsageStats
		complete              bool
		wantRevenue, wantCost float64
	}{
		{"complete", map[int64]AccountUsageStats{11: {UserCharge: 3, AccountCost: 2, BaseCost: 2}, 12: {UserCharge: 4, AccountCost: 3, BaseCost: 3}}, true, 7, 5},
		{"partial", map[int64]AccountUsageStats{11: {UserCharge: 3, AccountCost: 2, BaseCost: 2}}, false, 3, 2},
		{"negative income cannot be hidden by sum", map[int64]AccountUsageStats{11: {UserCharge: 3, AccountCost: 2}, 12: {UserCharge: -1, AccountCost: 3}}, false, 3, 2},
		{"nonfinite account cost", map[int64]AccountUsageStats{11: {UserCharge: 3, AccountCost: math.Inf(1)}, 12: {UserCharge: 4, AccountCost: 3}}, false, 4, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := newDegradationRunSQL(t,
				degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
				degradationRunSQLStep{contains: `FROM "relay_account_cost_overrides"`, columns: []string{"relay_station_id"}},
				degradationRunSQLStep{contains: `FROM "relay_accounts"`, columns: []string{"relay_station_id", "external_id", "base_url"}, rows: [][]driver.Value{{int64(1), int64(11), "https://channel.invalid"}, {int64(1), int64(12), "https://channel.invalid"}}},
			)
			s := NewService(repo, nil)
			s.client = &http.Client{Transport: profitNoNetworkTransport{t}}
			since := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
			s.usageCache[stationUsageCacheKey(storage.RelayStation{ID: 1}, accountUsageCacheKey(1, "today", since, []int64{11, 12}))] = usageCacheEntry{ExpiresAt: time.Now().Add(time.Minute), Summary: UsageSummary{Accounts: tc.stats}}
			got, err := s.MonitoredChannelUsageTotals(context.Background(), []storage.Channel{{ID: 7, MonitorEnabled: true, BalanceMode: storage.BalanceModeAuto, SiteURL: "https://channel.invalid"}}, "today", since)
			if err != nil || got[7].MatchedAccountCount != 2 || got[7].Complete != tc.complete || got[7].UserCharge != tc.wantRevenue || got[7].Cost != tc.wantCost {
				t.Fatalf("got=%+v err=%v", got, err)
			}
		})
	}
}

func TestChannelProfitUsageOnlyFetchesEnabledBindingsAndPreservesPausedAmbiguity(t *testing.T) {
	channels := []storage.Channel{
		{ID: 1, MonitorEnabled: true, BalanceMode: storage.BalanceModeAuto, SiteURL: "https://channel-enabled.example"},
		{ID: 2, MonitorEnabled: false, BalanceMode: storage.BalanceModeAuto, SiteURL: "https://channel-paused.example"},
		{ID: 3, MonitorEnabled: true, BalanceMode: storage.BalanceModeAuto, SiteURL: "https://channel-shared.example"},
		{ID: 4, MonitorEnabled: false, BalanceMode: storage.BalanceModeAuto, SiteURL: "https://channel-shared.example/api"},
	}
	repo, _ := newDegradationRunSQL(t,
		degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		degradationRunSQLStep{contains: `FROM "relay_account_cost_overrides"`, columns: []string{"relay_station_id"}},
		degradationRunSQLStep{contains: `FROM "relay_accounts"`, columns: []string{"relay_station_id", "external_id", "base_url"}, rows: [][]driver.Value{{int64(1), int64(11), "https://channel-enabled.example"}, {int64(1), int64(12), "https://channel-paused.example"}, {int64(1), int64(13), "https://channel-shared.example/api/v1"}}},
	)
	s := NewService(repo, nil)
	s.client = &http.Client{Transport: profitNoNetworkTransport{t}}
	since := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	// Only ID 11 has a cached response. Fetching paused/ambiguously-bound IDs
	// would hit an unexpected SQL step before reaching the forbidden transport.
	s.usageCache[stationUsageCacheKey(storage.RelayStation{ID: 1}, accountUsageCacheKey(1, "today", since, []int64{11}))] = usageCacheEntry{ExpiresAt: time.Now().Add(time.Minute), Summary: UsageSummary{Accounts: map[int64]AccountUsageStats{11: {UserCharge: 1, AccountCost: 2}}}}
	got, err := s.MonitoredChannelUsageTotals(context.Background(), channels, "today", since)
	if err != nil || got[1].MatchedAccountCount != 1 || got[2].MatchedAccountCount != 0 || got[3].MatchedAccountCount != 0 || got[4].MatchedAccountCount != 0 {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}
