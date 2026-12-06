package relay

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

func statisticsTestInputs(baseURL string, accounts ...storage.RelayAccount) ChannelStatisticsInputs {
	return ChannelStatisticsInputs{
		channels: []storage.Channel{{ID: 1, SiteURL: "https://channel.example.test", BalanceMode: storage.BalanceModeAuto, MonitorEnabled: true}},
		stations: []channelStatisticsStation{{id: 1, baseURL: baseURL, apiKey: "fixture-private-key", accounts: accounts}},
	}
}

func statisticsTestAccount(id int64) storage.RelayAccount {
	return storage.RelayAccount{RelayStationID: 1, ExternalID: id, BaseURL: "https://channel.example.test"}
}

func TestChannelStatisticsCalendarCostAndExclusion(t *testing.T) {
	since := time.Date(2026, 11, 30, 0, 0, 0, 0, time.FixedZone("fixture", 8*3600))
	until := since.Add(27*time.Hour + 4*time.Second)
	var mu sync.Mutex
	requests := make(map[string]int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/admin/usage/stats" || r.Header.Get("x-api-key") != "fixture-private-key" {
			t.Errorf("incorrect request method/path/auth")
		}
		start, end, err := statisticsNativeDateBounds(r)
		expectedEnd := time.Date(until.Year(), until.Month(), until.Day()+1, 0, 0, 0, 0, until.Location())
		if err != nil || !start.Equal(since) || !end.Equal(expectedEnd) || q.Get("nocache") != "true" || q.Has("start_time") || q.Has("end_time") {
			t.Errorf("incorrect native calendar interval: start=%v end=%v err=%v query=%s", start, end, err, r.URL.RawQuery)
		}
		id := q.Get("account_id")
		mu.Lock()
		requests[id]++
		mu.Unlock()
		switch id {
		case "":
			// The aggregate has no account-cost fields; only charge is required.
			io.WriteString(w, `{"code":0,"data":{"total_actual_cost":100}}`)
		case "11":
			io.WriteString(w, `{"code":0,"data":{"total_actual_cost":10,"total_cost":20,"total_account_cost":999}}`)
		case "12":
			io.WriteString(w, `{"code":0,"data":{"total_actual_cost":5,"total_cost":10,"total_account_cost":888}}`)
		case "13":
			// Excluded but unbound: do not require fields that do not enter cost.
			io.WriteString(w, `{"code":0,"data":{"total_actual_cost":7}}`)
		default:
			t.Errorf("fetched unbound/non-excluded account %s", id)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	multiplier := 0.25
	a := statisticsTestAccount(11)
	a.RateMultiplier, a.RateSource = &multiplier, "fixture"
	b := statisticsTestAccount(12)
	b.UserChargeExcluded = true
	c := statisticsTestAccount(13)
	c.BaseURL, c.UserChargeExcluded = "https://unbound.fixture", true
	d := statisticsTestAccount(14)
	d.BaseURL = "https://unbound.fixture"
	inputs := statisticsTestInputs(server.URL, a, b, c, d)
	inputs.channels = append(inputs.channels, storage.Channel{ID: 2, SiteURL: "https://other.fixture", BalanceMode: storage.BalanceModeManual, MonitorEnabled: false})
	channel := uint(2)
	inputs.stations[0].overrides = []storage.RelayAccountCostOverride{{RelayStationID: 1, RelayAccountExternalID: 12, Mode: "channel_group", MonitorChannelID: &channel, UpstreamGroup: "paused"}}
	inputs.rates = map[uint][]storage.RateSnapshot{2: {{ChannelID: 2, ModelName: "paused", Ratio: 0.5}}}
	service := NewService(nil, nil)
	usage, err := service.CollectChannelStatistics(context.Background(), inputs, since, until)
	if err != nil {
		t.Fatal(err)
	}
	if usage.TotalUserCharge != 100 || usage.ExcludedUserCharge != 12 {
		t.Fatalf("aggregate/excluded = %+v", usage)
	}
	if got := usage.Channels[1]; !got.Complete || got.Cost != 5 || got.UserCharge != 10 || got.MatchedAccountCount != 1 || got.CostBasis == "" {
		t.Fatalf("first channel = %+v", got)
	}
	if got := usage.Channels[2]; !got.Complete || got.Cost != 5 || got.UserCharge != 0 || got.MatchedAccountCount != 1 || got.CostBasis == "" {
		t.Fatalf("paused excluded channel lost cost = %+v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 4 {
		t.Fatalf("request set = %v", requests)
	}
	for id, count := range requests {
		if count != 1 {
			t.Errorf("account %q fetched %d times", id, count)
		}
	}
}

// This fixture deliberately reproduces the upstream date-only parser. It
// never reads start_time/end_time, which official Sub2API ignores.
func statisticsNativeDateBounds(r *http.Request) (time.Time, time.Time, error) {
	q := r.URL.Query()
	location := time.UTC
	if candidate, err := time.LoadLocation(q.Get("timezone")); err == nil {
		location = candidate
	}
	start, err := time.ParseInLocation(time.DateOnly, q.Get("start_date"), location)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	end, err := time.ParseInLocation(time.DateOnly, q.Get("end_date"), location)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return start, end.AddDate(0, 0, 1), nil
}

func TestChannelStatisticsClosed24HoursUsesRealNativeDateBounds(t *testing.T) {
	for hour := 0; hour < 24; hour++ {
		t.Run(fmt.Sprintf("UTC-hour-%02d", hour), func(t *testing.T) {
			// Include a year boundary as well as every possible closing hour.
			until := time.Date(2027, 1, 1, hour, 0, 0, 0, time.UTC)
			since := until.Add(-24 * time.Hour)
			events := []struct {
				at     time.Time
				amount int
			}{{since.Add(-time.Nanosecond), 1000}, {since, 1}, {until.Add(-time.Nanosecond), 2}, {until, 2000}}
			var calls atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				start, end, err := statisticsNativeDateBounds(r)
				q := r.URL.Query()
				if err != nil || !start.Equal(since) || !end.Equal(until) || q.Get("nocache") != "true" || q.Get("start_date") != q.Get("end_date") || q.Has("start_time") || q.Has("end_time") {
					t.Errorf("native handler bounds start=%v end=%v err=%v query=%s", start, end, err, r.URL.RawQuery)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				total := 0
				for _, event := range events {
					if !event.at.Before(start) && event.at.Before(end) {
						total += event.amount
					}
				}
				fmt.Fprintf(w, `{"code":0,"data":{"total_actual_cost":%d,"total_cost":%d,"total_account_cost":%d}}`, total, total*2, total*4)
			}))
			defer server.Close()
			account := statisticsTestAccount(11)
			multiplier := .5
			account.RateMultiplier, account.RateSource = &multiplier, "fixture"
			service := NewService(nil, nil)
			usage, err := service.CollectChannelStatistics(context.Background(), statisticsTestInputs(server.URL, account), since, until)
			if err != nil || calls.Load() != 2 || usage.TotalUserCharge != 3 || usage.Channels[1].Cost != 3 || usage.Channels[1].UserCharge != 3 || !usage.Channels[1].Complete {
				t.Fatalf("closed window expanded beyond 24h: usage=%+v calls=%d err=%v", usage, calls.Load(), err)
			}
		})
	}
}

