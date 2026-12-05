package storage

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

const (
	MaxRelayAccountFinancialBatch         = 10000
	MaxRelayAccountFinancialGroupBytes    = 256
	MaxRelayAccountFinancialEvidenceBytes = 128
)

// RelayAccountFinancialBinding is a durable, versioned resolved attribution, not
// an account snapshot. Nil MonitorChannelID explicitly means no association;
// consumers must not fill it from an older version. Value fields and ValidFrom
// never change. DeletedAt is deliberately *time.Time, not gorm.DeletedAt: leaving
// the live upstream account list must not hide or erase financial history.
// SourceKey hashes the normalized station endpoint, never its credentials.
// Evidence is a short machine label, not a name, credential or upstream response.
type RelayAccountFinancialBinding struct {
	ID                 uint       `gorm:"primaryKey"`
	RelayStationID     uint       `gorm:"not null;uniqueIndex:idx_relay_financial_binding_current,priority:1,where:valid_until IS NULL;check:chk_relay_fin_binding_station,relay_station_id > 0"`
	SourceKey          string     `gorm:"size:64;not null;uniqueIndex:idx_relay_financial_binding_current,priority:2,where:valid_until IS NULL;check:chk_relay_fin_binding_source,source_key ~ '^[0-9a-f]{64}$'"`
	AccountExternalID  int64      `gorm:"not null;uniqueIndex:idx_relay_financial_binding_current,priority:3,where:valid_until IS NULL;check:chk_relay_fin_binding_account,account_external_id > 0"`
	MonitorChannelID   *uint      `gorm:"check:chk_relay_fin_binding_channel,monitor_channel_id IS NULL OR monitor_channel_id > 0"`
	UpstreamGroup      string     `gorm:"type:text;not null;check:chk_relay_fin_binding_group,octet_length(upstream_group) <= 256 AND upstream_group !~ '[[:cntrl:]]'"`
	CostMultiplier     *float64   `gorm:"type:double precision;check:chk_relay_fin_binding_multiplier,cost_multiplier IS NULL OR (cost_multiplier >= 0 AND cost_multiplier < 'Infinity'::double precision)"`
	UserChargeExcluded bool       `gorm:"not null"`
	Evidence           string     `gorm:"size:128;not null;check:chk_relay_fin_binding_evidence,evidence ~ '^[-A-Za-z0-9_.:]{0,128}$'"`
	ValidFrom          time.Time  `gorm:"not null;check:chk_relay_fin_binding_from,isfinite(valid_from) AND valid_from >= '0001-01-01'::timestamptz AND valid_from <= now()"`
	ValidUntil         *time.Time `gorm:"check:chk_relay_fin_binding_until,valid_until IS NULL OR (isfinite(valid_until) AND valid_until > valid_from AND valid_until <= now())"`
	DeletedAt          *time.Time `gorm:"check:chk_relay_fin_binding_deleted,deleted_at IS NULL OR (isfinite(deleted_at) AND deleted_at >= valid_from AND deleted_at <= now())"`
	LastObservedAt     time.Time  `gorm:"not null;check:chk_relay_fin_binding_observed,isfinite(last_observed_at) AND last_observed_at >= valid_from AND last_observed_at <= now() AND (valid_until IS NULL OR last_observed_at <= valid_until)"`
}

func (RelayAccountFinancialBinding) TableName() string { return "relay_account_financial_bindings" }

// A per-source watermark also remembers an empty live list. Deriving this only
// from bindings would allow an older first observation to resurrect an account
// after a newer empty observation. It has no account data or foreign keys.
type relayAccountFinancialObservation struct {
	RelayStationID uint      `gorm:"primaryKey;autoIncrement:false;check:chk_relay_fin_observation_station,relay_station_id > 0"`
	SourceKey      string    `gorm:"primaryKey;size:64;check:chk_relay_fin_observation_source,source_key ~ '^[0-9a-f]{64}$'"`
	LastObservedAt time.Time `gorm:"not null;check:chk_relay_fin_observation_time,isfinite(last_observed_at) AND last_observed_at >= '0001-01-01'::timestamptz AND last_observed_at <= now()"`
}

func (relayAccountFinancialObservation) TableName() string {
	return "relay_account_financial_observations"
}

