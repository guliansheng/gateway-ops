package storage

// ListAccountsForStations loads the local account snapshots once for channel
// metrics. Keep station IDs in the result key: remote account IDs are not unique
// across stations.
func (r *RelayStations) ListAccountsForStations(stationIDs []uint) (map[uint][]RelayAccount, error) {
	result := make(map[uint][]RelayAccount, len(stationIDs))
	if len(stationIDs) == 0 {
		return result, nil
	}
	var accounts []RelayAccount
	if err := r.db.Where("relay_station_id IN ?", stationIDs).
		Order("relay_station_id ASC, name ASC, external_id ASC").Find(&accounts).Error; err != nil {
		return nil, err
	}
	for _, account := range accounts {
		result[account.RelayStationID] = append(result[account.RelayStationID], account)
	}
	return result, nil
}

func (r *RelayStations) ListCostOverridesForStations(stationIDs []uint) (map[uint][]RelayAccountCostOverride, error) {
	result := make(map[uint][]RelayAccountCostOverride, len(stationIDs))
	if len(stationIDs) == 0 {
		return result, nil
	}
	var overrides []RelayAccountCostOverride
	if err := r.db.Where("relay_station_id IN ?", stationIDs).
		Order("relay_station_id ASC, relay_account_external_id ASC").Find(&overrides).Error; err != nil {
		return nil, err
	}
	for _, override := range overrides {
		result[override.RelayStationID] = append(result[override.RelayStationID], override)
	}
	return result, nil
}
