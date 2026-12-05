// Package channelstats shares channel amount conversion and profit checks
// between read-only metrics, the authenticated check endpoint, and the scheduler.
package channelstats

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/guliansheng/gateway-ops/internal/notify"
	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

var ErrInvalidRange = errors.New("range must be one of today, yesterday, 24h, 7d, 30d, all")

const ProfitEpsilon = 1e-9

// SinceAt retains the dashboard's calendar-day and process-local timezone rules.
// Unknown GET ranges continue to default to today; mutation callers must validate.
func SinceAt(now time.Time, raw string) (time.Time, string) {
	since, _, name := BoundsAt(now, raw)
	return since, name
}

// BoundsAt returns a start-inclusive range and its optional exclusive end.
// Yesterday is the preceding local calendar day, including 23/25-hour DST days.
// Other ranges retain their existing open-ended or sliding-window semantics.
func BoundsAt(now time.Time, raw string) (since, until time.Time, name string) {
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	switch raw {
	case "all":
		return time.Time{}, time.Time{}, "all"
	case "yesterday":
		return start.AddDate(0, 0, -1), start, "yesterday"
	case "24h":
		return now.Add(-24 * time.Hour), time.Time{}, "24h"
	case "7d":
		return start.AddDate(0, 0, -6), time.Time{}, "7d"
	case "30d":
		return start.AddDate(0, 0, -29), time.Time{}, "30d"
	default:
		return start, time.Time{}, "today"
	}
}

func ValidRange(raw string) bool {
	switch raw {
	case "today", "yesterday", "24h", "7d", "30d", "all":
		return true
	default:
		return false
	}
}

type Metric struct {
	ChannelID                uint    `json:"channel_id"`
	ConsumptionAmount        float64 `json:"consumption_amount"`
	GrossConsumptionAmount   float64 `json:"gross_consumption_amount"`
	LinkedIncomeAmount       float64 `json:"linked_income_amount"`
	CumulativeRechargeAmount float64 `json:"cumulative_recharge_amount"`
	UserChargeAmount         float64 `json:"user_charge_amount"`
	MatchedAccountCount      int     `json:"matched_account_count"`
	UserChargeComplete       bool    `json:"user_charge_complete"`
	CurrentBalance           float64 `json:"current_balance"`
}

// Amounts retains the unadjusted conversion for callers without an income ledger.
func Amounts(item storage.Channel, interval relay.ChannelUsageTotal, balanceConsumption, recharge float64) Metric {
	return AmountsWithIncome(item, interval, balanceConsumption, recharge, 0)
}

// AmountsWithIncome converts upstream consumption once, then deducts explicitly
// linked ledger income in paid currency. A refund never increases a balance or
// makes another channel's consumption negative. Manual channels retain their
// attributed relay-cost basis rather than treating a manually cleared balance as usage.
func AmountsWithIncome(item storage.Channel, interval relay.ChannelUsageTotal, balanceConsumption, recharge, linkedIncome float64) Metric {
	currentBalance := float64(0)
	if balance := item.CurrentBalanceAmount(); balance != nil {
		currentBalance = *balance
	}
	if item.BalanceMode == storage.BalanceModeManual {
		balanceConsumption = interval.Cost
	}
	gross := item.ActualAmount(balanceConsumption)
	net := gross
	if !validAmount(linkedIncome) {
		// Do not turn corrupt input into an apparently valid profit or alert.
		net = math.NaN()
	} else if validAmount(gross) {
		net = math.Max(0, gross-linkedIncome)
	}
	return Metric{
		ChannelID: item.ID, ConsumptionAmount: net, GrossConsumptionAmount: gross, LinkedIncomeAmount: linkedIncome, CumulativeRechargeAmount: recharge,
		UserChargeAmount: interval.UserCharge, MatchedAccountCount: interval.MatchedAccountCount,
		UserChargeComplete: interval.Complete, CurrentBalance: currentBalance,
	}
}

// Profit is known only for complete, associated, nonnegative finite amounts.
func (m Metric) Profit() (float64, bool) {
	if !m.UserChargeComplete || m.MatchedAccountCount <= 0 || !validAmount(m.UserChargeAmount) || !validAmount(m.ConsumptionAmount) {
		return 0, false
	}
	return m.UserChargeAmount - m.ConsumptionAmount, true
}

func validAmount(value float64) bool {
	return value >= 0 && !math.IsNaN(value) && !math.IsInf(value, 0)
}

type ChannelSource interface {
	List() ([]storage.Channel, error)
}

type ConsumptionSource interface {
	ChannelConsumptionTotals(since time.Time) (map[uint]float64, error)
}