func TestChannelStatisticsDateQueryValidatesCalendarAndClosedWindows(t *testing.T) {
	until := time.Date(2026, 12, 2, 15, 2, 3, 0, time.UTC)
	invalid := []struct {
		name         string
		since, until time.Time
	}{
		{"missing end", time.Time{}, time.Time{}},
		{"reversed", until.Add(time.Hour), until},
		{"empty", until, until},
		{"rolling 24h not closed", until.Add(-24 * time.Hour), until},
		{"noncalendar start", until.Add(-27 * time.Hour), until},
		{"subsecond midnight", time.Date(2026, 12, 1, 0, 0, 0, 1, time.UTC), until},
	}
	service := NewService(nil, nil)
	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			usage, err := service.CollectChannelStatistics(context.Background(), ChannelStatisticsInputs{channels: []storage.Channel{{ID: 1}}}, test.since, test.until)
			if err == nil || usage.Channels[1].Complete {
				t.Fatalf("invalid interval accepted: %+v err=%v", usage, err)
			}
		})
	}
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 3, 7, 0, 0, 0, 0, location)
	end := time.Date(2026, 3, 9, 15, 0, 0, 0, location)
	query, err := channelStatisticsDateQuery(start, end)
	if err != nil || query.Get("timezone") != "America/New_York" {
		t.Fatalf("lost calendar DST zone: query=%v err=%v", query, err)
	}
	request := httptest.NewRequest(http.MethodGet, channelStatisticsUsageStatsURL("http://fixture", nil, query), nil)
	actualStart, actualEnd, err := statisticsNativeDateBounds(request)
	if err != nil || !actualStart.Equal(start) || !actualEnd.Equal(time.Date(2026, 3, 10, 0, 0, 0, 0, location)) {
		t.Fatalf("calendar DST dates = %v..%v err=%v", actualStart, actualEnd, err)
	}
	all, err := channelStatisticsDateQuery(time.Time{}, until)
	if err != nil || all.Get("start_date") != "1970-01-01" || all.Get("end_date") != "2026-12-02" || all.Get("nocache") != "true" {
		t.Fatalf("all-time native dates = %v err=%v", all, err)
	}
}

