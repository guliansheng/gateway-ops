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

const (
	MaxRelayPublicMonitorSnapshotBytes = 1 << 20
	// Includes whole views and small per-group fallbacks. Bound storage by count,
	// not capture age: an outage must not erase the last completed statistics.
	relayPublicMonitorSnapshotCapacity = 1024
)

func validRelayPublicMonitorSnapshotRange(rangeKey string) bool {
	switch rangeKey {
	case "90m", "yesterday", "24h", "7d", "30d":
		return true
	default:
		return false
	}
}

func validRelayPublicMonitorSnapshotScope(scopeHash string) bool {
	decoded, err := hex.DecodeString(scopeHash)
	return err == nil && len(decoded) == 32
}

// LoadPublicMonitorSnapshot returns historical display data for the exact
// station, range and private configuration scope. It never extends SnapshotAt.
func (r *RelayStations) LoadPublicMonitorSnapshot(ctx context.Context, stationID uint, rangeKey, scopeHash string, now time.Time) (*RelayPublicMonitorSnapshot, error) {
	if stationID == 0 || !validRelayPublicMonitorSnapshotRange(rangeKey) || !validRelayPublicMonitorSnapshotScope(scopeHash) || now.IsZero() {
		return nil, errors.New("invalid public monitor snapshot key")
	}
	var snapshot RelayPublicMonitorSnapshot
	err := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).
		Where("relay_station_id = ? AND range_key = ? AND scope_hash = ? AND snapshot_version = ? AND snapshot_at <= ?", stationID, rangeKey, scopeHash, 1, now).
		Where("octet_length(snapshot_json) BETWEEN 1 AND ?", MaxRelayPublicMonitorSnapshotBytes).
		First(&snapshot).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(snapshot.SnapshotJSON) == 0 || len(snapshot.SnapshotJSON) > MaxRelayPublicMonitorSnapshotBytes {
		return nil, errors.New("stored public monitor snapshot exceeds size limit")
	}
	return &snapshot, nil
}

// PublicMonitorSnapshotCandidates is a bounded compatibility read for projections
// created before presentation metadata was separated from source identity. The
// relay layer must verify each candidate's private hash before using any data.
func (r *RelayStations) PublicMonitorSnapshotCandidates(ctx context.Context, stationID uint, rangeKey string, now time.Time) ([]RelayPublicMonitorSnapshot, error) {
	if stationID == 0 || !validRelayPublicMonitorSnapshotRange(rangeKey) || now.IsZero() {
		return nil, errors.New("invalid public monitor snapshot key")
	}
	var snapshots []RelayPublicMonitorSnapshot
	err := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).
		Where("relay_station_id = ? AND range_key = ? AND snapshot_version = ? AND snapshot_at <= ?", stationID, rangeKey, 1, now).
		Where("octet_length(snapshot_json) BETWEEN 1 AND ?", MaxRelayPublicMonitorSnapshotBytes).
		Order("snapshot_at DESC, id DESC").Limit(128).Find(&snapshots).Error
	return snapshots, err
}

// SavePublicMonitorSnapshot keeps the newest row for each station/range/scope.
// Separate scopes cannot overwrite one another; a delayed write for the same
// scope cannot replace a later completed projection.
func (r *RelayStations) SavePublicMonitorSnapshot(ctx context.Context, snapshot RelayPublicMonitorSnapshot) error {
	if snapshot.RelayStationID == 0 || !validRelayPublicMonitorSnapshotRange(snapshot.RangeKey) || !validRelayPublicMonitorSnapshotScope(snapshot.ScopeHash) || snapshot.SnapshotVersion != 1 || snapshot.SnapshotAt.IsZero() || len(snapshot.SnapshotJSON) == 0 || len(snapshot.SnapshotJSON) > MaxRelayPublicMonitorSnapshotBytes {
		return errors.New("invalid public monitor snapshot")
	}
	var probe json.RawMessage
	if err := json.Unmarshal([]byte(snapshot.SnapshotJSON), &probe); err != nil || len(probe) == 0 || probe[0] != '{' {
		return errors.New("invalid public monitor snapshot JSON")
	}
	db := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	if err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "relay_station_id"}, {Name: "range_key"}, {Name: "scope_hash"}},
		DoUpdates: clause.AssignmentColumns([]string{"snapshot_json", "snapshot_at", "snapshot_version"}),
		Where: clause.Where{Exprs: []clause.Expression{
			clause.Expr{SQL: "EXCLUDED.snapshot_at > relay_public_monitor_snapshots.snapshot_at"},
		}},
	}).Create(&snapshot).Error; err != nil {
		return err
	}
	return nil
}

// PrunePublicMonitorSnapshots retains a bounded set of completed projections.
// The timestamp join protects a concurrent newer upsert from a stale prune plan.
func (r *RelayStations) PrunePublicMonitorSnapshots(ctx context.Context, _ time.Time) error {
	db := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	if err := db.Where("relay_station_id NOT IN (SELECT id FROM relay_stations WHERE deleted_at IS NULL)").Delete(&RelayPublicMonitorSnapshot{}).Error; err != nil {
		return err
	}
	return db.Exec(`
		DELETE FROM relay_public_monitor_snapshots AS stale
		USING (
			SELECT id, snapshot_at FROM relay_public_monitor_snapshots
			ORDER BY snapshot_at DESC, id DESC
			OFFSET ?
		) AS ranked
		WHERE stale.id = ranked.id AND stale.snapshot_at = ranked.snapshot_at`, relayPublicMonitorSnapshotCapacity).Error
}