// RelayAccountUsageArchive is one successful, explicit native date query's
// original amounts and capture-time attribution. Records are immutable evidence:
// overlapping queries must never be added together, and an archive is not a
// successful fresh query or a fallback for a failed fresh collection. Since and
// Until describe the represented interval; current-day upstream sampling is not
// atomic and does not claim an exact second-level cutoff. No account names,
// credentials, raw responses or references to ephemeral relay_accounts belong
// here. BindingID may refer to a closed binding, without a cascading foreign key.
type RelayAccountUsageArchive struct {
	ID                 uint      `gorm:"primaryKey;index:idx_relay_usage_archive_account_captured,priority:5,sort:desc"`
	RelayStationID     uint      `gorm:"not null;uniqueIndex:idx_relay_usage_archive_capture,priority:1;index:idx_relay_usage_archive_account_captured,priority:1;check:chk_relay_usage_archive_station,relay_station_id > 0"`
	SourceKey          string    `gorm:"size:64;not null;uniqueIndex:idx_relay_usage_archive_capture,priority:2;index:idx_relay_usage_archive_account_captured,priority:2;check:chk_relay_usage_archive_source,source_key ~ '^[0-9a-f]{64}$'"`
	AccountExternalID  int64     `gorm:"not null;uniqueIndex:idx_relay_usage_archive_capture,priority:3;index:idx_relay_usage_archive_account_captured,priority:3;check:chk_relay_usage_archive_account,account_external_id > 0"`
	BindingID          *uint     `gorm:"check:chk_relay_usage_archive_binding,binding_id IS NULL OR binding_id > 0"`
	QueryKey           string    `gorm:"size:64;not null;uniqueIndex:idx_relay_usage_archive_capture,priority:4;check:chk_relay_usage_archive_query,query_key ~ '^[0-9a-f]{64}$'"`
	Since              time.Time `gorm:"not null;check:chk_relay_usage_archive_since,isfinite(since) AND since >= '0001-01-01'::timestamptz"`
	Until              time.Time `gorm:"not null;check:chk_relay_usage_archive_until,isfinite(until) AND until > since AND until <= captured_at"`
	QueryTimezone      string    `gorm:"size:128;not null;check:chk_relay_usage_archive_timezone,query_timezone <> '' AND query_timezone <> 'Local' AND query_timezone ~ '^[-A-Za-z0-9_+/]+$'"`
	QueryStartDate     string    `gorm:"size:10;not null;check:chk_relay_usage_archive_start,query_start_date ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$' AND query_start_date::date::text = query_start_date"`
	QueryEndDate       string    `gorm:"size:10;not null;check:chk_relay_usage_archive_end,query_end_date ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$' AND query_end_date::date::text = query_end_date AND query_end_date >= query_start_date"`
	CapturedAt         time.Time `gorm:"not null;uniqueIndex:idx_relay_usage_archive_capture,priority:5;index:idx_relay_usage_archive_account_captured,priority:4,sort:desc;check:chk_relay_usage_archive_capture,isfinite(captured_at) AND captured_at >= '0001-01-01'::timestamptz AND captured_at <= now()"`
	UserCharge         float64   `gorm:"type:double precision;not null;check:chk_relay_usage_archive_charge,user_charge >= 0 AND user_charge < 'Infinity'::double precision"`
	BaseCost           float64   `gorm:"type:double precision;not null;check:chk_relay_usage_archive_base,base_cost >= 0 AND base_cost < 'Infinity'::double precision"`
	AccountCost        float64   `gorm:"type:double precision;not null;check:chk_relay_usage_archive_cost,account_cost >= 0 AND account_cost < 'Infinity'::double precision"`
	CostsComplete      bool      `gorm:"not null"`
	MonitorChannelID   *uint     `gorm:"check:chk_relay_usage_archive_channel,monitor_channel_id IS NULL OR monitor_channel_id > 0"`
	UpstreamGroup      string    `gorm:"type:text;not null;check:chk_relay_usage_archive_group,octet_length(upstream_group) <= 256 AND upstream_group !~ '[[:cntrl:]]'"`
	CostMultiplier     *float64  `gorm:"type:double precision;check:chk_relay_usage_archive_multiplier,cost_multiplier IS NULL OR (cost_multiplier >= 0 AND cost_multiplier < 'Infinity'::double precision)"`
	UserChargeExcluded bool      `gorm:"not null"`
	Evidence           string    `gorm:"size:128;not null;check:chk_relay_usage_archive_evidence,evidence ~ '^[-A-Za-z0-9_.:]{0,128}$'"`
}

