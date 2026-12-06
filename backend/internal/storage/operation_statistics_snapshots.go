package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

const MaxOperationStatisticsSnapshotBytes = 1 << 20

// OperationStatisticsSnapshot stores only the latest complete aggregate projection
// per range. Credentials, account lists and raw upstream logs do not belong here.
// Completeness and the payload's financial metadata are validated by the service.
type OperationStatisticsSnapshot struct {
	ID              uint      `gorm:"primaryKey"`
	RangeKey        string    `gorm:"size:16;not null;uniqueIndex:idx_operation_statistics_range;check:chk_operation_statistics_range,range_key IN ('today','yesterday','24h','7d','30d','all')"`
	SnapshotVersion int       `gorm:"not null;default:1;check:chk_operation_statistics_version,snapshot_version = 1"`
	SnapshotJSON    string    `gorm:"type:text;not null;check:chk_operation_statistics_json,octet_length(snapshot_json) BETWEEN 1 AND 1048576 AND json_typeof(snapshot_json::json) = 'object'"`
	SnapshotAt      time.Time `gorm:"not null;index;check:chk_operation_statistics_time,snapshot_at > TIMESTAMPTZ '0001-01-01 00:00:00+00' AND snapshot_at < TIMESTAMPTZ '10000-01-01 00:00:00+00' AND snapshot_at <= CURRENT_TIMESTAMP"`
}

func (OperationStatisticsSnapshot) TableName() string { return "operation_statistics_snapshots" }

type OperationStatisticsSnapshots struct{ db *gorm.DB }

func NewOperationStatisticsSnapshots(db *gorm.DB) *OperationStatisticsSnapshots {
	return &OperationStatisticsSnapshots{db: db}
}

func validOperationStatisticsRange(rangeKey string) bool {
	switch rangeKey {
	case "today", "yesterday", "24h", "7d", "30d", "all":
		return true
	default:
		return false
	}
}

func validOperationStatisticsTime(at, now time.Time) bool {
	return at.After(time.Time{}) && at.UTC().Year() <= 9999 && !at.After(now)
}

func validOperationStatisticsJSON(payload string) bool {
	if len(payload) == 0 || len(payload) > MaxOperationStatisticsSnapshotBytes || !utf8.ValidString(payload) {
		return false
	}
	var object map[string]json.RawMessage
	return json.Unmarshal([]byte(payload), &object) == nil && object != nil
}

// Load never expires complete historical displays by age. The original capture
// time and JSON are returned unchanged; the service validates their contents.
func (r *OperationStatisticsSnapshots) Load(ctx context.Context, rangeKey string, now time.Time) (*OperationStatisticsSnapshot, error) {
	if !validOperationStatisticsRange(rangeKey) || !validOperationStatisticsTime(now, now) {
		return nil, errors.New("invalid operation statistics snapshot key")
	}
	var row OperationStatisticsSnapshot
	err := r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).
		Where("range_key = ? AND snapshot_version = 1 AND snapshot_at > ? AND snapshot_at <= ?", rangeKey, time.Time{}, now).
		Where("octet_length(snapshot_json) BETWEEN 1 AND ?", MaxOperationStatisticsSnapshotBytes).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Defend old schemas and faulty drivers as well as the SQL predicates.
	if row.RangeKey != rangeKey || row.SnapshotVersion != 1 || !validOperationStatisticsTime(row.SnapshotAt, now) || !validOperationStatisticsJSON(row.SnapshotJSON) {
		return nil, errors.New("invalid operation statistics snapshot")
	}
	return &row, nil
}

// Save publishes only strictly newer captures. Equal-time retries and delayed
// writers cannot replace the current complete projection or its original time.
func (r *OperationStatisticsSnapshots) Save(ctx context.Context, row OperationStatisticsSnapshot) error {
	if !validOperationStatisticsRange(row.RangeKey) || row.SnapshotVersion != 1 || !validOperationStatisticsTime(row.SnapshotAt, time.Now()) || !validOperationStatisticsJSON(row.SnapshotJSON) {
		return errors.New("invalid operation statistics snapshot")
	}
	// The range, rather than an externally supplied primary key, owns the row.
	row.ID = 0
	return r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "range_key"}},
		DoUpdates: clause.AssignmentColumns([]string{"snapshot_version", "snapshot_json", "snapshot_at"}),
		Where:     clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "EXCLUDED.snapshot_at > operation_statistics_snapshots.snapshot_at"}}},
	}).Create(&row).Error
}

