package storage

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// RelayStations 管理中转站配置及其同步快照。
type RelayStations struct{ db *gorm.DB }

func NewRelayStations(db *gorm.DB) *RelayStations { return &RelayStations{db: db} }

func (r *RelayStations) List() ([]RelayStation, error) {
	var list []RelayStation
	err := r.db.Order("id ASC").Find(&list).Error
	return list, err
}

// RelayStationListItem is a read-only projection: runtime JSON and key
// ciphertext are intentionally absent. Do not save this partial station.
type RelayStationListItem struct {
	RelayStation
	APIKeyConfigured bool
}

// ListForManagement avoids transferring large per-account runtime state and
// credential ciphertext that the station list never displays.
func (r *RelayStations) ListForManagement(ctx context.Context) ([]RelayStationListItem, error) {
	var list []RelayStationListItem
	err := r.db.WithContext(ctx).Model(&RelayStation{}).
		Select(`id, name, base_url, (api_key_cipher <> '') AS api_key_configured,
			auto_adjust_enabled, auto_adjust_no_profit_enabled, auto_priority_enabled,
			auto_priority_recall_enabled, auto_priority_recall_minutes,
			new_account_model_type_match_mode, new_account_model_type_match_pattern,
			last_synced_at, last_error`).
		Order("id ASC").Find(&list).Error
	return list, err
}

func (r *RelayStations) FindByID(id uint) (*RelayStation, error) {
	return r.FindByIDContext(context.Background(), id)
}

func (r *RelayStations) FindByIDContext(ctx context.Context, id uint) (*RelayStation, error) {
	var station RelayStation
	if err := r.db.WithContext(ctx).First(&station, id).Error; err != nil {
		return nil, err
	}
	return &station, nil
}

func (r *RelayStations) Create(station *RelayStation) error { return r.db.Create(station).Error }
func (r *RelayStations) Update(station *RelayStation) error { return r.db.Save(station).Error }
func (r *RelayStations) Delete(id uint) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("relay_station_id = ?", id).Delete(&RelayPublicMonitorSnapshot{}).Error; err != nil {
			return err
		}
		if err := tx.Model(&OperationLedgerEntry{}).Where("relay_station_id = ?", id).Update("relay_station_id", nil).Error; err != nil {
			return err
		}
		if err := tx.Model(&LocalAccount{}).Where("relay_station_id = ?", id).Updates(map[string]any{
			"relay_station_id": nil, "relay_account_external_id": nil, "linked_at": nil,
			"status": gorm.Expr("CASE WHEN status = 'deployed' THEN 'ready' ELSE status END"),
		}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_station_id = ?", id).Delete(&RelayAccountAdjustmentLog{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_station_id = ?", id).Delete(&RelayUserAutoDisableLog{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_account_id IN (?)", tx.Model(&RelayAccount{}).Select("id").Where("relay_station_id = ?", id)).Delete(&RelayAccountGroup{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_station_id = ?", id).Delete(&RelayAccountCostOverride{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_station_id = ?", id).Delete(&RelayAccount{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_station_id = ?", id).Delete(&RelayChannelMapping{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_station_id = ?", id).Delete(&RelayChannelPricingChange{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_channel_id IN (?)", tx.Model(&RelayChannel{}).Select("id").Where("relay_station_id = ?", id)).Delete(&RelayChannelGroup{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_station_id = ?", id).Delete(&RelayGroup{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_station_id = ?", id).Delete(&RelayChannel{}).Error; err != nil {
			return err
		}
		return tx.Delete(&RelayStation{}, id).Error
	})
}

func (r *RelayStations) SetSyncError(id uint, message string) error {
	return r.db.Model(&RelayStation{}).Where("id = ?", id).Update("last_error", message).Error
}

// SetDynamicMonitorConfig 只写账号动态监测的规则配置，不影响站点其它字段。
func (r *RelayStations) SetDynamicMonitorConfig(id uint, config string) error {
	return r.db.Model(&RelayStation{}).Where("id = ?", id).Update("dynamic_monitor_config", config).Error
}

// SetDynamicMonitorState 只写账号动态监测的运行状态（被规则关闭的账号）。
// 状态随每次快照同步和定时开启任务更新，用独立列避免覆盖整行站点配置。
func (r *RelayStations) SetDynamicMonitorState(id uint, state string) error {
	return r.db.Model(&RelayStation{}).Where("id = ?", id).Update("dynamic_monitor_state", state).Error
}

// SetUserRiskConfig 只写当前中转站的用户风险配置，不影响其它站点策略。
func (r *RelayStations) SetUserRiskConfig(id uint, config string) error {
	return r.db.Model(&RelayStation{}).Where("id = ?", id).Update("user_risk_config_json", config).Error
}

// SetUserRiskConfigIfUnchanged 保留旧客户端省略的白名单时使用条件写入，
// 避免读取后覆盖其它请求刚保存的白名单。旧记录的 NULL 与空配置等价。
func (r *RelayStations) SetUserRiskConfigIfUnchanged(id uint, expectedRaw, config string) (bool, error) {
	result := r.db.Model(&RelayStation{}).
		Where("id = ? AND COALESCE(user_risk_config_json, '') = ?", id, expectedRaw).
		Update("user_risk_config_json", config)
	return result.RowsAffected > 0, result.Error
}

// UserRiskConfigRaw 返回当前中转站保存的用户风险配置 JSON。
func (r *RelayStations) UserRiskConfigRaw(id uint) (string, error) {
	var station RelayStation
	if err := r.db.Select("user_risk_config_json").First(&station, id).Error; err != nil {
		return "", err
	}
	return station.UserRiskConfigJSON, nil
}

// RecordUserAutoDisableLog 写入一次成功自动禁用的风险快照。
func (r *RelayStations) RecordUserAutoDisableLog(log *RelayUserAutoDisableLog) error {
	return r.db.Create(log).Error
}

const registrationAuditCacheMaxRows = 20000

// ListRegistrationAuditEvidence is used only by an explicit risk-data scan.
// The reserved audit_log_id=0 row is a scan watermark, never audit evidence.
func (r *RelayStations) ListRegistrationAuditEvidence(ctx context.Context, stationID uint) ([]RelayRegistrationAuditEvidence, error) {
	var rows []RelayRegistrationAuditEvidence
	err := r.db.WithContext(ctx).Where("relay_station_id = ?", stationID).
		Order("CASE WHEN audit_log_id = 0 THEN 0 ELSE 1 END, last_seen_at DESC, audit_log_id DESC").
		Limit(registrationAuditCacheMaxRows + 1).Find(&rows).Error
	return rows, err
}

// ConfirmedRegistrationAuditEvidence reads local, recently completed scans only.
// No remote request or mutation is ever performed for history display.
func (r *RelayStations) ConfirmedRegistrationAuditEvidence(ctx context.Context, stationID uint, userIDs []int64) ([]RelayRegistrationAuditEvidence, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	var rows []RelayRegistrationAuditEvidence
	err := r.db.WithContext(ctx).Where(
		"relay_station_id = ? AND audit_log_id > 0 AND matched_user_id IN ? AND match_status = ? AND scan_complete = ?",
		stationID, userIDs, "confirmed", true,
	).Find(&rows).Error
	return rows, err
}

// ReplaceRegistrationAuditEvidence atomically publishes a station-scoped scan.
// A locked watermark prevents an older scan overwriting a newer one. Scan
// completeness controls cache reuse, not the lifetime of already confirmed
// historical facts. Rows contain only a keyed email fingerprint, never an email
// or request body.
func (r *RelayStations) ReplaceRegistrationAuditEvidence(ctx context.Context, stationID uint, started time.Time, complete bool, rows []RelayRegistrationAuditEvidence) error {
	if stationID == 0 || started.IsZero() {
		return fmt.Errorf("invalid registration audit scan")
	}
	seen := make(map[int64]struct{}, len(rows))
	for i := range rows {
		if rows[i].AuditLogID <= 0 || (rows[i].RelayStationID != 0 && rows[i].RelayStationID != stationID) {
			return fmt.Errorf("invalid registration audit projection")
		}
		if _, ok := seen[rows[i].AuditLogID]; ok {
			return fmt.Errorf("duplicate registration audit projection")
		}
		seen[rows[i].AuditLogID] = struct{}{}
		rows[i].RelayStationID = stationID
		rows[i].LastSeenAt = started
		rows[i].ScanComplete = complete
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var station RelayStation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").First(&station, stationID).Error; err != nil {
			return err
		}
		var previous RelayRegistrationAuditEvidence
		err := tx.Where("relay_station_id = ? AND audit_log_id = 0", stationID).First(&previous).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && previous.LastSeenAt.After(started) {
			return fmt.Errorf("registration audit scan superseded")
		}
		if !complete && len(rows) > 0 {
			var confirmedIDs []int64
			ids := make([]int64, 0, len(rows))
			for _, row := range rows {
				ids = append(ids, row.AuditLogID)
			}
			if err := tx.Model(&RelayRegistrationAuditEvidence{}).
				Where("relay_station_id = ? AND audit_log_id IN ? AND match_status = ? AND scan_complete = ?", stationID, ids, "confirmed", true).
				Pluck("audit_log_id", &confirmedIDs).Error; err != nil {
				return err
			}
			preserve := make(map[int64]struct{}, len(confirmedIDs))
			for _, id := range confirmedIDs {
				preserve[id] = struct{}{}
			}
			filtered := rows[:0]
			for _, row := range rows {
				if _, ok := preserve[row.AuditLogID]; !ok {
					filtered = append(filtered, row)
				}
			}
			rows = filtered
		}
		watermark := RelayRegistrationAuditEvidence{RelayStationID: stationID, AuditLogID: 0, Action: "scan", AuditCreatedAt: started, MatchStatus: "scan", LastSeenAt: started, ScanComplete: complete}
		values := append([]RelayRegistrationAuditEvidence{watermark}, rows...)
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "relay_station_id"}, {Name: "audit_log_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"action", "audit_created_at", "status_code", "client_ip", "matched_user_id", "match_status", "email_fingerprint", "scan_complete", "source_verified", "detail_fetched_at", "last_seen_at", "retry_after", "last_error_code", "updated_at"}),
		}).CreateInBatches(&values, 250).Error
	})
}