func (RelayAccountUsageArchive) TableName() string { return "relay_account_usage_archives" }

func validAccountFinancialKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for _, c := range key {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func validAccountFinancialTime(value time.Time) bool {
	return !value.IsZero() && value.Year() >= 1 && value.Year() <= 9999
}

func accountFinancialTime(value time.Time) time.Time {
	// PostgreSQL timestamps have microsecond precision. Normalize before comparing
	// to stored watermarks so replays within the same microsecond stay idempotent.
	return value.UTC().Truncate(time.Microsecond)
}

func validAccountFinancialValues(channelID *uint, group string, multiplier *float64, evidence string) bool {
	if channelID != nil && *channelID == 0 {
		return false
	}
	if multiplier != nil && !validAccountFinancialAmount(*multiplier) {
		return false
	}
	if len(group) > MaxRelayAccountFinancialGroupBytes || !utf8.ValidString(group) || strings.IndexFunc(group, unicode.IsControl) >= 0 || len(evidence) > MaxRelayAccountFinancialEvidenceBytes {
		return false
	}
	for _, c := range evidence {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("-_.:", c)) {
			return false
		}
	}
	return true
}

func validAccountFinancialAmount(value float64) bool {
	return value >= 0 && !math.IsNaN(value) && !math.IsInf(value, 0)
}

func equalAccountFinancialUint(a, b *uint) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func equalAccountFinancialFloat(a, b *float64) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func sameAccountFinancialBinding(a, b RelayAccountFinancialBinding) bool {
	return equalAccountFinancialUint(a.MonitorChannelID, b.MonitorChannelID) && a.UpstreamGroup == b.UpstreamGroup &&
		equalAccountFinancialFloat(a.CostMultiplier, b.CostMultiplier) && a.UserChargeExcluded == b.UserChargeExcluded && a.Evidence == b.Evidence
}

func accountFinancialDB(db *gorm.DB, ctx context.Context) *gorm.DB {
	// Never put caller values into a SQL log on validation/constraint failures.
	return db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
}

func lockAccountFinancialSource(tx *gorm.DB, stationID uint, sourceKey string) error {
	key := sha256.Sum256([]byte(fmt.Sprintf("gatewayops:relay-account-financial:%d:%s", stationID, sourceKey)))
	return tx.Exec("SELECT pg_advisory_xact_lock(?)", int64(binary.BigEndian.Uint64(key[:8]))).Error
}

func requireAccountFinancialStation(tx *gorm.DB, stationID uint) error {
	var station RelayStation
	// Project only the ID; no credentials or account snapshot is read. SHARE
	// keeps a concurrent station soft-delete from racing this financial write.
	return tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("id").First(&station, stationID).Error
}

// SetAccountFinancialSourceKey pins the local account mirror to the endpoint it
// actually represents. Only this marker changes: no credential, timestamp or
// snapshot column is read or overwritten. An empty legacy marker may be
// bootstrapped; switching a non-empty marker requires the caller to have completed
// ReplaceSnapshot successfully and to serialize this with relay observations.
func (r *RelayStations) SetAccountFinancialSourceKey(ctx context.Context, stationID uint, sourceKey string) error {
	if stationID == 0 || !validAccountFinancialKey(sourceKey) {
		return errors.New("invalid account financial source marker")
	}
	return accountFinancialDB(r.db, ctx).Transaction(func(tx *gorm.DB) error {
		// The station row lock serializes marker changes across sources and with
		// financial writes' SHARE lock. Do not take a source advisory lock here:
		// multi-source archive batches may already hold this station's SHARE lock
		// while waiting for another source, creating an inverted lock cycle.
		var station RelayStation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").First(&station, stationID).Error; err != nil {
			return err
		}
		return tx.Model(&RelayStation{}).Where("id = ?", stationID).UpdateColumn("financial_source_key", sourceKey).Error
	})
}

