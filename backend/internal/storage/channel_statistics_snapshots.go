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

// ChannelStatisticsSnapshotMaxAge is retained for old callers/tests only.
// It no longer limits complete display retention or persistence reads.
const ChannelStatisticsSnapshotMaxAge = 24 * time.Hour

// ChannelStatisticsSnapshot contains aggregate amounts only. Source credentials,
// account details and raw upstream usage never belong in this table.
type ChannelStatisticsSnapshot struct {
	ID                uint      `gorm:"primaryKey"`
	RangeKey          string    `gorm:"size:16;not null;uniqueIndex:idx_channel_statistics_range_scope,priority:1;index:idx_channel_statistics_range_configuration,priority:1"`
	ScopeHash         string    `gorm:"size:64;not null;uniqueIndex:idx_channel_statistics_range_scope,priority:2"`
	ConfigurationHash string    `gorm:"size:64;not null;default:'';index:idx_channel_statistics_range_configuration,priority:2"`
	SnapshotVersion   int       `gorm:"not null;default:1"`
	SnapshotJSON      string    `gorm:"type:text;not null"`
	SnapshotAt        time.Time `gorm:"not null;index"`
}

func (ChannelStatisticsSnapshot) TableName() string { return "channel_statistics_snapshots" }

type ChannelStatisticsSnapshots struct{ db *gorm.DB }

func NewChannelStatisticsSnapshots(db *gorm.DB) *ChannelStatisticsSnapshots {
	return &ChannelStatisticsSnapshots{db: db}
}

func validChannelStatisticsRange(rangeKey string) bool {
	switch rangeKey {
	case "today", "yesterday", "24h", "7d", "30d", "all":
		return true
	default:
		return false
	}
}

func validChannelStatisticsHash(hash string) bool {
	decoded, err := hex.DecodeString(hash)
	return err == nil && len(decoded) == 32
}

func validChannelStatisticsKey(rangeKey, scope string) bool {
	return validChannelStatisticsRange(rangeKey) && validChannelStatisticsHash(scope)
}

func (r *ChannelStatisticsSnapshots) Load(ctx context.Context, rangeKey, scope string, now time.Time) (*ChannelStatisticsSnapshot, error) {
	if !validChannelStatisticsKey(rangeKey, scope) || now.IsZero() {
		return nil, errors.New("invalid channel statistics snapshot key")
	}
	var row ChannelStatisticsSnapshot
	err := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).
		Where("range_key = ? AND scope_hash = ? AND snapshot_version = 1 AND snapshot_at <= ?", rangeKey, scope, now).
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

// LoadHistory returns a bounded set of newest same-range complete candidates.
// It intentionally has no freshness predicate: callers validate configuration,
// capture interval, amounts and the row timestamp before displaying any result.
func (r *ChannelStatisticsSnapshots) LoadHistory(ctx context.Context, rangeKey, configurationHash string, now time.Time, limit int) ([]ChannelStatisticsSnapshot, error) {
	if !validChannelStatisticsRange(rangeKey) || !validChannelStatisticsHash(configurationHash) || now.IsZero() || limit < 1 || limit > 64 {
		return nil, errors.New("invalid channel statistics history key")
	}
	var rows []ChannelStatisticsSnapshot
	err := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).
		Where("range_key = ? AND snapshot_version = 1 AND snapshot_at <= ? AND octet_length(snapshot_json) BETWEEN 1 AND ?", rangeKey, now, MaxChannelStatisticsSnapshotBytes).
		Where("configuration_hash = ? OR configuration_hash = ''", configurationHash).
		Order("snapshot_at DESC,id DESC").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if len(row.SnapshotJSON) == 0 || len(row.SnapshotJSON) > MaxChannelStatisticsSnapshotBytes {
			return nil, errors.New("invalid channel statistics history size")
		}
	}
	return rows, nil
}

