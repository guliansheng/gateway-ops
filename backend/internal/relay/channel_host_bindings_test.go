package relay

import (
	"context"
	"database/sql/driver"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestChannelStatisticsManualHostBindingsKeepCostAndRevenueIndependent(t *testing.T) {
	channels := []storage.Channel{
		{ID: 1, SiteURL: "https://canvas.flownode.eu.cc", BalanceMode: storage.BalanceModeManual, MonitorEnabled: true},
		{ID: 2, SiteURL: "https://flownode.eu.cc", BalanceMode: storage.BalanceModeManual, MonitorEnabled: true},
	}
	stationID := uint(1)
	childAccountID, parentAccountID := int64(11), int64(22)
	childChannelID, parentChannelID := uint(1), uint(2)
	childAccount := storage.RelayAccount{RelayStationID: stationID, ExternalID: childAccountID, BaseURL: "https://canvas.flownode.eu.cc/admin", RateMultiplier: floatPtr(.2), RateSource: "upstream_probe"}
	parentAccount := storage.RelayAccount{RelayStationID: stationID, ExternalID: parentAccountID, BaseURL: "https://flownode.eu.cc/admin", RateMultiplier: floatPtr(.7), RateSource: "upstream_probe"}

	for _, test := range []struct {
		name              string
		childLinkChannel  uint
		wantChildCost     float64
		wantChildCharge   float64
		wantChildAccounts int
	}{
		{name: "each exact host uses its own auto link", childLinkChannel: childChannelID, wantChildCost: 2, wantChildCharge: 2, wantChildAccounts: 1},
		{name: "stale child link cannot steal parent multiplier", childLinkChannel: parentChannelID},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requestMu sync.Mutex
			var accountCalls, aggregateCalls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/admin/usage/stats" || r.Header.Get("x-api-key") != "fixture-only-key" {
					t.Errorf("unexpected statistics request %s %s", r.Method, r.URL.Path)
				}
				if r.URL.Query().Get("nocache") != "true" || r.URL.Query().Has("start_time") || r.URL.Query().Has("end_time") {
					t.Errorf("statistics request did not use native date parameters: %s", r.URL.RawQuery)
				}
				requestMu.Lock()
				defer requestMu.Unlock()
				if accountID := r.URL.Query().Get("account_id"); accountID != "" {
					accountCalls++
					// The two accounts have intentionally distinct upstream base costs;
					// only the matching relay_account rate may price each one.
					fmt.Fprint(w, `{"code":0,"data":{"total_actual_cost":2,"total_cost":10,"total_account_cost":1}}`)
					return
				}
				aggregateCalls++
				fmt.Fprint(w, `{"code":0,"data":{"total_actual_cost":4}}`)
			}))
			defer server.Close()

			inputs := ChannelStatisticsInputs{
				channels: channels,
				stations: []channelStatisticsStation{{
					id: stationID, baseURL: server.URL, apiKey: "fixture-only-key",
					accounts: []storage.RelayAccount{childAccount, parentAccount},
					overrides: []storage.RelayAccountCostOverride{
						{RelayStationID: stationID, RelayAccountExternalID: childAccountID, Mode: "auto_link", MonitorChannelID: &test.childLinkChannel, UpstreamGroup: "child-group"},
						{RelayStationID: stationID, RelayAccountExternalID: parentAccountID, Mode: "auto_link", MonitorChannelID: &parentChannelID, UpstreamGroup: "parent-group"},
					},
				}},
				rates: map[uint][]storage.RateSnapshot{
					childChannelID:  {{ChannelID: childChannelID, ModelName: "child-group", Ratio: .2, Source: storage.RateSnapshotSourceRelayAccount, RelayStationID: &stationID, RelayAccountExternalID: &childAccountID}},
					parentChannelID: {{ChannelID: parentChannelID, ModelName: "parent-group", Ratio: .7, Source: storage.RateSnapshotSourceRelayAccount, RelayStationID: &stationID, RelayAccountExternalID: &parentAccountID}},
				},
			}
			until := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
			usage, err := NewService(nil, nil).CollectChannelStatistics(context.Background(), inputs, time.Time{}, until)
			if err != nil {
				t.Fatal(err)
			}
			requestMu.Lock()
			gotAccountCalls, gotAggregateCalls := accountCalls, aggregateCalls
			requestMu.Unlock()
			wantAccountCalls := 1 + test.wantChildAccounts
			if gotAccountCalls != wantAccountCalls || gotAggregateCalls != 1 || usage.TotalUserCharge != 4 {
				t.Fatalf("unexpected request totals/aggregate: calls=%d want=%d aggregate=%d usage=%+v", gotAccountCalls, wantAccountCalls, gotAggregateCalls, usage)
			}
			parent := usage.Channels[parentChannelID]
			if !parent.Complete || parent.Cost != 7 || parent.UserCharge != 2 || parent.MatchedAccountCount != 1 {
				t.Fatalf("parent-domain channel borrowed child attribution: %+v", parent)
			}
			child := usage.Channels[childChannelID]
			if child.Cost != test.wantChildCost || child.UserCharge != test.wantChildCharge || child.MatchedAccountCount != test.wantChildAccounts {
				t.Fatalf("child-subdomain attribution = %+v, want cost=%v charge=%v accounts=%d", child, test.wantChildCost, test.wantChildCharge, test.wantChildAccounts)
			}
			if test.wantChildAccounts == 1 && (!child.Complete || child.Cost != 2 || child.UserCharge != 2) {
				t.Fatalf("full-host auto link did not produce the independent $2 cost/$2 revenue: %+v", child)
			}
		})
	}
}

