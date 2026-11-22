package storage

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AccountDegradationTask is a non-reclaimable once-only intent, not a schedule.
// Its template/type/model are immutable snapshots of the authorization at sync.
type AccountDegradationTask struct {
	ID                uint       `gorm:"primaryKey" json:"-"`
	StationID         uint       `gorm:"not null;uniqueIndex:idx_account_degradation_task_scope" json:"-"`
	AccountExternalID int64      `gorm:"not null;uniqueIndex:idx_account_degradation_task_scope" json:"account_id"`
	AccountPlatform   string     `gorm:"size:24;not null;default:''" json:"account_type"`
	Model             string     `gorm:"size:256;not null" json:"model"`
	Protocol          string     `gorm:"size:16;not null" json:"protocol"`
	TemplateJSON      string     `gorm:"type:text;not null" json:"-"`
	Status            string     `gorm:"size:24;not null;index:idx_account_degradation_task_pending" json:"status"`
	Reason            string     `gorm:"type:text" json:"reason,omitempty"`
	ResultID          uint       `gorm:"not null;default:0" json:"result_id,omitempty"`
	ResultJSON        string     `gorm:"type:text" json:"-"`
	CreatedAt         time.Time  `json:"created_at"`
	StartedAt         *time.Time `json:"started_at,omitempty"`
	FinishedAt        *time.Time `json:"finished_at,omitempty"`
	UpdatedAt         time.Time  `json:"-"`
}

func (AccountDegradationTask) TableName() string { return "account_degradation_tasks" }

func (r *RelayStations) ClaimNewAccountDegradationTasks(ctx context.Context, limit int) ([]AccountDegradationTask, error) {
	tasks := []AccountDegradationTask{}
	if limit <= 0 {
		return tasks, nil
	}
	if limit > 2 {
		limit = 2
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// One run (including both questions) is bounded to ten minutes. Interrupted
		// claims become terminal unknown failures; never execute/reclaim them again.
		stale := tx.Model(&AccountDegradationTask{}).Select("id").Where("status = ? AND started_at < ?", "running", time.Now().Add(-15*time.Minute)).Order("id ASC").Limit(2).Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		if err := tx.Model(&AccountDegradationTask{}).Where("id IN (?)", stale).Updates(map[string]any{"status": "failed", "reason": "自动降智任务已中断，执行结果不确定；为避免重复费用不会自动重试", "finished_at": time.Now()}).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).Where("status = ?", "pending").Order("id ASC").Limit(limit).Find(&tasks).Error; err != nil {
			return err
		}
		for i := range tasks {
			now := time.Now()
			tasks[i].Status, tasks[i].StartedAt = "running", &now
			if err := tx.Model(&tasks[i]).Where("status = ?", "pending").Updates(map[string]any{"status": "running", "started_at": now}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return tasks, err
}

func (r *RelayStations) newAccountTaskAllowed(ctx context.Context, stationID uint, accountID int64, platform, feature string) (bool, string, error) {
	config, err := r.NewAccountTestsConfig(ctx, stationID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, "中转站已删除；未发送请求", nil
	}
	if err != nil {
		return false, "", err
	}
	profile, known := config.Profiles[platform]
	if !known {
		return false, "任务缺少有效账号类型快照；未发送请求", nil
	}
	allowed := feature == "degradation" && config.DegradationEnabled && profile.DegradationEnabled || feature == "cache" && config.CacheEnabled && profile.CacheEnabled
	if !allowed {
		return false, "该账号类型的自动测试已关闭；未发送请求", nil
	}
	var account RelayAccount
	err = r.db.WithContext(ctx).Where("relay_station_id = ? AND external_id = ?", stationID, accountID).First(&account).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, "账号已消失；未发送请求", nil
	}
	if err != nil {
		return false, "", err
	}
	if strings.ToLower(strings.TrimSpace(account.Platform)) != platform {
		return false, "账号类型已改变；未发送请求", nil
	}
	if !newAccountCacheSupported(account) {
		return false, "账号认证类型不支持；未发送请求", nil
	}
	return true, "", nil
}
func (r *RelayStations) NewAccountDegradationTaskAllowed(ctx context.Context, task AccountDegradationTask) (bool, string, error) {
	return r.newAccountTaskAllowed(ctx, task.StationID, task.AccountExternalID, task.AccountPlatform, "degradation")
}

func (r *RelayStations) FinishNewAccountDegradationTask(ctx context.Context, task AccountDegradationTask, status, reason string, resultID uint, resultJSON string) error {
	if status != "pending" && status != "completed" && status != "failed" && status != "skipped" {
		return errors.New("invalid automatic degradation task status")
	}
	updates := map[string]any{"status": status, "reason": reason, "result_id": resultID, "result_json": resultJSON, "finished_at": time.Now()}
	if status == "pending" {
		// Only a pre-generation busy outcome can request this path. Policy updates
		// and requeue use the same station lock, so a disabled type cannot resurrect.
		return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var station RelayStation
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").First(&station, task.StationID).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			allowed := false
			if err == nil {
				allowed, _, err = (&RelayStations{db: tx}).NewAccountDegradationTaskAllowed(ctx, task)
				if err != nil {
					return err
				}
			}
			if !allowed {
				updates["status"], updates["reason"] = "skipped", "策略关闭或账号不可用；未发送请求"
			} else {
				updates["started_at"], updates["finished_at"] = nil, nil
			}
			return tx.Model(&AccountDegradationTask{}).Where("id = ? AND status = ?", task.ID, "running").Updates(updates).Error
		})
	}
	return r.db.WithContext(ctx).Model(&AccountDegradationTask{}).Where("id = ? AND status = ?", task.ID, "running").Updates(updates).Error
}
func (r *RelayStations) LatestNewAccountDegradationTask(ctx context.Context, stationID uint, accountID int64) (*AccountDegradationTask, error) {
	var station RelayStation
	if err := r.db.WithContext(ctx).Select("id").First(&station, stationID).Error; err != nil {
		return nil, err
	}
	var task AccountDegradationTask
	err := r.db.WithContext(ctx).Where("station_id = ? AND account_external_id = ?", stationID, accountID).First(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &task, err
}

// Find the referenced ordinary history entry without exposing another account's
// result. Retention pruning may remove it; the durable task still remains.
func (r *RelayStations) NewAccountDegradationTaskResult(ctx context.Context, task AccountDegradationTask) (*AccountDegradationResult, error) {
	if task.ResultID == 0 {
		return nil, nil
	}
	var result AccountDegradationResult
	err := r.db.WithContext(ctx).Where("id = ? AND station_id = ? AND account_external_id = ?", task.ResultID, task.StationID, task.AccountExternalID).First(&result).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &result, err
}
