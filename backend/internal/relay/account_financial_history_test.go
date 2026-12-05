package relay

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// The store captures the relay/storage boundary. Persistence/versioning itself is
// covered by storage tests; these tests must not need a database or an upstream.
type memoryAccountFinancialStore struct {
	mu               sync.Mutex
	bindings         map[uint][]storage.RelayAccountFinancialBinding
	archives         []storage.RelayAccountUsageArchive
	listBindingsErr  error
	saveErr          error
	observations     []accountHistoryTestObservation
	deletions        []accountHistoryTestDeletion
	saveCalls        int
	listArchiveCalls int
}

type accountHistoryTestObservation struct {
	station uint
	source  string
	rows    []storage.RelayAccountFinancialBinding
	live    []int64
	at      time.Time
}

type accountHistoryTestDeletion struct {
	station uint
	source  string
	account int64
	at      time.Time
}

var _ accountFinancialHistoryStore = (*memoryAccountFinancialStore)(nil)

func (m *memoryAccountFinancialStore) ObserveAccountFinancialBindings(ctx context.Context, station uint, source string, rows []storage.RelayAccountFinancialBinding, live []int64, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.observations = append(m.observations, accountHistoryTestObservation{station, source, append([]storage.RelayAccountFinancialBinding(nil), rows...), append([]int64(nil), live...), at})
	return nil
}

func (m *memoryAccountFinancialStore) ListAccountFinancialBindings(ctx context.Context, ids []uint) (map[uint][]storage.RelayAccountFinancialBinding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.listBindingsErr != nil {
		return nil, m.listBindingsErr
	}
	out := make(map[uint][]storage.RelayAccountFinancialBinding)
	for _, id := range ids {
		out[id] = append([]storage.RelayAccountFinancialBinding(nil), m.bindings[id]...)
	}
	return out, nil
}

func (m *memoryAccountFinancialStore) MarkAccountFinancialDeleted(ctx context.Context, station uint, source string, account int64, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletions = append(m.deletions, accountHistoryTestDeletion{station, source, account, at})
	return nil
}

func (m *memoryAccountFinancialStore) SaveAccountUsageArchives(ctx context.Context, rows []storage.RelayAccountUsageArchive) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saveCalls++
	if m.saveErr != nil {
		return m.saveErr
	}
	m.archives = append(m.archives, rows...)
	return nil
}