// LoadDisplayHistory reads only this instance's saved captures for the selected
// range. Unlike LoadHistory it does not require today's account/rate generation:
// the service validates the captured identity and returns it as historical data.
func (r *ChannelStatisticsSnapshots) LoadDisplayHistory(ctx context.Context, rangeKey string, now time.Time, limit int) ([]ChannelStatisticsSnapshot, error) {
	if !validChannelStatisticsRange(rangeKey) || now.IsZero() || limit < 1 || limit > 64 {
		return nil, errors.New("invalid channel statistics display history key")
	}
	var rows []ChannelStatisticsSnapshot
	err := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).
		Where("range_key = ? AND snapshot_version = 1 AND snapshot_at <= ? AND octet_length(snapshot_json) BETWEEN 1 AND ?", rangeKey, now, MaxChannelStatisticsSnapshotBytes).
		Order("snapshot_at DESC,id DESC").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if len(row.SnapshotJSON) == 0 || len(row.SnapshotJSON) > MaxChannelStatisticsSnapshotBytes {
			return nil, errors.New("invalid channel statistics snapshot size")
		}
	}
	return rows, nil
}

func (r *ChannelStatisticsSnapshots) Save(ctx context.Context, row ChannelStatisticsSnapshot) error {
	if !validChannelStatisticsKey(row.RangeKey, row.ScopeHash) || (row.ConfigurationHash != "" && !validChannelStatisticsHash(row.ConfigurationHash)) || row.SnapshotVersion != 1 || row.SnapshotAt.IsZero() || len(row.SnapshotJSON) == 0 || len(row.SnapshotJSON) > MaxChannelStatisticsSnapshotBytes {
		return errors.New("invalid channel statistics snapshot")
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(row.SnapshotJSON), &probe); err != nil || probe == nil {
		return errors.New("invalid channel statistics snapshot JSON")
	}
	return r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "range_key"}, {Name: "scope_hash"}},
		DoUpdates: clause.AssignmentColumns([]string{"snapshot_json", "snapshot_at", "snapshot_version", "configuration_hash"}),
		Where:     clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "EXCLUDED.snapshot_at > channel_statistics_snapshots.snapshot_at"}}},
	}).Create(&row).Error
}

func (r *ChannelStatisticsSnapshots) Prune(ctx context.Context, _ time.Time) error {
	// Reserve the latest capture of every range before filling the bounded
	// history. Rapid account/configuration changes in one busy range must not
	// evict the only prior capture of a slower range. Guard capture time so a
	// concurrent newer upsert cannot be deleted using an old rank.
	return r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).
		Exec(`WITH ranked AS (
			SELECT id, snapshot_at, configuration_hash,
				ROW_NUMBER() OVER (PARTITION BY range_key, configuration_hash ORDER BY snapshot_at DESC,id DESC) AS configuration_rank,
				ROW_NUMBER() OVER (PARTITION BY range_key ORDER BY snapshot_at DESC,id DESC) AS range_rank
			FROM channel_statistics_snapshots
		), retained AS (
			SELECT id FROM ranked
			WHERE configuration_hash = '' OR configuration_rank = 1
			ORDER BY (range_rank = 1) DESC,snapshot_at DESC,id DESC LIMIT 64
		)
		DELETE FROM channel_statistics_snapshots AS snapshots USING ranked
		WHERE snapshots.id = ranked.id AND snapshots.snapshot_at = ranked.snapshot_at
		AND ranked.id NOT IN (SELECT id FROM retained)`).Error
}

// ListForStatistics avoids loading channel credentials. Dynamic balances remain
// available to Amounts, but are excluded from the configuration identity.
func (r *Channels) ListForStatistics(ctx context.Context) ([]Channel, error) {
	var result []Channel
	err := r.db.WithContext(ctx).Select("id,name,type,site_url,site_aliases,balance_mode,recharge_multiplier,monitor_enabled,manual_balance,last_balance").Order("id ASC").Find(&result).Error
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