// ObserveAccountFinancialBindings atomically observes one complete source list.
// Every live ID must have exactly one resolved value, including explicit nil
// associations. Caller-provided row IDs and lifecycle timestamps are not copied.
// Older/equal observations are no-ops; historical versions and tombstones remain.
func (r *RelayStations) ObserveAccountFinancialBindings(ctx context.Context, stationID uint, sourceKey string, observed []RelayAccountFinancialBinding, liveAccountIDs []int64, observedAt time.Time) error {
	if stationID == 0 || !validAccountFinancialKey(sourceKey) || !validAccountFinancialTime(observedAt) || observedAt.After(time.Now()) || len(observed) > MaxRelayAccountFinancialBatch || len(liveAccountIDs) > MaxRelayAccountFinancialBatch || len(observed) != len(liveAccountIDs) {
		return errors.New("invalid account financial observation")
	}
	observedAt = accountFinancialTime(observedAt)
	live := make(map[int64]struct{}, len(liveAccountIDs))
	for _, id := range liveAccountIDs {
		if id <= 0 {
			return errors.New("invalid live account financial ID")
		}
		if _, duplicate := live[id]; duplicate {
			return errors.New("duplicate live account financial ID")
		}
		live[id] = struct{}{}
	}
	values := make(map[int64]RelayAccountFinancialBinding, len(observed))
	for _, row := range observed {
		if row.AccountExternalID <= 0 || (row.RelayStationID != 0 && row.RelayStationID != stationID) || (row.SourceKey != "" && row.SourceKey != sourceKey) || !validAccountFinancialValues(row.MonitorChannelID, row.UpstreamGroup, row.CostMultiplier, row.Evidence) {
			return errors.New("invalid account financial binding")
		}
		if _, exists := live[row.AccountExternalID]; !exists {
			return errors.New("account financial binding is not in live list")
		}
		if _, duplicate := values[row.AccountExternalID]; duplicate {
			return errors.New("duplicate account financial binding")
		}
		row.ID, row.RelayStationID, row.SourceKey = 0, stationID, sourceKey
		row.ValidFrom, row.LastObservedAt = observedAt, observedAt
		row.ValidUntil, row.DeletedAt = nil, nil
		values[row.AccountExternalID] = row
	}
	return accountFinancialDB(r.db, ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockAccountFinancialSource(tx, stationID, sourceKey); err != nil {
			return err
		}
		if err := requireAccountFinancialStation(tx, stationID); err != nil {
			return err
		}
		var watermark relayAccountFinancialObservation
		err := tx.Where("relay_station_id = ? AND source_key = ?", stationID, sourceKey).First(&watermark).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && !observedAt.After(watermark.LastObservedAt) {
			return nil
		}
		var current []RelayAccountFinancialBinding
		if err := tx.Where("relay_station_id = ? AND source_key = ? AND valid_until IS NULL", stationID, sourceKey).Order("id ASC").Find(&current).Error; err != nil {
			return err
		}
		for _, previous := range current {
			row, present := values[previous.AccountExternalID]
			delete(values, previous.AccountExternalID)
			// A successful explicit delete can be newer than the last full-list
			// watermark. A stale in-flight list must not clear that tombstone.
			if !observedAt.After(previous.LastObservedAt) || (previous.DeletedAt != nil && !observedAt.After(*previous.DeletedAt)) {
				continue
			}
			if !present {
				if previous.DeletedAt == nil {
					if err := tx.Model(&RelayAccountFinancialBinding{}).Where("id = ?", previous.ID).Update("deleted_at", observedAt).Error; err != nil {
						return err
					}
				}
				continue
			}
			if sameAccountFinancialBinding(previous, row) {
				if err := tx.Model(&RelayAccountFinancialBinding{}).Where("id = ?", previous.ID).Updates(map[string]any{"last_observed_at": observedAt, "deleted_at": nil}).Error; err != nil {
					return err
				}
				continue
			}
			if err := tx.Model(&RelayAccountFinancialBinding{}).Where("id = ?", previous.ID).Update("valid_until", observedAt).Error; err != nil {
				return err
			}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		}
		// Stable insertion order also gives stable IDs for a new complete list.
		ids := make([]int64, 0, len(values))
		for id := range values {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		rows := make([]RelayAccountFinancialBinding, 0, len(ids))
		for _, id := range ids {
			rows = append(rows, values[id])
		}
		if len(rows) > 0 {
			if err := tx.CreateInBatches(&rows, 250).Error; err != nil {
				return err
			}
		}
		watermark = relayAccountFinancialObservation{RelayStationID: stationID, SourceKey: sourceKey, LastObservedAt: observedAt}
		return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "relay_station_id"}, {Name: "source_key"}}, DoUpdates: clause.AssignmentColumns([]string{"last_observed_at"})}).Create(&watermark).Error
	})
}