func (s *Service) consumptionTotals(ctx context.Context, since time.Time, rangeName string) (map[uint]float64, error) {
	if rangeName == "yesterday" {
		bounded, ok := s.consumption.(interface {
			ChannelConsumptionTotalsAt(context.Context, time.Time, time.Time) (map[uint]float64, error)
		})
		if !ok {
			return nil, errors.New("bounded channel consumption source is unavailable")
		}
		// The balance ledger source has an inclusive closing timestamp.
		return bounded.ChannelConsumptionTotalsAt(ctx, since, since.AddDate(0, 0, 1).Add(-time.Nanosecond))
	}
	return s.consumption.ChannelConsumptionTotals(since)
}

type RechargeSource interface {
	ChannelRechargeTotals() (map[uint]float64, error)
}

type UsageSource interface {
	ChannelUsageTotals(context.Context, []storage.Channel, string, time.Time) (map[uint]relay.ChannelUsageTotal, error)
	MonitoredChannelUsageTotals(context.Context, []storage.Channel, string, time.Time) (map[uint]relay.ChannelUsageTotal, error)
}

type Dispatcher interface {
	Dispatch(context.Context, notify.Message) error
}

type Service struct {
	channels    ChannelSource
	consumption ConsumptionSource
	recharges   RechargeSource
	usage       UsageSource
	dispatcher  Dispatcher
	log         *slog.Logger
	now         func() time.Time
	snapshots   *statisticsState
}

func New(channels ChannelSource, consumption ConsumptionSource, recharges RechargeSource, usage UsageSource, dispatcher Dispatcher, log *slog.Logger) *Service {
	return &Service{channels: channels, consumption: consumption, recharges: recharges, usage: usage, dispatcher: dispatcher, log: log, now: time.Now}
}

func (s *Service) Metrics(ctx context.Context, rawRange string) ([]Metric, error) {
	if s.SnapshotsEnabled() {
		view, err := s.Snapshot(ctx, rawRange)
		return view.Metrics, err
	}
	since, rangeName := SinceAt(s.now(), rawRange)
	channels, err := s.channels.List()
	if err != nil {
		return nil, err
	}
	var recharges map[uint]float64
	if rangeName == "yesterday" {
		bounded, ok := s.recharges.(interface {
			ChannelRechargeTotalsAt(context.Context, time.Time) (map[uint]float64, error)
		})
		if !ok {
			return nil, errors.New("bounded channel recharge source is unavailable")
		}
		recharges, err = bounded.ChannelRechargeTotalsAt(ctx, since.AddDate(0, 0, 1).Add(-time.Nanosecond))
	} else {
		recharges, err = s.recharges.ChannelRechargeTotals()
	}
	if err != nil {
		return nil, err
	}
	consumption, err := s.consumptionTotals(ctx, since, rangeName)
	if err != nil {
		return nil, err
	}
	incomes, err := s.incomeTotals(ctx, channels, since, localStatisticsCutoff(since, s.now(), rangeName))
	if err != nil {
		return nil, err
	}
	usage, err := s.usage.ChannelUsageTotals(ctx, channels, rangeName, since)
	if err != nil {
		return nil, err
	}
	result := make([]Metric, 0, len(channels))
	for _, item := range channels {
		result = append(result, AmountsWithIncome(item, usage[item.ID], consumption[item.ID], recharges[item.ID], incomes[item.ID]))
	}
	return result, nil
}

// ProfitAlertCheck reports detection, not successful delivery. The dispatcher
// can suppress a negative channel because of subscriptions or persistent cooldown.
type ProfitAlertCheck struct {
	Range              string `json:"range"`
	CheckedCount       int    `json:"checked_count"`
	NegativeCount      int    `json:"negative_count"`
	SkippedCount       int    `json:"skipped_count"`
	DispatchErrorCount int    `json:"dispatch_error_count"`
}

