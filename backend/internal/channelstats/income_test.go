package channelstats

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestAmountsWithIncomeUsesPaidCurrencyAndClampsPerChannel(t *testing.T) {
	for _, tc := range []struct {
		name                                                   string
		mode                                                   storage.BalanceMode
		multiplier, balanceCost, relayCost, income, gross, net float64
	}{
		{"cleared balance after refund", storage.BalanceModeAuto, 1, 100, 999, 80, 100, 20},
		{"income is not multiplied twice", storage.BalanceModeAuto, 0.1, 1000, 999, 80, 100, 20},
		{"full refund", storage.BalanceModeAuto, 0.25, 400, 999, 100, 100, 0},
		{"excess refund", storage.BalanceModeAuto, 1, 100, 999, 150, 100, 0},
		{"no linked income", storage.BalanceModeAuto, 1, 100, 999, 0, 100, 100},
		{"manual retains relay cost basis", storage.BalanceModeManual, 0.1, 999, 1000, 80, 100, 20},
		{"legacy multiplier", storage.BalanceModeAuto, 0, 100, 999, 80, 100, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			balance := float64(0)
			ch := storage.Channel{ID: 1, BalanceMode: tc.mode, RechargeMultiplier: tc.multiplier, LastBalance: &balance}
			got := AmountsWithIncome(ch, relay.ChannelUsageTotal{Cost: tc.relayCost, UserCharge: 30, Complete: true, MatchedAccountCount: 1}, tc.balanceCost, 500, tc.income)
			if got.ConsumptionAmount != tc.net || got.GrossConsumptionAmount != tc.gross || got.LinkedIncomeAmount != tc.income || got.CumulativeRechargeAmount != 500 || got.CurrentBalance != 0 || got.UserChargeAmount != 30 {
				t.Fatalf("amounts=%+v", got)
			}
			profit, complete := got.Profit()
			if !complete || profit != 30-tc.net {
				t.Fatalf("profit=%v complete=%v", profit, complete)
			}
		})
	}
	for _, invalid := range []float64{-1, math.NaN(), math.Inf(1)} {
		metric := AmountsWithIncome(storage.Channel{ID: 1}, relay.ChannelUsageTotal{UserCharge: 1, Complete: true, MatchedAccountCount: 1}, 100, 0, invalid)
		if _, ok := metric.Profit(); ok {
			t.Fatalf("invalid linked income %v qualified for profit: %+v", invalid, metric)
		}
	}
	metric := AmountsWithIncome(storage.Channel{}, relay.ChannelUsageTotal{}, -1, 0, 100)
	if !math.IsNaN(metric.ConsumptionAmount) && metric.ConsumptionAmount >= 0 {
		t.Fatal("an income offset hid a corrupt negative original cost")
	}
}

type incomeStatisticsSource struct {
	*statisticsFixture
	incomeMu     sync.Mutex
	income       map[uint]float64
	err          error
	since, until time.Time
}

func (f *incomeStatisticsSource) ChannelIncomeTotalsAt(ctx context.Context, since, until time.Time) (map[uint]float64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.incomeMu.Lock()
	defer f.incomeMu.Unlock()
	f.since, f.until = since, until
	return cloneStatisticsAmounts(f.income), f.err
}
func (f *incomeStatisticsSource) setIncome(amount float64) {
	f.incomeMu.Lock()
	defer f.incomeMu.Unlock()
	f.income = map[uint]float64{1: amount}
}
func (f *incomeStatisticsSource) service(store SnapshotStore) *Service {
	svc := New(f.statisticsFixture, f.statisticsFixture, f, f.statisticsFixture, nil, nil)
	svc.now = f.clock
	svc.EnableSnapshots(store)
	return svc
}

