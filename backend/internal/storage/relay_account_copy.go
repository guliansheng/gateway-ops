package storage

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// Account-copy reads never log SQL parameters: station rows contain encrypted
// credentials and even fixture/database errors can include sensitive values.
func (r *RelayStations) AccountCopyStations(ctx context.Context, ids []uint) ([]RelayStation, error) {
	var stations []RelayStation
	err := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).
		Where("id IN ?", ids).Find(&stations).Error
	return stations, err
}

func (r *RelayStations) AccountCopySources(ctx context.Context, stationID uint, ids []int64) ([]RelayAccount, error) {
	var accounts []RelayAccount
	err := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).
		Select("external_id", "name", "type").Where("relay_station_id = ? AND external_id IN ?", stationID, ids).Find(&accounts).Error
	return accounts, err
}

// RefreshAccountCopySnapshot refreshes only the target's account inventory. It
// retains stable local IDs and operator-owned columns, and rebuilds joins solely
// from the target's own snapshot. It never creates or changes upstream bindings,
// runs automatic group policies, or stores exported credentials/extra JSON.
func (r *RelayStations) RefreshAccountCopySnapshot(ctx context.Context, stationID uint, accounts []RelayAccount, links []RelayAccountSnapshotLink, syncedAt time.Time) error {
	return r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).Transaction(func(tx *gorm.DB) error {
		var previous []RelayAccount
		if err := tx.Where("relay_station_id = ?", stationID).Find(&previous).Error; err != nil {
			return err
		}
		oldByID := make(map[int64]RelayAccount, len(previous))
		for _, item := range previous {
			oldByID[item.ExternalID] = item
		}
		var groups []RelayGroup
		if err := tx.Select("id", "external_id").Where("relay_station_id = ?", stationID).Find(&groups).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_account_id IN (?)", tx.Model(&RelayAccount{}).Select("id").Where("relay_station_id = ?", stationID)).Delete(&RelayAccountGroup{}).Error; err != nil {
			return err
		}
		externalIDs := make([]int64, 0, len(accounts))
		for i := range accounts {
			accounts[i].RelayStationID = stationID
			accounts[i].SyncedAt = syncedAt
			externalIDs = append(externalIDs, accounts[i].ExternalID)
			if old, ok := oldByID[accounts[i].ExternalID]; ok {
				accounts[i].ID = old.ID
				// Unknown probe cost must not erase a previously known cost.
				if accounts[i].RateMultiplier == nil && old.RateSource == "upstream_probe" {
					accounts[i].RateMultiplier = old.RateMultiplier
					accounts[i].RateSource = old.RateSource
					accounts[i].RateObservedAt = old.RateObservedAt
				}
				if accounts[i].CreatedAt == nil {
					accounts[i].CreatedAt = old.CreatedAt
				}
			}
		}
		remove := tx.Where("relay_station_id = ?", stationID)
		if len(externalIDs) > 0 {
			remove = remove.Where("external_id NOT IN ?", externalIDs)
		}
		if err := remove.Delete(&RelayAccount{}).Error; err != nil {
			return err
		}
		if len(accounts) > 0 {
			// Deliberately exclude local ModelType, UserChargeExcluded and all
			// optional latency/traffic metrics from conflict updates.
			columns := []string{"name", "base_url", "platform", "type", "status", "schedulable", "concurrency", "current_concurrency", "priority", "pool_mode", "pool_mode_retry_count", "account_plan", "rate_multiplier", "rate_source", "rate_observed_at", "created_at", "last_used_at", "synced_at"}
			if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "relay_station_id"}, {Name: "external_id"}}, DoUpdates: clause.AssignmentColumns(columns)}).CreateInBatches(&accounts, 250).Error; err != nil {
				return err
			}
		}
		accountIDs := make(map[int64]uint, len(accounts))
		for _, account := range accounts {
			accountIDs[account.ExternalID] = account.ID
		}
		groupIDs := make(map[int64]uint, len(groups))
		for _, group := range groups {
			groupIDs[group.ExternalID] = group.ID
		}
		joins := make([]RelayAccountGroup, 0, len(links))
		for _, link := range links {
			accountID, groupID := accountIDs[link.AccountExternalID], groupIDs[link.GroupExternalID]
			if accountID != 0 && groupID != 0 {
				joins = append(joins, RelayAccountGroup{RelayAccountID: accountID, RelayGroupID: groupID})
			}
		}
		if len(joins) > 0 {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&joins, 250).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