// ListUserAutoDisableLogs 返回当前站点最近的自动禁用记录。
func (r *RelayStations) ListUserAutoDisableLogs(stationID uint, limit int) ([]RelayUserAutoDisableLog, error) {
	page, err := r.ListUserAutoDisableLogsPage(stationID, limit, "")
	return page.Items, err
}

// RelayUserAutoDisableLogPage 是稳定的历史读取窗口。游标按 triggered_at/id
// 倒序定位，因此新增记录不会让翻页重复或跳过已有记录。
type RelayUserAutoDisableLogPage struct {
	Items      []RelayUserAutoDisableLog
	Total      int64
	HasMore    bool
	NextCursor string
}

func encodeUserAutoDisableCursor(item RelayUserAutoDisableLog) string {
	raw := fmt.Sprintf("%s|%d", item.TriggeredAt.UTC().Format(time.RFC3339Nano), item.ID)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// ErrInvalidUserAutoDisableCursor distinguishes user input from database errors.
var ErrInvalidUserAutoDisableCursor = errors.New("无效的自动禁用历史游标")

func decodeUserAutoDisableCursor(raw string) (time.Time, uint, error) {
	if len(raw) > 80 {
		return time.Time{}, 0, ErrInvalidUserAutoDisableCursor
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return time.Time{}, 0, ErrInvalidUserAutoDisableCursor
	}
	parts := strings.Split(string(decoded), "|")
	if len(parts) != 2 {
		return time.Time{}, 0, ErrInvalidUserAutoDisableCursor
	}
	at, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, 0, ErrInvalidUserAutoDisableCursor
	}
	id, err := strconv.ParseInt(parts[1], 10, strconv.IntSize)
	if err != nil || id <= 0 {
		return time.Time{}, 0, ErrInvalidUserAutoDisableCursor
	}
	return at, uint(id), nil
}

func (r *RelayStations) userRiskHistoryDB(ctx context.Context) *gorm.DB {
	// History handlers return fixed errors. Keep driver details out of SQL logs
	// without disabling the normal access audit.
	return r.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
}

func normalizeUserAutoDisablePageLimit(limit int) int {
	if limit <= 0 || limit > 200 {
		return 100
	}
	return limit
}

var ErrUserRiskHistoryStationNotFound = errors.New("站点不存在")

// ReadUserAutoDisableHistory reads the station config and local history. A
// preview takes one repeatable-read snapshot. A subsequent cursor request
// starts a new snapshot at the supplied position.
func (r *RelayStations) ReadUserAutoDisableHistory(ctx context.Context, stationID uint, limit int, cursor string, preview bool) (RelayUserAutoDisableLogPage, string, error) {
	limit = normalizeUserAutoDisablePageLimit(limit)
	if preview {
		// Combine up to 20 ordinary pages in one bounded query.
		const maxPages, maxRecords = 20, 2000
		limit = min(limit*maxPages, maxRecords)
	}
	var station RelayStation
	var page RelayUserAutoDisableLogPage
	read := func(db *gorm.DB) error {
		if err := db.Select("id", "user_risk_config_json").First(&station, stationID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrUserRiskHistoryStationNotFound
			}
			return err
		}
		var err error
		page, err = listUserAutoDisableLogsPage(db, stationID, limit, cursor)
		return err
	}
	db := r.userRiskHistoryDB(ctx)
	var err error
	if preview {
		err = db.Transaction(read, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	} else {
		err = read(db)
	}
	if err != nil {
		return RelayUserAutoDisableLogPage{}, "", err
	}
	return page, station.UserRiskConfigJSON, nil
}

// ListUserAutoDisableLogsPage 返回本地历史，不触发远端同步或写入。
func (r *RelayStations) ListUserAutoDisableLogsPage(stationID uint, limit int, cursor string) (RelayUserAutoDisableLogPage, error) {
	return listUserAutoDisableLogsPage(r.userRiskHistoryDB(context.Background()), stationID, normalizeUserAutoDisablePageLimit(limit), cursor)
}

