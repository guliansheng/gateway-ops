package storage

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

const MaxChannelStatisticsSnapshotBytes = 1 << 20
const ChannelStatisticsSnapshotMaxAge = 24 * time.Hour

// ChannelStatisticsSnapshot contains aggregate amounts only. Source credentials,
// account details and raw upstream usage never belong in this table.
type ChannelStatisticsSnapshot struct {
	ID              uint      `gorm:"primaryKey"`
	RangeKey        string    `gorm:"size:16;not null;uniqueIndex:idx_channel_statistics_range_scope,priority:1"`
	ScopeHash       string    `gorm:"size:64;not null;uniqueIndex:idx_channel_statistics_range_scope,priority:2"`
	SnapshotVersion int       `gorm:"not null;default:1"`
	SnapshotJSON    string    `gorm:"type:text;not null"`
	SnapshotAt      time.Time `gorm:"not null;index"`
}

func (ChannelStatisticsSnapshot) TableName() string { return "channel_statistics_snapshots" }

type ChannelStatisticsSnapshots struct{ db *gorm.DB }

func NewChannelStatisticsSnapshots(db *gorm.DB) *ChannelStatisticsSnapshots {
	return &ChannelStatisticsSnapshots{db: db}
}

func validChannelStatisticsKey(rangeKey, scope string) bool {
	switch rangeKey {
	case "today", "24h", "7d", "30d", "all":
	default:
		return false
	}
	decoded, err := hex.DecodeString(scope)
	return err == nil && len(decoded) == 32
}

func (r *ChannelStatisticsSnapshots) Load(ctx context.Context, rangeKey, scope string, now time.Time) (*ChannelStatisticsSnapshot, error) {
	if !validChannelStatisticsKey(rangeKey, scope) || now.IsZero() {
		return nil, errors.New("invalid channel statistics snapshot key")
	}
	var row ChannelStatisticsSnapshot
	err := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).
		Where("range_key = ? AND scope_hash = ? AND snapshot_version = 1 AND snapshot_at > ? AND snapshot_at <= ?", rangeKey, scope, now.Add(-ChannelStatisticsSnapshotMaxAge), now).
		Where("octet_length(snapshot_json) BETWEEN 1 AND ?", MaxChannelStatisticsSnapshotBytes).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(row.SnapshotJSON) == 0 || len(row.SnapshotJSON) > MaxChannelStatisticsSnapshotBytes {
		return nil, errors.New("invalid channel statistics snapshot size")
	}
	return &row, nil
}

func (r *ChannelStatisticsSnapshots) Save(ctx context.Context, row ChannelStatisticsSnapshot) error {
	if !validChannelStatisticsKey(row.RangeKey, row.ScopeHash) || row.SnapshotVersion != 1 || row.SnapshotAt.IsZero() || len(row.SnapshotJSON) == 0 || len(row.SnapshotJSON) > MaxChannelStatisticsSnapshotBytes {
		return errors.New("invalid channel statistics snapshot")
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(row.SnapshotJSON), &probe); err != nil || probe == nil {
		return errors.New("invalid channel statistics snapshot JSON")
	}
	return r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "range_key"}, {Name: "scope_hash"}},
		DoUpdates: clause.AssignmentColumns([]string{"snapshot_json", "snapshot_at", "snapshot_version"}),
		Where:     clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "EXCLUDED.snapshot_at > channel_statistics_snapshots.snapshot_at"}}},
	}).Create(&row).Error
}

func (r *ChannelStatisticsSnapshots) Prune(ctx context.Context, now time.Time) error {
	db := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	if err := db.Where("snapshot_at <= ?", now.Add(-ChannelStatisticsSnapshotMaxAge)).Delete(&ChannelStatisticsSnapshot{}).Error; err != nil {
		return err
	}
	return db.Exec(`DELETE FROM channel_statistics_snapshots WHERE id IN
		(SELECT id FROM channel_statistics_snapshots ORDER BY snapshot_at DESC,id DESC OFFSET 64)`).Error
}

// ListForStatistics avoids loading channel credentials. Dynamic balances remain
// available to Amounts, but are excluded from the configuration identity.
func (r *Channels) ListForStatistics(ctx context.Context) ([]Channel, error) {
	var result []Channel
	err := r.db.WithContext(ctx).Select("id,name,type,site_url,balance_mode,recharge_multiplier,monitor_enabled,manual_balance,last_balance").Order("id ASC").Find(&result).Error
	return result, err
}

func (r *Rates) ChannelConsumptionTotalsAt(ctx context.Context, since, until time.Time) (map[uint]float64, error) {
	return (&Rates{db: r.db.WithContext(ctx)}).channelConsumptionTotals(since, until)
}

func (o *Operations) ChannelRechargeTotalsAt(ctx context.Context, until time.Time) (map[uint]float64, error) {
	type row struct {
		ChannelID uint
		Amount    float64
	}
	var rows []row
	err := o.db.WithContext(ctx).Model(&OperationLedgerEntry{}).
		Select("channel_id, COALESCE(SUM(amount), 0) AS amount").
		Where("channel_id IS NOT NULL AND direction = ? AND category = ? AND occurred_at <= ?", "expense", "upstream_recharge", until).
		Group("channel_id").Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	result := make(map[uint]float64, len(rows))
	for _, item := range rows {
		result[item.ChannelID] = item.Amount
	}
	return result, nil
}
