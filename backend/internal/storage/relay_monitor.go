package storage

import "context"

// MonitorInputs reads only the local configuration needed by the public monitor.
// It never performs upstream requests or loads account/runtime JSON. The encrypted
// credential remains inside the service and must not be returned by a public API.
func (r *RelayStations) MonitorInputs(ctx context.Context, stationID uint) (*RelayStation, []RelayGroup, error) {
	var station RelayStation
	if err := r.db.WithContext(ctx).Select("id, name, base_url, api_key_cipher").First(&station, stationID).Error; err != nil {
		return nil, nil, err
	}
	var groups []RelayGroup
	err := r.db.WithContext(ctx).
		Select("external_id, name, description, platform, status, rate_multiplier, monitor_enabled, sort_order").
		Where("relay_station_id = ? AND monitor_enabled = ?", stationID, true).
		Order("sort_order ASC").Order("external_id ASC").Find(&groups).Error
	return &station, groups, err
}

// MonitorStationIDs uses a bounded keyset page. Opting a group into monitoring is
// the existing opt-in for read-only background collection; unconfigured stations
// and stations without monitored groups never incur upstream traffic.
func (r *RelayStations) MonitorStationIDs(ctx context.Context, after uint, limit int) ([]uint, error) {
	if limit <= 0 || limit > 64 {
		limit = 64
	}
	var ids []uint
	err := r.db.WithContext(ctx).Model(&RelayStation{}).
		Where("id > ? AND api_key_cipher <> ''", after).
		Where("EXISTS (SELECT 1 FROM relay_groups WHERE relay_groups.relay_station_id = relay_stations.id AND relay_groups.monitor_enabled = ?)", true).
		Order("id ASC").Limit(limit).Pluck("id", &ids).Error
	return ids, err
}