func listUserAutoDisableLogsPage(db *gorm.DB, stationID uint, limit int, cursor string) (RelayUserAutoDisableLogPage, error) {
	query := db.Where("relay_station_id = ?", stationID)
	if cursor != "" {
		at, id, err := decodeUserAutoDisableCursor(cursor)
		if err != nil {
			return RelayUserAutoDisableLogPage{}, err
		}
		query = query.Where("(triggered_at < ?) OR (triggered_at = ? AND id < ?)", at, at, id)
	}
	var total int64
	if err := db.Model(&RelayUserAutoDisableLog{}).Where("relay_station_id = ?", stationID).Count(&total).Error; err != nil {
		return RelayUserAutoDisableLogPage{}, err
	}
	var list []RelayUserAutoDisableLog
	if err := query.Order("triggered_at DESC, id DESC").Limit(limit + 1).Find(&list).Error; err != nil {
		return RelayUserAutoDisableLogPage{}, err
	}
	page := RelayUserAutoDisableLogPage{Items: list, Total: total}
	if len(page.Items) > limit {
		page.HasMore = true
		page.Items = page.Items[:limit]
		page.NextCursor = encodeUserAutoDisableCursor(page.Items[len(page.Items)-1])
	}
	return page, nil
}

// ReplaceSnapshot 用一次成功同步的完整结果替换站点镜像。映射不随同步删除，
// 这样分组/渠道临时缺失后恢复时仍保留用户的显式配置。
// RelaySnapshotLink is intentionally keyed by remote IDs. RelayChannel and RelayGroup
// rows are replaced during a sync, while their external IDs remain stable.
type RelaySnapshotLink struct {
	ChannelExternalID int64
	GroupExternalID   int64
}

type RelayAccountSnapshotLink struct {
	AccountExternalID int64
	GroupExternalID   int64
}

func (r *RelayStations) ReplaceSnapshot(
	stationID uint,
	groups []RelayGroup,
	channels []RelayChannel,
	links []RelaySnapshotLink,
	accounts []RelayAccount,
	accountLinks []RelayAccountSnapshotLink,
	newAccountMatchMode string,
	newAccountMatchPattern string,
	syncedAt time.Time,
	financialSourceKeys ...string,
) error {
	if len(financialSourceKeys) > 1 || (len(financialSourceKeys) == 1 && !validAccountFinancialKey(financialSourceKeys[0])) {
		return errors.New("invalid account snapshot financial source")
	}
	return r.db.Transaction(func(tx *gorm.DB) error {
		sourceChanged := false
		if len(financialSourceKeys) == 1 {
			var station RelayStation
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id, financial_source_key").First(&station, stationID).Error; err != nil {
				return err
			}
			sourceChanged = station.FinancialSourceKey != "" && station.FinancialSourceKey != financialSourceKeys[0]
			if sourceChanged {
				// Current overrides/rates refer to the previous endpoint. Durable
				// financial identities and archives are deliberately not touched.
				if err := tx.Where("relay_station_id = ?", stationID).Delete(&RelayAccountCostOverride{}).Error; err != nil {
					return err
				}
				if err := tx.Where("relay_station_id = ? AND source = ?", stationID, RateSnapshotSourceRelayAccount).Delete(&RateSnapshot{}).Error; err != nil {
					return err
				}
			}
		}
		if err := trackNewAccountTests(tx, stationID, accounts, syncedAt); err != nil {
			return err
		}
		var previous []RelayChannel
		if err := tx.Where("relay_station_id = ?", stationID).Find(&previous).Error; err != nil {
			return err
		}
		previousByExternalID := make(map[int64]RelayChannel, len(previous))
		for _, channel := range previous {
			if !sourceChanged {
				previousByExternalID[channel.ExternalID] = channel
			}
		}
		var previousGroups []RelayGroup
		if err := tx.Where("relay_station_id = ?", stationID).Find(&previousGroups).Error; err != nil {
			return err
		}
		previousGroupByExternalID := make(map[int64]RelayGroup, len(previousGroups))
		for _, item := range previousGroups {
			if !sourceChanged {
				previousGroupByExternalID[item.ExternalID] = item
			}
		}
		var previousAccounts []RelayAccount
		if err := tx.Where("relay_station_id = ?", stationID).Find(&previousAccounts).Error; err != nil {
			return err
		}
		previousAccountByExternalID := make(map[int64]RelayAccount, len(previousAccounts))
		for _, item := range previousAccounts {
			if !sourceChanged {
				previousAccountByExternalID[item.ExternalID] = item
			}
		}
		if err := tx.Where("relay_account_id IN (?)", tx.Model(&RelayAccount{}).Select("id").Where("relay_station_id = ?", stationID)).Delete(&RelayAccountGroup{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_station_id = ?", stationID).Delete(&RelayAccount{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_channel_id IN (?)", tx.Model(&RelayChannel{}).Select("id").Where("relay_station_id = ?", stationID)).Delete(&RelayChannelGroup{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_station_id = ?", stationID).Delete(&RelayGroup{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_station_id = ?", stationID).Delete(&RelayChannel{}).Error; err != nil {
			return err
		}
		if len(groups) > 0 {
			for i := range groups {
				if old, ok := previousGroupByExternalID[groups[i].ExternalID]; ok {
					// Public pricing scopes retain these local IDs across ordinary syncs.
					groups[i].ID = old.ID
					groups[i].ModelTypesJSON = old.ModelTypesJSON
					groups[i].MonitorEnabled = old.MonitorEnabled
					groups[i].ModelPricingEnabled = old.ModelPricingEnabled
				} else {
					// Only pricing defaults follow visibility; keep the existing monitoring defaults.
					groups[i].ModelPricingEnabled = !groups[i].IsExclusive
				}
			}
			if err := tx.Create(&groups).Error; err != nil {
				return err
			}
		}
		changes := make([]RelayChannelPricingChange, 0)
		for i := range channels {
			channel := &channels[i]
			old, ok := previousByExternalID[channel.ExternalID]
			if !ok {
				continue
			}
			channel.ID = old.ID
			channel.PricingChangedAt = old.PricingChangedAt
			if old.PricingHash == "" || old.PricingHash == channel.PricingHash {
				continue
			}
			channel.PricingChangedAt = &syncedAt
			changes = append(changes, RelayChannelPricingChange{
				RelayStationID: stationID, RelayChannelExternalID: channel.ExternalID,
				OldPricingJSON: old.PricingJSON, NewPricingJSON: channel.PricingJSON,
				OldModelCount: old.PricingModelCount, NewModelCount: channel.PricingModelCount,
				OldRuleCount: old.PricingRuleCount, NewRuleCount: channel.PricingRuleCount,
				ChangedAt: syncedAt,
			})
		}
		if len(channels) > 0 {
			if err := tx.Create(&channels).Error; err != nil {
				return err
			}
		}
		if len(accounts) > 0 {
			eligibleLinks, err := filterNewAccountModelTypeLinks(accounts, accountLinks, newAccountMatchMode, newAccountMatchPattern)
			if err != nil {
				return err
			}
			newAccountModelType := resolveNewAccountModelTypes(groups, eligibleLinks)
			for i := range accounts {
				if old, ok := previousAccountByExternalID[accounts[i].ExternalID]; ok {
					sameProvider := accounts[i].BaseURL == old.BaseURL && accounts[i].Type == old.Type && accounts[i].Platform == old.Platform
					if sameProvider {
						// A surviving provider keeps its identity; A -> B -> A gets
						// a new ID so A's old background result cannot reach it.
						accounts[i].ID = old.ID
						accounts[i].LatencySamplesJSON = old.LatencySamplesJSON
						accounts[i].CacheHitRate = old.CacheHitRate
						accounts[i].SuccessRate = old.SuccessRate
						accounts[i].MetricsObservedAt = old.MetricsObservedAt
					}
					accounts[i].ModelType = old.ModelType
					accounts[i].UserChargeExcluded = old.UserChargeExcluded
					if accounts[i].CreatedAt == nil {
						accounts[i].CreatedAt = old.CreatedAt
					}
					if sameProvider && accounts[i].RateMultiplier == nil && old.RateMultiplier != nil && old.RateSource == "upstream_probe" {
						value := *old.RateMultiplier
						accounts[i].RateMultiplier = &value
						accounts[i].RateSource = old.RateSource
						accounts[i].RateObservedAt = old.RateObservedAt
					}
					continue
				}
				if strings.TrimSpace(accounts[i].ModelType) == "" {
					accounts[i].ModelType = newAccountModelType[accounts[i].ExternalID]
				}
			}
			if err := tx.Create(&accounts).Error; err != nil {
				return err
			}
		}
		if len(changes) > 0 {
			if err := tx.Create(&changes).Error; err != nil {
				return err
			}
		}
		if len(links) > 0 {
			var persistedGroups []RelayGroup
			if err := tx.Where("relay_station_id = ?", stationID).Find(&persistedGroups).Error; err != nil {
				return err
			}
			var persistedChannels []RelayChannel
			if err := tx.Where("relay_station_id = ?", stationID).Find(&persistedChannels).Error; err != nil {
				return err
			}
			groupByExternalID := make(map[int64]uint, len(persistedGroups))
			for _, group := range persistedGroups {
				groupByExternalID[group.ExternalID] = group.ID
			}
			channelByExternalID := make(map[int64]uint, len(persistedChannels))
			for _, channel := range persistedChannels {
				channelByExternalID[channel.ExternalID] = channel.ID
			}
			resolved := make([]RelayChannelGroup, 0, len(links))
			for _, link := range links {
				channelID, channelOK := channelByExternalID[link.ChannelExternalID]
				groupID, groupOK := groupByExternalID[link.GroupExternalID]
				if channelOK && groupOK {
					resolved = append(resolved, RelayChannelGroup{RelayChannelID: channelID, RelayGroupID: groupID})
				}
			}
			if len(resolved) > 0 {
				if err := tx.Create(&resolved).Error; err != nil {
					return err
				}
			}
		}
		if len(accountLinks) > 0 {
			var persistedGroups []RelayGroup
			if err := tx.Where("relay_station_id = ?", stationID).Find(&persistedGroups).Error; err != nil {
				return err
			}
			var persistedAccounts []RelayAccount
			if err := tx.Where("relay_station_id = ?", stationID).Find(&persistedAccounts).Error; err != nil {
				return err
			}
			groupByExternalID := make(map[int64]uint, len(persistedGroups))
			for _, group := range persistedGroups {
				groupByExternalID[group.ExternalID] = group.ID
			}
			accountByExternalID := make(map[int64]uint, len(persistedAccounts))
			for _, account := range persistedAccounts {
				accountByExternalID[account.ExternalID] = account.ID
			}
			resolved := make([]RelayAccountGroup, 0, len(accountLinks))
			for _, link := range accountLinks {
				accountID, accountOK := accountByExternalID[link.AccountExternalID]
				groupID, groupOK := groupByExternalID[link.GroupExternalID]
				if accountOK && groupOK {
					resolved = append(resolved, RelayAccountGroup{RelayAccountID: accountID, RelayGroupID: groupID})
				}
			}
			if len(resolved) > 0 {
				if err := tx.Create(&resolved).Error; err != nil {
					return err
				}
			}
		}
		stationUpdates := map[string]any{
			"last_synced_at": syncedAt, "last_error": "",
		}
		if len(financialSourceKeys) == 1 {
			stationUpdates["financial_source_key"] = financialSourceKeys[0]
		}
		return tx.Model(&RelayStation{}).Where("id = ?", stationID).Updates(stationUpdates).Error
	})
}

func filterNewAccountModelTypeLinks(accounts []RelayAccount, links []RelayAccountSnapshotLink, mode, pattern string) ([]RelayAccountSnapshotLink, error) {
	nameMatches, err := newAccountNameMatcher(mode, pattern)
	if err != nil {
		return nil, err
	}
	nameByID := make(map[int64]string, len(accounts))
	for _, account := range accounts {
		nameByID[account.ExternalID] = account.Name
	}
	eligible := make([]RelayAccountSnapshotLink, 0, len(links))
	for _, link := range links {
		if !nameMatches(nameByID[link.AccountExternalID]) {
			eligible = append(eligible, link)
		}
	}
	return eligible, nil
}

func ValidateNewAccountModelTypeMatch(mode, pattern string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "keyword"
	}
	if mode != "keyword" && mode != "regex" {
		return fmt.Errorf("名称匹配方式必须是 keyword 或 regex")
	}
	if utf8.RuneCountInString(pattern) > 512 {
		return fmt.Errorf("名称匹配规则不能超过 512 个字符")
	}
	if mode == "regex" && strings.TrimSpace(pattern) != "" {
		if _, err := regexp.Compile(pattern); err != nil {
			return fmt.Errorf("账号名称正则无效: %w", err)
		}
	}
	return nil
}

