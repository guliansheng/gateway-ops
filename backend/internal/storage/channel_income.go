package storage

import (
	"context"
	"time"
)

// ChannelIncomeTotalsAt returns CNY income explicitly linked to each channel.
// Amounts are already CNY and must not be converted by channel multipliers.
// Nonzero bounds are inclusive, matching ChannelConsumptionTotalsAt.
func (o *Operations) ChannelIncomeTotalsAt(ctx context.Context, since, until time.Time) (map[uint]float64, error) {
	type row struct {
		ChannelID uint
		Amount    float64
	}
	query := o.db.WithContext(ctx).Model(&OperationLedgerEntry{}).
		Select("channel_id, COALESCE(SUM(amount), 0) AS amount").
		Where("channel_id IS NOT NULL AND channel_id > 0 AND direction = ? AND currency = ?", "income", "CNY")
	if !since.IsZero() {
		query = query.Where("occurred_at >= ?", since)
	}
	if !until.IsZero() {
		query = query.Where("occurred_at <= ?", until)
	}
	var rows []row
	if err := query.Group("channel_id").Scan(&rows).Error; err != nil {
		return nil, err
	}
	totals := make(map[uint]float64, len(rows))
	for _, item := range rows {
		totals[item.ChannelID] = item.Amount
	}
	return totals, nil
}
