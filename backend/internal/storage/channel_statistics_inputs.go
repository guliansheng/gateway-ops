package storage

import "context"

// ChannelStatisticsStationInput is a private-use projection for the relay
// collector. JSON serialization is disabled, including the encrypted admin key.
// Runtime JSON is never selected.
type ChannelStatisticsStationInput struct {
	ID                 uint   `json:"-"`
	BaseURL            string `json:"-"`
	APIKeyCipher       string `json:"-"`
	FinancialSourceKey string `json:"-"`
}

// ChannelStatisticsAccountInput contains stable accounting fields only. The
// runtime metrics and latency JSON columns are intentionally not selected.
type ChannelStatisticsAccountInput struct {
	RelayStationID     uint     `json:"-"`
	ExternalID         int64    `json:"-"`
	BaseURL            string   `json:"-"`
	UserChargeExcluded bool     `json:"-"`
	RateMultiplier     *float64 `json:"-"`
	RateSource         string   `json:"-"`
}

// ChannelStatisticsOverrideInput contains the actual durable cost binding.
type ChannelStatisticsOverrideInput struct {
	RelayStationID         uint     `json:"-"`
	RelayAccountExternalID int64    `json:"-"`
	Mode                   string   `json:"-"`
	MonitorChannelID       *uint    `json:"-"`
	UpstreamGroup          string   `json:"-"`
	ManualMultiplier       *float64 `json:"-"`
}

// ListChannelStatisticsStations returns only station identity and the encrypted
// admin key needed to issue an upstream request. It is not exposed to JSON.
func (r *RelayStations) ListChannelStatisticsStations(ctx context.Context) ([]ChannelStatisticsStationInput, error) {
	var rows []ChannelStatisticsStationInput
	err := r.db.WithContext(ctx).Model(&RelayStation{}).
		Select("id, base_url, api_key_cipher, financial_source_key").Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *RelayStations) ListChannelStatisticsAccounts(ctx context.Context, stationIDs []uint) (map[uint][]ChannelStatisticsAccountInput, error) {
	result := make(map[uint][]ChannelStatisticsAccountInput, len(stationIDs))
	if len(stationIDs) == 0 {
		return result, nil
	}
	var rows []ChannelStatisticsAccountInput
	err := r.db.WithContext(ctx).Model(&RelayAccount{}).
		Select("relay_station_id, external_id, base_url, user_charge_excluded, rate_multiplier, rate_source").
		Where("relay_station_id IN ?", stationIDs).
		Order("relay_station_id ASC, external_id ASC").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.RelayStationID] = append(result[row.RelayStationID], row)
	}
	return result, nil
}

func (r *RelayStations) ListChannelStatisticsOverrides(ctx context.Context, stationIDs []uint) (map[uint][]ChannelStatisticsOverrideInput, error) {
	result := make(map[uint][]ChannelStatisticsOverrideInput, len(stationIDs))
	if len(stationIDs) == 0 {
		return result, nil
	}
	var rows []ChannelStatisticsOverrideInput
	err := r.db.WithContext(ctx).Model(&RelayAccountCostOverride{}).
		Select("relay_station_id, relay_account_external_id, mode, monitor_channel_id, upstream_group, manual_multiplier").
		Where("relay_station_id IN ?", stationIDs).
		Order("relay_station_id ASC, relay_account_external_id ASC").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.RelayStationID] = append(result[row.RelayStationID], row)
	}
	return result, nil
}