func newAccountNameMatcher(mode, pattern string) (func(string) bool, error) {
	if err := ValidateNewAccountModelTypeMatch(mode, pattern); err != nil {
		return nil, err
	}
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return func(string) bool { return false }, nil
	}
	if strings.EqualFold(strings.TrimSpace(mode), "regex") {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, err
		}
		return re.MatchString, nil
	}
	pattern = strings.ToLower(pattern)
	return func(name string) bool { return strings.Contains(strings.ToLower(name), pattern) }, nil
}

// resolveNewAccountModelTypes 计算“首次出现的新账号”应继承的模型类型。
//
// 规则：取账号所属分组中 rate_multiplier 最高的那个分组，再取其 model_types 的第一个值；
// 倍率相同时取 name 更靠前（字典序）的分组，保证结果稳定。分组未配置模型类型时返回空串。
// 返回 external_id → 模型类型，仅包含有值可设的账号。
func resolveNewAccountModelTypes(groups []RelayGroup, accountLinks []RelayAccountSnapshotLink) map[int64]string {
	type groupMeta struct {
		rate       float64
		name       string
		modelTypes string
	}
	metaByExternalID := make(map[int64]groupMeta, len(groups))
	for _, group := range groups {
		metaByExternalID[group.ExternalID] = groupMeta{rate: group.RateMultiplier, name: group.Name, modelTypes: group.ModelTypesJSON}
	}
	if len(metaByExternalID) == 0 || len(accountLinks) == 0 {
		return nil
	}

	bestByAccount := make(map[int64]groupMeta, len(accountLinks))
	for _, link := range accountLinks {
		meta, ok := metaByExternalID[link.GroupExternalID]
		if !ok {
			continue
		}
		current, exists := bestByAccount[link.AccountExternalID]
		if !exists || meta.rate > current.rate || (meta.rate == current.rate && meta.name < current.name) {
			bestByAccount[link.AccountExternalID] = meta
		}
	}

	result := make(map[int64]string, len(bestByAccount))
	for externalID, meta := range bestByAccount {
		if modelType := firstGroupModelType(meta.modelTypes); modelType != "" {
			result[externalID] = modelType
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// firstGroupModelType 返回分组 model_types 里的第一个值（转小写并去空白）；无值时返回空串。
func firstGroupModelType(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return ""
	}
	for _, value := range values {
		if trimmed := strings.ToLower(strings.TrimSpace(value)); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (r *RelayStations) ListPricingChanges(stationID uint, since time.Time, limit int) ([]RelayChannelPricingChange, error) {
	return r.ListPricingChangesRange(stationID, since, time.Time{}, limit)
}

func (r *RelayStations) ListPricingChangesRange(stationID uint, since, until time.Time, limit int) ([]RelayChannelPricingChange, error) {
	if limit <= 0 {
		limit = 50
	}
	var list []RelayChannelPricingChange
	query := r.db.Where("relay_station_id = ? AND changed_at >= ?", stationID, since)
	if !until.IsZero() {
		query = query.Where("changed_at < ?", until)
	}
	err := query.Order("changed_at DESC").Limit(limit).Find(&list).Error
	return list, err
}

func (r *RelayStations) ListGroups(stationID uint) ([]RelayGroup, error) {
	return r.ListGroupsContext(context.Background(), stationID)
}

func (r *RelayStations) ListGroupsContext(ctx context.Context, stationID uint) ([]RelayGroup, error) {
	var list []RelayGroup
	err := r.db.WithContext(ctx).Where("relay_station_id = ?", stationID).Order("sort_order ASC").Order("external_id ASC").Find(&list).Error
	return list, err
}

// UpdateGroupSortOrders persists the complete order for one station.
func (r *RelayStations) UpdateGroupSortOrders(stationID uint, updates map[int64]int) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		for externalID, sortOrder := range updates {
			if err := tx.Model(&RelayGroup{}).
				Where("relay_station_id = ? AND external_id = ?", stationID, externalID).
				Update("sort_order", sortOrder).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *RelayStations) FindGroupByExternalID(stationID uint, externalID int64) (*RelayGroup, error) {
	return r.FindGroupByExternalIDContext(context.Background(), stationID, externalID)
}

func (r *RelayStations) FindGroupByExternalIDContext(ctx context.Context, stationID uint, externalID int64) (*RelayGroup, error) {
	var group RelayGroup
	if err := r.db.WithContext(ctx).Where("relay_station_id = ? AND external_id = ?", stationID, externalID).First(&group).Error; err != nil {
		return nil, err
	}
	return &group, nil
}

func (r *RelayStations) UpdateGroup(group *RelayGroup) error {
	return r.db.Model(&RelayGroup{}).
		Where("relay_station_id = ? AND external_id = ?", group.RelayStationID, group.ExternalID).
		Updates(map[string]any{
			"name": group.Name, "rate_multiplier": group.RateMultiplier,
			"is_exclusive": group.IsExclusive, "status": group.Status,
			"description": group.Description, "model_types_json": group.ModelTypesJSON,
			"monitor_enabled":       group.MonitorEnabled,
			"model_pricing_enabled": group.ModelPricingEnabled,
			"synced_at":             group.SyncedAt,
		}).Error
}

// UpdateGroupAndSyncAccountModelType updates a group and carries a
// deterministic single-type transition to its linked accounts in one
// transaction. Accounts that have been manually rebound to another type are
// left untouched.
func (r *RelayStations) UpdateGroupAndSyncAccountModelType(group *RelayGroup, oldType, newType string) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&RelayGroup{}).
			Where("relay_station_id = ? AND external_id = ?", group.RelayStationID, group.ExternalID).
			Updates(map[string]any{
				"name": group.Name, "rate_multiplier": group.RateMultiplier,
				"is_exclusive": group.IsExclusive, "status": group.Status,
				"description": group.Description, "model_types_json": group.ModelTypesJSON,
				"monitor_enabled":       group.MonitorEnabled,
				"model_pricing_enabled": group.ModelPricingEnabled,
				"synced_at":             group.SyncedAt,
			}).Error; err != nil {
			return err
		}

		accountQuery := tx.Model(&RelayAccount{}).
			Where("relay_station_id = ? AND id IN (?)", group.RelayStationID,
				tx.Table("relay_account_groups").Select("relay_account_id").Where("relay_group_id = ?", group.ID))
		if strings.TrimSpace(oldType) == "" {
			accountQuery = accountQuery.Where("model_type IS NULL OR BTRIM(model_type) = ''")
		} else {
			accountQuery = accountQuery.Where("LOWER(BTRIM(model_type)) = ?", strings.ToLower(strings.TrimSpace(oldType)))
		}
		return accountQuery.Update("model_type", strings.ToLower(strings.TrimSpace(newType))).Error
	})
}

