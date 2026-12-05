package channelstats

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// IncomeSource uses the same fixed, inclusive local ledger cutoff as balance
// consumption. Values are already in CNY and must never be multiplied again.
type IncomeSource interface {
	ChannelIncomeTotalsAt(context.Context, time.Time, time.Time) (map[uint]float64, error)
}

func localStatisticsCutoff(since, until time.Time, rangeName string) time.Time {
	if rangeName == "yesterday" {
		return since.AddDate(0, 0, 1).Add(-time.Nanosecond)
	}
	return until
}

func (s *Service) incomeTotals(ctx context.Context, channels []storage.Channel, since, until time.Time) (map[uint]float64, error) {
	source, ok := s.recharges.(IncomeSource)
	if !ok {
		// Legacy embedders may provide a recharge-only source. Production uses
		// storage.Operations, whose income query errors are never treated as zero.
		return map[uint]float64{}, nil
	}
	totals, err := source.ChannelIncomeTotalsAt(ctx, since, until)
	if err != nil {
		return nil, err
	}
	result := make(map[uint]float64)
	for _, ch := range channels {
		amount := totals[ch.ID]
		if !validAmount(amount) {
			return nil, errors.New("invalid linked channel income")
		}
		if amount != 0 {
			result[ch.ID] = amount
		}
	}
	return result, nil
}

func closeFinancialAmount(a, b float64) bool {
	return validAmount(a) && validAmount(b) && math.Abs(a-b) <= ProfitEpsilon*math.Max(1, math.Max(math.Abs(a), math.Abs(b)))
}

func validIncomeAccounting(view Snapshot) bool {
	if view.AccountingVersion == 0 {
		// Legacy captures did not contain these values. They are retained only
		// as their original historical display, not relabelled as net amounts.
		return true
	}
	if view.AccountingVersion != statisticsAccountingVersion {
		return false
	}
	var gross, income float64
	for _, metric := range view.Metrics {
		if !validAmount(metric.GrossConsumptionAmount) || !validAmount(metric.LinkedIncomeAmount) || !closeFinancialAmount(metric.ConsumptionAmount, math.Max(0, metric.GrossConsumptionAmount-metric.LinkedIncomeAmount)) {
			return false
		}
		gross += metric.GrossConsumptionAmount
		income += metric.LinkedIncomeAmount
	}
	// Clamp per channel, not after summing: excess refunds on one channel
	// cannot cancel the actual usage of an unrelated channel.
	return closeFinancialAmount(gross, view.Summary.GrossConsumptionAmount) && closeFinancialAmount(income, view.Summary.LinkedIncomeAmount)
}