func TestChannelStatisticsStationAccountIsolationAndNoUsageCache(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		charge, accountCost := 10, 3
		if r.Header.Get("x-api-key") == "second-private-key" {
			charge, accountCost = 20, 8
		}
		fmt.Fprintf(w, `{"code":0,"data":{"total_actual_cost":%d,"total_cost":2,"total_account_cost":%d}}`, charge, accountCost)
	}))
	defer server.Close()
	inputs := statisticsTestInputs(server.URL, statisticsTestAccount(11))
	secondAccount := statisticsTestAccount(11)
	secondAccount.RelayStationID = 2
	inputs.stations = append(inputs.stations, channelStatisticsStation{id: 2, baseURL: server.URL, apiKey: "second-private-key", accounts: []storage.RelayAccount{secondAccount}})
	firstStation, secondStation, accountID := uint(1), uint(2), int64(11)
	inputs.rates = map[uint][]storage.RateSnapshot{1: {
		{ChannelID: 1, ModelName: "first", Ratio: .5, Source: storage.RateSnapshotSourceRelayAccount, RelayStationID: &firstStation, RelayAccountExternalID: &accountID},
		{ChannelID: 1, ModelName: "second", Ratio: 1.5, Source: storage.RateSnapshotSourceRelayAccount, RelayStationID: &secondStation, RelayAccountExternalID: &accountID},
	}}
	service := NewService(nil, nil)
	for i := 0; i < 2; i++ {
		usage, err := service.CollectChannelStatistics(context.Background(), inputs, time.Time{}, time.Date(2026, 12, 2, 1, 2, i, 0, time.UTC))
		if err != nil {
			t.Fatal(err)
		}
		got := usage.Channels[1]
		if !got.Complete || got.Cost != 4 || got.UserCharge != 30 || got.MatchedAccountCount != 2 || usage.TotalUserCharge != 30 {
			t.Fatalf("cross-station account IDs collided: %+v", usage)
		}
	}
	if calls.Load() != 8 {
		t.Fatalf("reused legacy usage cache: calls=%d", calls.Load())
	}
}

func TestChannelStatisticsRejectsIncompleteMoneyAndUpstreamFailures(t *testing.T) {
	tests := []struct {
		name, payload string
		status        int
	}{
		{"missing charge", `{"code":0,"data":{"total_cost":1,"total_account_cost":1}}`, 200},
		{"null charge", `{"code":0,"data":{"total_actual_cost":null,"total_cost":1,"total_account_cost":1}}`, 200},
		{"missing base", `{"code":0,"data":{"total_actual_cost":1,"total_account_cost":1}}`, 200},
		{"missing account cost", `{"code":0,"data":{"total_actual_cost":1,"total_cost":1}}`, 200},
		{"null account cost", `{"code":0,"data":{"total_actual_cost":1,"total_cost":1,"total_account_cost":null}}`, 200},
		{"negative", `{"code":0,"data":{"total_actual_cost":-1,"total_cost":1,"total_account_cost":1}}`, 200},
		{"string", `{"code":0,"data":{"total_actual_cost":"1","total_cost":1,"total_account_cost":1}}`, 200},
		{"infinity", `{"code":0,"data":{"total_actual_cost":1e999,"total_cost":1,"total_account_cost":1}}`, 200},
		{"nan", `{"code":0,"data":{"total_actual_cost":NaN,"total_cost":1,"total_account_cost":1}}`, 200},
		{"null data", `{"code":0,"data":null}`, 200},
		{"missing data", `{"code":0}`, 200},
		{"array data", `{"code":0,"data":[]}`, 200},
		{"envelope error", `{"code":1,"message":"http://private.fixture fixture-private-key","data":{}}`, 200},
		{"http failure", `http://private.fixture fixture-private-key`, 503},
		{"malformed", `{`, 200},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("account_id") == "" {
					io.WriteString(w, `{"code":0,"data":{"total_actual_cost":10}}`)
					return
				}
				w.WriteHeader(test.status)
				io.WriteString(w, test.payload)
			}))
			defer server.Close()
			service := NewService(nil, nil)
			usage, err := service.CollectChannelStatistics(context.Background(), statisticsTestInputs(server.URL, statisticsTestAccount(11)), time.Time{}, time.Now())
			if err == nil || usage.Channels[1].Complete {
				t.Fatalf("accepted incomplete candidate: usage=%+v err=%v", usage, err)
			}
			if strings.Contains(err.Error(), "fixture") || strings.Contains(err.Error(), server.URL) {
				t.Fatalf("leaked upstream data: %v", err)
			}
			if len(service.monitorPageSlots) != 0 {
				t.Fatal("HTTP slot leaked")
			}
		})
	}
}

