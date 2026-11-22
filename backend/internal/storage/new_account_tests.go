package storage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// NewAccountTestsSettings and SeenRelayAccount deliberately do not reference
// snapshot row IDs: a successful sync deletes and recreates relay_accounts.
type NewAccountTestsSettings struct {
	StationID           uint   `gorm:"primaryKey;autoIncrement:false"`
	DegradationEnabled  bool   `gorm:"not null;default:false"`
	CacheEnabled        bool   `gorm:"not null;default:false"`
	DegradationJSON     string `gorm:"type:text;not null"`
	CacheJSON           string `gorm:"type:text;not null"`
	ProfilesJSON        string `gorm:"type:text;not null;default:''"`
	BaselineInitialized bool   `gorm:"not null;default:false"`
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

func (NewAccountTestsSettings) TableName() string { return "new_account_tests_settings" }

type SeenRelayAccount struct {
	StationID         uint  `gorm:"primaryKey;autoIncrement:false"`
	AccountExternalID int64 `gorm:"primaryKey;autoIncrement:false"`
	CreatedAt         time.Time
}

func (SeenRelayAccount) TableName() string { return "seen_relay_accounts" }

type NewAccountCacheTemplate struct {
	Model    string `json:"model"`
	Protocol string `json:"protocol"`
	Rounds   int    `json:"rounds"`
}
type NewAccountTestsConfig struct {
	DegradationEnabled bool                             `json:"degradation_enabled"`
	CacheEnabled       bool                             `json:"cache_enabled"`
	Degradation        AccountDegradationConfig         `json:"degradation"`
	Cache              NewAccountCacheTemplate          `json:"cache"`
	Profiles           map[string]NewAccountTestProfile `json:"profiles"`
}

var ErrInvalidNewAccountTests = errors.New("新增账号自动测试配置无效")

func (s NewAccountTestsSettings) config() (NewAccountTestsConfig, error) {
	c := DefaultNewAccountTestsConfig()
	c.DegradationEnabled, c.CacheEnabled = s.DegradationEnabled, s.CacheEnabled
	if s.DegradationJSON != "" {
		if err := json.Unmarshal([]byte(s.DegradationJSON), &c.Degradation); err != nil {
			return c, err
		}
	}
	if s.CacheJSON != "" {
		if err := json.Unmarshal([]byte(s.CacheJSON), &c.Cache); err != nil {
			return c, err
		}
	}
	c.Profiles = nil // Empty column is legacy, not an explicit empty selection.
	if s.ProfilesJSON != "" {
		if err := json.Unmarshal([]byte(s.ProfilesJSON), &c.Profiles); err != nil || c.Profiles == nil {
			return c, ErrInvalidNewAccountTests
		}
	}
	return NormalizeNewAccountTestsConfig(c)
}
func (r *RelayStations) NewAccountTestsConfig(ctx context.Context, stationID uint) (NewAccountTestsConfig, error) {
	var station RelayStation
	if err := r.db.WithContext(ctx).Select("id").First(&station, stationID).Error; err != nil {
		return DefaultNewAccountTestsConfig(), err
	}
	var s NewAccountTestsSettings
	err := r.db.WithContext(ctx).First(&s, "station_id = ?", stationID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return DefaultNewAccountTestsConfig(), nil
	}
	if err != nil {
		return DefaultNewAccountTestsConfig(), err
	}
	return s.config()
}

// lockNewAccountTests serializes policy changes, baseline creation and snapshots
// on the durable station row, even before any settings row exists.
func lockNewAccountTests(tx *gorm.DB, stationID uint) (RelayStation, NewAccountTestsSettings, error) {
	var station RelayStation
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "last_synced_at").First(&station, stationID).Error; err != nil {
		return station, NewAccountTestsSettings{}, err
	}
	seed := NewAccountTestsSettings{StationID: stationID, DegradationJSON: "{}", CacheJSON: "{}"}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&seed).Error; err != nil {
		return station, seed, err
	}
	var settings NewAccountTestsSettings
	err := tx.First(&settings, "station_id = ?", stationID).Error
	return station, settings, err
}
func baselineNewAccountTests(tx *gorm.DB, station RelayStation, settings *NewAccountTestsSettings) error {
	if settings.BaselineInitialized {
		return nil
	}
	if err := tx.Exec(`INSERT INTO seen_relay_accounts (station_id, account_external_id, created_at) SELECT relay_station_id, external_id, CURRENT_TIMESTAMP FROM relay_accounts WHERE relay_station_id = ? ON CONFLICT DO NOTHING`, station.ID).Error; err != nil {
		return err
	}
	if station.LastSyncedAt != nil {
		settings.BaselineInitialized = true
	}
	return nil
}
func (r *RelayStations) SaveNewAccountTestsConfig(ctx context.Context, stationID uint, c NewAccountTestsConfig) (NewAccountTestsConfig, error) {
	c, err := NormalizeNewAccountTestsConfig(c)
	if err != nil {
		return c, err
	}
	degradation, _ := json.Marshal(c.Degradation)
	cache, _ := json.Marshal(c.Cache)
	profiles, _ := json.Marshal(c.Profiles)
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		station, settings, err := lockNewAccountTests(tx, stationID)
		if err != nil {
			return err
		}
		if err := baselineNewAccountTests(tx, station, &settings); err != nil {
			return err
		}
		if err := tx.Model(&settings).Updates(map[string]any{"degradation_enabled": c.DegradationEnabled, "cache_enabled": c.CacheEnabled, "degradation_json": string(degradation), "cache_json": string(cache), "profiles_json": string(profiles), "baseline_initialized": settings.BaselineInitialized}).Error; err != nil {
			return err
		}
		// Cancel only pending work whose own feature/type was deselected. Running
		// paid work is never reset, and template edits never retarget queued jobs.
		for _, feature := range []string{"degradation", "cache"} {
			var enabledPlatforms []string
			for platform, profile := range c.Profiles {
				if feature == "degradation" && c.DegradationEnabled && profile.DegradationEnabled || feature == "cache" && c.CacheEnabled && profile.CacheEnabled {
					enabledPlatforms = append(enabledPlatforms, platform)
				}
			}
			var model any = &AccountDegradationTask{}
			if feature == "cache" {
				model = &AccountCacheTask{}
			}
			query := tx.Model(model).Where("station_id = ? AND status = ?", stationID, "pending")
			if len(enabledPlatforms) > 0 {
				query = query.Where("account_platform NOT IN ?", enabledPlatforms)
			}
			if err := query.Updates(map[string]any{"status": "cancelled", "finished_at": time.Now(), "reason": "该账号类型的自动测试已关闭；未发送请求"}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return c, err
}

// Called inside ReplaceSnapshot's transaction, before changing any snapshot.
// A failed snapshot rolls back seen IDs and all paid-work intents together.
func trackNewAccountTests(tx *gorm.DB, stationID uint, accounts []RelayAccount, now time.Time) error {
	station, settings, err := lockNewAccountTests(tx, stationID)
	if err != nil {
		return err
	}
	if err := baselineNewAccountTests(tx, station, &settings); err != nil {
		return err
	}
	config, err := settings.config()
	if err != nil {
		return err
	}
	for _, account := range accounts {
		if account.ExternalID <= 0 {
			continue
		}
		seen := SeenRelayAccount{StationID: stationID, AccountExternalID: account.ExternalID, CreatedAt: now}
		inserted := tx.Clauses(clause.OnConflict{DoNothing: true}, clause.Returning{Columns: []clause.Column{{Name: "account_external_id"}}}).Create(&seen)
		if inserted.Error != nil {
			return inserted.Error
		}
		if inserted.RowsAffected == 0 || !settings.BaselineInitialized {
			continue
		}
		platform := strings.ToLower(strings.TrimSpace(account.Platform))
		profile, selected := config.Profiles[platform]
		if !selected {
			continue
		}
		if config.DegradationEnabled && profile.DegradationEnabled {
			// Independent once-only intent: NEVER insert/update a recurring
			// AccountDegradationConfig, including an existing manual schedule.
			template := profile.Degradation
			template.Enabled = false
			raw, err := json.Marshal(template)
			if err != nil {
				return err
			}
			task := AccountDegradationTask{StationID: stationID, AccountExternalID: account.ExternalID, AccountPlatform: platform, Model: template.Model, Protocol: template.Protocol, TemplateJSON: string(raw), Status: "pending", CreatedAt: now}
			if !newAccountCacheSupported(account) {
				task.Status, task.Reason, task.FinishedAt = "skipped", "自动降智测试仅支持原生 API Key 账号；未发送请求", &now
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&task).Error; err != nil {
				return err
			}
		}
		if config.CacheEnabled && profile.CacheEnabled {
			task := AccountCacheTask{StationID: stationID, AccountExternalID: account.ExternalID, AccountPlatform: platform, Model: profile.Cache.Model, Protocol: profile.Cache.Protocol, Rounds: profile.Cache.Rounds, Status: "pending", CreatedAt: now}
			if !newAccountCacheSupported(account) {
				task.Status = "skipped"
				task.Reason = "当前自动缓存测试仅支持 OpenAI 或 Claude（Anthropic）API Key 账号；未发送请求"
				task.FinishedAt = &now
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&task).Error; err != nil {
				return err
			}
		}
	}
	return tx.Model(&settings).Update("baseline_initialized", true).Error
}
func newAccountCacheSupported(a RelayAccount) bool {
	platform := strings.ToLower(strings.TrimSpace(a.Platform))
	return strings.EqualFold(strings.TrimSpace(a.Type), "apikey") && (platform == "openai" || platform == "anthropic")
}

// running is an at-most-once terminal claim, not a reclaimable lease. A crash
// may leave it uncertain, but must never silently repeat a potentially paid run.
type AccountCacheTask struct {
	ID                uint       `gorm:"primaryKey" json:"-"`
	StationID         uint       `gorm:"not null;uniqueIndex:idx_account_cache_task_scope" json:"-"`
	AccountExternalID int64      `gorm:"not null;uniqueIndex:idx_account_cache_task_scope" json:"account_id"`
	AccountPlatform   string     `gorm:"size:24;not null;default:''" json:"account_type"`
	Model             string     `gorm:"size:256;not null" json:"model"`
	Protocol          string     `gorm:"size:16;not null" json:"protocol"`
	Rounds            int        `gorm:"not null;default:3" json:"rounds"`
	Status            string     `gorm:"size:24;not null;index:idx_account_cache_task_pending" json:"status"`
	Reason            string     `gorm:"type:text" json:"reason,omitempty"`
	ResultJSON        string     `gorm:"type:text" json:"-"`
	CreatedAt         time.Time  `json:"created_at"`
	StartedAt         *time.Time `json:"started_at,omitempty"`
	FinishedAt        *time.Time `json:"finished_at,omitempty"`
	UpdatedAt         time.Time  `json:"-"`
}

func (AccountCacheTask) TableName() string { return "account_cache_tasks" }

func (r *RelayStations) ClaimNewAccountCacheTasks(ctx context.Context, limit int) ([]AccountCacheTask, error) {
	tasks := []AccountCacheTask{}
	if limit <= 0 {
		return tasks, nil
	}
	if limit > 2 {
		limit = 2
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Terminate uncertain interrupted runs, in a bounded batch, but never
		// reclaim them for execution. Ten minutes exceeds the full run budget.
		stale := tx.Model(&AccountCacheTask{}).Select("id").Where("status = ? AND started_at < ?", "running", time.Now().Add(-10*time.Minute)).Order("id ASC").Limit(2).Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		if err := tx.Model(&AccountCacheTask{}).Where("id IN (?)", stale).Updates(map[string]any{"status": "failed", "reason": "自动缓存任务已中断，执行结果不确定；为避免重复费用不会自动重试", "finished_at": time.Now()}).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).Where("status = ?", "pending").Order("id ASC").Limit(limit).Find(&tasks).Error; err != nil {
			return err
		}
		for i := range tasks {
			now := time.Now()
			tasks[i].Status = "running"
			tasks[i].StartedAt = &now
			if err := tx.Model(&tasks[i]).Where("status = ?", "pending").Updates(map[string]any{"status": "running", "started_at": now}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return tasks, err
}

// Validate just before invoking the existing bounded executor. No model or
// account-quality writes happen here. Missing/deleted targets safely terminate.
func (r *RelayStations) NewAccountCacheTaskAllowed(ctx context.Context, task AccountCacheTask) (bool, string, error) {
	return r.newAccountTaskAllowed(ctx, task.StationID, task.AccountExternalID, task.AccountPlatform, "cache")
}
func (r *RelayStations) FinishNewAccountCacheTask(ctx context.Context, task AccountCacheTask, status, reason, result string) error {
	if status != "pending" && status != "completed" && status != "failed" && status != "skipped" {
		return errors.New("invalid automatic cache task status")
	}
	updates := map[string]any{"status": status, "reason": reason, "result_json": result, "finished_at": time.Now()}
	if status == "pending" {
		// Busy is the only retry: the executor guarantees it made no request.
		// Use the same station lock as PUT so closing the switch cannot race
		// cancellation and accidentally restore a pending task afterwards.
		return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var station RelayStation
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").First(&station, task.StationID).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			allowed := false
			if err == nil {
				allowed, _, err = (&RelayStations{db: tx}).NewAccountCacheTaskAllowed(ctx, task)
				if err != nil {
					return err
				}
			}
			if !allowed {
				updates["status"] = "skipped"
				updates["reason"] = "策略关闭或账号不可用；未发送请求"
			} else {
				updates["finished_at"] = nil
				updates["started_at"] = nil
			}
			return tx.Model(&AccountCacheTask{}).Where("id = ? AND status = ?", task.ID, "running").Updates(updates).Error
		})
	}
	return r.db.WithContext(ctx).Model(&AccountCacheTask{}).Where("id = ? AND status = ?", task.ID, "running").Updates(updates).Error
}
func (r *RelayStations) LatestNewAccountCacheTask(ctx context.Context, stationID uint, accountID int64) (*AccountCacheTask, error) {
	var station RelayStation
	if err := r.db.WithContext(ctx).Select("id").First(&station, stationID).Error; err != nil {
		return nil, err
	}
	var task AccountCacheTask
	// Pending/running tasks must be observable too; a nil result means no task,
	// not merely that an existing once-only task has yet to finish.
	err := r.db.WithContext(ctx).Where("station_id = ? AND account_external_id = ?", stationID, accountID).First(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &task, err
}