func TestIncomeStatisticsSnapshotPerChannelTotalsAndFixedRanges(t *testing.T) {
	for _, rangeName := range []string{"today", "yesterday", "24h", "7d", "30d", "all"} {
		t.Run(rangeName, func(t *testing.T) {
			base := newStatisticsFixture()
			base.channels = append(base.channels, storage.Channel{ID: 2, RechargeMultiplier: 1, BalanceMode: storage.BalanceModeAuto})
			base.consumption = map[uint]float64{1: 200, 2: 40}
			base.usage.Channels[2] = relay.ChannelUsageTotal{UserCharge: 3, Complete: true, MatchedAccountCount: 1}
			f := &incomeStatisticsSource{statisticsFixture: base, income: map[uint]float64{1: 150, 999: 10000}}
			svc := f.service(nil)
			defer svc.StopStatisticsBackgroundWork()
			inputs, err := svc.prepareStatistics(context.Background(), rangeName)
			if err != nil {
				t.Fatal(err)
			}
			view, err := svc.collectStatistics(context.Background(), inputs)
			if err != nil {
				t.Fatal(err)
			}
			if view.AccountingVersion != statisticsAccountingVersion || view.Metrics[0].ConsumptionAmount != 0 || view.Metrics[1].ConsumptionAmount != 40 || view.Summary.ConsumptionAmount != 40 || view.Summary.GrossConsumptionAmount != 140 || view.Summary.LinkedIncomeAmount != 150 || view.Summary.UserChargeAmount != 17 || view.Summary.CumulativeRechargeAmount != 30 {
				t.Fatalf("view=%+v", view)
			}
			f.incomeMu.Lock()
			gotSince, gotUntil := f.since, f.until
			f.incomeMu.Unlock()
			if !gotSince.Equal(inputs.since) || !gotUntil.Equal(localStatisticsCutoff(inputs.since, inputs.until, rangeName)) {
				t.Fatalf("range=%v..%v", gotSince, gotUntil)
			}
			if _, present := inputs.linkedIncome[999]; present {
				t.Fatal("unrelated channel affected accounting scope")
			}
		})
	}
}

func TestIncomeStatisticsEditsRebindsAndDeletesInvalidateFreshScope(t *testing.T) {
	f := &incomeStatisticsSource{statisticsFixture: newStatisticsFixture(), income: map[uint]float64{1: 2}}
	store := &memoryStatisticsStore{}
	svc := f.service(store)
	defer svc.StopStatisticsBackgroundWork()
	readStatistics(t, svc, "all")
	awaitStatisticsIdle(t, svc)
	old := readStatistics(t, svc, "all")
	if old.Summary.ConsumptionAmount != 3 {
		t.Fatalf("old=%+v", old)
	}
	for _, amount := range []float64{4, 0, 1} {
		f.setIncome(amount)
		f.advance(time.Second)
		inputs, err := svc.prepareStatistics(context.Background(), "all")
		if err != nil {
			t.Fatal(err)
		}
		if old.ConfigurationKey == statisticsConfigurationKey(inputs.scope) {
			t.Fatal("changed ledger reused the prior fresh scope")
		}
		readStatistics(t, svc, "all")
		awaitStatisticsIdle(t, svc)
		view := readStatistics(t, svc, "all")
		if view.Stale || view.Summary.ConsumptionAmount != 5-amount || view.Summary.LinkedIncomeAmount != amount || !view.UpdatedAt.After(*old.UpdatedAt) {
			t.Fatalf("after edit=%+v", view)
		}
		old = view
	}
}

func TestIncomeStatisticsLoadFailurePreservesCapturedAmountsAndTime(t *testing.T) {
	f := &incomeStatisticsSource{statisticsFixture: newStatisticsFixture(), income: map[uint]float64{1: 2}}
	svc := f.service(&memoryStatisticsStore{})
	defer svc.StopStatisticsBackgroundWork()
	readStatistics(t, svc, "today")
	awaitStatisticsIdle(t, svc)
	old := readStatistics(t, svc, "today")
	f.incomeMu.Lock()
	f.err = errors.New("isolated income query failed")
	f.incomeMu.Unlock()
	f.advance(time.Minute)
	view := readStatistics(t, svc, "today")
	if !view.Stale || !view.UpdatedAt.Equal(*old.UpdatedAt) || !reflect.DeepEqual(view.Summary, old.Summary) {
		t.Fatalf("failure replaced original capture: %+v", view)
	}
}

