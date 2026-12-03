package storage

import "context"

// ListForStatistics avoids loading channel credentials. Dynamic balances remain
// available to Amounts, but are excluded from the configuration identity.
func (r *Channels) ListForStatistics(ctx context.Context) ([]Channel, error) {
	var result []Channel
	err := r.db.WithContext(ctx).Select("id,name,type,site_url,balance_mode,recharge_multiplier,monitor_enabled,manual_balance,last_balance").Order("id ASC").Find(&result).Error
	return result, err
}