// ListAccountFinancialBindings reads current versions including tombstones, for
// existing stations only. Source validation is the caller's responsibility: a
// station endpoint can change without erasing its old source's financial rows.
func (r *RelayStations) ListAccountFinancialBindings(ctx context.Context, stationIDs []uint) (map[uint][]RelayAccountFinancialBinding, error) {
	result := make(map[uint][]RelayAccountFinancialBinding)
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if len(stationIDs) > MaxRelayAccountFinancialBatch {
		return result, errors.New("too many account financial stations")
	}
	for _, id := range stationIDs {
		if id == 0 {
			return result, errors.New("invalid account financial station")
		}
	}
	if len(stationIDs) == 0 {
		return result, nil
	}
	var rows []RelayAccountFinancialBinding
	err := accountFinancialDB(r.db, ctx).Where("relay_station_id IN ? AND valid_until IS NULL", stationIDs).
		Where("EXISTS (SELECT 1 FROM relay_stations WHERE relay_stations.id = relay_account_financial_bindings.relay_station_id AND relay_stations.deleted_at IS NULL)").Order("id ASC").Find(&rows).Error
	for _, row := range rows {
		result[row.RelayStationID] = append(result[row.RelayStationID], row)
	}
	return result, err
}

// MarkAccountFinancialDeleted preserves the first deletion timestamp and all
// value fields of the specified current version. Missing account bindings and
// repeated deletes are idempotent, but a missing/deleted station is an error.
func (r *RelayStations) MarkAccountFinancialDeleted(ctx context.Context, stationID uint, sourceKey string, accountID int64, deletedAt time.Time) error {
	if stationID == 0 || accountID <= 0 || !validAccountFinancialKey(sourceKey) || !validAccountFinancialTime(deletedAt) || deletedAt.After(time.Now()) {
		return errors.New("invalid account financial deletion")
	}
	deletedAt = accountFinancialTime(deletedAt)
	return accountFinancialDB(r.db, ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockAccountFinancialSource(tx, stationID, sourceKey); err != nil {
			return err
		}
		if err := requireAccountFinancialStation(tx, stationID); err != nil {
			return err
		}
		var row RelayAccountFinancialBinding
		err := tx.Where("relay_station_id = ? AND source_key = ? AND account_external_id = ? AND valid_until IS NULL", stationID, sourceKey, accountID).First(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.DeletedAt != nil || deletedAt.Before(row.LastObservedAt) {
			return nil
		}
		return tx.Model(&RelayAccountFinancialBinding{}).Where("id = ?", row.ID).Update("deleted_at", deletedAt).Error
	})
}

func accountUsageArchiveDates(timezone, startDate, endDate string) (time.Time, time.Time, error) {
	if timezone == "" || timezone == "Local" || len(timezone) > 128 || strings.TrimSpace(timezone) != timezone || len(startDate) != 10 || len(endDate) != 10 {
		return time.Time{}, time.Time{}, errors.New("invalid account usage date query")
	}
	for _, c := range timezone {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("-_+/", c)) {
			return time.Time{}, time.Time{}, errors.New("invalid account usage timezone")
		}
	}
	location, err := time.LoadLocation(timezone)
	if err != nil {
		return time.Time{}, time.Time{}, errors.New("invalid account usage timezone")
	}
	start, startErr := time.ParseInLocation(time.DateOnly, startDate, location)
	end, endErr := time.ParseInLocation(time.DateOnly, endDate, location)
	if startErr != nil || endErr != nil || start.Format(time.DateOnly) != startDate || end.Format(time.DateOnly) != endDate || !validAccountFinancialTime(start) || end.Before(start) || end.Year() >= 9999 {
		return time.Time{}, time.Time{}, errors.New("invalid account usage query dates")
	}
	return start, end.AddDate(0, 0, 1), nil
}