func TestIncomeStatisticsEditDuringCollectionCannotPublishOrAlert(t *testing.T) {
	for _, alert := range []bool{false, true} {
		t.Run(map[bool]string{false: "snapshot", true: "alert"}[alert], func(t *testing.T) {
			f := &incomeStatisticsSource{statisticsFixture: newStatisticsFixture(), income: map[uint]float64{1: 2}}
			gate := make(chan struct{})
			f.gate = gate
			store := &memoryStatisticsStore{}
			svc := f.service(store)
			defer svc.StopStatisticsBackgroundWork()
			events := []string{}
			dispatcher := &snapshotAlertDispatcher{events: &events}
			svc.dispatcher = dispatcher
			result := make(chan error, 1)
			if alert {
				go func() { _, err := svc.CheckProfitAlerts(context.Background(), "today"); result <- err }()
			} else {
				readStatistics(t, svc, "today")
			}
			awaitStatistics(t, svc, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.calls == 1 })
			f.setIncome(4)
			close(gate)
			if alert {
				err := <-result
				if err == nil || !strings.Contains(err.Error(), "configuration changed") {
					t.Fatalf("alert err=%v", err)
				}
				if len(dispatcher.messages) != 0 {
					t.Fatal("ledger changed but stale loss was dispatched")
				}
			} else {
				awaitStatisticsIdle(t, svc)
				store.mu.Lock()
				saves := store.saves
				store.mu.Unlock()
				if saves != 0 {
					t.Fatal("ledger changed but stale accounting was persisted")
				}
			}
		})
	}
}

func TestIncomeStatisticsProfitUsesAdjustedConsumptionAndFreshLedger(t *testing.T) {
	for _, amount := range []float64{0, 9} {
		base := newStatisticsFixture()
		base.consumption[1] = 40 // Gross CNY 20, user charge CNY 12.
		f := &incomeStatisticsSource{statisticsFixture: base, income: map[uint]float64{1: amount}}
		svc := f.service(nil)
		defer svc.StopStatisticsBackgroundWork()
		events := []string{}
		dispatcher := &snapshotAlertDispatcher{events: &events}
		svc.dispatcher = dispatcher
		check, err := svc.CheckProfitAlerts(context.Background(), "today")
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if amount == 0 {
			want = 1
		}
		if check.CheckedCount != 1 || check.NegativeCount != want || len(dispatcher.messages) != want {
			t.Fatalf("income=%v check=%+v", amount, check)
		}
	}
}

func TestIncomeStatisticsSnapshotValidationRejectsForgedOffsets(t *testing.T) {
	f := &incomeStatisticsSource{statisticsFixture: newStatisticsFixture(), income: map[uint]float64{1: 2}}
	svc := f.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	inputs, _ := svc.prepareStatistics(context.Background(), "today")
	original, err := svc.collectStatistics(context.Background(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []string{"net", "gross", "income", "summary gross", "summary income", "version"} {
		t.Run(mutation, func(t *testing.T) {
			view := cloneStatistics(original)
			switch mutation {
			case "net":
				view.Metrics[0].ConsumptionAmount++
			case "gross":
				view.Metrics[0].GrossConsumptionAmount++
			case "income":
				view.Metrics[0].LinkedIncomeAmount++
			case "summary gross":
				view.Summary.GrossConsumptionAmount++
			case "summary income":
				view.Summary.LinkedIncomeAmount++
			case "version":
				view.AccountingVersion = 999
			}
			if validStatisticsSnapshot(view, inputs, f.clock()) {
				t.Fatal("forged accounting accepted")
			}
		})
	}
	legacy := cloneStatistics(original)
	legacy.AccountingVersion = 0
	legacy.Metrics[0].ConsumptionAmount = legacy.Metrics[0].GrossConsumptionAmount
	legacy.Metrics[0].GrossConsumptionAmount, legacy.Metrics[0].LinkedIncomeAmount = 0, 0
	legacy.Summary.ConsumptionAmount = legacy.Metrics[0].ConsumptionAmount
	legacy.Summary.GrossConsumptionAmount, legacy.Summary.LinkedIncomeAmount = 0, 0
	body, _ := json.Marshal(legacy)
	row := &storage.ChannelStatisticsSnapshot{RangeKey: "today", ScopeHash: inputs.scope, SnapshotVersion: 1, SnapshotAt: *legacy.UpdatedAt, SnapshotJSON: string(body)}
	if _, ok := decodeStatisticsPreviousCapture(row, inputs, f.clock()); !ok {
		t.Fatal("valid legacy original capture was discarded instead of remaining historical display")
	}
}