func (r *RelayStations) ListChannels(stationID uint) ([]RelayChannel, error) {
	return r.ListChannelsContext(context.Background(), stationID)
}

func (r *RelayStations) ListChannelsContext(ctx context.Context, stationID uint) ([]RelayChannel, error) {
	var list []RelayChannel
	err := r.db.WithContext(ctx).Where("relay_station_id = ?", stationID).Order("name ASC").Order("external_id ASC").Find(&list).Error
	return list, err
}

func (r *RelayStations) ListAccounts(stationID uint) ([]RelayAccount, error) {
	return r.ListAccountsContext(context.Background(), stationID)
}

func (r *RelayStations) ListAccountsContext(ctx context.Context, stationID uint) ([]RelayAccount, error) {
	var list []RelayAccount
	err := r.db.WithContext(ctx).Where("relay_station_id = ?", stationID).Order("name ASC, external_id ASC").Find(&list).Error
	return list, err
}

func (r *RelayStations) ListCostOverrides(stationID uint) ([]RelayAccountCostOverride, error) {
	var list []RelayAccountCostOverride
	err := r.db.Where("relay_station_id = ?", stationID).
		Order("relay_account_external_id ASC").Find(&list).Error
	return list, err
}

// ChannelRateBoundAccount is an explicit account-to-channel-group cost
// binding. Account snapshots can be temporarily absent, so the external ID is
// kept as the stable identifier and the name is optional.
type ChannelRateBoundAccount struct {
	UpstreamGroup          string
	RelayStationID         uint
	RelayStationName       string
	RelayAccountExternalID int64
	RelayAccountName       string
}

// ListChannelRateBoundAccounts lists user bindings and automatically matched
// account bindings for one monitored channel, grouped by the caller using
// UpstreamGroup.
func (r *RelayStations) ListChannelRateBoundAccounts(channelID uint) ([]ChannelRateBoundAccount, error) {
	var list []ChannelRateBoundAccount
	err := r.db.Raw(`
		SELECT
			o.upstream_group,
			o.relay_station_id,
			s.name AS relay_station_name,
			o.relay_account_external_id,
			COALESCE(a.name, '') AS relay_account_name
		FROM relay_account_cost_overrides AS o
		JOIN relay_stations AS s ON s.id = o.relay_station_id
		LEFT JOIN relay_accounts AS a
			ON a.relay_station_id = o.relay_station_id
			AND a.external_id = o.relay_account_external_id
		WHERE o.mode IN ('channel_group', 'auto_link')
			AND o.monitor_channel_id = ?
			AND BTRIM(o.upstream_group) <> ''
		ORDER BY o.upstream_group ASC, s.name ASC, a.name ASC NULLS LAST, o.relay_account_external_id ASC
	`, channelID).Scan(&list).Error
	return list, err
}