// AccountUsageArchiveQueryKey hashes the canonical native date query, not a
// display range, station credential or moving current-day timestamp. Start/end
// are YYYY-MM-DD; end is inclusive in the upstream query. No normalization of an
// invalid/non-IANA timezone or ambiguous date is silently performed.
func AccountUsageArchiveQueryKey(timezone, startDate, endDate string) (string, error) {
	if _, _, err := accountUsageArchiveDates(timezone, startDate, endDate); err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(timezone + "\n" + startDate + "\n" + endDate))
	return hex.EncodeToString(digest[:]), nil
}

func prepareAccountUsageArchive(row RelayAccountUsageArchive, now time.Time) (RelayAccountUsageArchive, error) {
	if row.RelayStationID == 0 || row.AccountExternalID <= 0 || !validAccountFinancialKey(row.SourceKey) || !validAccountFinancialKey(row.QueryKey) || (row.BindingID != nil && *row.BindingID == 0) || !validAccountFinancialValues(row.MonitorChannelID, row.UpstreamGroup, row.CostMultiplier, row.Evidence) || !validAccountFinancialAmount(row.UserCharge) || !validAccountFinancialAmount(row.BaseCost) || !validAccountFinancialAmount(row.AccountCost) || !validAccountFinancialTime(row.Since) || !validAccountFinancialTime(row.Until) || !validAccountFinancialTime(row.CapturedAt) || row.CapturedAt.After(now) {
		return row, errors.New("invalid account usage archive")
	}
	start, endExclusive, err := accountUsageArchiveDates(row.QueryTimezone, row.QueryStartDate, row.QueryEndDate)
	if err != nil {
		return row, err
	}
	key, err := AccountUsageArchiveQueryKey(row.QueryTimezone, row.QueryStartDate, row.QueryEndDate)
	if err != nil || row.QueryKey != key || !row.Since.Equal(start) || !row.Until.After(row.Since) || row.Until.After(endExclusive) || row.Until.After(row.CapturedAt) {
		return row, errors.New("invalid account usage archive interval or query key")
	}
	row.ID = 0
	row.Since, row.Until, row.CapturedAt = accountFinancialTime(row.Since), accountFinancialTime(row.Until), accountFinancialTime(row.CapturedAt)
	if !row.Until.After(row.Since) {
		return row, errors.New("account usage archive interval below timestamp precision")
	}
	return row, nil
}

func archiveAccountFinancialBinding(row RelayAccountUsageArchive) RelayAccountFinancialBinding {
	return RelayAccountFinancialBinding{MonitorChannelID: row.MonitorChannelID, UpstreamGroup: row.UpstreamGroup,
		CostMultiplier: row.CostMultiplier, UserChargeExcluded: row.UserChargeExcluded, Evidence: row.Evidence}
}

func sameAccountUsageArchiveAttribution(a, b RelayAccountUsageArchive) bool {
	return equalAccountFinancialUint(a.BindingID, b.BindingID) && sameAccountFinancialBinding(archiveAccountFinancialBinding(a), archiveAccountFinancialBinding(b))
}

func keepAccountUsageArchive(row, latest RelayAccountUsageArchive) bool {
	if !row.CapturedAt.After(latest.CapturedAt) {
		return false
	}
	if !sameAccountUsageArchiveAttribution(row, latest) {
		return true
	}
	// Until moves every refresh of an open date query. It must not turn an
	// unchanged amount projection into an unbounded series of identical rows.
	if row.UserCharge == latest.UserCharge && row.BaseCost == latest.BaseCost && row.AccountCost == latest.AccountCost && row.CostsComplete == latest.CostsComplete {
		return false
	}
	_, endExclusive, _ := accountUsageArchiveDates(row.QueryTimezone, row.QueryStartDate, row.QueryEndDate)
	return !row.CapturedAt.Before(endExclusive) || row.CapturedAt.Sub(latest.CapturedAt) >= time.Hour
}

