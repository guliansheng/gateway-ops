package channelstats

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/notify"
	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

type fixture struct {
	channels                   []storage.Channel
	consumption                map[uint]float64
	usage                      map[uint]relay.ChannelUsageTotal
	err                        error
	messages                   []notify.Message
	dispatchErr                error
	usageCalls, monitoredCalls int
	since                      time.Time
	rangeName                  string
}

func (f *fixture) List() ([]storage.Channel, error) { return f.channels, f.err }
func (f *fixture) ChannelConsumptionTotals(since time.Time) (map[uint]float64, error) {
	f.since = since
	return f.consumption, f.err
}
func (f *fixture) ChannelRechargeTotals() (map[uint]float64, error) {
	return map[uint]float64{1: 17}, f.err
}
func (f *fixture) ChannelUsageTotals(_ context.Context, channels []storage.Channel, rangeName string, since time.Time) (map[uint]relay.ChannelUsageTotal, error) {
	f.usageCalls++
	f.rangeName = rangeName
	return f.usage, f.err
}
func (f *fixture) MonitoredChannelUsageTotals(_ context.Context, channels []storage.Channel, rangeName string, since time.Time) (map[uint]relay.ChannelUsageTotal, error) {
	f.monitoredCalls++
	f.rangeName = rangeName
	if len(channels) != len(f.channels) {
		panic("paused channels removed before attribution")
	}
	return f.usage, f.err
}
func (f *fixture) Dispatch(_ context.Context, msg notify.Message) error {
	f.messages = append(f.messages, msg)
	return f.dispatchErr
}
func (f *fixture) service() *Service { return New(f, f, f, f, f, nil) }

func TestProfitAlertsKnownPositiveZeroNegativeAndMultipliers(t *testing.T) {
	for _, tc := range []struct {
		name                                          string
		mode                                          storage.BalanceMode
		multiplier, balanceCost, accountCost, revenue float64
		negative                                      bool
		wantCost                                      float64
	}{
		{"positive", storage.BalanceModeAuto, 1, 10, 999, 11, false, 10},
		{"zero", storage.BalanceModeAuto, 1, 10, 999, 10, false, 10},
		{"negative", storage.BalanceModeAuto, 1, 10, 999, 9, true, 10},
		{"rounding residue", storage.BalanceModeAuto, 1, 10, 999, 10 - 5e-10, false, 10},
		{"automatic converted", storage.BalanceModeAuto, 0.1, 30, 999, 2, true, 3},
		{"manual uses relay cost", storage.BalanceModeManual, 0.1, 999, 20, 1, true, 2},
		{"legacy zero multiplier", storage.BalanceModeAuto, 0, 3, 999, 2, true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fixture{channels: []storage.Channel{{ID: 1, Name: "渠道", MonitorEnabled: true, BalanceMode: tc.mode, RechargeMultiplier: tc.multiplier}}, consumption: map[uint]float64{1: tc.balanceCost}, usage: map[uint]relay.ChannelUsageTotal{1: {Cost: tc.accountCost, UserCharge: tc.revenue, MatchedAccountCount: 2, Complete: true}}}
			got, err := f.service().CheckProfitAlerts(context.Background(), "7d")
			wantNeg := 0
			if tc.negative {
				wantNeg = 1
			}
			if err != nil || got.CheckedCount != 1 || got.NegativeCount != wantNeg || got.SkippedCount != 0 || len(f.messages) != wantNeg || f.monitoredCalls != 1 || f.usageCalls != 0 {
				t.Fatalf("got=%+v err=%v messages=%v", got, err, f.messages)
			}
			if tc.negative {
				msg := f.messages[0]
				if msg.Event != storage.EventChannelProfitNegative || msg.ChannelID != 1 || msg.Extra["consumption_amount"] != tc.wantCost || !strings.Contains(msg.Body, "统计完整") {
					t.Fatalf("message=%+v", msg)
				}
			}
		})
	}
}