func (m *memoryAccountFinancialStore) ListAccountUsageArchives(ctx context.Context, station uint, source string, account int64, limit int) ([]storage.RelayAccountUsageArchive, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listArchiveCalls++
	var out []storage.RelayAccountUsageArchive
	for _, row := range m.archives {
		if row.RelayStationID == station && row.SourceKey == source && row.AccountExternalID == account {
			out = append(out, row)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CapturedAt.After(out[j].CapturedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func accountHistoryTestBinding(station uint, source string, account int64, channel *uint, multiplier *float64, excluded bool) storage.RelayAccountFinancialBinding {
	at := time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC)
	group, evidence := "historical", "channel_group"
	if channel == nil {
		group, evidence = "", "unbound"
	}
	return storage.RelayAccountFinancialBinding{ID: uint(100 + account), RelayStationID: station, SourceKey: source, AccountExternalID: account, MonitorChannelID: channel, CostMultiplier: multiplier, UserChargeExcluded: excluded, Evidence: evidence, UpstreamGroup: group, ValidFrom: at, LastObservedAt: at}
}

func accountHistoryTestChannels() []storage.Channel {
	return []storage.Channel{
		{ID: 1, SiteURL: "https://first-channel.example.test", BalanceMode: storage.BalanceModeAuto},
		{ID: 2, SiteURL: "https://second-channel.example.test", BalanceMode: storage.BalanceModeAuto},
	}
}

func TestAccountFinancialHistoryDeletionTombstonesOverrideStaleLiveMirror(t *testing.T) {
	channelOne, channelTwo := uint(1), uint(2)
	liveMultiplier, historicalMultiplier := .8, .25
	station := channelStatisticsStation{
		id: 7, baseURL: "https://relay.example.test",
		// The DELETE succeeded but the following account sync failed, leaving
		// both the old explicit binding and exclusion bit in the disposable mirror.
		accounts: []storage.RelayAccount{
			{RelayStationID: 7, ExternalID: 10, BaseURL: "https://second-channel.example.test", RateMultiplier: &liveMultiplier, UserChargeExcluded: true},
			{RelayStationID: 7, ExternalID: 11, BaseURL: "https://second-channel.example.test", RateMultiplier: &liveMultiplier, UserChargeExcluded: true},
		},
		financialBindings: nil,
		overrides: []storage.RelayAccountCostOverride{
			{RelayStationID: 7, RelayAccountExternalID: 10, Mode: "channel_group", MonitorChannelID: &channelTwo, UpstreamGroup: "stale"},
			{RelayStationID: 7, RelayAccountExternalID: 11, Mode: "channel_group", MonitorChannelID: &channelTwo, UpstreamGroup: "stale"},
		},
	}
	deletedAt := time.Date(2025, 12, 2, 12, 0, 0, 0, time.UTC)
	boundTombstone := accountHistoryTestBinding(7, accountFinancialSourceKey(station.baseURL), 10, &channelOne, &historicalMultiplier, false)
	boundTombstone.DeletedAt = &deletedAt
	unboundTombstone := accountHistoryTestBinding(7, accountFinancialSourceKey(station.baseURL), 11, nil, nil, false)
	unboundTombstone.DeletedAt = &deletedAt
	station.financialBindings = []storage.RelayAccountFinancialBinding{boundTombstone, unboundTombstone}

	live := financialLiveAccounts(station)
	if len(live) != 0 {
		t.Fatalf("successfully deleted IDs remained live after failed refresh: %+v", live)
	}
	bindings := channelStatisticsStationBindings(accountHistoryTestChannels(), station, nil)
	if len(bindings) != 1 || bindings[10].ChannelID != channelOne || !reflect.DeepEqual(bindings[10].Multiplier, &historicalMultiplier) {
		t.Fatalf("bound deletion tombstone lost historical binding or retained stale override: %+v", bindings)
	}
	if _, ok := bindings[11]; ok {
		t.Fatalf("unbound deletion tombstone retained stale override: %+v", bindings[11])
	}
	if excluded := stationFinancialExclusions(station); len(excluded) != 0 {
		t.Fatalf("stale live excluded bits survived deletion tombstones: %v", excluded)
	}
}

func TestAccountFinancialHistoryInheritsMissingAccountsAndPrioritizesLiveChoices(t *testing.T) {
	first, second, gone := uint(1), uint(2), uint(999)
	zero, historical, current := 0.0, .25, .75
	station := channelStatisticsStation{
		id: 7, baseURL: "https://relay.example.test",
		accounts: []storage.RelayAccount{
			{RelayStationID: 7, ExternalID: 20, BaseURL: "https://second-channel.example.test", RateMultiplier: &current, RateSource: "fixture"},
			{RelayStationID: 7, ExternalID: 21, BaseURL: "https://unbound.example.test"},
			{RelayStationID: 7, ExternalID: 22, BaseURL: "https://first-channel.example.test"},
			{RelayStationID: 7, ExternalID: 23, BaseURL: "https://unbound.example.test", UserChargeExcluded: true},
		},
		overrides: []storage.RelayAccountCostOverride{
			// An override can survive removal of the replaceable live account.
			{RelayAccountExternalID: 10, Mode: "channel_group", MonitorChannelID: &second, UpstreamGroup: "current"},
			{RelayAccountExternalID: 13, Mode: "channel_group", MonitorChannelID: &second, UpstreamGroup: "current"},
			{RelayAccountExternalID: 22, Mode: "channel_group", MonitorChannelID: &second, UpstreamGroup: "current"},
		},
	}
	source := accountFinancialSourceKey(station.baseURL)
	station.financialBindings = []storage.RelayAccountFinancialBinding{
		accountHistoryTestBinding(7, source, 10, &first, &zero, true),
		accountHistoryTestBinding(7, source, 11, &first, nil, false),
		accountHistoryTestBinding(7, source, 12, &second, &historical, true),
		accountHistoryTestBinding(7, source, 13, nil, nil, false),
		accountHistoryTestBinding(7, source, 14, &gone, &historical, false),
		accountHistoryTestBinding(7, source, 20, &first, &historical, true),
		accountHistoryTestBinding(7, source, 21, &first, &historical, true),
		accountHistoryTestBinding(7, source, 22, &first, &historical, true),
		accountHistoryTestBinding(7, source, 23, &first, &historical, false),
	}
	bindings := channelStatisticsStationBindings(accountHistoryTestChannels(), station, map[uint][]storage.RateSnapshot{2: {{ModelName: "current", Ratio: .6}}})
	for _, test := range []struct {
		account    int64
		channel    uint
		multiplier *float64
	}{
		{10, 1, &zero}, {11, 1, nil}, {12, 2, &historical}, {20, 2, &current}, {22, 2, func() *float64 { value := .6; return &value }()},
	} {
		got, ok := bindings[test.account]
		if !ok || got.ChannelID != test.channel || !reflect.DeepEqual(got.Multiplier, test.multiplier) {
			t.Errorf("account %d attribution = %+v (present=%v), want channel=%d multiplier=%v", test.account, got, ok, test.channel, test.multiplier)
		}
	}
	for _, id := range []int64{13, 14, 21, 23} {
		if got, ok := bindings[id]; ok {
			t.Errorf("unbound/live-cleared account %d inherited an old channel: %+v", id, got)
		}
	}
	excluded := stationFinancialExclusions(station)
	if !reflect.DeepEqual(excluded, map[int64]struct{}{10: {}, 12: {}, 23: {}}) {
		t.Fatalf("historical flags overrode live choices: %v", excluded)
	}
}

func TestAccountFinancialHistorySourceAndStationIsolation(t *testing.T) {
	for _, pair := range [][2]string{
		{"https://Relay.Example:443/", "https://relay.example"},
		{"http://Relay.Example:80/api/", "http://relay.example/api"},
		{" https://relay.example/api/// ", "https://relay.example/api"},
		{"https://[::1]:443/", "https://[::1]"},
	} {
		left, right := accountFinancialSourceKey(pair[0]), accountFinancialSourceKey(pair[1])
		if len(left) != 64 || left != right {
			t.Errorf("same canonical source differs: %q / %q: %q / %q", pair[0], pair[1], left, right)
		}
	}
	base := accountFinancialSourceKey("https://relay.example")
	for _, other := range []string{"http://relay.example", "https://other.example", "https://relay.example/api", "https://relay.example:8443"} {
		if base == accountFinancialSourceKey(other) {
			t.Errorf("distinct source %s reused an identity", other)
		}
	}
	for _, invalid := range []string{"", "relay.example", "ftp://relay.example", "https://user:secret@relay.example", "https://relay.example?key=secret"} {
		if got := accountFinancialSourceKey(invalid); got != "" {
			t.Errorf("invalid source produced an identity: %q", got)
		}
	}
	first, second := uint(1), uint(2)
	station := channelStatisticsStation{id: 1, baseURL: "https://relay.example"}
	expired := accountHistoryTestBinding(1, base, 60, &second, nil, true)
	end := expired.ValidFrom.Add(time.Hour)
	expired.ValidUntil = &end
	station.financialBindings = []storage.RelayAccountFinancialBinding{
		accountHistoryTestBinding(1, base, 55, &first, nil, false),
		// Identical external IDs must not import another station's attribution.
		accountHistoryTestBinding(2, base, 55, &second, nil, true),
		// Replacing the source URL on one station cannot inherit the old source.
		accountHistoryTestBinding(1, accountFinancialSourceKey("https://old.example"), 55, &second, nil, true),
		expired,
	}
	bindings := channelStatisticsStationBindings(accountHistoryTestChannels(), station, nil)
	if len(bindings) != 1 || bindings[55].ChannelID != 1 {
		t.Fatalf("source/station/closed-version attribution leaked: %+v", bindings)
	}
	if len(stationFinancialExclusions(station)) != 0 {
		t.Fatal("wrong source/station or closed version leaked an exclusion")
	}
}

func TestAccountFinancialHistoryScopeTracksAttributionNotObservation(t *testing.T) {
	first, second := uint(1), uint(2)
	zero := 0.0
	station := channelStatisticsStation{id: 7, baseURL: "https://relay.example.test", apiKey: "fixture-private-key"}
	record := accountHistoryTestBinding(7, accountFinancialSourceKey(station.baseURL), 10, &first, &zero, true)
	hash := func(records ...storage.RelayAccountFinancialBinding) string {
		t.Helper()
		copy := station
		copy.financialBindings = records
		got, err := channelStatisticsScopeHash(accountHistoryTestChannels(), []channelStatisticsStation{copy}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	initial := hash(record)
	for _, test := range []struct {
		name   string
		change func(*storage.RelayAccountFinancialBinding)
	}{
		{"channel", func(r *storage.RelayAccountFinancialBinding) { r.MonitorChannelID = &second }},
		{"cleared channel", func(r *storage.RelayAccountFinancialBinding) { r.MonitorChannelID = nil }},
		{"nil versus zero multiplier", func(r *storage.RelayAccountFinancialBinding) { r.CostMultiplier = nil }},
		{"nonzero multiplier", func(r *storage.RelayAccountFinancialBinding) { value := .5; r.CostMultiplier = &value }},
		{"exclusion", func(r *storage.RelayAccountFinancialBinding) { r.UserChargeExcluded = false }},
		{"group", func(r *storage.RelayAccountFinancialBinding) { r.UpstreamGroup = "different" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			changed := record
			test.change(&changed)
			if hash(changed) == initial {
				t.Fatal("historical accounting change reused scope")
			}
		})
	}
	observed := record
	observed.ID++
	observed.ValidFrom = observed.ValidFrom.Add(time.Minute)
	observed.LastObservedAt = observed.LastObservedAt.Add(2 * time.Hour)
	deleted := observed.LastObservedAt
	observed.DeletedAt = &deleted
	if hash(observed) != initial {
		t.Fatal("observation/deletion timestamps or row ID changed accounting scope")
	}
	other := accountHistoryTestBinding(7, record.SourceKey, 11, &second, nil, false)
	if hash(record, other) != hash(other, record) {
		t.Fatal("historical record order changed accounting scope")
	}
	station.accounts = []storage.RelayAccount{{ExternalID: 10}}
	live := hash(record)
	changed := record
	changed.MonitorChannelID, changed.CostMultiplier, changed.UserChargeExcluded = &second, nil, false
	if hash(changed) != live {
		t.Fatal("unused historical values for a live account changed accounting scope")
	}
}

func TestAccountFinancialHistoryPreparedFromLocalStore(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint("store-fails=", fail), func(t *testing.T) {
			repo, _ := newDegradationRunSQL(t,
				degradationRunSQLStep{contains: `SELECT id, base_url, api_key_cipher, financial_source_key FROM "relay_stations"`, columns: []string{"id", "base_url", "api_key_cipher", "financial_source_key"}, rows: [][]driver.Value{{int64(7), "https://no-network.example.test", "", ""}}},
				degradationRunSQLStep{contains: `FROM "relay_accounts"`, columns: []string{"relay_station_id", "external_id", "base_url", "user_charge_excluded", "rate_multiplier", "rate_source"}},
				degradationRunSQLStep{contains: `FROM "relay_account_cost_overrides"`, columns: []string{"relay_station_id", "relay_account_external_id", "mode", "monitor_channel_id", "upstream_group", "manual_multiplier"}},
			)
			channel := uint(1)
			store := &memoryAccountFinancialStore{bindings: map[uint][]storage.RelayAccountFinancialBinding{7: {accountHistoryTestBinding(7, accountFinancialSourceKey("https://no-network.example.test"), 10, &channel, nil, true)}}}
			if fail {
				store.listBindingsErr = errors.New("history unavailable")
			}
			service := NewService(repo, nil)
			service.accountFinancialStore = store
			service.client.Transport = statisticsNoHTTPTransport{t}
			inputs, err := service.PrepareChannelStatistics(context.Background(), accountHistoryTestChannels())
			if fail {
				if !errors.Is(err, errChannelStatisticsPrepare) {
					t.Fatalf("history failure accepted: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(inputs.stations) != 1 || len(inputs.stations[0].accounts) != 0 || len(inputs.stations[0].financialBindings) != 1 {
				t.Fatalf("removed account not prepared from history: %+v", inputs.stations)
			}
			bindings := channelStatisticsStationBindings(inputs.channels, inputs.stations[0], inputs.rates)
			if len(inputs.ScopeHash) != 64 || bindings[10].ChannelID != 1 {
				t.Fatalf("history not used by prepared collector: scope=%q bindings=%+v", inputs.ScopeHash, bindings)
			}
		})
	}
}

func TestAccountFinancialHistoryCollectsMissingAccountCostsAndExcludedUnionOnce(t *testing.T) {
	var mu sync.Mutex
	requests := make(map[string]int)
	payloads := map[string]string{
		"":   `{"total_actual_cost":50}`,
		"11": `{"total_actual_cost":10,"total_cost":20,"total_account_cost":999}`,
		"12": `{"total_actual_cost":4,"total_cost":12,"total_account_cost":888}`,
		"13": `{"total_actual_cost":6,"total_cost":8,"total_account_cost":9}`,
		// Excluded independently of binding: costs are not required.
		"14": `{"total_actual_cost":3}`,
		"15": `{"total_actual_cost":7,"total_cost":8,"total_account_cost":777}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/admin/usage/stats" || r.Method != http.MethodGet || r.Header.Get("x-api-key") != "fixture-private-key" {
			t.Error("unexpected upstream request")
		}
		id := r.URL.Query().Get("account_id")
		mu.Lock()
		requests[id]++
		mu.Unlock()
		payload, ok := payloads[id]
		if !ok {
			t.Errorf("requested unbound, non-excluded identity %q", id)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"code":0,"data":%s}`, payload)
	}))
	defer server.Close()
	first, second := uint(1), uint(2)
	zero, quarter, half := 0.0, .25, .5
	source := accountFinancialSourceKey(server.URL)
	station := channelStatisticsStation{id: 7, baseURL: server.URL, apiKey: "fixture-private-key", financialBindings: []storage.RelayAccountFinancialBinding{
		accountHistoryTestBinding(7, source, 11, &first, &quarter, false),
		accountHistoryTestBinding(7, source, 12, &first, &zero, false),
		accountHistoryTestBinding(7, source, 13, &second, nil, true),
		accountHistoryTestBinding(7, source, 14, nil, nil, true),
		accountHistoryTestBinding(7, source, 15, &second, &half, true),
		accountHistoryTestBinding(7, source, 16, nil, nil, false),
	}}
	store := &memoryAccountFinancialStore{}
	service := NewService(nil, nil)
	service.accountFinancialStore = store
	until := time.Date(2025, 12, 2, 0, 0, 0, 0, time.UTC)
	before := time.Now().UTC()
	usage, err := service.CollectChannelStatistics(context.Background(), ChannelStatisticsInputs{channels: accountHistoryTestChannels(), stations: []channelStatisticsStation{station}}, until.Add(-24*time.Hour), until)
	after := time.Now().UTC()
	if err != nil {
		t.Fatal(err)
	}
	if usage.TotalUserCharge != 50 || usage.ExcludedUserCharge != 16 {
		t.Fatalf("station accounting=%+v", usage)
	}
	if got := usage.Channels[1]; !got.Complete || got.Cost != 5 || got.UserCharge != 14 || got.MatchedAccountCount != 2 || got.CostBasis == "" {
		t.Errorf("frozen zero/nonzero multipliers lost: %+v", got)
	}
	if got := usage.Channels[2]; !got.Complete || got.Cost != 13 || got.UserCharge != 0 || got.MatchedAccountCount != 2 || got.CostBasis == "" {
		t.Errorf("excluded/nil multiplier costs lost: %+v", got)
	}
	mu.Lock()
	if len(requests) != 6 {
		t.Errorf("request union=%v", requests)
	}
	for id, count := range requests {
		if count != 1 {
			t.Errorf("identity %q requested %d times", id, count)
		}
	}
	mu.Unlock()
	if store.saveCalls != 1 || len(store.archives) != 5 {
		t.Fatalf("archive batch was not the deduplicated account union: calls=%d rows=%d", store.saveCalls, len(store.archives))
	}
	byID := make(map[int64]storage.RelayAccountUsageArchive)
	for _, row := range store.archives {
		if _, duplicate := byID[row.AccountExternalID]; duplicate {
			t.Fatalf("duplicate archive for account %d", row.AccountExternalID)
		}
		byID[row.AccountExternalID] = row
		if row.RelayStationID != 7 || row.SourceKey != source || row.BindingID == nil || *row.BindingID != uint(100+row.AccountExternalID) {
			t.Errorf("archive identity=%+v", row)
		}
		if row.CapturedAt.Before(before) || row.CapturedAt.After(after) {
			t.Errorf("archive did not preserve actual capture time: %+v", row)
		}
	}
	if got := byID[11]; got.UserCharge != 10 || got.BaseCost != 20 || got.AccountCost != 999 || !got.CostsComplete || got.CostMultiplier == nil || *got.CostMultiplier != .25 {
		t.Errorf("raw historical amount/rate evidence lost: %+v", got)
	}
	if got := byID[12]; got.CostMultiplier == nil || *got.CostMultiplier != 0 {
		t.Errorf("zero multiplier became unknown: %+v", got)
	}
	if got := byID[13]; got.CostMultiplier != nil || !got.UserChargeExcluded {
		t.Errorf("unknown multiplier/excluded evidence lost: %+v", got)
	}
	if got := byID[14]; got.MonitorChannelID != nil || got.CostsComplete || got.UserCharge != 3 || !got.UserChargeExcluded || got.Evidence != "unbound" {
		t.Errorf("unbound exclusion archive=%+v", got)
	}
}

func TestAccountFinancialHistoryCollectsSameAccountIDIndependentlyAcrossSources(t *testing.T) {
	var mu sync.Mutex
	requests := make(map[string]int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path + "?account_id=" + r.URL.Query().Get("account_id")
		mu.Lock()
		requests[key]++
		mu.Unlock()
		switch key {
		case "/first/api/v1/admin/usage/stats?account_id=55":
			io.WriteString(w, `{"code":0,"data":{"total_actual_cost":10,"total_cost":20,"total_account_cost":999}}`)
		case "/second/api/v1/admin/usage/stats?account_id=55":
			io.WriteString(w, `{"code":0,"data":{"total_actual_cost":3,"total_cost":8,"total_account_cost":888}}`)
		case "/first/api/v1/admin/usage/stats?account_id=":
			io.WriteString(w, `{"code":0,"data":{"total_actual_cost":30}}`)
		case "/second/api/v1/admin/usage/stats?account_id=":
			io.WriteString(w, `{"code":0,"data":{"total_actual_cost":40}}`)
		default:
			t.Errorf("unexpected source/account request %s", key)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	first, second := uint(1), uint(2)
	quarter, half := .25, .5
	bindings := []storage.RelayAccountFinancialBinding{
		accountHistoryTestBinding(1, accountFinancialSourceKey(server.URL+"/first"), 55, &first, &quarter, false),
		accountHistoryTestBinding(2, accountFinancialSourceKey(server.URL+"/second"), 55, &second, &half, true),
	}
	store := &memoryAccountFinancialStore{}
	service := NewService(nil, nil)
	service.accountFinancialStore = store
	until := time.Date(2025, 12, 2, 0, 0, 0, 0, time.UTC)
	inputs := ChannelStatisticsInputs{channels: accountHistoryTestChannels(), stations: []channelStatisticsStation{
		{id: 1, baseURL: server.URL + "/first", financialBindings: bindings},
		{id: 2, baseURL: server.URL + "/second", financialBindings: bindings},
	}}
	usage, err := service.CollectChannelStatistics(context.Background(), inputs, until.Add(-24*time.Hour), until)
	if err != nil {
		t.Fatal(err)
	}
	if usage.TotalUserCharge != 70 || usage.ExcludedUserCharge != 3 || usage.Channels[1].Cost != 5 || usage.Channels[1].UserCharge != 10 || usage.Channels[2].Cost != 4 || usage.Channels[2].UserCharge != 0 {
		t.Fatalf("cross-source external ID collided: %+v", usage)
	}
	for id, total := range usage.Channels {
		if !total.Complete || total.MatchedAccountCount != 1 {
			t.Errorf("channel %d lost separate identity: %+v", id, total)
		}
	}
	if len(store.archives) != 2 || store.archives[0].SourceKey == store.archives[1].SourceKey || store.archives[0].RelayStationID == store.archives[1].RelayStationID {
		t.Fatalf("archive identities collided: %+v", store.archives)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 4 {
		t.Fatalf("source request set=%v", requests)
	}
	for key, count := range requests {
		if count != 1 {
			t.Errorf("source/account %s requested %d times", key, count)
		}
	}
}

func TestAccountFinancialHistoryArchivesOriginalNativeQueryBounds(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name                       string
		since, until, archiveStart time.Time
		zone, startDate, endDate   string
	}{
		{"closed 24h", time.Date(2025, 12, 1, 5, 0, 0, 0, time.UTC), time.Date(2025, 12, 2, 5, 0, 0, 0, time.UTC), time.Date(2025, 12, 1, 5, 0, 0, 0, time.UTC), "Etc/GMT+5", "2025-12-01", "2025-12-01"},
		{"calendar", time.Date(2025, 12, 1, 0, 0, 0, 0, shanghai), time.Date(2025, 12, 2, 15, 4, 5, 0, shanghai), time.Date(2025, 12, 1, 0, 0, 0, 0, shanghai), "Asia/Shanghai", "2025-12-01", "2025-12-02"},
		{"all local 1970", time.Time{}, time.Date(2025, 12, 2, 15, 4, 5, 0, shanghai), time.Date(1970, 1, 1, 0, 0, 0, 0, shanghai), "Asia/Shanghai", "1970-01-01", "2025-12-02"},
		{"DST calendar", time.Date(2025, 3, 8, 0, 0, 0, 0, newYork), time.Date(2025, 3, 10, 15, 4, 5, 0, newYork), time.Date(2025, 3, 8, 0, 0, 0, 0, newYork), "America/New_York", "2025-03-08", "2025-03-10"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if q.Get("timezone") != test.zone || q.Get("start_date") != test.startDate || q.Get("end_date") != test.endDate || q.Get("nocache") != "true" || q.Has("start_time") || q.Has("end_time") {
					t.Errorf("native query=%s", r.URL.RawQuery)
				}
				io.WriteString(w, `{"code":0,"data":{"total_actual_cost":4,"total_cost":2,"total_account_cost":3}}`)
			}))
			defer server.Close()
			channel := uint(1)
			station := channelStatisticsStation{id: 7, baseURL: server.URL, apiKey: "fixture-private-key", financialBindings: []storage.RelayAccountFinancialBinding{accountHistoryTestBinding(7, accountFinancialSourceKey(server.URL), 10, &channel, nil, false)}}
			store := &memoryAccountFinancialStore{}
			service := NewService(nil, nil)
			service.accountFinancialStore = store
			before := time.Now().UTC()
			usage, err := service.CollectChannelStatistics(context.Background(), ChannelStatisticsInputs{channels: accountHistoryTestChannels(), stations: []channelStatisticsStation{station}}, test.since, test.until)
			after := time.Now().UTC()
			if err != nil || !usage.Channels[1].Complete || len(store.archives) != 1 {
				t.Fatalf("archive collection: usage=%+v archives=%d err=%v", usage, len(store.archives), err)
			}
			row := store.archives[0]
			key, err := storage.AccountUsageArchiveQueryKey(test.zone, test.startDate, test.endDate)
			if err != nil {
				t.Fatal(err)
			}
			if row.QueryKey != key || row.QueryTimezone != test.zone || row.QueryStartDate != test.startDate || row.QueryEndDate != test.endDate || !row.Since.Equal(test.archiveStart) || !row.Until.Equal(test.until) {
				t.Errorf("original query bounds lost: %+v", row)
			}
			if row.CapturedAt.Before(before) || row.CapturedAt.After(after) || row.CapturedAt.Equal(row.Until) {
				t.Errorf("capture time replaced by input bound: %+v", row)
			}
		})
	}
}