type accountFinancialSource struct {
	stationID uint
	sourceKey string
}

type accountUsageArchiveKey struct {
	accountID int64
	queryKey  string
}

// SaveAccountUsageArchives validates the complete batch before writing, then
// serializes each station/source in one transaction. Unchanged same-query
// amounts/attribution are deduplicated; changing open-query amounts are sampled
// at most hourly. Attribution changes and changed final closed-day values can
// be appended immediately. A failed fresh query must not call this with zeros.
func (r *RelayStations) SaveAccountUsageArchives(ctx context.Context, records []RelayAccountUsageArchive) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(records) > MaxRelayAccountFinancialBatch {
		return errors.New("too many account usage archives")
	}
	if len(records) == 0 {
		return nil
	}
	groups := make(map[accountFinancialSource][]RelayAccountUsageArchive)
	bindingIDs := make(map[uint]struct{})
	now := time.Now()
	for _, original := range records {
		row, err := prepareAccountUsageArchive(original, now)
		if err != nil {
			return err
		}
		scope := accountFinancialSource{row.RelayStationID, row.SourceKey}
		groups[scope] = append(groups[scope], row)
		if row.BindingID != nil {
			bindingIDs[*row.BindingID] = struct{}{}
		}
	}
	scopes := make([]accountFinancialSource, 0, len(groups))
	for scope := range groups {
		scopes = append(scopes, scope)
	}
	sort.Slice(scopes, func(i, j int) bool {
		if scopes[i].stationID != scopes[j].stationID {
			return scopes[i].stationID < scopes[j].stationID
		}
		return scopes[i].sourceKey < scopes[j].sourceKey
	})
	return accountFinancialDB(r.db, ctx).Transaction(func(tx *gorm.DB) error {
		// Stable lock order prevents cross-station batches deadlocking.
		for i, scope := range scopes {
			if err := lockAccountFinancialSource(tx, scope.stationID, scope.sourceKey); err != nil {
				return err
			}
			if i == 0 || scope.stationID != scopes[i-1].stationID {
				if err := requireAccountFinancialStation(tx, scope.stationID); err != nil {
					return err
				}
			}
		}
		bindings := make(map[uint]RelayAccountFinancialBinding, len(bindingIDs))
		if len(bindingIDs) > 0 {
			ids := make([]uint, 0, len(bindingIDs))
			for id := range bindingIDs {
				ids = append(ids, id)
			}
			var rows []RelayAccountFinancialBinding
			if err := tx.Where("id IN ?", ids).Find(&rows).Error; err != nil {
				return err
			}
			for _, row := range rows {
				bindings[row.ID] = row
			}
		}
		for _, scope := range scopes {
			rows := groups[scope]
			accounts, queries := make(map[int64]struct{}), make(map[string]struct{})
			for _, row := range rows {
				accounts[row.AccountExternalID], queries[row.QueryKey] = struct{}{}, struct{}{}
				if row.BindingID != nil {
					binding, ok := bindings[*row.BindingID]
					if !ok || binding.RelayStationID != scope.stationID || binding.SourceKey != scope.sourceKey || binding.AccountExternalID != row.AccountExternalID || !sameAccountFinancialBinding(binding, archiveAccountFinancialBinding(row)) {
						return errors.New("account usage archive binding does not match attribution")
					}
				}
			}
			accountIDs := make([]int64, 0, len(accounts))
			queryKeys := make([]string, 0, len(queries))
			for id := range accounts {
				accountIDs = append(accountIDs, id)
			}
			for key := range queries {
				queryKeys = append(queryKeys, key)
			}
			var previous []RelayAccountUsageArchive
			if err := tx.Raw(`SELECT DISTINCT ON (account_external_id, query_key) * FROM relay_account_usage_archives
				WHERE relay_station_id = ? AND source_key = ? AND account_external_id IN ? AND query_key IN ?
				ORDER BY account_external_id, query_key, captured_at DESC, id DESC`, scope.stationID, scope.sourceKey, accountIDs, queryKeys).Scan(&previous).Error; err != nil {
				return err
			}
			latest := make(map[accountUsageArchiveKey]RelayAccountUsageArchive, len(previous))
			for _, row := range previous {
				latest[accountUsageArchiveKey{row.AccountExternalID, row.QueryKey}] = row
			}
			sort.SliceStable(rows, func(i, j int) bool { return rows[i].CapturedAt.Before(rows[j].CapturedAt) })
			pending := make([]RelayAccountUsageArchive, 0, len(rows))
			for _, row := range rows {
				key := accountUsageArchiveKey{row.AccountExternalID, row.QueryKey}
				if old, ok := latest[key]; ok && !keepAccountUsageArchive(row, old) {
					continue
				}
				pending = append(pending, row)
				latest[key] = row
			}
			if len(pending) > 0 {
				if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "relay_station_id"}, {Name: "source_key"}, {Name: "account_external_id"}, {Name: "query_key"}, {Name: "captured_at"}}, DoNothing: true}).CreateInBatches(&pending, 250).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// ListAccountUsageArchives is bounded management history, newest first with a