func TestChannelStatisticsBodyLimitAndRedirect(t *testing.T) {
	for _, redirect := range []bool{false, true} {
		t.Run(fmt.Sprint("redirect=", redirect), func(t *testing.T) {
			var redirected atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirected" {
					redirected.Add(1)
					io.WriteString(w, `{"code":0,"data":{"total_actual_cost":1}}`)
					return
				}
				if redirect {
					http.Redirect(w, r, "/redirected", http.StatusFound)
					return
				}
				io.WriteString(w, `{"code":0,"data":{"total_actual_cost":1},"padding":"`)
				io.WriteString(w, strings.Repeat("x", maxRemoteJSONResponseBytes))
				io.WriteString(w, `"}`)
			}))
			defer server.Close()
			service := NewService(nil, nil)
			usage, err := service.CollectChannelStatistics(context.Background(), statisticsTestInputs(server.URL), time.Time{}, time.Now())
			if err == nil || usage.Channels[1].Complete || redirected.Load() != 0 || len(service.monitorPageSlots) != 0 {
				t.Fatalf("body/redirect accepted: %+v err=%v", usage, err)
			}
		})
	}
}

func TestChannelStatisticsRateLimitSharedCooldownWithoutRetryOrSlot(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	service := NewService(nil, nil)
	inputs := statisticsTestInputs(server.URL)
	// Admission adds a 90-second collection deadline when callers have none.
	// Keep this caller's earlier budget below the useful retry window so a
	// 60-second cooldown is reported without waiting or sending another request.
	initialCtx, cancelInitial := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelInitial()
	usage, err := service.CollectChannelStatistics(initialCtx, inputs, time.Time{}, time.Now())
	var limited *UpstreamRateLimitError
	if !errors.As(err, &limited) || !errors.Is(err, remoteHTTPStatusError(http.StatusTooManyRequests)) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || usage.Channels[1].Complete {
		t.Fatalf("429 cause not preserved: usage=%+v err=%v", usage, err)
	}
	if len(service.monitorPageSlots) != 0 {
		t.Fatal("429 response retained an HTTP slot")
	}
	remaining := service.monitorSourceCooldownRemaining(server.URL, "fixture-private-key")
	if requests.Load() != 1 || remaining < 50*time.Second {
		t.Fatalf("Retry-After not captured: requests=%d remaining=%v", requests.Load(), remaining)
	}
	// A preexisting monitor cooldown must affect this collector before gate
	// acquisition, even when every slot is already occupied by other work.
	for i := 0; i < monitorPageConcurrency; i++ {
		service.monitorPageSlots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started := time.Now()
	if _, err := service.CollectChannelStatistics(ctx, inputs, time.Time{}, time.Now()); err == nil {
		t.Fatal("cooldown accepted")
	}
	if time.Since(started) > 500*time.Millisecond || requests.Load() != 1 || len(service.monitorPageSlots) != monitorPageConcurrency {
		t.Fatal("cooldown waited for/acquired slot or retried upstream")
	}
	for i := 0; i < monitorPageConcurrency; i++ {
		<-service.monitorPageSlots
	}
	var page channelStatisticsRemote
	if err := service.getMonitorPageData(context.Background(), usageStatsURL(server.URL, nil, time.Time{}, time.Now()), "fixture-private-key", &page); err == nil || requests.Load() != 1 {
		t.Fatal("collector cooldown did not affect existing monitor path")
	}
}

func TestChannelStatisticsSharesGlobalGateAndJoinsOnCancel(t *testing.T) {
	var active, peak atomic.Int64
	entered := make(chan struct{}, 32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		defer active.Add(-1)
		entered <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	service := NewService(nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Existing monitor callers occupy four slots; the collector shares the
	// remaining two instead of allocating another six-request budget.
	var monitorWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		monitorWG.Add(1)
		go func() {
			defer monitorWG.Done()
			var page channelStatisticsRemote
			_ = service.getMonitorPageData(ctx, server.URL, "other-key", &page)
		}()
	}
	for i := 0; i < 4; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("monitor did not start")
		}
	}
	accounts := make([]storage.RelayAccount, 12)
	for i := range accounts {
		accounts[i] = statisticsTestAccount(int64(i + 1))
	}
	done := make(chan error, 1)
	go func() {
		_, err := service.CollectChannelStatistics(ctx, statisticsTestInputs(server.URL, accounts...), time.Time{}, time.Now())
		done <- err
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("collector did not start")
		}
	}
	if got := peak.Load(); got != monitorPageConcurrency {
		t.Fatalf("peak=%d want=%d", got, monitorPageConcurrency)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel error=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("collector left workers running")
	}
	monitorWG.Wait()
	if len(service.monitorPageSlots) != 0 || peak.Load() > monitorPageConcurrency {
		t.Fatalf("gate leak/overflow: slots=%d peak=%d", len(service.monitorPageSlots), peak.Load())
	}
}