func (r *RelayStations) FindCostOverride(stationID uint, accountExternalID int64) (*RelayAccountCostOverride, error) {
	var item RelayAccountCostOverride
	if err := r.db.Where("relay_station_id = ? AND relay_account_external_id = ?", stationID, accountExternalID).First(&item).Error; err != nil {
		return nil, err
	}
	return &item, nil
}

func (r *RelayStations) UpsertCostOverride(item *RelayAccountCostOverride) error {
	return r.db.Where("relay_station_id = ? AND relay_account_external_id = ?", item.RelayStationID, item.RelayAccountExternalID).
		Assign(map[string]any{
			"mode": item.Mode, "monitor_channel_id": item.MonitorChannelID,
			"upstream_group": item.UpstreamGroup, "manual_multiplier": item.ManualMultiplier,
		}).FirstOrCreate(item).Error
}

func (r *RelayStations) DeleteCostOverride(stationID uint, accountExternalID int64) error {
	return r.db.Where("relay_station_id = ? AND relay_account_external_id = ?", stationID, accountExternalID).
		Delete(&RelayAccountCostOverride{}).Error
}

// AutomaticChannelAccountBinding is the durable form of a manual-channel
// URL match. The relay account is the source of truth for both its generated
// channel group name and multiplier.
type AutomaticChannelAccountBinding struct {
	ChannelID              uint
	RelayStationID         uint
	RelayStationName       string
	RelayAccountExternalID int64
	RelayAccountName       string
	RateMultiplier         float64
	RateObservedAt         *time.Time
}

func automaticBindingKey(stationID uint, accountExternalID int64) string {
	return fmt.Sprintf("%d:%d", stationID, accountExternalID)
}

// ReconcileAutomaticChannelAccountBindings atomically makes relay-account
// matches visible as read-only channel groups and as explicit cost bindings.
// It only owns rows marked auto_link / relay_account; a user-created
// channel_group binding always remains untouched.
func (r *RelayStations) ReconcileAutomaticChannelAccountBindings(bindings []AutomaticChannelAccountBinding) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		wanted := make(map[string]AutomaticChannelAccountBinding, len(bindings))
		for _, binding := range bindings {
			if binding.ChannelID == 0 || binding.RelayStationID == 0 || binding.RelayAccountExternalID <= 0 || binding.RateMultiplier < 0 {
				continue
			}
			wanted[automaticBindingKey(binding.RelayStationID, binding.RelayAccountExternalID)] = binding
		}

		var existingOverrides []RelayAccountCostOverride
		if err := tx.Where("mode = ?", "auto_link").Find(&existingOverrides).Error; err != nil {
			return err
		}
		for _, override := range existingOverrides {
			binding, ok := wanted[automaticBindingKey(override.RelayStationID, override.RelayAccountExternalID)]
			if ok && override.MonitorChannelID != nil && *override.MonitorChannelID == binding.ChannelID {
				continue
			}
			if err := tx.Delete(&override).Error; err != nil {
				return err
			}
		}

		var existingRates []RateSnapshot
		if err := tx.Where("source = ?", RateSnapshotSourceRelayAccount).Find(&existingRates).Error; err != nil {
			return err
		}
		rateByBinding := make(map[string]RateSnapshot, len(existingRates))
		for _, rate := range existingRates {
			if rate.RelayStationID == nil || rate.RelayAccountExternalID == nil {
				if err := tx.Delete(&rate).Error; err != nil {
					return err
				}
				continue
			}
			key := automaticBindingKey(*rate.RelayStationID, *rate.RelayAccountExternalID)
			binding, ok := wanted[key]
			if !ok || rate.ChannelID != binding.ChannelID {
				if err := tx.Delete(&rate).Error; err != nil {
					return err
				}
				continue
			}
			rateByBinding[key] = rate
		}

		for key, binding := range wanted {
			var existingOverride RelayAccountCostOverride
			overrideErr := tx.Where("relay_station_id = ? AND relay_account_external_id = ?", binding.RelayStationID, binding.RelayAccountExternalID).
				First(&existingOverride).Error
			if overrideErr != nil && overrideErr != gorm.ErrRecordNotFound {
				return overrideErr
			}
			// A manual association is an explicit operator decision. It prevents
			// this automatic match from replacing its group or multiplier.
			if overrideErr == nil && existingOverride.Mode != "auto_link" {
				continue
			}

			existing, found := rateByBinding[key]
			groupName, err := automaticRelayAccountGroupName(tx, binding, func() uint {
				if found {
					return existing.ID
				}
				return 0
			}())
			if err != nil {
				return err
			}
			description := automaticRelayAccountGroupDescription(binding)
			now := time.Now().UTC()
			if !found {
				stationID, accountID := binding.RelayStationID, binding.RelayAccountExternalID
				existing = RateSnapshot{
					ChannelID: binding.ChannelID, ModelName: groupName, Description: description,
					Ratio: binding.RateMultiplier, CompletionRatio: binding.RateMultiplier,
					Source: RateSnapshotSourceRelayAccount, RelayStationID: &stationID, RelayAccountExternalID: &accountID,
					FirstSeenAt: now, LastSeenAt: now,
				}
				if err := tx.Create(&existing).Error; err != nil {
					return err
				}
			} else {
				oldRatio, oldCompletion := existing.Ratio, existing.CompletionRatio
				if err := tx.Model(&existing).Updates(map[string]any{
					"model_name": groupName, "description": description,
					"ratio": binding.RateMultiplier, "completion_ratio": binding.RateMultiplier,
					"last_seen_at": now,
				}).Error; err != nil {
					return err
				}
				if oldRatio != binding.RateMultiplier || oldCompletion != binding.RateMultiplier {
					if err := tx.Create(&RateChangeLog{
						ChannelID: binding.ChannelID, ModelName: groupName,
						OldRatio: &oldRatio, NewRatio: binding.RateMultiplier,
						OldCompletionRatio: &oldCompletion, NewCompletionRatio: binding.RateMultiplier,
						ChangedAt: now,
					}).Error; err != nil {
						return err
					}
				}
			}

			channelID := binding.ChannelID
			if overrideErr == gorm.ErrRecordNotFound {
				override := RelayAccountCostOverride{
					RelayStationID: binding.RelayStationID, RelayAccountExternalID: binding.RelayAccountExternalID,
					Mode: "auto_link", MonitorChannelID: &channelID, UpstreamGroup: groupName,
				}
				if err := tx.Create(&override).Error; err != nil {
					return err
				}
			} else if err := tx.Model(&existingOverride).Updates(map[string]any{
				"monitor_channel_id": &channelID, "upstream_group": groupName, "manual_multiplier": nil,
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func automaticRelayAccountGroupName(tx *gorm.DB, binding AutomaticChannelAccountBinding, currentID uint) (string, error) {
	base := strings.TrimSpace(binding.RelayAccountName)
	if base == "" {
		base = fmt.Sprintf("账号 #%d", binding.RelayAccountExternalID)
	}
	candidates := []string{base, fmt.Sprintf("%s (#%d)", base, binding.RelayAccountExternalID), fmt.Sprintf("%s (#%d-%d)", base, binding.RelayStationID, binding.RelayAccountExternalID)}
	for _, candidate := range candidates {
		candidate = trimRateSnapshotName(candidate)
		var conflict RateSnapshot
		err := tx.Where("channel_id = ? AND model_name = ?", binding.ChannelID, candidate).First(&conflict).Error
		if err == gorm.ErrRecordNotFound || (err == nil && conflict.ID == currentID) {
			return candidate, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("渠道 %d 已存在与中转账号 %d 冲突的自动分组名称", binding.ChannelID, binding.RelayAccountExternalID)
}

func trimRateSnapshotName(value string) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) <= 256 {
		return value
	}
	return strings.TrimSpace(string(runes[:256]))
}

func automaticRelayAccountGroupDescription(binding AutomaticChannelAccountBinding) string {
	name := strings.TrimSpace(binding.RelayStationName)
	if name == "" {
		name = fmt.Sprintf("中转站 #%d", binding.RelayStationID)
	}
	return fmt.Sprintf("自动关联 %s / 账号 #%d", name, binding.RelayAccountExternalID)
}

func (r *RelayStations) FindAccountByExternalID(stationID uint, externalID int64) (*RelayAccount, error) {
	var account RelayAccount
	if err := r.db.Where("relay_station_id = ? AND external_id = ?", stationID, externalID).First(&account).Error; err != nil {
		return nil, err
	}
	return &account, nil
}

func (r *RelayStations) UpdateAccountProbe(stationID uint, externalID int64, account RelayAccount) error {
	return r.db.Model(&RelayAccount{}).
		Where("relay_station_id = ? AND external_id = ?", stationID, externalID).
		Updates(map[string]any{
			"name": account.Name, "base_url": account.BaseURL,
			"platform": account.Platform, "type": account.Type, "status": account.Status,
			"schedulable": account.Schedulable, "concurrency": account.Concurrency, "priority": account.Priority,
			"pool_mode": account.PoolMode, "pool_mode_retry_count": account.PoolModeRetryCount,
			"account_plan": account.AccountPlan, "last_used_at": account.LastUsedAt,
			"rate_multiplier": account.RateMultiplier,
			"rate_source":     account.RateSource, "rate_observed_at": account.RateObservedAt,
			"synced_at": account.SyncedAt,
		}).Error
}

type RelayAccountRateUpdate struct {
	ExternalID     int64
	RateMultiplier *float64
	RateSource     string
	RateObservedAt *time.Time
}

// UpdateAccountRates changes only probe-derived billing fields so a rate job
// cannot replace group, scheduling, pricing, or latency snapshot data.
func (r *RelayStations) UpdateAccountRates(stationID uint, updates []RelayAccountRateUpdate, syncedAt time.Time) error {
	return r.UpdateAccountRatesContext(context.Background(), stationID, updates, syncedAt)
}

func (r *RelayStations) UpdateAccountRatesContext(ctx context.Context, stationID uint, updates []RelayAccountRateUpdate, syncedAt time.Time) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, update := range updates {
			values := map[string]any{"synced_at": syncedAt}
			if update.RateMultiplier != nil {
				values["rate_multiplier"] = update.RateMultiplier
				values["rate_source"] = update.RateSource
				values["rate_observed_at"] = update.RateObservedAt
			}
			if err := tx.Model(&RelayAccount{}).
				Where("relay_station_id = ? AND external_id = ?", stationID, update.ExternalID).
				Updates(values).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *RelayStations) ListAccountLinks(stationID uint) ([]RelayAccountGroup, error) {
	var list []RelayAccountGroup
	err := r.db.Table("relay_account_groups").
		Joins("JOIN relay_accounts ON relay_accounts.id = relay_account_groups.relay_account_id").
		Where("relay_accounts.relay_station_id = ?", stationID).
		Find(&list).Error
	return list, err
}

func (r *RelayStations) SetAccountGroups(stationID uint, accountExternalID int64, groupExternalIDs []int64) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		var account RelayAccount
		if err := tx.Where("relay_station_id = ? AND external_id = ?", stationID, accountExternalID).First(&account).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_account_id = ?", account.ID).Delete(&RelayAccountGroup{}).Error; err != nil {
			return err
		}
		if len(groupExternalIDs) == 0 {
			return nil
		}
		var groups []RelayGroup
		if err := tx.Where("relay_station_id = ? AND external_id IN ?", stationID, groupExternalIDs).Find(&groups).Error; err != nil {
			return err
		}
		byExternalID := make(map[int64]uint, len(groups))
		for _, group := range groups {
			byExternalID[group.ExternalID] = group.ID
		}
		links := make([]RelayAccountGroup, 0, len(groupExternalIDs))
		for _, externalID := range groupExternalIDs {
			if groupID, ok := byExternalID[externalID]; ok {
				links = append(links, RelayAccountGroup{RelayAccountID: account.ID, RelayGroupID: groupID})
			}
		}
		if len(links) > 0 {
			return tx.Create(&links).Error
		}
		return nil
	})
}