// stable ID tie-breaker. It never aggregates or supplies fresh collection data.
// Removed stations are filtered, not deleted from the financial history tables.
func (r *RelayStations) ListAccountUsageArchives(ctx context.Context, stationID uint, sourceKey string, accountID int64, limit int) ([]RelayAccountUsageArchive, error) {
	if stationID == 0 || accountID <= 0 || !validAccountFinancialKey(sourceKey) || limit < 1 || limit > 200 {
		return nil, errors.New("invalid account usage archive query")
	}
	var rows []RelayAccountUsageArchive
	err := accountFinancialDB(r.db, ctx).Where("relay_station_id = ? AND source_key = ? AND account_external_id = ?", stationID, sourceKey, accountID).
		Where("EXISTS (SELECT 1 FROM relay_stations WHERE relay_stations.id = relay_account_usage_archives.relay_station_id AND relay_stations.deleted_at IS NULL)").Order("captured_at DESC, id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// The SQL migration and AutoMigrate install the same guards. These triggers make
// immutable financial values an actual database invariant, even if a future
// caller accidentally uses Save/Updates/Delete instead of the history methods.
const relayAccountFinancialHistoryGuardsSQL = `
CREATE OR REPLACE FUNCTION gatewayops_guard_account_financial_binding() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'account financial bindings are durable history';
    END IF;
    IF ROW(NEW.id, NEW.relay_station_id, NEW.source_key, NEW.account_external_id,
        NEW.monitor_channel_id, NEW.upstream_group, NEW.cost_multiplier,
        NEW.user_charge_excluded, NEW.evidence, NEW.valid_from)
        IS DISTINCT FROM ROW(OLD.id, OLD.relay_station_id, OLD.source_key, OLD.account_external_id,
        OLD.monitor_channel_id, OLD.upstream_group, OLD.cost_multiplier,
        OLD.user_charge_excluded, OLD.evidence, OLD.valid_from) THEN
        RAISE EXCEPTION 'account financial binding values are immutable';
    END IF;
    IF OLD.valid_until IS NOT NULL AND NEW.valid_until IS DISTINCT FROM OLD.valid_until THEN
        RAISE EXCEPTION 'closed account financial bindings cannot be reopened';
    END IF;
    IF NEW.last_observed_at < OLD.last_observed_at THEN
        RAISE EXCEPTION 'account financial observation cannot move backwards';
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS trg_relay_account_financial_binding_guard ON relay_account_financial_bindings;
CREATE TRIGGER trg_relay_account_financial_binding_guard
    BEFORE UPDATE OR DELETE ON relay_account_financial_bindings
    FOR EACH ROW EXECUTE FUNCTION gatewayops_guard_account_financial_binding();
CREATE OR REPLACE FUNCTION gatewayops_guard_account_usage_archive() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'account usage archives are durable history';
    END IF;
    IF NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'account usage archives are immutable';
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS trg_relay_account_usage_archive_guard ON relay_account_usage_archives;
CREATE TRIGGER trg_relay_account_usage_archive_guard
    BEFORE UPDATE OR DELETE ON relay_account_usage_archives
    FOR EACH ROW EXECUTE FUNCTION gatewayops_guard_account_usage_archive();
`

func migrateRelayAccountFinancialHistory(db *gorm.DB) error {
	return db.Exec(relayAccountFinancialHistoryGuardsSQL).Error
}