func TestChannelStatisticsEmptyAndInvalidFiniteTotals(t *testing.T) {
	service := NewService(nil, nil)
	usage, err := service.CollectChannelStatistics(context.Background(), ChannelStatisticsInputs{channels: []storage.Channel{{ID: 1}}}, time.Time{}, time.Now())
	if err != nil || !usage.Channels[1].Complete || usage.TotalUserCharge != 0 {
		t.Fatalf("empty complete zero=%+v err=%v", usage, err)
	}
	if _, err := service.CollectChannelStatistics(context.Background(), ChannelStatisticsInputs{}, time.Time{}, time.Time{}); err == nil {
		t.Fatal("missing cutoff accepted")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"code":0,"data":{"total_actual_cost":1,"total_cost":1e308,"total_account_cost":1}}`)
	}))
	defer server.Close()
	account := statisticsTestAccount(11)
	multiplier := 1e308
	account.RateMultiplier, account.RateSource = &multiplier, "fixture"
	usage, err = service.CollectChannelStatistics(context.Background(), statisticsTestInputs(server.URL, account), time.Time{}, time.Now())
	if err == nil || usage.Channels[1].Complete {
		t.Fatalf("overflow published: %+v err=%v", usage, err)
	}
}

func TestChannelStatisticsScopeStableAndSensitive(t *testing.T) {
	multiplier, manual, channelID, stationID, accountID := 0.25, 0.75, uint(1), uint(1), int64(11)
	channels := []storage.Channel{{ID: 2, SiteURL: "https://other.fixture", MonitorEnabled: false}, {ID: 1, SiteURL: "https://channel.example.test", BalanceMode: storage.BalanceModeAuto, MonitorEnabled: true}}
	stations := []channelStatisticsStation{{id: 1, baseURL: "https://station.fixture", apiKey: "private-key", accounts: []storage.RelayAccount{{ExternalID: 12}, {ExternalID: 11, BaseURL: "https://channel.example.test", RateMultiplier: &multiplier, RateSource: "fixture"}}, overrides: []storage.RelayAccountCostOverride{{RelayAccountExternalID: 11, Mode: "channel_group", MonitorChannelID: &channelID, UpstreamGroup: "group", ManualMultiplier: &manual}}}}
	rates := map[uint][]storage.RateSnapshot{1: {{ChannelID: 1, ModelName: "group", Ratio: .25, Source: storage.RateSnapshotSourceRelayAccount, RelayStationID: &stationID, RelayAccountExternalID: &accountID}}}
	hash := func() string {
		t.Helper()
		got, err := channelStatisticsScopeHash(channels, stations, rates)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	first := hash()
	channels[0], channels[1] = channels[1], channels[0]
	stations[0].accounts[0], stations[0].accounts[1] = stations[0].accounts[1], stations[0].accounts[0]
	channels[0].Name, channels[0].PasswordCipher, channels[0].Username = "renamed", "unused-channel-credential", "unused-user"
	balance := 999.0
	channels[0].LastBalance, channels[0].UpdatedAt = &balance, time.Now()
	stations[0].accounts[0].SyncedAt = time.Now()
	stations[0].accounts[0].Name = "new account display name"
	list := rates[1]
	list[0].LastSeenAt, list[0].Description = time.Now(), "display"
	rates[1] = list
	if first != hash() {
		t.Fatal("dynamic fields/order invalidated scope")
	}
	changes := []func(){
		func() { stations[0].apiKey = "rotated-private-key" },
		func() { stations[0].baseURL += "/changed" },
		func() { stations[0].accounts[0].BaseURL += "/changed" },
		func() { stations[0].accounts[0].UserChargeExcluded = true },
		func() { multiplier = .5 },
		func() { stations[0].accounts[0].RateSource = "changed" },
		func() { stations[0].overrides[0].UpstreamGroup = "changed" },
		func() { manual = .9 },
		func() { list := rates[1]; list[0].Ratio = .9; rates[1] = list },
		func() { channels[0].MonitorEnabled = false },
	}
	previous := first
	for i, change := range changes {
		change()
		next := hash()
		if previous == next {
			t.Fatalf("stable accounting configuration change %d did not change scope", i)
		}
		previous = next
	}
	list = rates[1]
	list[0].Ratio = math.NaN()
	rates[1] = list
	if _, err := channelStatisticsScopeHash(channels, stations, rates); err == nil {
		t.Fatal("invalid numeric config accepted as empty hash")
	}
}

func TestChannelStatisticsPrepareLocalProjectionAndPrivateJSON(t *testing.T) {
	cipher, err := crypto.NewCipher("statistics-fixture-encryption-key")
	if err != nil {
		t.Fatal(err)
	}
	key, err := cipher.Encrypt("statistics-private-admin-key")
	if err != nil {
		t.Fatal(err)
	}
	check := func(ctx context.Context, query string, _ []driver.NamedValue) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("SQL lost caller context")
		}
		for _, forbidden := range []string{"SELECT *", "runtime_json", "latency", "monitor_snapshot", "synced_at"} {
			if strings.Contains(strings.ToLower(query), strings.ToLower(forbidden)) {
				t.Errorf("heavy projection: %s", query)
			}
		}
	}
	repo, _ := newDegradationRunSQL(t,
		degradationRunSQLStep{contains: `SELECT id, base_url, api_key_cipher, financial_source_key FROM "relay_stations"`, columns: []string{"id", "base_url", "api_key_cipher", "financial_source_key"}, rows: [][]driver.Value{{int64(1), "https://no-network.fixture", key, ""}}, check: check},
		degradationRunSQLStep{contains: `SELECT relay_station_id, external_id, base_url, user_charge_excluded, rate_multiplier, rate_source FROM "relay_accounts"`, columns: []string{"relay_station_id", "external_id", "base_url", "user_charge_excluded", "rate_multiplier", "rate_source"}, rows: [][]driver.Value{{int64(1), int64(11), "https://channel.example.test", true, .25, "fixture"}}, check: check},
		degradationRunSQLStep{contains: `SELECT relay_station_id, relay_account_external_id, mode, monitor_channel_id, upstream_group, manual_multiplier FROM "relay_account_cost_overrides"`, columns: []string{"relay_station_id", "relay_account_external_id", "mode", "monitor_channel_id", "upstream_group", "manual_multiplier"}, rows: [][]driver.Value{{int64(1), int64(11), "channel_group", int64(1), "group", .25}}, check: check},
	)
	service := NewService(repo, cipher)
	service.client.Transport = statisticsNoHTTPTransport{t}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	inputs, err := service.PrepareChannelStatistics(ctx, []storage.Channel{{ID: 1, SiteURL: "https://channel.example.test", MonitorEnabled: false}})
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs.ScopeHash) != 64 || len(inputs.stations) != 1 || len(inputs.stations[0].accounts) != 1 || inputs.stations[0].apiKey != "statistics-private-admin-key" || inputs.channels[0].MonitorEnabled {
		t.Fatalf("bad private input projection: scope=%s", inputs.ScopeHash)
	}
	payload, err := json.Marshal(inputs)
	if err != nil {
		t.Fatal(err)
	}
	if string(payload) != `{"scope_hash":"`+inputs.ScopeHash+`"}` {
		t.Fatalf("input escaped into JSON: %s", payload)
	}
	payload, err = json.Marshal(storage.ChannelStatisticsStationInput{ID: 1, APIKeyCipher: key, BaseURL: "https://private.fixture"})
	if err != nil || string(payload) != "{}" {
		t.Fatal("private storage projection escaped JSON")
	}
}

type statisticsNoHTTPTransport struct{ t *testing.T }

func (transport statisticsNoHTTPTransport) RoundTrip(*http.Request) (*http.Response, error) {
	transport.t.Error("Prepare contacted upstream")
	return nil, errors.New("unexpected HTTP")
}