func TestAutomaticChannelBindingRequiresExactHostAndUniqueGlobalCandidates(t *testing.T) {
	manualHost := storage.Channel{ID: 1, SiteURL: "https://flownode.eu.cc", BalanceMode: storage.BalanceModeManual}
	for _, accountURL := range []string{
		"https://canvas.flownode.eu.cc/v1", // child host
		"https://other.flownode.eu.cc/v1",  // sibling host
		"https://notflownode.eu.cc/v1",     // brand-similar host
		"https://flownode.eu.cc.evil/v1",   // deceptive suffix
	} {
		if got, ok := uniqueChannelForAccountBaseURL([]storage.Channel{manualHost}, accountURL); ok {
			t.Errorf("host %q was automatically attributed to channel %d", accountURL, got)
		}
	}

	// A channel-only request must not shrink the candidate set before checking
	// ambiguity. Both channels are global candidates with the same host; the
	// second match means neither may be selected for this account.
	requested := []storage.Channel{{ID: 1, SiteURL: "https://shared.example"}}
	globalCandidates := []storage.Channel{
		requested[0],
		{ID: 2, SiteURL: "https://shared.example/api"},
	}
	accounts := []storage.RelayAccount{{RelayStationID: 1, ExternalID: 7, BaseURL: "https://shared.example/api/v1"}}
	requestedOnlyBindings := resolveChannelUsageCostBindings(requested, accounts, nil, nil)
	if len(requestedOnlyBindings) != 1 {
		t.Fatalf("fixture no longer demonstrates a request-only false unique match: %v", requestedOnlyBindings)
	}
	globalBindings := resolveChannelUsageCostBindings(globalCandidates, accounts, nil, nil)
	requestedBindings := requestedChannelUsageBindings(requested, globalBindings)
	if len(globalBindings) != 0 || len(requestedBindings) != 0 {
		t.Fatalf("requested-channel filtering hid globally ambiguous candidates: global=%v requested=%v", globalBindings, requestedBindings)
	}
}

func TestOperatorChannelGroupBindingSurvivesDifferentHosts(t *testing.T) {
	channelID := uint(1)
	channels := []storage.Channel{{ID: channelID, SiteURL: "https://manual-channel.example", BalanceMode: storage.BalanceModeManual}}
	accounts := []storage.RelayAccount{{RelayStationID: 3, ExternalID: 9, BaseURL: "https://different-upstream.example"}}
	rate := storage.RateSnapshot{ChannelID: channelID, ModelName: "operator-selected", Ratio: .45, Source: storage.RateSnapshotSourceManual}
	binding := resolveChannelUsageCostBindings(channels, accounts, []storage.RelayAccountCostOverride{{
		RelayStationID: 3, RelayAccountExternalID: 9, Mode: "channel_group", MonitorChannelID: &channelID, UpstreamGroup: "operator-selected",
	}}, map[uint][]storage.RateSnapshot{channelID: {rate}})[9]
	if binding.ChannelID != channelID || binding.Mode != "channel_group" || binding.Multiplier == nil || *binding.Multiplier != .45 {
		t.Fatalf("operator-selected cross-host channel group was discarded: %+v", binding)
	}
}