func (s *Service) CheckProfitAlerts(ctx context.Context, rawRange string) (ProfitAlertCheck, error) {
	result := ProfitAlertCheck{Range: rawRange}
	if !ValidRange(rawRange) {
		return result, ErrInvalidRange
	}
	if s.dispatcher == nil {
		return result, errors.New("channel profit notifications are unavailable")
	}
	if s.SnapshotsEnabled() {
		return s.checkStatisticsProfitAlerts(ctx, rawRange)
	}
	now := s.now()
	since, rangeName := SinceAt(now, rawRange)
	channels, err := s.channels.List()
	if err != nil {
		return result, err
	}
	enabled := false
	for _, item := range channels {
		enabled = enabled || item.MonitorEnabled
	}
	if !enabled {
		return result, nil
	}
	consumption, err := s.consumptionTotals(ctx, since, rangeName)
	if err != nil {
		return result, err
	}
	incomes, err := s.incomeTotals(ctx, channels, since, localStatisticsCutoff(since, now, rangeName))
	if err != nil {
		return result, err
	}
	// Preserve the full channel set for account attribution, but do not fetch
	// usage for paused channels. Removing paused channels before attribution
	// could turn an ambiguous URL into an incorrect match on an enabled channel.
	usage, err := s.usage.MonitoredChannelUsageTotals(ctx, channels, rangeName, since)
	if err != nil {
		return result, err
	}
	metrics := make([]Metric, 0, len(channels))
	for _, item := range channels {
		metrics = append(metrics, AmountsWithIncome(item, usage[item.ID], consumption[item.ID], 0, incomes[item.ID]))
	}
	until := now
	if rangeName == "yesterday" {
		until = since.AddDate(0, 0, 1)
	}
	return s.dispatchProfitAlerts(ctx, channels, metrics, rangeName, since, until)
}

// Notification checks never use a restored or previously completed projection.
// Recheck its configuration after collection so an edit or interval rollover
// cannot dispatch a message for a superseded attribution/window.
func (s *Service) checkStatisticsProfitAlerts(ctx context.Context, rawRange string) (ProfitAlertCheck, error) {
	result := ProfitAlertCheck{Range: rawRange}
	inputs, err := s.prepareStatistics(ctx, rawRange)
	if err != nil {
		return result, err
	}
	enabled := false
	for _, item := range inputs.channels {
		enabled = enabled || item.MonitorEnabled
	}
	if !enabled {
		return result, nil
	}
	view, err := s.collectStatistics(ctx, inputs)
	if err != nil {
		return result, err
	}
	current, err := s.prepareStatistics(ctx, rawRange)
	if err != nil {
		return result, err
	}
	if current.key != inputs.key {
		return result, errors.New("channel statistics configuration changed")
	}
	return s.dispatchProfitAlerts(ctx, inputs.channels, view.Metrics, inputs.rangeName, inputs.since, inputs.until)
}

func (s *Service) dispatchProfitAlerts(ctx context.Context, channels []storage.Channel, metrics []Metric, rangeName string, since, until time.Time) (ProfitAlertCheck, error) {
	result := ProfitAlertCheck{Range: rangeName}
	for i, item := range channels {
		if !item.MonitorEnabled {
			continue
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		metric := metrics[i]
		profit, complete := metric.Profit()
		// Zero retains the legacy default multiplier of 1; corrupted negative
		// or non-finite multipliers must not silently produce a loss alert.
		if !complete || !validAmount(item.RechargeMultiplier) {
			result.SkippedCount++
			continue
		}
		result.CheckedCount++
		if profit >= -ProfitEpsilon {
			continue
		}
		result.NegativeCount++
		if err := s.dispatcher.Dispatch(ctx, profitMessage(item, metric, profit, rangeName, since, until)); err != nil {
			result.DispatchErrorCount++
			if s.log != nil {
				s.log.Warn("channel negative profit notification failed", "channel_id", item.ID, "range", rangeName, "err", err)
			}
		}
	}
	return result, nil
}

func profitMessage(item storage.Channel, metric Metric, profit float64, rangeName string, since, until time.Time) notify.Message {
	start := "全部历史"
	if !since.IsZero() {
		start = since.Format("2006-01-02 15:04:05 -07:00")
	}
	profitDigits := 6
	if math.Abs(profit) < 0.0000005 {
		profitDigits = 9
	}
	return notify.Message{
		Event: storage.EventChannelProfitNegative, ChannelID: item.ID,
		Subject: fmt.Sprintf("【渠道负收益提醒】%s", item.Name),
		Body: fmt.Sprintf("渠道：%s\n统计范围：%s\n区间：%s 至 %s\n用户扣费：%.6f\n渠道消耗：%.6f\n渠道收益：%.*f\n关联账号：%d（统计完整）",
			item.Name, rangeName, start, until.Format("2006-01-02 15:04:05 -07:00"), metric.UserChargeAmount, metric.ConsumptionAmount, profitDigits, profit, metric.MatchedAccountCount),
		Extra: map[string]any{"range": rangeName, "user_charge_amount": metric.UserChargeAmount, "consumption_amount": metric.ConsumptionAmount, "gross_consumption_amount": metric.GrossConsumptionAmount, "linked_income_amount": metric.LinkedIncomeAmount, "profit_amount": profit},
	}
}
