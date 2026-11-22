package storage

import (
	"context"
	"strconv"
	"time"
)

// NewAccountTestTaskStatus is deliberately limited to polling metadata. Neither
// result/template JSON nor account credentials are loaded by the status query.
type NewAccountTestTaskStatus struct {
	ID         uint       `json:"id"`
	Status     string     `json:"status"`
	Model      string     `json:"model"`
	UpdatedAt  time.Time  `json:"updated_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	ResultID   uint       `json:"result_id,omitempty"`
}

type NewAccountTestStatus struct {
	Degradation *NewAccountTestTaskStatus `json:"degradation,omitempty"`
	Cache       *NewAccountTestTaskStatus `json:"cache,omitempty"`
}

type newAccountTestTaskStatusRow struct {
	AccountExternalID        int64
	NewAccountTestTaskStatus `gorm:"embedded"`
}

// NewAccountTestsStatus performs exactly two station-scoped bulk reads, regardless
// of account count. No snapshot/config/result tables, locks, upstream requests or
// task updates are involved. An empty station/task scope yields an empty map.
// Stale running tasks remain running here; only the existing worker terminates them.
func (r *RelayStations) NewAccountTestsStatus(ctx context.Context, stationID uint) (map[string]NewAccountTestStatus, error) {
	var degradation []newAccountTestTaskStatusRow
	if err := r.db.WithContext(ctx).Model(&AccountDegradationTask{}).
		Select("account_external_id", "id", "status", "model", "updated_at", "finished_at", "result_id").
		Where("station_id = ?", stationID).Find(&degradation).Error; err != nil {
		return nil, err
	}
	var cache []newAccountTestTaskStatusRow
	if err := r.db.WithContext(ctx).Model(&AccountCacheTask{}).
		Select("account_external_id", "id", "status", "model", "updated_at", "finished_at").
		Where("station_id = ?", stationID).Find(&cache).Error; err != nil {
		return nil, err
	}
	status := make(map[string]NewAccountTestStatus, len(degradation)+len(cache))
	for _, row := range degradation {
		key := strconv.FormatInt(row.AccountExternalID, 10)
		entry := status[key]
		task := row.NewAccountTestTaskStatus
		entry.Degradation = &task
		status[key] = entry
	}
	for _, row := range cache {
		key := strconv.FormatInt(row.AccountExternalID, 10)
		entry := status[key]
		task := row.NewAccountTestTaskStatus
		entry.Cache = &task
		status[key] = entry
	}
	return status, nil
}