func TestAccountFinancialHistoryNeverCompletesFromOldArchiveAfterFailure(t *testing.T) {
	for _, failure := range []string{"archive save", "account request", "station request"} {
		t.Run(failure, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				account := r.URL.Query().Get("account_id") != ""
				if (failure == "account request" && account) || (failure == "station request" && !account) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				io.WriteString(w, `{"code":0,"data":{"total_actual_cost":4,"total_cost":2,"total_account_cost":3}}`)
			}))
			defer server.Close()
			channel := uint(1)
			until := time.Date(2025, 12, 2, 0, 0, 0, 0, time.UTC)
			queryKey, err := storage.AccountUsageArchiveQueryKey("UTC", "2025-12-01", "2025-12-01")
			if err != nil {
				t.Fatal(err)
			}
			old := storage.RelayAccountUsageArchive{RelayStationID: 7, SourceKey: accountFinancialSourceKey(server.URL), AccountExternalID: 10, QueryKey: queryKey, Since: until.Add(-24 * time.Hour), Until: until, QueryTimezone: "UTC", QueryStartDate: "2025-12-01", QueryEndDate: "2025-12-01", CapturedAt: until.Add(time.Hour), UserCharge: 777, BaseCost: 555, AccountCost: 333, CostsComplete: true, MonitorChannelID: &channel}
			store := &memoryAccountFinancialStore{archives: []storage.RelayAccountUsageArchive{old}}
			if failure == "archive save" {
				store.saveErr = errors.New("fixture archive save failure")
			}
			station := channelStatisticsStation{id: 7, baseURL: server.URL, financialBindings: []storage.RelayAccountFinancialBinding{accountHistoryTestBinding(7, old.SourceKey, 10, &channel, nil, false)}}
			service := NewService(nil, nil)
			service.accountFinancialStore = store
			usage, err := service.CollectChannelStatistics(context.Background(), ChannelStatisticsInputs{channels: accountHistoryTestChannels(), stations: []channelStatisticsStation{station}}, old.Since, old.Until)
			if !errors.Is(err, errChannelStatisticsCollect) {
				t.Fatalf("failed fresh query did not fail collection: %v", err)
			}
			for id, total := range usage.Channels {
				if total.Complete {
					t.Errorf("channel %d complete after %s: %+v", id, failure, total)
				}
			}
			if store.listArchiveCalls != 0 || !reflect.DeepEqual(store.archives, []storage.RelayAccountUsageArchive{old}) {
				t.Fatalf("failed fresh collection reused/rewrote archive: reads=%d archives=%+v", store.listArchiveCalls, store.archives)
			}
			wantSaveCalls := 0
			if failure == "archive save" {
				wantSaveCalls = 1
			}
			if store.saveCalls != wantSaveCalls {
				t.Fatalf("save attempted without complete fresh evidence: calls=%d want=%d", store.saveCalls, wantSaveCalls)
			}
		})
	}
}