func TestProfitAlertsSkipPartialUnlinkedInvalidAndPaused(t *testing.T) {
	valid := relay.ChannelUsageTotal{Cost: 10, UserCharge: 1, MatchedAccountCount: 1, Complete: true}
	for _, tc := range []struct {
		name               string
		usage              relay.ChannelUsageTotal
		amount, multiplier float64
		paused             bool
	}{
		{"partial", relay.ChannelUsageTotal{UserCharge: 1, MatchedAccountCount: 2}, 10, 1, false},
		{"unlinked", relay.ChannelUsageTotal{Complete: true}, 10, 1, false},
		{"negative revenue", relay.ChannelUsageTotal{UserCharge: -1, MatchedAccountCount: 1, Complete: true}, 10, 1, false},
		{"nan revenue", relay.ChannelUsageTotal{UserCharge: math.NaN(), MatchedAccountCount: 1, Complete: true}, 10, 1, false},
		{"infinite revenue", relay.ChannelUsageTotal{UserCharge: math.Inf(1), MatchedAccountCount: 1, Complete: true}, 10, 1, false},
		{"negative cost", valid, -1, 1, false},
		{"infinite cost", valid, math.Inf(1), 1, false},
		{"negative multiplier", valid, 10, -1, false},
		{"nan multiplier", valid, 10, math.NaN(), false},
		{"infinite multiplier", valid, 10, math.Inf(1), false},
		{"paused", valid, 10, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fixture{channels: []storage.Channel{{ID: 1, MonitorEnabled: !tc.paused, RechargeMultiplier: tc.multiplier}}, consumption: map[uint]float64{1: tc.amount}, usage: map[uint]relay.ChannelUsageTotal{1: tc.usage}}
			got, err := f.service().CheckProfitAlerts(context.Background(), "today")
			wantSkip := 1
			if tc.paused {
				wantSkip = 0
			}
			if err != nil || got.CheckedCount != 0 || got.NegativeCount != 0 || got.SkippedCount != wantSkip || len(f.messages) != 0 {
				t.Fatalf("got=%+v err=%v messages=%v", got, err, f.messages)
			}
			if tc.paused && f.monitoredCalls != 0 {
				t.Fatal("all-paused scan fetched usage")
			}
		})
	}
}

func TestProfitAlertFailuresAreNotSuccessfulDelivery(t *testing.T) {
	f := &fixture{channels: []storage.Channel{{ID: 1, MonitorEnabled: true}}, consumption: map[uint]float64{1: 10}, usage: map[uint]relay.ChannelUsageTotal{1: {UserCharge: 1, MatchedAccountCount: 1, Complete: true}}, dispatchErr: errors.New("offline send failure")}
	got, err := f.service().CheckProfitAlerts(context.Background(), "today")
	if err != nil || got.NegativeCount != 1 || got.DispatchErrorCount != 1 {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	f.err = errors.New("source failure")
	if _, err := f.service().CheckProfitAlerts(context.Background(), "today"); err == nil {
		t.Fatal("source failure hidden")
	}
	if _, err := f.service().CheckProfitAlerts(context.Background(), "invalid"); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("invalid range=%v", err)
	}
}

func TestMetricsRemainReadOnlyAndIncludePausedChannels(t *testing.T) {
	f := &fixture{channels: []storage.Channel{{ID: 1, MonitorEnabled: false, RechargeMultiplier: 0.1}}, consumption: map[uint]float64{1: 30}, usage: map[uint]relay.ChannelUsageTotal{1: {UserCharge: 1, MatchedAccountCount: 1, Complete: true}}}
	metrics, err := f.service().Metrics(context.Background(), "today")
	if err != nil || len(metrics) != 1 || metrics[0].ConsumptionAmount != 3 || metrics[0].CumulativeRechargeAmount != 17 || len(f.messages) != 0 || f.usageCalls != 1 || f.monitoredCalls != 0 {
		t.Fatalf("metrics=%+v err=%v", metrics, err)
	}
}

func TestProfitAlertTinyLossIsNotFormattedAsNegativeZero(t *testing.T) {
	for _, tc := range []struct {
		profit float64
		want   string
	}{
		{-1.1e-9, "渠道收益：-0.000000001"},
		{-4e-7, "渠道收益：-0.000000400"},
		{-0.5, "渠道收益：-0.500000"},
	} {
		message := profitMessage(storage.Channel{ID: 1}, Metric{UserChargeComplete: true, MatchedAccountCount: 1}, tc.profit, "today", time.Now(), time.Now())
		if !strings.Contains(message.Body, tc.want+"\n") {
			t.Fatalf("profit=%g body=%s", tc.profit, message.Body)
		}
	}
}

func TestRangeRulesUseCalendarDaysInExistingLocalTimezone(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	now := time.Date(2026, 11, 24, 12, 34, 56, 0, loc)
	start := time.Date(2026, 11, 24, 0, 0, 0, 0, loc)
	for _, tc := range []struct {
		raw  string
		want time.Time
	}{
		{"today", start}, {"yesterday", start.AddDate(0, 0, -1)}, {"24h", now.Add(-24 * time.Hour)}, {"7d", start.AddDate(0, 0, -6)}, {"30d", start.AddDate(0, 0, -29)}, {"all", time.Time{}},
	} {
		got, name := SinceAt(now, tc.raw)
		if !got.Equal(tc.want) || name != tc.raw {
			t.Fatalf("%s: %v %s", tc.raw, got, name)
		}
	}
	f := &fixture{channels: []storage.Channel{{ID: 1, MonitorEnabled: true}}, usage: map[uint]relay.ChannelUsageTotal{}}
	svc := f.service()
	svc.now = func() time.Time { return now }
	_, _ = svc.CheckProfitAlerts(context.Background(), "today")
	if !f.since.Equal(start) {
		t.Fatalf("scheduler/API since=%v", f.since)
	}
}