func TestValidAutomaticCostOverridesFilterDerivedLinksButKeepOperatorModes(t *testing.T) {
	childID, parentID := uint(1), uint(2)
	stationID := uint(1)
	childAccountID, parentAccountID := int64(11), int64(22)
	channels := []storage.Channel{
		{ID: childID, SiteURL: "https://canvas.flownode.eu.cc", BalanceMode: storage.BalanceModeManual},
		{ID: parentID, SiteURL: "https://flownode.eu.cc", BalanceMode: storage.BalanceModeManual},
	}
	accounts := []storage.RelayAccount{
		{RelayStationID: stationID, ExternalID: childAccountID, BaseURL: "https://canvas.flownode.eu.cc"},
		{RelayStationID: stationID, ExternalID: parentAccountID, BaseURL: "https://flownode.eu.cc"},
	}
	wrongTarget := storage.RelayAccountCostOverride{RelayStationID: stationID, RelayAccountExternalID: childAccountID, Mode: "auto_link", MonitorChannelID: &parentID, UpstreamGroup: "parent-group"}
	wrongRateIdentity := storage.RelayAccountCostOverride{RelayStationID: stationID, RelayAccountExternalID: childAccountID, Mode: "auto_link", MonitorChannelID: &childID, UpstreamGroup: "child-group"}
	validParent := storage.RelayAccountCostOverride{RelayStationID: stationID, RelayAccountExternalID: parentAccountID, Mode: "auto_link", MonitorChannelID: &parentID, UpstreamGroup: "parent-group"}
	operatorGroup := storage.RelayAccountCostOverride{RelayStationID: stationID, RelayAccountExternalID: 33, Mode: "channel_group", MonitorChannelID: &parentID, UpstreamGroup: "manual-group"}
	manual := storage.RelayAccountCostOverride{RelayStationID: stationID, RelayAccountExternalID: 44, Mode: "manual", ManualMultiplier: floatPtr(.3)}
	rates := map[uint][]storage.RateSnapshot{
		childID:  {{ChannelID: childID, ModelName: "child-group", Ratio: .8, Source: storage.RateSnapshotSourceRelayAccount, RelayStationID: &stationID, RelayAccountExternalID: &parentAccountID}},
		parentID: {{ChannelID: parentID, ModelName: "parent-group", Ratio: .7, Source: storage.RateSnapshotSourceRelayAccount, RelayStationID: &stationID, RelayAccountExternalID: &parentAccountID}},
	}
	got := validAutomaticCostOverrides(channels, accounts, []storage.RelayAccountCostOverride{wrongTarget, wrongRateIdentity, validParent, operatorGroup, manual}, rates)
	if len(got) != 3 {
		t.Fatalf("validated overrides = %+v; want only valid auto_link, channel_group, and manual", got)
	}
	kept := make(map[string]bool)
	for _, override := range got {
		kept[fmt.Sprintf("%s:%d", override.Mode, override.RelayAccountExternalID)] = true
	}
	for _, key := range []string{"auto_link:22", "channel_group:33", "manual:44"} {
		if !kept[key] {
			t.Errorf("valid/operator override %s was lost: %+v", key, got)
		}
	}
	if kept[fmt.Sprintf("auto_link:%d", childAccountID)] {
		t.Fatalf("invalid derived child links survived validation: %+v", got)
	}
}

func TestCurrentAccountCostMultipliersFallsBackAfterInvalidAutoLink(t *testing.T) {
	stationID, channelID := uint(1), uint(2)
	accountID := int64(11)
	knownUpstreamCost := .35
	repo, _ := newDegradationRunSQL(t,
		degradationRunSQLStep{contains: `FROM "relay_account_cost_overrides"`, columns: []string{
			"id", "relay_station_id", "relay_account_external_id", "mode", "monitor_channel_id", "upstream_group", "manual_multiplier", "created_at", "updated_at",
		}, rows: [][]driver.Value{{int64(1), int64(stationID), accountID, "auto_link", int64(channelID), "stale-parent", nil, time.Now(), time.Now()}}},
	)
	service := NewService(repo, nil)
	multipliers, err := service.currentAccountCostMultipliers(stationID, []storage.RelayAccount{{
		RelayStationID: stationID, ExternalID: accountID, BaseURL: "https://canvas.flownode.eu.cc",
		RateMultiplier: &knownUpstreamCost, RateSource: "upstream_probe",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got := multipliers[accountID]; got != knownUpstreamCost {
		t.Fatalf("invalid derived override suppressed known upstream cost: got=%v want=%v, all=%v", got, knownUpstreamCost, multipliers)
	}
}

func floatPtr(value float64) *float64 { return &value }