func TestAccountFinancialHistoryReadsOriginalArchiveWithCurrentSourceIsolation(t *testing.T) {
	for _, endpoint := range []string{"https://Relay.Example:443/", "https://replacement.example"} {
		t.Run(endpoint, func(t *testing.T) {
			repo, _ := newDegradationRunSQL(t, degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id", "base_url"}, rows: [][]driver.Value{{int64(7), endpoint}}})
			at := time.Date(2025, 12, 2, 1, 2, 3, 0, time.UTC)
			key, err := storage.AccountUsageArchiveQueryKey("UTC", "2025-12-01", "2025-12-01")
			if err != nil {
				t.Fatal(err)
			}
			original := storage.RelayAccountUsageArchive{RelayStationID: 7, SourceKey: accountFinancialSourceKey("https://relay.example"), AccountExternalID: 10, QueryKey: key, Since: time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC), Until: time.Date(2025, 12, 2, 0, 0, 0, 0, time.UTC), CapturedAt: at, QueryTimezone: "UTC", QueryStartDate: "2025-12-01", QueryEndDate: "2025-12-01", UserCharge: 4, BaseCost: 2, AccountCost: 3, CostsComplete: true}
			otherStation := original
			otherStation.RelayStationID, otherStation.UserCharge = 8, 999
			otherAccount := original
			otherAccount.AccountExternalID, otherAccount.UserCharge = 11, 888
			store := &memoryAccountFinancialStore{archives: []storage.RelayAccountUsageArchive{original, otherStation, otherAccount}}
			service := NewService(repo, nil)
			service.accountFinancialStore = store
			service.client.Transport = statisticsNoHTTPTransport{t}
			rows, err := service.AccountUsageArchives(context.Background(), 7, 10, 20)
			if err != nil {
				t.Fatal(err)
			}
			if endpoint == "https://replacement.example" {
				if len(rows) != 0 {
					t.Fatalf("replacement source reused old financial usage: %+v", rows)
				}
			} else if !reflect.DeepEqual(rows, []storage.RelayAccountUsageArchive{original}) {
				t.Fatalf("history lost original times/amounts or mixed station/account identity: %+v", rows)
			}
			if store.listArchiveCalls != 1 || store.saveCalls != 0 {
				t.Fatalf("archive read modified data: reads=%d saves=%d", store.listArchiveCalls, store.saveCalls)
			}
		})
	}
	service := NewService(nil, nil)
	service.accountFinancialStore = &memoryAccountFinancialStore{}
	for _, test := range []struct {
		account int64
		limit   int
	}{{0, 20}, {-1, 20}, {10, 0}, {10, 201}} {
		if _, err := service.AccountUsageArchives(context.Background(), 7, test.account, test.limit); err == nil {
			t.Errorf("invalid archive read accepted: %+v", test)
		}
	}
}