func (r *RelayStations) SetAccountSchedulable(stationID uint, accountExternalID int64, schedulable bool) error {
	return r.db.Model(&RelayAccount{}).
		Where("relay_station_id = ? AND external_id = ?", stationID, accountExternalID).
		Update("schedulable", schedulable).Error
}

func (r *RelayStations) SetAccountRuntimeSettings(stationID uint, accountExternalID int64, concurrency, priority *int, retryCount ...*int) error {
	updates := make(map[string]any, 3)
	if concurrency != nil {
		updates["concurrency"] = *concurrency
	}
	if priority != nil {
		updates["priority"] = *priority
	}
	if len(retryCount) > 0 && retryCount[0] != nil {
		updates["pool_mode_retry_count"] = *retryCount[0]
	}
	if len(updates) == 0 {
		return nil
	}
	return r.db.Model(&RelayAccount{}).
		Where("relay_station_id = ? AND external_id = ?", stationID, accountExternalID).
		Updates(updates).Error
}

func (r *RelayStations) SetAccountModelTypes(stationID uint, accountExternalIDs []int64, modelType string) error {
	modelType = strings.TrimSpace(modelType)
	if len(accountExternalIDs) == 0 {
		return nil
	}
	return r.db.Model(&RelayAccount{}).Where("relay_station_id = ? AND external_id IN ?", stationID, accountExternalIDs).Update("model_type", modelType).Error
}

// SetAccountLatencySamples updates only a surviving account's optional samples.
// The caller holds the station gate and compares the samples' original times.
func (r *RelayStations) SetAccountLatencySamples(ctx context.Context, stationID uint, externalID int64, accountID uint, samples string) error {
	return r.db.WithContext(ctx).Model(&RelayAccount{}).
		Where("relay_station_id = ? AND external_id = ? AND id = ?", stationID, externalID, accountID).
		Update("latency_samples_json", samples).Error
}

// AccountTrafficMetrics 是一个账号的近 1 小时流量指标。
// CacheHitRate/SuccessRate 为 nil 表示该窗口内没有可用数据。
type AccountTrafficMetrics struct {
	AccountExternalID int64
	AccountID         uint
	ObservedAt        time.Time
	CacheHitRate      *float64
	SuccessRate       *float64
}

