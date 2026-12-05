package storage

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const MaxRelayPublicPricingSnapshotBytes = 1 << 20

// RelayPublicPricingSnapshot contains only a completed public pricing projection
// or model availability. GroupID is a local RelayGroup.ID; zero denotes the
// station-wide public view. Credentials and raw upstream responses do not belong
// in Payload. The service validates the domain-specific projection on restore.
type RelayPublicPricingSnapshot struct {
	ID             uint      `gorm:"primaryKey"`
	RelayStationID uint      `gorm:"not null;uniqueIndex:idx_relay_public_pricing_station_group_scope,priority:1;check:chk_relay_public_pricing_station,relay_station_id > 0"`
	GroupID        uint      `gorm:"not null;uniqueIndex:idx_relay_public_pricing_station_group_scope,priority:2;check:chk_relay_public_pricing_group,group_id >= 0"`
	ScopeHash      string    `gorm:"size:64;not null;uniqueIndex:idx_relay_public_pricing_station_group_scope,priority:3;check:chk_relay_public_pricing_scope,scope_hash ~ '^[0-9A-Fa-f]{64}$'"`
	Version        int       `gorm:"not null;default:1;check:chk_relay_public_pricing_version,version = 1"`
	Payload        string    `gorm:"type:jsonb;not null;check:chk_relay_public_pricing_payload,jsonb_typeof(payload) = 'object' AND octet_length(payload::text) BETWEEN 1 AND 1048576"`
	SnapshotAt     time.Time `gorm:"not null;index"`
}

func (RelayPublicPricingSnapshot) TableName() string { return "relay_public_pricing_snapshots" }

func validRelayPublicPricingScope(scopeHash string) bool {
	decoded, err := hex.DecodeString(scopeHash)
	return err == nil && len(decoded) == 32
}

func validRelayPublicPricingPayload(payload string) bool {
	if len(payload) == 0 || len(payload) > MaxRelayPublicPricingSnapshotBytes {
		return false
	}
	var object map[string]json.RawMessage
	return json.Unmarshal([]byte(payload), &object) == nil && object != nil
}

// LoadPublicPricingSnapshot reads the exact private scope without extending the
// original collection time. Historical data has no absolute-age cutoff. Group
// ownership is rechecked so removed/moved groups cannot restore stale prices.
func (r *RelayStations) LoadPublicPricingSnapshot(ctx context.Context, stationID, groupID uint, scopeHash string, now time.Time) (*RelayPublicPricingSnapshot, error) {
	if stationID == 0 || !validRelayPublicPricingScope(scopeHash) || now.IsZero() {
		return nil, errors.New("invalid public pricing snapshot key")
	}
	var snapshot RelayPublicPricingSnapshot
	db := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).
		Where("relay_station_id = ? AND group_id = ? AND scope_hash = ? AND version = ? AND snapshot_at <= ?", stationID, groupID, scopeHash, 1, minPricingSnapshotTime(now, time.Now())).
		Where("EXISTS (SELECT 1 FROM relay_stations WHERE relay_stations.id = relay_public_pricing_snapshots.relay_station_id AND relay_stations.deleted_at IS NULL)").
		Where("jsonb_typeof(payload) = 'object' AND octet_length(payload::text) BETWEEN 1 AND ?", MaxRelayPublicPricingSnapshotBytes)
	if groupID > 0 {
		db = db.Where("EXISTS (SELECT 1 FROM relay_groups WHERE relay_groups.id = relay_public_pricing_snapshots.group_id AND relay_groups.relay_station_id = relay_public_pricing_snapshots.relay_station_id)")
	}
	if err := db.First(&snapshot).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if snapshot.RelayStationID != stationID || snapshot.GroupID != groupID || snapshot.ScopeHash != scopeHash || snapshot.Version != 1 || snapshot.SnapshotAt.IsZero() || snapshot.SnapshotAt.After(now) || snapshot.SnapshotAt.After(time.Now()) || !validRelayPublicPricingPayload(snapshot.Payload) {
		return nil, errors.New("invalid stored public pricing snapshot")
	}
	return &snapshot, nil
}

func minPricingSnapshotTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// SavePublicPricingSnapshot validates ownership and upserts in one SQL statement.
// The strict timestamp predicate prevents older/equal concurrent completions from
// replacing a newer projection. Group zero deliberately has no foreign key.
func (r *RelayStations) SavePublicPricingSnapshot(ctx context.Context, snapshot RelayPublicPricingSnapshot) error {
	if snapshot.RelayStationID == 0 || !validRelayPublicPricingScope(snapshot.ScopeHash) || snapshot.Version != 1 || snapshot.SnapshotAt.IsZero() || snapshot.SnapshotAt.After(time.Now()) || !validRelayPublicPricingPayload(snapshot.Payload) {
		return errors.New("invalid public pricing snapshot")
	}
	var owner struct{ Valid bool }
	err := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).Raw(`
		WITH owner AS (
			SELECT EXISTS (
				SELECT 1 FROM relay_stations WHERE id = ? AND deleted_at IS NULL
			) AND (CAST(? AS bigint) = 0 OR EXISTS (
				SELECT 1 FROM relay_groups WHERE id = ? AND relay_station_id = ?
			)) AS valid
		), saved AS (
			INSERT INTO relay_public_pricing_snapshots
				(relay_station_id, group_id, scope_hash, version, payload, snapshot_at)
			SELECT ?, ?, ?, ?, CAST(? AS jsonb), ? FROM owner WHERE valid
			ON CONFLICT (relay_station_id, group_id, scope_hash) DO UPDATE
			SET version = EXCLUDED.version, payload = EXCLUDED.payload, snapshot_at = EXCLUDED.snapshot_at
			WHERE EXCLUDED.snapshot_at > relay_public_pricing_snapshots.snapshot_at
			RETURNING id
		)
		SELECT valid FROM owner`,
		snapshot.RelayStationID, snapshot.GroupID, snapshot.GroupID, snapshot.RelayStationID,
		snapshot.RelayStationID, snapshot.GroupID, snapshot.ScopeHash, snapshot.Version, snapshot.Payload, snapshot.SnapshotAt,
	).Scan(&owner).Error
	if err != nil {
		return err
	}
	if !owner.Valid {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// PrunePublicPricingSnapshots removes orphaned data and obsolete private scopes.
// Every live station/group keeps its latest projection, regardless of capture
// age. The timestamp join protects concurrent newer writes from a stale plan.
func (r *RelayStations) PrunePublicPricingSnapshots(ctx context.Context) error {
	db := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	if err := db.Where(`version <> 1 OR snapshot_at > ?
		OR NOT EXISTS (SELECT 1 FROM relay_stations WHERE relay_stations.id = relay_public_pricing_snapshots.relay_station_id AND relay_stations.deleted_at IS NULL)
		OR (group_id > 0 AND NOT EXISTS (SELECT 1 FROM relay_groups WHERE relay_groups.id = relay_public_pricing_snapshots.group_id AND relay_groups.relay_station_id = relay_public_pricing_snapshots.relay_station_id))`, time.Now()).
		Delete(&RelayPublicPricingSnapshot{}).Error; err != nil {
		return err
	}
	return db.Exec(`
		DELETE FROM relay_public_pricing_snapshots AS stale
		USING (
			SELECT id, snapshot_at, ROW_NUMBER() OVER (
				PARTITION BY relay_station_id, group_id ORDER BY snapshot_at DESC, id DESC
			) AS position FROM relay_public_pricing_snapshots
		) AS ranked
		WHERE ranked.position > 1 AND stale.id = ranked.id AND stale.snapshot_at = ranked.snapshot_at`).Error
}

// PricingWarmStationIDs selects only lightweight configured station IDs. Status
// normalization matches public pricing eligibility, without reading account JSON.
func (r *RelayStations) PricingWarmStationIDs(ctx context.Context, after uint, limit int) ([]uint, error) {
	if limit <= 0 || limit > 64 {
		limit = 64
	}
	var ids []uint
	err := r.db.WithContext(ctx).Model(&RelayStation{}).
		Where("id > ? AND api_key_cipher <> ''", after).
		Where(`EXISTS (SELECT 1 FROM relay_groups WHERE relay_groups.relay_station_id = relay_stations.id
			AND relay_groups.model_pricing_enabled = ? AND COALESCE(relay_groups.is_exclusive, false) = ?
			AND LOWER(BTRIM(COALESCE(relay_groups.status, ''))) IN ('', 'active', 'enabled'))`, true, false).
		Order("id ASC").Limit(limit).Pluck("id", &ids).Error
	return ids, err
}
