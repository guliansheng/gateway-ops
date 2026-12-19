package storage

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// These records are review leads, never a request admission or user status policy.
// Only aggregate counters are persisted; prompts, responses and request identities
// are deliberately absent.
type DistillationWindow struct {
	Start               time.Time `json:"start"`
	End                 time.Time `json:"end"`
	Requests            int       `json:"requests"`
	ActiveMinutes       int       `json:"active_minutes"`
	InputTokens         int64     `json:"input_tokens"` // upstream input, excludes cache tokens
	OutputTokens        int64     `json:"output_tokens"`
	CacheReadTokens     int64     `json:"cache_read_tokens"`
	CacheCreationTokens int64     `json:"cache_creation_tokens"`
}

type DistillationEvidence struct {
	Version         int                    `json:"version"`
	Windows         [2]DistillationWindow  `json:"windows"`
	MinRequests     int                    `json:"min_requests"`
	MinOutputTokens int64                  `json:"min_output_tokens"`
}

type RelayDistillationObservation struct {
	ID             uint       `gorm:"primaryKey" json:"id"`
	RelayStationID uint       `gorm:"not null;uniqueIndex:idx_distillation_window,priority:1;index:idx_distillation_list,priority:1" json:"-"`
	SourceHash     string     `gorm:"size:64;not null;uniqueIndex:idx_distillation_window,priority:2;index:idx_distillation_list,priority:2" json:"-"`
	GroupID        int64      `gorm:"not null;uniqueIndex:idx_distillation_window,priority:3" json:"group_id"`
	UserID         int64      `gorm:"not null;uniqueIndex:idx_distillation_window,priority:4" json:"user_id"`
	WindowStart    time.Time  `gorm:"not null" json:"window_start"`
	WindowEnd      time.Time  `gorm:"not null;uniqueIndex:idx_distillation_window,priority:5;index:idx_distillation_list,priority:3,sort:desc" json:"window_end"`
	EvidenceJSON   string     `gorm:"type:text;not null" json:"-"`
	ReviewStatus   string     `gorm:"size:16;not null;default:pending;check:chk_distillation_review,review_status IN ('pending','dismissed','reviewed')" json:"review_status"`
	ReviewedAt     *time.Time `json:"reviewed_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

func (RelayDistillationObservation) TableName() string { return "relay_distillation_observations" }

var ErrDistillationChanged = errors.New("蒸馏观察配置或来源已变化，请刷新后重试")
var ErrDistillationReviewConflict = errors.New("该记录已被复核或不属于当前站点来源，请刷新后重试")

func (r *RelayStations) SaveDistillationConfig(ctx context.Context, expected RelayStation, raw string) error {
	result := r.db.WithContext(ctx).Model(&RelayStation{}).
		Where("id = ? AND base_url = ? AND api_key_cipher = ? AND COALESCE(distillation_config_json, '') = ?",
			expected.ID, expected.BaseURL, expected.APIKeyCipher, expected.DistillationConfigJSON).
		UpdateColumn("distillation_config_json", raw)
	if result.Error != nil { return result.Error }
	if result.RowsAffected != 1 { return ErrDistillationChanged }
	return nil
}

// Publish checks the immutable scan input while holding a station row lock. A
// concurrent configuration/source save cannot publish old input as current data.
// Repeated scans cannot reset a human review or replace the original evidence.
func (r *RelayStations) PublishDistillationObservations(ctx context.Context, expected RelayStation, records []RelayDistillationObservation) (int, error) {
	if len(records) > 200 { return 0, errors.New("蒸馏观察候选超出本轮上限") }
	for _, record := range records {
		if record.RelayStationID != expected.ID || record.GroupID <= 0 || record.UserID <= 0 || len(record.SourceHash) != 64 ||
			record.WindowEnd.Sub(record.WindowStart) != 30*time.Minute || len(record.EvidenceJSON) > 4096 || !json.Valid([]byte(record.EvidenceJSON)) ||
			record.ReviewStatus != "pending" || record.ReviewedAt != nil {
			return 0, errors.New("蒸馏观察记录无效")
		}
	}
	count := 0
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current RelayStation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "base_url", "api_key_cipher", "distillation_config_json").First(&current, expected.ID).Error; err != nil { return err }
		if current.BaseURL != expected.BaseURL || current.APIKeyCipher != expected.APIKeyCipher || current.DistillationConfigJSON != expected.DistillationConfigJSON { return ErrDistillationChanged }
		for i := range records {
			result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&records[i])
			if result.Error != nil { return result.Error }
			count += int(result.RowsAffected)
		}
		// Keep a bounded review history per station. The newest records are kept,
		// including their original review decision; repeated reads never prune.
		return tx.Exec(`DELETE FROM relay_distillation_observations WHERE relay_station_id = ? AND id IN (
			SELECT id FROM relay_distillation_observations WHERE relay_station_id = ? ORDER BY window_end DESC, id DESC OFFSET 2000
		)`, expected.ID, expected.ID).Error
	})
	if err != nil { return 0, err }
	return count, nil
}

func (r *RelayStations) ListDistillationObservations(ctx context.Context, stationID uint, sourceHash string, groupID int64, limit int) ([]RelayDistillationObservation, bool, error) {
	if limit < 1 || limit > 100 { return nil, false, errors.New("limit 必须在 1 到 100 之间") }
	query := r.db.WithContext(ctx).Where("relay_station_id = ? AND source_hash = ?", stationID, sourceHash)
	if groupID > 0 { query = query.Where("group_id = ?", groupID) }
	var items []RelayDistillationObservation
	if err := query.Order("window_end DESC, id DESC").Limit(limit+1).Find(&items).Error; err != nil { return nil, false, err }
	more := len(items) > limit
	if more { items = items[:limit] }
	if items == nil { items = []RelayDistillationObservation{} }
	return items, more, nil
}

func (r *RelayStations) ReviewDistillationObservation(ctx context.Context, stationID uint, sourceHash string, id uint, status string) (*RelayDistillationObservation, error) {
	if status != "dismissed" && status != "reviewed" { return nil, errors.New("仅支持标记正常业务或已复核") }
	var item RelayDistillationObservation
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		result := tx.Model(&RelayDistillationObservation{}).
			Where("id = ? AND relay_station_id = ? AND source_hash = ? AND review_status = ?", id, stationID, sourceHash, "pending").
			Updates(map[string]any{"review_status": status, "reviewed_at": now})
		if result.Error != nil { return result.Error }
		if result.RowsAffected != 1 { return ErrDistillationReviewConflict }
		return tx.Where("id = ? AND relay_station_id = ? AND source_hash = ?", id, stationID, sourceHash).First(&item).Error
	})
	return &item, err
}