func TestAccountFinancialHistoryArchiveBindingIDMatchesCurrentAttribution(t *testing.T) {
	first, second := uint(1), uint(2)
	oldMultiplier, currentMultiplier := .25, .75
	station := channelStatisticsStation{id: 7, baseURL: "https://relay.example.test", accounts: []storage.RelayAccount{{ExternalID: 10}}}
	old := accountHistoryTestBinding(7, accountFinancialSourceKey(station.baseURL), 10, &first, &oldMultiplier, false)
	station.financialBindings = []storage.RelayAccountFinancialBinding{old}
	for _, test := range []struct {
		name     string
		binding  channelUsageCostBinding
		excluded bool
		matches  bool
	}{
		{"unchanged", channelUsageCostBinding{ChannelID: first, Mode: old.Evidence, GroupName: old.UpstreamGroup, Multiplier: &oldMultiplier}, false, true},
		{"current channel", channelUsageCostBinding{ChannelID: second, Mode: old.Evidence, GroupName: old.UpstreamGroup, Multiplier: &oldMultiplier}, false, false},
		{"current multiplier", channelUsageCostBinding{ChannelID: first, Mode: old.Evidence, GroupName: old.UpstreamGroup, Multiplier: &currentMultiplier}, false, false},
		{"current exclusion", channelUsageCostBinding{ChannelID: first, Mode: old.Evidence, GroupName: old.UpstreamGroup, Multiplier: &oldMultiplier}, true, false},
		{"current group", channelUsageCostBinding{ChannelID: first, Mode: old.Evidence, GroupName: "current", Multiplier: &oldMultiplier}, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			row := financialBindingRecord(station, 10, test.binding, true, test.excluded)
			if row.MonitorChannelID == nil || *row.MonitorChannelID != test.binding.ChannelID || !reflect.DeepEqual(row.CostMultiplier, test.binding.Multiplier) || row.UserChargeExcluded != test.excluded || row.UpstreamGroup != test.binding.GroupName {
				t.Fatalf("archive did not use live current attribution: %+v", row)
			}
			if test.matches {
				if row.BindingID == nil || *row.BindingID != old.ID {
					t.Fatalf("matching history identity lost: %+v", row)
				}
			} else if row.BindingID != nil {
				t.Fatalf("archive points at incompatible historical binding %d; storage will reject live attribution: %+v", *row.BindingID, row)
			}
		})
	}
}