// SetAccountTrafficMetrics 批量写入账号的缓存命中率与成功率。
// 逐条更新，避免把不同账号的不同数值合并成同一条语句。
func (r *RelayStations) SetAccountTrafficMetrics(stationID uint, observedAt time.Time, metrics []AccountTrafficMetrics) error {
	return r.SetAccountTrafficMetricsContext(context.Background(), stationID, observedAt, metrics)
}

func (r *RelayStations) SetAccountTrafficMetricsContext(ctx context.Context, stationID uint, observedAt time.Time, metrics []AccountTrafficMetrics) error {
	if len(metrics) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, item := range metrics {
			at := item.ObservedAt
			if at.IsZero() {
				at = observedAt
			}
			if at.IsZero() {
				continue
			}
			query := tx.Model(&RelayAccount{}).
				Where("relay_station_id = ? AND external_id = ?", stationID, item.AccountExternalID).
				Where("metrics_observed_at IS NULL OR metrics_observed_at < ?", at)
			if item.AccountID != 0 {
				query = query.Where("id = ?", item.AccountID)
			}
			if err := query.Updates(map[string]any{
				"cache_hit_rate":      item.CacheHitRate,
				"success_rate":        item.SuccessRate,
				"metrics_observed_at": at,
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// SetAccountsUserChargeExcluded 批量设置账号是否计入用户扣费统计。该标记只属于
// Hub 侧口径：不改写远端中转站，也不修改账号自身的扣费数据，明细仍按原值展示。
func (r *RelayStations) SetAccountsUserChargeExcluded(stationID uint, accountExternalIDs []int64, excluded bool) error {
	if len(accountExternalIDs) == 0 {
		return nil
	}
	return r.db.Model(&RelayAccount{}).
		Where("relay_station_id = ? AND external_id IN ?", stationID, accountExternalIDs).
		Update("user_charge_excluded", excluded).Error
}

func (r *RelayStations) CreateAdjustmentLog(log *RelayAccountAdjustmentLog) error {
	return r.db.Create(log).Error
}

func (r *RelayStations) ListAdjustmentLogs(stationID uint, limit int) ([]RelayAccountAdjustmentLog, error) {
	if limit <= 0 {
		limit = 50
	}
	var list []RelayAccountAdjustmentLog
	err := r.db.Where("relay_station_id = ?", stationID).Order("applied_at DESC").Limit(limit).Find(&list).Error
	return list, err
}

// ListAdjustmentLogsByCategory returns the newest records for each tracked UI
// category independently, so a busy category cannot evict another one. Manual
// concurrency and retry-count changes are intentionally excluded. Historical
// combined runtime rows are reduced to their priority change.
func (r *RelayStations) ListAdjustmentLogsByCategory(stationID uint, limitPerCategory int) ([]RelayAccountAdjustmentLog, error) {
	if limitPerCategory <= 0 {
		limitPerCategory = 50
	}
	byID := make(map[uint]RelayAccountAdjustmentLog, limitPerCategory*3)
	runtimeActions := []string{"enable_scheduling", "disable_scheduling", "priority_update", "concurrency_update", "runtime_settings_update", "retry_count_update"}
	var groupRows []RelayAccountAdjustmentLog
	if err := r.db.Where("relay_station_id = ? AND action NOT IN ?", stationID, runtimeActions).
		Order("applied_at DESC").Limit(limitPerCategory).Find(&groupRows).Error; err != nil {
		return nil, err
	}
	for _, row := range groupRows {
		byID[row.ID] = row
	}
	var schedulingRows []RelayAccountAdjustmentLog
	if err := r.db.Where("relay_station_id = ? AND action IN ?", stationID, []string{"enable_scheduling", "disable_scheduling"}).
		Order("applied_at DESC").Limit(limitPerCategory).Find(&schedulingRows).Error; err != nil {
		return nil, err
	}
	for _, row := range schedulingRows {
		byID[row.ID] = row
	}
	var priorityRows []RelayAccountAdjustmentLog
	if err := r.db.Where("relay_station_id = ? AND (action = ? OR (action = ? AND old_priority IS NOT NULL AND new_priority IS NOT NULL))", stationID, "priority_update", "runtime_settings_update").
		Order("applied_at DESC").Limit(limitPerCategory).Find(&priorityRows).Error; err != nil {
		return nil, err
	}
	for _, row := range priorityRows {
		if row.Action == "runtime_settings_update" {
			row.Action = "priority_update"
			row.OldConcurrency = nil
			row.NewConcurrency = nil
			row.OldPoolModeRetryCount = nil
			row.NewPoolModeRetryCount = nil
		}
		byID[row.ID] = row
	}
	list := make([]RelayAccountAdjustmentLog, 0, len(byID))
	for _, row := range byID {
		list = append(list, row)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].AppliedAt.Equal(list[j].AppliedAt) {
			return list[i].ID > list[j].ID
		}
		return list[i].AppliedAt.After(list[j].AppliedAt)
	})
	return list, nil
}

func (r *RelayStations) FindChannelByExternalID(stationID uint, externalID int64) (*RelayChannel, error) {
	var channel RelayChannel
	if err := r.db.Where("relay_station_id = ? AND external_id = ?", stationID, externalID).First(&channel).Error; err != nil {
		return nil, err
	}
	return &channel, nil
}

func (r *RelayStations) ListLinks(stationID uint) ([]RelayChannelGroup, error) {
	return r.ListLinksContext(context.Background(), stationID)
}

func (r *RelayStations) ListLinksContext(ctx context.Context, stationID uint) ([]RelayChannelGroup, error) {
	var list []RelayChannelGroup
	err := r.db.WithContext(ctx).Table("relay_channel_groups").
		Joins("JOIN relay_channels ON relay_channels.id = relay_channel_groups.relay_channel_id").
		Where("relay_channels.relay_station_id = ?", stationID).
		Find(&list).Error
	return list, err
}

func (r *RelayStations) ListMappings(stationID uint) ([]RelayChannelMapping, error) {
	var list []RelayChannelMapping
	err := r.db.Where("relay_station_id = ?", stationID).Order("relay_channel_external_id ASC").Find(&list).Error
	return list, err
}

func (r *RelayStations) UpsertMapping(mapping *RelayChannelMapping) error {
	return r.db.Where("relay_station_id = ? AND relay_channel_external_id = ?", mapping.RelayStationID, mapping.RelayChannelExternalID).
		Assign(map[string]any{
			"monitor_channel_id": mapping.MonitorChannelID,
			"upstream_group":     mapping.UpstreamGroup,
		}).
		FirstOrCreate(mapping).Error
}

func (r *RelayStations) DeleteMapping(stationID uint, externalID int64) error {
	return r.db.Where("relay_station_id = ? AND relay_channel_external_id = ?", stationID, externalID).
		Delete(&RelayChannelMapping{}).Error
}

func (r *RelayStations) ClearMonitorChannel(channelID uint) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&RelayChannelMapping{}).Where("monitor_channel_id = ?", channelID).Updates(map[string]any{
			"monitor_channel_id": nil,
			"upstream_group":     "",
		}).Error; err != nil {
			return err
		}
		return tx.Where("monitor_channel_id = ?", channelID).Delete(&RelayAccountCostOverride{}).Error
	})
}