// OperationStatisticsLocal is a consistent, credential-free local projection.
// Revision covers global financial facts, including facts outside this interval,
// so callers can compare before/after collection without timestamp watermarks.
type OperationStatisticsLocal struct {
	Ledger    LedgerSummary
	Breakdown []LedgerCategorySummary
	LocalPool LocalAccountSummary
	Revision  string
}

// ReadStatisticsLocal reads ledger [since, until) and the global local-account
// pool in one read-only repeatable-read view. A zero since means all history; a
// zero until leaves the upper end open, matching LedgerSummaryRange.
func (o *Operations) ReadStatisticsLocal(ctx context.Context, since, until time.Time) (OperationStatisticsLocal, error) {
	var result OperationStatisticsLocal
	err := o.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		result.Ledger, result.Breakdown, err = NewOperations(tx).LedgerSummaryRange(since, until)
		if err != nil {
			return err
		}
		if err := tx.Model(&LocalAccount{}).Select(`
			COUNT(*) AS total_count,
			COUNT(*) FILTER (WHERE status = 'ready') AS ready_count,
			COUNT(*) FILTER (WHERE status = 'deployed') AS deployed_count,
			COUNT(*) FILTER (WHERE status = 'disabled') AS disabled_count,
			COUNT(*) FILTER (WHERE relay_station_id IS NULL OR relay_account_external_id IS NULL) AS unlinked_count,
			COALESCE(SUM(purchase_cost), 0) AS purchase_cost,
			COALESCE(SUM(CASE WHEN status NOT IN ('retired') THEN purchase_cost ELSE 0 END), 0) AS active_purchase_cost,
			COALESCE(SUM(CASE WHEN status NOT IN ('retired') THEN expected_quota ELSE 0 END), 0) AS expected_quota
		`).Scan(&result.LocalPool).Error; err != nil {
			return err
		}
		var revision struct{ Digest string }
		if err := tx.Raw(operationStatisticsRevisionSQL).Scan(&revision).Error; err != nil {
			return err
		}
		if revision.Digest == "" {
			return errors.New("missing operation statistics local revision")
		}
		digest := sha256.Sum256([]byte(revision.Digest))
		result.Revision = hex.EncodeToString(digest[:])
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return OperationStatisticsLocal{}, err
	}
	return result, nil
}

// Hash each complete financial fact inside PostgreSQL, then accumulate four
// unsigned 32-bit limbs as NUMERIC sums. Unlike string_agg, memory/result size is
// fixed; unlike count/max(updated_at), changes to non-max rows and equal-total
// edits remain observable. No account identity, description or credential is
// selected. Numeric SUM avoids overflow as the ledger grows. Epoch timestamps
// avoid session-timezone-dependent digests. Display-neutral metadata is omitted.
const operationStatisticsRevisionSQL = `
	WITH financial_facts AS (
		SELECT md5(jsonb_build_array('ledger', id, direction, category, amount,
			EXTRACT(EPOCH FROM occurred_at))::text) AS digest
		FROM operation_ledger_entries
		UNION ALL
		SELECT md5(jsonb_build_array('pool', id, status, purchase_cost, expected_quota,
			(relay_station_id IS NULL OR relay_account_external_id IS NULL))::text) AS digest
		FROM local_accounts
	)
	SELECT concat_ws(':', 'operation-statistics-v1', COUNT(*)::text,
		COALESCE(SUM(('x' || substr(digest, 1, 8))::bit(32)::bigint), 0)::text,
		COALESCE(SUM(('x' || substr(digest, 9, 8))::bit(32)::bigint), 0)::text,
		COALESCE(SUM(('x' || substr(digest, 17, 8))::bit(32)::bigint), 0)::text,
		COALESCE(SUM(('x' || substr(digest, 25, 8))::bit(32)::bigint), 0)::text) AS digest
	FROM financial_facts
`
