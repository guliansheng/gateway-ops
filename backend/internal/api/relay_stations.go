package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/gorm"
)

func registerRelayStations(g *gin.RouterGroup, d *Deps) {
	gp := g.Group("/relay-stations")
	gp.GET("/:id/new-account-tests", func(c *gin.Context) { relayStationNewAccountTests(c, d) })
	gp.GET("/:id/new-account-tests/status", func(c *gin.Context) { relayStationNewAccountTestsStatus(c, d) })
	gp.PUT("/:id/new-account-tests", func(c *gin.Context) { updateRelayStationNewAccountTests(c, d) })
	gp.GET("/:id/accounts/:external_id/cache-test/latest", func(c *gin.Context) { relayStationAccountCacheLatest(c, d) })
	gp.GET("/:id/accounts/:external_id/degradation-test/latest", func(c *gin.Context) { relayStationAccountDegradationTestLatest(c, d) })
	gp.GET("", func(c *gin.Context) { listRelayStations(c, d) })
	gp.POST("", func(c *gin.Context) { createRelayStation(c, d) })
	gp.POST("/sync-all", func(c *gin.Context) { syncAllRelayStations(c, d) })
	gp.GET("/:id", func(c *gin.Context) { relayStationOverview(c, d) })
	gp.GET("/:id/usage", func(c *gin.Context) { relayStationUsage(c, d) })
	gp.GET("/:id/usage/recent", func(c *gin.Context) { relayStationRecentUsage(c, d) })
	gp.GET("/:id/users", func(c *gin.Context) { relayStationUsers(c, d) })
	gp.PUT("/:id/users/:user_id/status", func(c *gin.Context) { updateRelayStationUserStatus(c, d) })
	gp.GET("/:id/user-risk-config", func(c *gin.Context) { relayStationUserRiskConfig(c, d) })
	gp.PUT("/:id/user-risk-config", func(c *gin.Context) { updateRelayStationUserRiskConfig(c, d) })
	gp.GET("/:id/distillation-config", func(c *gin.Context) { relayStationDistillationConfig(c, d) })
	gp.PUT("/:id/distillation-config", func(c *gin.Context) { updateRelayStationDistillationConfig(c, d) })
	gp.GET("/:id/distillation-observations", func(c *gin.Context) { relayStationDistillationObservations(c, d) })
	gp.POST("/:id/distillation-scan", func(c *gin.Context) { scanRelayStationDistillation(c, d) })
	gp.PUT("/:id/distillation-observations/:observation_id/review", func(c *gin.Context) { reviewRelayStationDistillation(c, d) })
	gp.GET("/:id/user-risk-auto-disable-logs", func(c *gin.Context) { relayStationUserRiskAutoDisableLogs(c, d) })
	gp.GET("/:id/user-risk-auto-disable-associations/preview", func(c *gin.Context) { relayStationUserRiskAutoDisableAssociationsPreview(c, d) })
	gp.POST("/:id/users/batch-limits", func(c *gin.Context) { updateRelayStationUserLimits(c, d) })
	gp.POST("/:id/users/batch-delete", func(c *gin.Context) { deleteRelayStationUsers(c, d) })
	gp.POST("/:id/accounts/batch-clone", func(c *gin.Context) { batchCloneRelayAccounts(c, d) })
	gp.POST("/:id/accounts/copy", func(c *gin.Context) { copyRelayStationAccounts(c, d) })
	gp.GET("/:id/users/:user_id/balance-history", func(c *gin.Context) { relayStationUserBalanceHistory(c, d) })
	gp.GET("/:id/accounts/:external_id/models", func(c *gin.Context) { relayStationAccountModels(c, d) })
	gp.GET("/:id/accounts/:external_id/usage-archives", func(c *gin.Context) { relayStationAccountUsageArchives(c, d) })
	gp.POST("/:id/accounts/:external_id/test", func(c *gin.Context) { relayStationTestAccount(c, d) })
	gp.POST("/:id/accounts/:external_id/cache-test", func(c *gin.Context) { relayStationAccountCacheTest(c, d) })
	gp.GET("/:id/accounts/:external_id/model-whitelist", func(c *gin.Context) { relayStationAccountModelWhitelist(c, d) })
	gp.POST("/:id/accounts/:external_id/model-whitelist/sync", func(c *gin.Context) { syncRelayStationAccountModelWhitelist(c, d) })
	gp.POST("/:id/accounts/:external_id/model-whitelist/test", func(c *gin.Context) { testRelayStationAccountModels(c, d) })
	gp.POST("/:id/accounts/:external_id/model-whitelist/remove", func(c *gin.Context) { removeRelayStationAccountModels(c, d) })
	gp.DELETE("/:id/accounts/:external_id/model-whitelist", func(c *gin.Context) { clearRelayStationAccountModelWhitelist(c, d) })
	gp.DELETE("/:id/accounts/:external_id", func(c *gin.Context) { deleteRelayStationAccount(c, d) })
	gp.DELETE("/:id/accounts", func(c *gin.Context) { deleteAllRelayStationAccounts(c, d) })
	gp.GET("/:id/groups/:external_id/models", func(c *gin.Context) { relayStationGroupModels(c, d) })
	gp.POST("/:id/groups/:external_id/test", func(c *gin.Context) { relayStationTestGroup(c, d) })
	gp.DELETE("/:id/groups/:external_id", func(c *gin.Context) { deleteRelayStationGroup(c, d) })
	gp.DELETE("/:id/groups", func(c *gin.Context) { deleteAllRelayStationGroups(c, d) })
	gp.PUT("/:id", func(c *gin.Context) { updateRelayStation(c, d) })
	gp.DELETE("/:id", func(c *gin.Context) { deleteRelayStation(c, d) })
	gp.POST("/:id/sync", func(c *gin.Context) { syncRelayStation(c, d) })
	gp.PUT("/:id/groups/sort-order", func(c *gin.Context) { updateRelayGroupSortOrder(c, d) })
	gp.PUT("/:id/groups/:external_id", func(c *gin.Context) { updateRelayGroup(c, d) })
	gp.PUT("/:id/channels/:external_id/mapping", func(c *gin.Context) { updateRelayMapping(c, d) })
	gp.PUT("/:id/accounts/cost-overrides", func(c *gin.Context) { updateRelayCostOverrides(c, d) })
	gp.PUT("/:id/accounts/groups", func(c *gin.Context) { updateRelayAccountGroupsBatch(c, d) })
	gp.PUT("/:id/accounts/model-types", func(c *gin.Context) { updateRelayAccountModelTypes(c, d) })
	gp.PUT("/:id/accounts/runtime-settings", func(c *gin.Context) { updateRelayAccountRuntimeSettings(c, d) })
	gp.PUT("/:id/dynamic-monitor", func(c *gin.Context) { updateRelayDynamicMonitor(c, d) })
	gp.PUT("/:id/accounts/schedulable", func(c *gin.Context) { updateRelayAccountsSchedulable(c, d) })
	gp.PUT("/:id/accounts/user-charge-excluded", func(c *gin.Context) { updateRelayAccountsUserChargeExcluded(c, d) })
	gp.POST("/:id/accounts/apply-suggestions", func(c *gin.Context) { applyRelayAccountSuggestions(c, d) })
	gp.POST("/:id/accounts/add-downgrades", func(c *gin.Context) { addRelayAccountDowngrades(c, d) })
	gp.PUT("/:id/accounts/:external_id/groups", func(c *gin.Context) { updateRelayAccountGroups(c, d) })
	gp.POST("/:id/accounts/:external_id/groups", func(c *gin.Context) { addRelayAccountGroup(c, d) })
	gp.PUT("/:id/accounts/:external_id/schedulable", func(c *gin.Context) { updateRelayAccountSchedulable(c, d) })
	gp.POST("/:id/accounts/:external_id/probe", func(c *gin.Context) { probeRelayAccount(c, d) })
	gp.POST("/:id/accounts/:external_id/apply-suggestion", func(c *gin.Context) { applyRelayAccountSuggestion(c, d) })
}

func syncAllRelayStations(c *gin.Context, d *Deps) {
	synced, failed, err := d.Relay.SyncAll(c.Request.Context())
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"synced": synced, "failed": failed}})
}

type relayStationInput struct {
	Name    string `json:"name"`
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
}

type relayStationUpdateInput struct {
	Name                            *string `json:"name"`
	BaseURL                         *string `json:"base_url"`
	APIKey                          *string `json:"api_key"`
	AutoAdjustEnabled               *bool   `json:"auto_adjust_enabled"`
	AutoAdjustNoProfitEnabled       *bool   `json:"auto_adjust_no_profit_enabled"`
	AutoPriorityEnabled             *bool   `json:"auto_priority_enabled"`
	AutoPriorityRecallEnabled       *bool   `json:"auto_priority_recall_enabled"`
	AutoPriorityRecallMinutes       *int    `json:"auto_priority_recall_minutes"`
	NewAccountModelTypeMatchMode    *string `json:"new_account_model_type_match_mode"`
	NewAccountModelTypeMatchPattern *string `json:"new_account_model_type_match_pattern"`
}

type relayMappingInput struct {
	MonitorChannelID *uint  `json:"monitor_channel_id"`
	UpstreamGroup    string `json:"upstream_group"`
}

type relayCostOverrideInput struct {
	AccountExternalIDs []int64  `json:"account_external_ids"`
	Mode               string   `json:"mode"`
	MonitorChannelID   *uint    `json:"monitor_channel_id"`
	UpstreamGroup      string   `json:"upstream_group"`
	ManualMultiplier   *float64 `json:"manual_multiplier"`
	Clear              bool     `json:"clear"`
}

type relayAccountGroupsInput struct {
	AccountExternalIDs []int64 `json:"account_external_ids"`
	GroupExternalIDs   []int64 `json:"group_external_ids"`
}

type relayAccountAddGroupInput struct {
	GroupExternalID int64 `json:"group_external_id"`
}

type relayAccountSchedulableInput struct {
	Schedulable *bool `json:"schedulable"`
}

type relayAccountSchedulableBatchInput struct {
	AccountExternalIDs []int64 `json:"account_external_ids"`
	Schedulable        *bool   `json:"schedulable"`
}

type relayAccountActionBatchInput struct {
	AccountExternalIDs      []int64           `json:"account_external_ids"`
	AccountGroupExternalIDs map[int64][]int64 `json:"account_group_external_ids"`
}

type relayAccountRuntimeSettingsInput struct {
	AccountExternalIDs []int64 `json:"account_external_ids"`
	Concurrency        *int    `json:"concurrency"`
	Priority           *int    `json:"priority"`
	PoolModeRetryCount *int    `json:"pool_mode_retry_count"`
}

type relayAccountModelTypesInput struct {
	AccountExternalIDs []int64 `json:"account_external_ids"`
	ModelType          string  `json:"model_type"`
}

type relayAccountUserChargeExcludedInput struct {
	AccountExternalIDs []int64 `json:"account_external_ids"`
	UserChargeExcluded *bool   `json:"user_charge_excluded"`
}

type relayAccountBatchCloneInput struct {
	Groups []relay.BatchCloneGroup `json:"groups"`
}

type relayGroupUpdateInput struct {
	Name                *string   `json:"name"`
	Description         *string   `json:"description"`
	RateMultiplier      *float64  `json:"rate_multiplier"`
	IsExclusive         *bool     `json:"is_exclusive"`
	Status              *string   `json:"status"`
	ModelTypes          *[]string `json:"model_types"`
	MonitorEnabled      *bool     `json:"monitor_enabled"`
	ModelPricingEnabled *bool     `json:"model_pricing_enabled"`
}

type relayGroupSortOrderInput struct {
	Updates []relay.GroupSortOrderUpdate `json:"updates"`
}

type relayUserStatusInput struct {
	Status string `json:"status"`
}

type relayUserLimitsInput struct {
	UserIDs     []int64 `json:"user_ids"`
	Concurrency *int    `json:"concurrency"`
	RPMLimit    *int    `json:"rpm_limit"`
}

type relayUserDeleteInput struct {
	UserIDs []int64 `json:"user_ids"`
}

type relayStationSummary struct {
	ID                              uint       `json:"id"`
	Name                            string     `json:"name"`
	BaseURL                         string     `json:"base_url"`
	APIKeyConfigured                bool       `json:"api_key_configured"`
	AutoAdjustEnabled               bool       `json:"auto_adjust_enabled"`
	AutoAdjustNoProfitEnabled       bool       `json:"auto_adjust_no_profit_enabled"`
	AutoPriorityEnabled             bool       `json:"auto_priority_enabled"`
	AutoPriorityRecallEnabled       bool       `json:"auto_priority_recall_enabled"`
	AutoPriorityRecallMinutes       int        `json:"auto_priority_recall_minutes"`
	NewAccountModelTypeMatchMode    string     `json:"new_account_model_type_match_mode"`
	NewAccountModelTypeMatchPattern string     `json:"new_account_model_type_match_pattern"`
	LastSyncedAt                    *time.Time `json:"last_synced_at,omitempty"`
	LastError                       string     `json:"last_error,omitempty"`
}

type relayOverview struct {
	Station             relayStationSummary        `json:"station"`
	Groups              []relayGroupView           `json:"groups"`
	Accounts            []relayAccountView         `json:"accounts"`
	Summary             relayRiskSummary           `json:"summary"`
	Adjustments         []relayAdjustmentView      `json:"adjustments"`
	MonitorChannels     []monitorChannelOption     `json:"monitor_channels"`
	DynamicMonitor      relay.DynamicMonitorConfig `json:"dynamic_monitor"`
	DynamicMonitorState relay.DynamicMonitorState  `json:"dynamic_monitor_state"`
	SyncAvailable       bool                       `json:"sync_available"`
	Range               string                     `json:"range"`
	UsageComplete       bool                       `json:"usage_complete"`
	UsageFailedAccounts int                        `json:"usage_failed_accounts"`
}

type relayUsageAccountView struct {
	ExternalID        int64    `json:"external_id"`
	UsageTotalTokens  int64    `json:"usage_total_tokens"`
	UserChargeAmount  float64  `json:"user_charge_amount"`
	AccountCostAmount *float64 `json:"account_cost_amount"`
	RequestCount      int64    `json:"request_count"`
}

type relayUsageView struct {
	Range          string                  `json:"range"`
	Accounts       []relayUsageAccountView `json:"accounts"`
	Complete       bool                    `json:"complete"`
	FailedAccounts int                     `json:"failed_accounts"`
}

// Explicit management projection: never serialize the storage archive itself.
// Null attribution fields preserve unknown/unbound values rather than implying 0.
type relayAccountUsageArchiveView struct {
	ID                 uint      `json:"id"`
	AccountExternalID  int64     `json:"account_external_id"`
	ChannelID          *uint     `json:"channel_id"`
	UpstreamGroup      string    `json:"upstream_group"`
	CostMultiplier     *float64  `json:"cost_multiplier"`
	UserChargeExcluded bool      `json:"user_charge_excluded"`
	Since              time.Time `json:"since"`
	Until              time.Time `json:"until"`
	QueryTimezone      string    `json:"query_timezone"`
	QueryStartDate     string    `json:"query_start_date"`
	QueryEndDate       string    `json:"query_end_date"`
	CapturedAt         time.Time `json:"captured_at"`
	UserCharge         float64   `json:"user_charge"`
	BaseCost           float64   `json:"base_cost"`
	AccountCost        float64   `json:"account_cost"`
	CostsComplete      bool      `json:"costs_complete"`
	BindingID          *uint     `json:"binding_id"`
	Evidence           string    `json:"evidence"`
}

func accountUsageArchiveViews(records []storage.RelayAccountUsageArchive) []relayAccountUsageArchiveView {
	views := make([]relayAccountUsageArchiveView, 0, len(records))
	for _, record := range records {
		views = append(views, relayAccountUsageArchiveView{
			ID: record.ID, AccountExternalID: record.AccountExternalID,
			ChannelID: record.MonitorChannelID, UpstreamGroup: record.UpstreamGroup,
			CostMultiplier: record.CostMultiplier, UserChargeExcluded: record.UserChargeExcluded,
			Since: record.Since, Until: record.Until, QueryTimezone: record.QueryTimezone,
			QueryStartDate: record.QueryStartDate, QueryEndDate: record.QueryEndDate,
			CapturedAt: record.CapturedAt, UserCharge: record.UserCharge,
			BaseCost: record.BaseCost, AccountCost: record.AccountCost,
			CostsComplete: record.CostsComplete, BindingID: record.BindingID, Evidence: record.Evidence,
		})
	}
	return views
}

type relayGroupOption struct {
	ExternalID       int64    `json:"external_id"`
	Name             string   `json:"name"`
	Platform         string   `json:"platform,omitempty"`
	Status           string   `json:"status,omitempty"`
	IsExclusive      bool     `json:"is_exclusive"`
	RequireOAuthOnly bool     `json:"require_oauth_only"`
	ModelTypes       []string `json:"model_types,omitempty"`
	RateMultiplier   float64  `json:"rate_multiplier"`
}

type relayAccountView struct {
	ExternalID            int64                        `json:"external_id"`
	Name                  string                       `json:"name"`
	BaseURL               string                       `json:"base_url,omitempty"`
	Platform              string                       `json:"platform,omitempty"`
	Type                  string                       `json:"type,omitempty"`
	Status                string                       `json:"status,omitempty"`
	Schedulable           bool                         `json:"schedulable"`
	Concurrency           int                          `json:"concurrency"`
	CurrentConcurrency    int                          `json:"current_concurrency"`
	Priority              int                          `json:"priority"`
	PoolMode              bool                         `json:"pool_mode"`
	PoolModeRetryCount    int                          `json:"pool_mode_retry_count"`
	CostMultiplier        *float64                     `json:"cost_multiplier,omitempty"`
	CostSource            string                       `json:"cost_source,omitempty"`
	CostObservedAt        *time.Time                   `json:"cost_observed_at,omitempty"`
	CostOverrideMode      string                       `json:"cost_override_mode,omitempty"`
	CostOverrideChannelID *uint                        `json:"cost_override_channel_id,omitempty"`
	CostOverrideGroup     string                       `json:"cost_override_group,omitempty"`
	CurrentGroups         []relayGroupOption           `json:"current_groups"`
	UnsafeGroups          []relayGroupOption           `json:"unsafe_groups"`
	NoProfitGroups        []relayGroupOption           `json:"no_profit_groups"`
	RecommendedGroup      *relayGroupOption            `json:"recommended_group,omitempty"`
	DowngradeGroup        *relayGroupOption            `json:"downgrade_group,omitempty"`
	DowngradeGroups       []relayGroupOption           `json:"downgrade_groups"`
	SuggestedGroupIDs     []int64                      `json:"suggested_group_ids"`
	CurrentMinMultiplier  *float64                     `json:"current_min_multiplier,omitempty"`
	Margin                *float64                     `json:"margin,omitempty"`
	RiskState             string                       `json:"risk_state"`
	CanApply              bool                         `json:"can_apply"`
	LatencySamples        []storage.RelayLatencySample `json:"latency_samples"`
	UsageTotalTokens      int64                        `json:"usage_total_tokens"`
	UserChargeAmount      float64                      `json:"user_charge_amount"`
	AccountPlan           string                       `json:"account_plan,omitempty"`
	ModelType             string                       `json:"model_type,omitempty"`
	UserChargeExcluded    bool                         `json:"user_charge_excluded"`
	// 近 1 小时的缓存命中率与成功率，nil 表示该窗口内无数据。
	CacheHitRate      *float64   `json:"cache_hit_rate,omitempty"`
	SuccessRate       *float64   `json:"success_rate,omitempty"`
	MetricsObservedAt *time.Time `json:"metrics_observed_at,omitempty"`
	CreatedAt         *time.Time `json:"created_at,omitempty"`
	LastUsedAt        *time.Time `json:"last_used_at,omitempty"`
}

type relayRiskSummary struct {
	AccountCount         int        `json:"account_count"`
	RiskAccountCount     int        `json:"risk_account_count"`
	NoProfitAccountCount int        `json:"no_profit_account_count"`
	NoSafeCandidateCount int        `json:"no_safe_candidate_count"`
	UnknownCostCount     int        `json:"unknown_cost_count"`
	AutoAdjustedCount    int        `json:"auto_adjusted_count"`
	LastAdjustmentAt     *time.Time `json:"last_adjustment_at,omitempty"`
}

type relayAdjustmentView struct {
	ID                     uint      `json:"id"`
	RelayStationID         uint      `json:"relay_station_id"`
	RelayStationName       string    `json:"relay_station_name,omitempty"`
	RelayAccountExternalID int64     `json:"relay_account_external_id"`
	AccountName            string    `json:"account_name"`
	AccountPlatform        string    `json:"account_platform,omitempty"`
	CostMultiplier         float64   `json:"cost_multiplier"`
	OldGroupIDs            []int64   `json:"old_group_ids"`
	NewGroupIDs            []int64   `json:"new_group_ids"`
	OldGroupNames          []string  `json:"old_group_names"`
	NewGroupNames          []string  `json:"new_group_names"`
	RecommendedGroupID     *int64    `json:"recommended_group_id,omitempty"`
	OldConcurrency         *int      `json:"old_concurrency,omitempty"`
	NewConcurrency         *int      `json:"new_concurrency,omitempty"`
	OldPriority            *int      `json:"old_priority,omitempty"`
	NewPriority            *int      `json:"new_priority,omitempty"`
	OldPoolModeRetryCount  *int      `json:"old_pool_mode_retry_count,omitempty"`
	NewPoolModeRetryCount  *int      `json:"new_pool_mode_retry_count,omitempty"`
	Source                 string    `json:"source"`
	Action                 string    `json:"action"`
	Success                bool      `json:"success"`
	ErrorMessage           string    `json:"error_message,omitempty"`
	AppliedAt              time.Time `json:"applied_at"`
}

type monitorChannelOption struct {
	ID     uint     `json:"id"`
	Name   string   `json:"name"`
	Type   string   `json:"type"`
	Groups []string `json:"groups"`
}

type relayGroupView struct {
	ID                  uint               `json:"id"`
	ExternalID          int64              `json:"external_id"`
	Name                string             `json:"name"`
	Description         string             `json:"description,omitempty"`
	Platform            string             `json:"platform,omitempty"`
	Status              string             `json:"status,omitempty"`
	IsExclusive         bool               `json:"is_exclusive"`
	RequireOAuthOnly    bool               `json:"require_oauth_only"`
	SortOrder           int                `json:"sort_order"`
	AccountTypes        []string           `json:"account_types"`
	ModelTypes          []string           `json:"model_types"`
	RateMultiplier      float64            `json:"rate_multiplier"`
	MonitorEnabled      bool               `json:"monitor_enabled"`
	ModelPricingEnabled bool               `json:"model_pricing_enabled"`
	AccountCount        int                `json:"account_count"`
	PricedAccountCount  int                `json:"priced_account_count"`
	Channels            []relayChannelView `json:"channels"`
}

type relayChannelView struct {
	ExternalID                 int64      `json:"external_id"`
	Name                       string     `json:"name"`
	Description                string     `json:"description,omitempty"`
	Status                     string     `json:"status,omitempty"`
	MonitorChannelID           *uint      `json:"monitor_channel_id,omitempty"`
	UpstreamGroup              string     `json:"upstream_group,omitempty"`
	UpstreamRatio              *float64   `json:"upstream_ratio,omitempty"`
	UpstreamLastSeenAt         *time.Time `json:"upstream_last_seen_at,omitempty"`
	RatioDelta                 *float64   `json:"ratio_delta,omitempty"`
	ProfitRatio                *float64   `json:"profit_ratio,omitempty"`
	ProfitSource               string     `json:"profit_source,omitempty"`
	BillingModelSource         string     `json:"billing_model_source,omitempty"`
	ApplyPricingToAccountStats bool       `json:"apply_pricing_to_account_stats"`
	PricingModelCount          int        `json:"pricing_model_count"`
	PricingRuleCount           int        `json:"pricing_rule_count"`
	PricingModels              []string   `json:"pricing_models"`
	PricingChangedAt           *time.Time `json:"pricing_changed_at,omitempty"`
}

func listRelayStations(c *gin.Context, d *Deps) {
	list, err := d.RelayStations.ListForManagement(c.Request.Context())
	if err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	out := make([]relayStationSummary, 0, len(list))
	for _, station := range list {
		item := stationSummary(&station.RelayStation)
		item.APIKeyConfigured = station.APIKeyConfigured
		out = append(out, item)
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

func createRelayStation(c *gin.Context, d *Deps) {
	var in relayStationInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	station, err := d.Relay.Create(relay.CreateInput{Name: in.Name, BaseURL: in.BaseURL, APIKey: in.APIKey})
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": stationSummary(station)})
}

func updateRelayStation(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	var in relayStationUpdateInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	station, err := d.Relay.Update(id, relay.UpdateInput{
		Name: in.Name, BaseURL: in.BaseURL, APIKey: in.APIKey,
		AutoAdjustEnabled: in.AutoAdjustEnabled, AutoAdjustNoProfitEnabled: in.AutoAdjustNoProfitEnabled,
		AutoPriorityEnabled: in.AutoPriorityEnabled, AutoPriorityRecallEnabled: in.AutoPriorityRecallEnabled,
		AutoPriorityRecallMinutes:       in.AutoPriorityRecallMinutes,
		NewAccountModelTypeMatchMode:    in.NewAccountModelTypeMatchMode,
		NewAccountModelTypeMatchPattern: in.NewAccountModelTypeMatchPattern,
	})
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": stationSummary(station)})
}

func relayStationUserRiskConfig(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	config, err := d.Relay.UserRiskConfig(id)
	if err != nil {
		fail(c, http.StatusNotFound, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"config": config, "examples": relay.UserRiskExamples(config)}})
}

func updateRelayStationUserRiskConfig(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	var input relay.UserRiskConfig
	if err := c.ShouldBindJSON(&input); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	config, err := d.Relay.SaveUserRiskConfig(id, input)
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"config": config, "examples": relay.UserRiskExamples(config)}})
}

type relayUserAutoDisableLogView struct {
	ID                  uint                          `json:"id"`
	UserID              int64                         `json:"user_id"`
	Email               string                        `json:"email"`
	Username            string                        `json:"username,omitempty"`
	RegistrationIP      string                        `json:"registration_ip,omitempty"`
	AssociationEvidence relay.UserAssociationEvidence `json:"association_evidence"`
	RiskScore           int                           `json:"risk_score"`
	Threshold           int                           `json:"threshold"`
	Reasons             []relay.UserRiskReason        `json:"reasons"`
	ReasonsUnavailable  bool                          `json:"reasons_unavailable,omitempty"`
	TriggeredAt         time.Time                     `json:"triggered_at"`
}

func relayStationUserRiskAutoDisableLogs(c *gin.Context, d *Deps) {
	relayStationUserRiskAutoDisableLogsInternal(c, d, false)
}

func relayStationUserRiskAutoDisableAssociationsPreview(c *gin.Context, d *Deps) {
	relayStationUserRiskAutoDisableLogsInternal(c, d, true)
}

// History reads local records only. Preview is an explicit bounded read-only
// operation; neither path evaluates risk or writes snapshots or cache.
func relayStationUserRiskAutoDisableLogsInternal(c *gin.Context, d *Deps, preview bool) {
	id, err := uintParam(c, "id")
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID_STATION_ID", "error": "无效的站点标识"})
		return
	}
	limit := 100
	if raw := c.Query("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 200 {
			c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID_LIMIT", "error": "limit 必须是 1 到 200 的正整数"})
			return
		}
	}
	readFailure := gin.H{"code": "HISTORY_READ_FAILED", "error": "无法读取历史记录"}
	if preview {
		readFailure = gin.H{"code": "PREVIEW_READ_FAILED", "error": "无法读取预演数据"}
	}
	ctx := c.Request.Context()
	cursor := c.Query("cursor")
	page, rawConfig, err := d.RelayStations.ReadUserAutoDisableHistory(ctx, id, limit, cursor, preview)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrUserRiskHistoryStationNotFound):
			c.JSON(http.StatusNotFound, gin.H{"code": "STATION_NOT_FOUND", "error": "站点不存在"})
		case errors.Is(err, storage.ErrInvalidUserAutoDisableCursor):
			c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID_HISTORY_CURSOR", "error": "无效的历史游标"})
		default:
			c.JSON(http.StatusInternalServerError, readFailure)
		}
		return
	}
	items := make([]relayUserAutoDisableLogView, 0, len(page.Items))
	associationDataComplete := true
	for _, item := range page.Items {
		evidence, reasons, reasonsValid := relay.UserAutoDisableLogSnapshots(item)
		registrationIP := ""
		if evidence.Registration != nil {
			registrationIP = evidence.Registration.IP
		}
		if evidence.Registration == nil || evidence.Status == "partial" || evidence.Status == "unavailable" {
			associationDataComplete = false
		}
		items = append(items, relayUserAutoDisableLogView{
			ID: item.ID, UserID: item.UserID, Email: item.Email, Username: item.Username,
			RegistrationIP: registrationIP, AssociationEvidence: evidence,
			RiskScore: item.RiskScore, Threshold: item.Threshold, Reasons: reasons, ReasonsUnavailable: !reasonsValid, TriggeredAt: item.TriggeredAt,
		})
	}
	if preview {
		// No verified registration subject is available to add edges. Report
		// saved associations without using cache rows or contacting the station.
		matches := d.Relay.PreviewRegistrationAssociations(ctx, id, page.Items)
		result := redactedAssociationPreview(items, page, matches)
		countMatches := !page.HasMore && cursor == "" && int64(len(page.Items)) == page.Total
		result["history_count_matches_total"] = countMatches
		result["history_consistency_verified"] = true
		result["history_consistency_scope"] = "request"
		result["history_incomplete"] = !countMatches
		result["loaded_association_data_complete"] = len(items) == 0
		result["association_data_complete"] = countMatches && len(items) == 0
		result["registration_verification_available"] = false
		result["scope"] = "bounded_history"
		c.JSON(http.StatusOK, gin.H{"data": result})
		return
	}
	config := relay.ParseUserRiskConfig(rawConfig)
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"logs": items, "config": config, "examples": relay.UserRiskExamples(config),
		"association_data_complete": associationDataComplete,
		"total":                     page.Total, "has_more": page.HasMore, "next_cursor": page.NextCursor,
		"history_kind": "auto_disable_success", "history_incomplete": page.HasMore,
		// COUNT and page queries are separate statements, and subsequent pages
		// are separate requests; even a single page has no snapshot guarantee.
		"history_consistency_verified": false,
	}})
}

// redactedAssociationPreview reports saved associations using only safe
// identifiers and aggregate counts. Current sources cannot add any edges.
func redactedAssociationPreview(items []relayUserAutoDisableLogView, page storage.RelayUserAutoDisableLogPage, matches map[uint]relay.AssociationPreviewMatch) gin.H {
	records := make([]gin.H, 0, len(items))
	counts := map[string]int{"confirmed": 0, "already_confirmed": 0, "not_checked": 0, "no_current_user": 0, "ambiguous": 0, "missing_detail": 0, "timeout": 0, "incomplete": 0}
	for _, item := range items {
		evidence := item.AssociationEvidence
		outcome, kind := "missing_detail", "none"
		refsByKind := make(map[string][]int64)
		for _, source := range evidence.Sources {
			if source.Status != "confirmed" {
				continue
			}
			sourceKind := ""
			switch source.Kind {
			case "registration_audit":
				sourceKind, kind = "audit_log_detail", "audit_log_detail"
				outcome = "already_confirmed"
			case "same_ip_concurrent":
				sourceKind = "usage_overlap"
				if outcome == "missing_detail" {
					outcome, kind = "already_confirmed", sourceKind
				}
			case "legacy_snapshot":
				sourceKind = "legacy_snapshot"
				if outcome == "missing_detail" {
					outcome, kind = "already_confirmed", sourceKind
				}
			default:
				continue
			}
			if _, exists := refsByKind[sourceKind]; !exists {
				refsByKind[sourceKind] = []int64{}
			}
			for _, ref := range source.ReferenceIDs {
				if ref > 0 {
					refsByKind[sourceKind] = append(refsByKind[sourceKind], ref)
				}
			}
		}
		if match, ok := matches[item.ID]; ok && outcome == "missing_detail" {
			// A historical cache hit is evidence about the past, not proof that
			// the user exists or remains unique today.
			outcome = match.Outcome
		} else if outcome == "missing_detail" && (evidence.Status == "partial" || evidence.Status == "unavailable" || (evidence.Status == "legacy" && evidence.Registration == nil)) {
			outcome = "incomplete"
		}
		counts[outcome]++
		// The legacy single-source fields contain only IDs of source_kind;
		// clients needing all references can use the typed sources array.
		typedSources := make([]gin.H, 0, len(refsByKind))
		for _, entry := range []struct{ kind, referenceType string }{{"audit_log_detail", "audit_log_id"}, {"usage_overlap", "user_id"}, {"legacy_snapshot", "none"}} {
			if ids, ok := refsByKind[entry.kind]; ok {
				typedSources = append(typedSources, gin.H{"kind": entry.kind, "reference_type": entry.referenceType, "reference_ids": ids})
			}
		}
		refs := refsByKind[kind]
		if refs == nil {
			refs = []int64{}
		}
		record := gin.H{"log_id": item.ID, "user_id": item.UserID, "outcome": outcome, "source_kind": kind, "source_reference_ids": refs, "sources": typedSources, "would_write": false}
		if match, ok := matches[item.ID]; ok {
			record["registration_outcome"] = match.Outcome
			if match.Outcome == "not_checked" {
				record["registration_reason"] = "identity_unproven"
			}
		}
		records = append(records, record)
	}
	groups := associationPreviewGroups(items)
	return gin.H{
		"mode": "dry-run", "writes": 0, "scanned_logs": len(items), "records": records,
		"counts": counts, "groups_before": groups, "groups_after": groups, "expected_group_changes": 0,
		"expected_group_changes_unit": "pairwise_group_merges", "group_statistics_scope": "loaded_records_only", "group_partition_monotonic": true,
		"total": page.Total, "has_more": page.HasMore, "next_cursor": page.NextCursor,
		"source": "local_snapshots",
	}
}

func associationPreviewSourceConfirmed(e relay.UserAssociationEvidence, kind string) bool {
	for _, source := range e.Sources {
		if source.Kind == kind && source.Status == "confirmed" {
			return true
		}
	}
	return false
}

// associationPreviewGroups computes only aggregate sizes; internal IP keys are
// never included in the response. Each saved log is counted exactly once.
func associationPreviewGroups(items []relayUserAutoDisableLogView) gin.H {
	parents := make([]int, len(items))
	for i := range parents {
		parents[i] = i
	}
	var root func(int) int
	root = func(i int) int {
		if parents[i] != i {
			parents[i] = root(parents[i])
		}
		return parents[i]
	}
	owners := make(map[string]int)
	join := func(i int, key string) {
		if previous, ok := owners[key]; ok {
			parents[root(i)] = root(previous)
		} else {
			owners[key] = i
		}
	}
	validUserID := func(id int64) bool { return id > 0 && id <= 9007199254740991 }
	for i, item := range items {
		e := item.AssociationEvidence
		if validUserID(item.UserID) {
			join(i, "user:"+strconv.FormatInt(item.UserID, 10))
			if e.Status == "legacy" || associationPreviewSourceConfirmed(e, "same_ip_concurrent") {
				for _, userID := range e.ConcurrentUserIDs {
					if validUserID(userID) && userID != item.UserID {
						join(i, "user:"+strconv.FormatInt(userID, 10))
					}
				}
			}
		}
		if e.Registration != nil && strings.TrimSpace(e.Registration.IP) != "" && (e.Status == "legacy" || associationPreviewSourceConfirmed(e, "registration_audit")) {
			join(i, "registration:"+strings.TrimSpace(e.Registration.IP))
		}
	}
	sizes := make(map[int]int)
	accounts := make(map[int]map[int64]struct{})
	for i, item := range items {
		key := root(i)
		sizes[key]++
		if accounts[key] == nil {
			accounts[key] = make(map[int64]struct{})
		}
		if validUserID(item.UserID) {
			accounts[key][item.UserID] = struct{}{}
		}
	}
	recordHistogram := make(map[string]int)
	accountHistogram := make(map[string]int)
	for key, size := range sizes {
		recordHistogram[strconv.Itoa(size)]++
		accountHistogram[strconv.Itoa(len(accounts[key]))]++
	}
	// size_histogram is retained for compatibility and counts saved records.
	return gin.H{"count": len(sizes), "size_histogram": recordHistogram, "size_histogram_unit": "history_records", "record_count_histogram": recordHistogram, "account_count_histogram": accountHistogram}
}

func updateRelayDynamicMonitor(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	var in relay.DynamicMonitorConfig
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	config, err := d.Relay.SaveDynamicMonitorConfig(id, in)
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	station, err := d.RelayStations.FindByID(id)
	if err != nil {
		fail(c, http.StatusNotFound, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"config": config,
		"state":  relay.ParseDynamicMonitorState(station.DynamicMonitorState),
	}})
}

func updateRelayGroup(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	externalID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || externalID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("无效的中转站分组 ID"))
		return
	}
	var in relayGroupUpdateInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	group, err := d.Relay.UpdateGroup(c.Request.Context(), stationID, externalID, relay.GroupUpdateInput{
		Name: in.Name, Description: in.Description, RateMultiplier: in.RateMultiplier,
		IsExclusive: in.IsExclusive, Status: in.Status,
		ModelTypes: in.ModelTypes, MonitorEnabled: in.MonitorEnabled, ModelPricingEnabled: in.ModelPricingEnabled,
	})
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": groupOption(*group)})
}

func deleteRelayStationGroup(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	externalID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || externalID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("无效的中转站分组 ID"))
		return
	}
	if err := d.Relay.DeleteGroup(c.Request.Context(), stationID, externalID); err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"deleted": true}})
}

func deleteRelayStationAccount(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	externalID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || externalID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("无效的中转站账号 ID"))
		return
	}
	if err := d.Relay.DeleteAccount(c.Request.Context(), stationID, externalID); err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"deleted": true}})
}

func deleteAllRelayStationAccounts(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	deleted, err := d.Relay.DeleteAllAccounts(c.Request.Context(), stationID)
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"deleted": deleted}})
}

func batchCloneRelayAccounts(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	var in relayAccountBatchCloneInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	result, err := d.Relay.BatchCloneAccounts(c.Request.Context(), stationID, relay.BatchCloneInput{Groups: in.Groups})
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, relay.ErrInvalidBatchCloneInput) {
			status = http.StatusBadRequest
		}
		fail(c, status, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func deleteAllRelayStationGroups(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	deleted, err := d.Relay.DeleteAllGroups(c.Request.Context(), stationID)
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"deleted": deleted}})
}

func updateRelayGroupSortOrder(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	var in relayGroupSortOrderInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if err := d.Relay.UpdateGroupSortOrders(c.Request.Context(), stationID, in.Updates); err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"updated": len(in.Updates)}})
}

func deleteRelayStation(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if err := d.Relay.Delete(id); err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func syncRelayStation(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if err := d.Relay.Sync(c.Request.Context(), id); err != nil {
		failRelayAdminRead(c, err)
		return
	}
	relayStationOverview(c, d)
}

func updateRelayMapping(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	externalID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || externalID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("无效的中转站渠道 ID"))
		return
	}
	var in relayMappingInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if _, err := d.RelayStations.FindByID(stationID); err != nil {
		fail(c, http.StatusNotFound, errors.New("中转站不存在"))
		return
	}
	if _, err := d.RelayStations.FindChannelByExternalID(stationID, externalID); err != nil {
		fail(c, http.StatusNotFound, errors.New("中转站渠道不存在或快照已过期"))
		return
	}
	in.UpstreamGroup = strings.TrimSpace(in.UpstreamGroup)
	if in.MonitorChannelID == nil {
		if err := d.RelayStations.DeleteMapping(stationID, externalID); err != nil {
			fail(c, http.StatusInternalServerError, err)
			return
		}
		relayStationOverview(c, d)
		return
	}
	if in.MonitorChannelID != nil {
		if _, err := d.Channels.FindByID(*in.MonitorChannelID); err != nil {
			fail(c, http.StatusBadRequest, errors.New("监测渠道不存在"))
			return
		}
	}
	if in.UpstreamGroup == "" {
		fail(c, http.StatusBadRequest, errors.New("选择成本来源渠道后必须选择分组"))
		return
	}
	rates, err := d.Rates.ListByChannel(*in.MonitorChannelID)
	if err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	groupExists := false
	for _, rate := range rates {
		if rate.ModelName == in.UpstreamGroup {
			if rate.Source == storage.RateSnapshotSourceRelayAccount {
				fail(c, http.StatusBadRequest, errors.New("自动关联账号分组不能作为手工成本来源"))
				return
			}
			groupExists = true
			break
		}
	}
	if !groupExists {
		fail(c, http.StatusBadRequest, errors.New("所选成本来源分组不存在，请先同步该监测渠道"))
		return
	}
	if err := d.RelayStations.UpsertMapping(&storage.RelayChannelMapping{
		RelayStationID: stationID, RelayChannelExternalID: externalID,
		MonitorChannelID: in.MonitorChannelID, UpstreamGroup: in.UpstreamGroup,
	}); err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	relayStationOverview(c, d)
}

func updateRelayCostOverrides(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	var in relayCostOverrideInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if len(in.AccountExternalIDs) == 0 || len(in.AccountExternalIDs) > 100 {
		fail(c, http.StatusBadRequest, errors.New("account_external_ids 必须包含 1 到 100 个账号"))
		return
	}
	if _, err := d.RelayStations.FindByID(stationID); err != nil {
		fail(c, http.StatusNotFound, errors.New("中转站不存在"))
		return
	}
	if in.Clear {
		if err := d.Relay.SetAccountCostOverrides(c.Request.Context(), stationID, in.AccountExternalIDs, nil); err != nil {
			fail(c, http.StatusInternalServerError, err)
			return
		}
		relayStationOverview(c, d)
		return
	}
	in.Mode = strings.ToLower(strings.TrimSpace(in.Mode))
	in.UpstreamGroup = strings.TrimSpace(in.UpstreamGroup)
	switch in.Mode {
	case "channel_group":
		if in.MonitorChannelID == nil || in.UpstreamGroup == "" {
			fail(c, http.StatusBadRequest, errors.New("渠道分组绑定必须选择渠道和分组"))
			return
		}
		if _, err := d.Channels.FindByID(*in.MonitorChannelID); err != nil {
			fail(c, http.StatusBadRequest, errors.New("监测渠道不存在"))
			return
		}
		rates, err := d.Rates.ListByChannel(*in.MonitorChannelID)
		if err != nil {
			fail(c, http.StatusInternalServerError, err)
			return
		}
		found := false
		for _, rate := range rates {
			if rate.ModelName == in.UpstreamGroup && rate.Ratio >= 0 {
				if rate.Source == storage.RateSnapshotSourceRelayAccount {
					fail(c, http.StatusBadRequest, errors.New("自动关联账号分组不能作为手工成本来源"))
					return
				}
				found = true
				break
			}
		}
		if !found {
			fail(c, http.StatusBadRequest, errors.New("所选渠道分组倍率不存在，请先同步渠道"))
			return
		}
	case "manual":
		if in.ManualMultiplier == nil || *in.ManualMultiplier < 0 {
			fail(c, http.StatusBadRequest, errors.New("手工倍率必须是非负数"))
			return
		}
	default:
		fail(c, http.StatusBadRequest, errors.New("成本绑定模式必须是 channel_group 或 manual"))
		return
	}
	if err := d.Relay.SetAccountCostOverrides(c.Request.Context(), stationID, in.AccountExternalIDs, &storage.RelayAccountCostOverride{
		Mode: in.Mode, MonitorChannelID: in.MonitorChannelID, UpstreamGroup: in.UpstreamGroup,
		ManualMultiplier: in.ManualMultiplier,
	}); err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	relayStationOverview(c, d)
}

func updateRelayAccountGroups(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	externalID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || externalID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("无效的中转站账号 ID"))
		return
	}
	var in relayAccountGroupsInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if err := d.Relay.SetGroups(c.Request.Context(), stationID, externalID, in.GroupExternalIDs); err != nil {
		fail(c, http.StatusConflict, err)
		return
	}
	relayStationOverview(c, d)
}

func addRelayAccountGroup(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	externalID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || externalID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("无效的中转站账号 ID"))
		return
	}
	var in relayAccountAddGroupInput
	if err := c.ShouldBindJSON(&in); err != nil || in.GroupExternalID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("group_external_id 必须是有效的销售分组 ID"))
		return
	}
	if err := d.Relay.AddGroup(c.Request.Context(), stationID, externalID, in.GroupExternalID); err != nil {
		fail(c, http.StatusConflict, err)
		return
	}
	relayStationOverview(c, d)
}

func updateRelayAccountGroupsBatch(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	var in relayAccountGroupsInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if len(in.AccountExternalIDs) == 0 || len(in.AccountExternalIDs) > 100 {
		fail(c, http.StatusBadRequest, errors.New("account_external_ids 必须包含 1 到 100 个账号"))
		return
	}
	if err := d.Relay.SetGroupsBatch(c.Request.Context(), stationID, in.AccountExternalIDs, in.GroupExternalIDs); err != nil {
		fail(c, http.StatusConflict, err)
		return
	}
	relayStationOverview(c, d)
}

func updateRelayAccountModelTypes(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	var in relayAccountModelTypesInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if len(in.AccountExternalIDs) == 0 || len(in.AccountExternalIDs) > 100 {
		fail(c, http.StatusBadRequest, errors.New("account_external_ids 必须包含 1 到 100 个账号"))
		return
	}
	modelType := strings.TrimSpace(in.ModelType)
	if len(modelType) > 64 {
		fail(c, http.StatusBadRequest, errors.New("模型类型过长"))
		return
	}
	if err := d.RelayStations.SetAccountModelTypes(stationID, in.AccountExternalIDs, modelType); err != nil {
		fail(c, http.StatusConflict, err)
		return
	}
	relayStationOverview(c, d)
}

func updateRelayAccountSchedulable(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	externalID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || externalID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("无效的中转站账号 ID"))
		return
	}
	var in relayAccountSchedulableInput
	if err := c.ShouldBindJSON(&in); err != nil || in.Schedulable == nil {
		fail(c, http.StatusBadRequest, errors.New("schedulable 必须是布尔值"))
		return
	}
	if err := d.Relay.SetSchedulable(c.Request.Context(), stationID, externalID, *in.Schedulable); err != nil {
		fail(c, http.StatusConflict, err)
		return
	}
	relayStationOverview(c, d)
}

// updateRelayAccountsUserChargeExcluded 批量标记账号是否计入用户扣费统计。
// 只改 Hub 侧汇总口径，不触碰远端中转站，因此返回的仍是标准批量执行结果。
func updateRelayAccountsUserChargeExcluded(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	var in relayAccountUserChargeExcludedInput
	if err := c.ShouldBindJSON(&in); err != nil || in.UserChargeExcluded == nil {
		fail(c, http.StatusBadRequest, errors.New("user_charge_excluded 必须是布尔值"))
		return
	}
	if err := validateRelayAccountBatchIDs(in.AccountExternalIDs); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	result, err := d.Relay.SetUserChargeExcludedBatch(stationID, in.AccountExternalIDs, *in.UserChargeExcluded)
	if err != nil {
		fail(c, http.StatusConflict, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func updateRelayAccountsSchedulable(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	var in relayAccountSchedulableBatchInput
	if err := c.ShouldBindJSON(&in); err != nil || in.Schedulable == nil {
		fail(c, http.StatusBadRequest, errors.New("schedulable 必须是布尔值"))
		return
	}
	if err := validateRelayAccountBatchIDs(in.AccountExternalIDs); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	result, err := d.Relay.SetSchedulableBatch(c.Request.Context(), stationID, in.AccountExternalIDs, *in.Schedulable)
	if err != nil {
		fail(c, http.StatusConflict, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func applyRelayAccountSuggestions(c *gin.Context, d *Deps) {
	stationID, ids, selectedGroups, ok := relayAccountActionBatchParams(c)
	if !ok {
		return
	}
	result, err := d.Relay.ApplySuggestionsBatchWithSelections(c.Request.Context(), stationID, ids, selectedGroups)
	if err != nil {
		fail(c, http.StatusConflict, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func addRelayAccountDowngrades(c *gin.Context, d *Deps) {
	stationID, ids, selectedGroups, ok := relayAccountActionBatchParams(c)
	if !ok {
		return
	}
	result, err := d.Relay.AddDowngradesBatchWithSelections(c.Request.Context(), stationID, ids, selectedGroups)
	if err != nil {
		fail(c, http.StatusConflict, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func relayAccountActionBatchParams(c *gin.Context) (uint, []int64, map[int64][]int64, bool) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return 0, nil, nil, false
	}
	var in relayAccountActionBatchInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return 0, nil, nil, false
	}
	if err := validateRelayAccountBatchIDs(in.AccountExternalIDs); err != nil {
		fail(c, http.StatusBadRequest, err)
		return 0, nil, nil, false
	}
	return stationID, in.AccountExternalIDs, in.AccountGroupExternalIDs, true
}

func validateRelayAccountBatchIDs(ids []int64) error {
	if len(ids) == 0 || len(ids) > 1000 {
		return errors.New("account_external_ids 必须包含 1 到 1000 个账号")
	}
	return nil
}

func updateRelayAccountRuntimeSettings(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	var in relayAccountRuntimeSettingsInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if len(in.AccountExternalIDs) == 0 || len(in.AccountExternalIDs) > 100 {
		fail(c, http.StatusBadRequest, errors.New("account_external_ids 必须包含 1 到 100 个账号"))
		return
	}
	if err := d.Relay.SetRuntimeSettingsBatch(c.Request.Context(), stationID, in.AccountExternalIDs, in.Concurrency, in.Priority, in.PoolModeRetryCount); err != nil {
		fail(c, http.StatusConflict, err)
		return
	}
	relayStationOverview(c, d)
}

func probeRelayAccount(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	externalID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || externalID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("无效的中转站账号 ID"))
		return
	}
	if err := d.Relay.ProbeAccount(c.Request.Context(), stationID, externalID); err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	relayStationOverview(c, d)
}

func applyRelayAccountSuggestion(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	externalID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || externalID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("无效的中转站账号 ID"))
		return
	}
	if err := d.Relay.ApplySuggestion(c.Request.Context(), stationID, externalID); err != nil {
		fail(c, http.StatusConflict, err)
		return
	}
	relayStationOverview(c, d)
}

func relayAccountViewFromRisk(risk relay.AccountRisk) relayAccountView {
	account := risk.Account
	view := relayAccountView{
		ExternalID: account.ExternalID, Name: account.Name,
		BaseURL: account.BaseURL, Platform: account.Platform, Type: account.Type,
		Status: account.Status, Schedulable: account.Schedulable,
		AccountPlan: account.AccountPlan, CreatedAt: account.CreatedAt, LastUsedAt: account.LastUsedAt, ModelType: account.ModelType,
		CacheHitRate: account.CacheHitRate, SuccessRate: account.SuccessRate, MetricsObservedAt: account.MetricsObservedAt,
		Concurrency: account.Concurrency, CurrentConcurrency: account.CurrentConcurrency, Priority: account.Priority,
		PoolMode: account.PoolMode, PoolModeRetryCount: account.PoolModeRetryCount,
		UserChargeExcluded: account.UserChargeExcluded,
		CostMultiplier:     account.RateMultiplier, CurrentGroups: groupOptions(risk.CurrentGroups),
		CostSource: account.RateSource, CostObservedAt: account.RateObservedAt,
		UnsafeGroups: groupOptions(risk.UnsafeGroups), NoProfitGroups: groupOptions(risk.NoProfitGroups),
		DowngradeGroups: groupOptions(risk.DowngradeGroups), SuggestedGroupIDs: risk.SuggestedGroupIDs,
		CurrentMinMultiplier: risk.CurrentMinMultiplier, Margin: risk.Margin,
		RiskState: risk.State, CanApply: risk.CanApply, LatencySamples: []storage.RelayLatencySample{},
	}
	if account.LatencySamplesJSON != "" {
		_ = json.Unmarshal([]byte(account.LatencySamplesJSON), &view.LatencySamples)
	}
	if risk.CostOverride != nil {
		view.CostOverrideMode = risk.CostOverride.Mode
		view.CostOverrideChannelID = risk.CostOverride.MonitorChannelID
		view.CostOverrideGroup = risk.CostOverride.UpstreamGroup
	}
	if risk.RecommendedGroup != nil {
		candidate := groupOption(*risk.RecommendedGroup)
		view.RecommendedGroup = &candidate
	}
	if risk.DowngradeGroup != nil {
		candidate := groupOption(*risk.DowngradeGroup)
		view.DowngradeGroup = &candidate
	}
	return view
}

func relayStationOverview(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	station, err := d.RelayStations.FindByID(id)
	if err != nil {
		fail(c, http.StatusNotFound, err)
		return
	}
	groups, err := d.RelayStations.ListGroups(id)
	if err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	channels, err := d.RelayStations.ListChannels(id)
	if err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	links, err := d.RelayStations.ListLinks(id)
	if err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	mappings, err := d.RelayStations.ListMappings(id)
	if err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	monitorChannels, err := d.Channels.List()
	if err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	risks, err := d.Relay.Risks(id)
	if err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	_, rangeName := dashboardSince(c.DefaultQuery("range", "today"))
	adjustments, err := d.RelayStations.ListAdjustmentLogsByCategory(id, 50)
	if err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	channelByLocalID := make(map[uint]storage.RelayChannel, len(channels))
	for _, channel := range channels {
		channelByLocalID[channel.ID] = channel
	}
	mappingByExternalID := make(map[int64]storage.RelayChannelMapping, len(mappings))
	for _, mapping := range mappings {
		mappingByExternalID[mapping.RelayChannelExternalID] = mapping
	}
	// Options and explicit mappings share one read, including mappings to a
	// channel absent from the current list. Never turn a read failure into an
	// apparently successful empty cost mapping.
	rateChannelIDs := relayOverviewRateChannelIDs(monitorChannels, mappings)
	rateCache, err := d.Rates.ListByChannelsContext(c.Request.Context(), rateChannelIDs)
	if err != nil {
		fail(c, http.StatusInternalServerError, err)
		return
	}
	monitorOptions, ratesByGroup := relayOverviewRateViews(monitorChannels, rateCache)
	linksByGroup := relayOverviewLinksByGroup(links)

	groupViews := make([]relayGroupView, 0, len(groups))
	accountTypesByGroup := make(map[int64]map[string]struct{}, len(groups))
	// 分组账号数按“账号归属”统计：用账号集合去重，避免同一账号在同组重复计数，
	// 与 account_count 字段的“该分组下的账号总数”语义保持一致。
	accountsByGroup := make(map[int64]map[int64]struct{}, len(groups))
	for _, risk := range risks {
		accountType := strings.ToLower(strings.TrimSpace(risk.Account.Type))
		if accountType == "" {
			accountType = "unknown"
		}
		for _, group := range risk.CurrentGroups {
			if accountTypesByGroup[group.ExternalID] == nil {
				accountTypesByGroup[group.ExternalID] = make(map[string]struct{})
			}
			accountTypesByGroup[group.ExternalID][accountType] = struct{}{}
			if accountsByGroup[group.ExternalID] == nil {
				accountsByGroup[group.ExternalID] = make(map[int64]struct{})
			}
			accountsByGroup[group.ExternalID][risk.Account.ExternalID] = struct{}{}
		}
	}
	for _, group := range groups {
		accountTypes := make([]string, 0, len(accountTypesByGroup[group.ExternalID]))
		for accountType := range accountTypesByGroup[group.ExternalID] {
			accountTypes = append(accountTypes, accountType)
		}
		sort.Strings(accountTypes)
		var modelTypes []string
		if strings.TrimSpace(group.ModelTypesJSON) != "" {
			_ = json.Unmarshal([]byte(group.ModelTypesJSON), &modelTypes)
		}
		view := relayGroupView{ID: group.ID, ExternalID: group.ExternalID, Name: group.Name, Description: group.Description, Platform: group.Platform, Status: group.Status, IsExclusive: group.IsExclusive, RequireOAuthOnly: group.RequireOAuthOnly, SortOrder: group.SortOrder, AccountTypes: accountTypes, ModelTypes: modelTypes, RateMultiplier: group.RateMultiplier, MonitorEnabled: group.MonitorEnabled, ModelPricingEnabled: group.ModelPricingEnabled, Channels: []relayChannelView{}}
		for _, link := range linksByGroup[group.ID] {
			channel, ok := channelByLocalID[link.RelayChannelID]
			if !ok {
				continue
			}
			mapping := mappingByExternalID[channel.ExternalID]
			pricingModels := make([]string, 0)
			_ = json.Unmarshal([]byte(channel.PricingModelsJSON), &pricingModels)
			item := relayChannelView{
				ExternalID: channel.ExternalID, Name: channel.Name, Description: channel.Description, Status: channel.Status,
				MonitorChannelID: mapping.MonitorChannelID, UpstreamGroup: mapping.UpstreamGroup,
				BillingModelSource: channel.BillingModelSource, ApplyPricingToAccountStats: channel.ApplyPricingToAccountStats,
				PricingModelCount: channel.PricingModelCount, PricingRuleCount: channel.PricingRuleCount,
				PricingModels: pricingModels, PricingChangedAt: channel.PricingChangedAt,
			}
			if channel.PricingModelCount > 0 {
				view.PricedAccountCount++
			}
			if mapping.MonitorChannelID != nil && mapping.UpstreamGroup != "" {
				if rate, ok := ratesByGroup[*mapping.MonitorChannelID][mapping.UpstreamGroup]; ok {
					ratio, delta := rate.Ratio, group.RateMultiplier-rate.Ratio
					item.UpstreamRatio = &ratio
					item.RatioDelta = &delta
					last := rate.LastSeenAt
					item.UpstreamLastSeenAt = &last
				}
			}
			if item.UpstreamRatio != nil {
				delta := group.RateMultiplier - *item.UpstreamRatio
				item.RatioDelta = &delta
				item.ProfitRatio = &delta
				item.ProfitSource = "显式成本映射"
			}
			view.Channels = append(view.Channels, item)
		}
		// 该分组下的账号总数（按账号去重），不是关联渠道数。
		view.AccountCount = len(accountsByGroup[group.ExternalID])
		groupViews = append(groupViews, view)
	}

	accountViews := make([]relayAccountView, 0, len(risks))
	summary := relayRiskSummary{AccountCount: len(risks)}
	for _, risk := range risks {
		view := relayAccountViewFromRisk(risk)
		switch risk.State {
		case relay.RiskStateRisk:
			summary.RiskAccountCount++
		case relay.RiskStateNoProfit:
			summary.NoProfitAccountCount++
		case relay.RiskStateNoSafeCandidate:
			summary.NoSafeCandidateCount++
		case relay.RiskStateCostUnknown:
			summary.UnknownCostCount++
		}
		accountViews = append(accountViews, view)
	}
	adjustmentViews := make([]relayAdjustmentView, 0, len(adjustments))
	for _, adjustment := range adjustments {
		view := relayAdjustmentView{
			ID: adjustment.ID, RelayStationID: station.ID, RelayStationName: station.Name,
			RelayAccountExternalID: adjustment.RelayAccountExternalID,
			AccountName:            adjustment.AccountName, AccountPlatform: adjustment.AccountPlatform,
			CostMultiplier:     adjustment.CostMultiplier,
			RecommendedGroupID: adjustment.RecommendedGroupID, Source: adjustment.Source,
			OldConcurrency: adjustment.OldConcurrency, NewConcurrency: adjustment.NewConcurrency,
			OldPriority: adjustment.OldPriority, NewPriority: adjustment.NewPriority,
			OldPoolModeRetryCount: adjustment.OldPoolModeRetryCount, NewPoolModeRetryCount: adjustment.NewPoolModeRetryCount,
			Action:  adjustment.Action,
			Success: adjustment.Success, ErrorMessage: adjustment.ErrorMessage, AppliedAt: adjustment.AppliedAt,
		}
		_ = json.Unmarshal([]byte(adjustment.OldGroupIDsJSON), &view.OldGroupIDs)
		_ = json.Unmarshal([]byte(adjustment.NewGroupIDsJSON), &view.NewGroupIDs)
		view.OldGroupNames = relayAdjustmentGroupNames(view.OldGroupIDs, groups)
		view.NewGroupNames = relayAdjustmentGroupNames(view.NewGroupIDs, groups)
		if adjustment.Source == "auto" && adjustment.Success && adjustment.Action != "priority_update" && adjustment.Action != "concurrency_update" && adjustment.Action != "runtime_settings_update" {
			summary.AutoAdjustedCount++
		}
		if summary.LastAdjustmentAt == nil || adjustment.AppliedAt.After(*summary.LastAdjustmentAt) {
			at := adjustment.AppliedAt
			summary.LastAdjustmentAt = &at
		}
		adjustmentViews = append(adjustmentViews, view)
	}

	c.JSON(http.StatusOK, gin.H{"data": relayOverview{
		Station: stationSummary(station), Groups: groupViews, Accounts: accountViews, Summary: summary,
		Adjustments: adjustmentViews, MonitorChannels: monitorOptions, SyncAvailable: station.APIKeyCipher != "",
		DynamicMonitor:      relay.ParseDynamicMonitorConfig(station.DynamicMonitorConfig),
		DynamicMonitorState: relay.ParseDynamicMonitorState(station.DynamicMonitorState),
		Range:               rangeName, UsageComplete: false, UsageFailedAccounts: 0,
	}})
}

func relayStationUsage(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	since, rangeName := operationSince(c.DefaultQuery("range", "today"))
	usage, usageErr := d.Relay.UsageStats(c.Request.Context(), id, rangeName, since)
	if usageErr != nil && d.Log != nil {
		d.Log.Warn("relay usage stats failed", "station_id", id, "range", rangeName, "err", usageErr)
	}
	accounts := make([]relayUsageAccountView, 0, len(usage.Accounts))
	for externalID, stats := range usage.Accounts {
		var accountCostAmount *float64
		if stats.AccountCostKnown {
			accountCostAmount = &stats.AccountCost
		}
		accounts = append(accounts, relayUsageAccountView{
			ExternalID:        externalID,
			UsageTotalTokens:  stats.TotalTokens,
			UserChargeAmount:  stats.UserCharge,
			AccountCostAmount: accountCostAmount,
			RequestCount:      stats.Requests,
		})
	}
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].ExternalID < accounts[j].ExternalID })
	c.JSON(http.StatusOK, gin.H{"data": relayUsageView{
		Range:          rangeName,
		Accounts:       accounts,
		Complete:       usageErr == nil && usage.FailedAccounts == 0,
		FailedAccounts: usage.FailedAccounts,
	}})
}

func relayStationRecentUsage(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))
	items, err := d.Relay.RecentUsage(c.Request.Context(), id, limit)
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

func relayStationUsers(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "50"))
	since, rangeName := operationSince(c.DefaultQuery("range", "today"))
	result, err := d.Relay.Users(c.Request.Context(), id, relay.UserListQuery{
		Page: page, PageSize: pageSize, Search: c.Query("search"), RangeName: rangeName, Since: since,
		SortBy: c.DefaultQuery("sort_by", "balance"), SortOrder: c.DefaultQuery("sort_order", "desc"),
		RiskLevel:      c.DefaultQuery("risk_level", "all"),
		RegistrationIP: c.Query("registration_ip"),
	})
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func updateRelayStationUserStatus(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	userID, err := strconv.ParseInt(c.Param("user_id"), 10, 64)
	if err != nil || userID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("用户 ID 无效"))
		return
	}
	var input relayUserStatusInput
	if err := c.ShouldBindJSON(&input); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if err := d.Relay.UpdateUserStatus(c.Request.Context(), id, userID, input.Status); err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"status": strings.ToLower(strings.TrimSpace(input.Status))}})
}

func updateRelayStationUserLimits(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	var input relayUserLimitsInput
	if err := c.ShouldBindJSON(&input); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	affected, err := d.Relay.UpdateUserLimits(c.Request.Context(), id, relay.UserBatchLimitsInput{
		UserIDs: input.UserIDs, Concurrency: input.Concurrency, RPMLimit: input.RPMLimit,
	})
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"affected": affected}})
}

func deleteRelayStationUsers(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	var input relayUserDeleteInput
	if err := c.ShouldBindJSON(&input); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	if len(input.UserIDs) == 0 || len(input.UserIDs) > 300 {
		fail(c, http.StatusBadRequest, errors.New("user_ids 必须包含 1 到 300 个用户"))
		return
	}
	result, err := d.Relay.DeleteUsers(c.Request.Context(), id, input.UserIDs)
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func relayStationUserBalanceHistory(c *gin.Context, d *Deps) {
	id, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	userID, err := strconv.ParseInt(c.Param("user_id"), 10, 64)
	if err != nil || userID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("用户 ID 无效"))
		return
	}
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "15"))
	result, err := d.Relay.UserBalanceHistory(c.Request.Context(), id, userID, page, pageSize, c.Query("type"))
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

type relayAccountTestInput struct {
	ModelID string `json:"model_id"`
	Mode    string `json:"mode"`
}

type relayGroupTestInput struct {
	Model string `json:"model"`
	Count int    `json:"count"`
}

func relayStationAccountUsageArchives(c *gin.Context, d *Deps) {
	c.Header("Cache-Control", "no-store")
	stationRaw, accountRaw := c.Param("id"), c.Param("external_id")
	stationID, stationErr := strconv.ParseUint(stationRaw, 10, strconv.IntSize)
	if !archivePositiveDecimal(stationRaw) || stationErr != nil || stationID == 0 {
		fail(c, http.StatusBadRequest, errors.New("中转站 ID 无效"))
		return
	}
	accountID, accountErr := strconv.ParseInt(accountRaw, 10, 64)
	if !archivePositiveDecimal(accountRaw) || accountErr != nil || accountID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("账号 ID 无效"))
		return
	}
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	limit := 50
	if err == nil {
		for key, values := range query {
			if key != "limit" || len(values) != 1 || !archivePositiveDecimal(values[0]) {
				err = errors.New("invalid archive query")
				break
			}
			limit, err = strconv.Atoi(values[0])
			if err != nil || limit < 1 || limit > 200 {
				err = errors.New("invalid archive limit")
				break
			}
		}
	}
	if err != nil {
		fail(c, http.StatusBadRequest, errors.New("归档查询参数无效，limit 必须是 1 到 200 的正整数"))
		return
	}
	if d == nil || d.Relay == nil {
		fail(c, http.StatusServiceUnavailable, errors.New("账号财务归档服务不可用"))
		return
	}
	// Account mirrors are replaceable; this reads only the durable history, so
	// a removed account can still be queried without an upstream request.
	records, err := d.Relay.AccountUsageArchives(c.Request.Context(), uint(stationID), accountID, limit)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			fail(c, http.StatusNotFound, errors.New("中转站不存在"))
		} else {
			fail(c, http.StatusServiceUnavailable, errors.New("读取账号财务归档失败"))
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": accountUsageArchiveViews(records)})
}

func archivePositiveDecimal(raw string) bool {
	if raw == "" {
		return false
	}
	for _, value := range raw {
		if value < '0' || value > '9' {
			return false
		}
	}
	return true
}

func relayStationAccountModels(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	accountID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || accountID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("账号 ID 无效"))
		return
	}
	models, err := d.Relay.AccountModels(c.Request.Context(), stationID, accountID)
	if err != nil {
		failRelayAdminRead(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": models})
}

func relayStationTestAccount(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	accountID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || accountID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("账号 ID 无效"))
		return
	}
	var in relayAccountTestInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	in.ModelID = strings.TrimSpace(in.ModelID)
	in.Mode = strings.TrimSpace(in.Mode)
	if in.ModelID == "" {
		fail(c, http.StatusBadRequest, errors.New("请选择测试模型"))
		return
	}
	if in.Mode != "regular" && in.Mode != "stream" {
		fail(c, http.StatusBadRequest, errors.New("测试模式无效"))
		return
	}
	result, err := d.Relay.TestAccount(c.Request.Context(), stationID, accountID, in.ModelID, in.Mode)
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func relayStationAccountModelWhitelist(c *gin.Context, d *Deps) {
	stationID, accountID, ok := relayStationAccountIDs(c)
	if !ok {
		return
	}
	models, err := d.Relay.AccountModelWhitelist(c.Request.Context(), stationID, accountID)
	if err != nil {
		failRelayAdminRead(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": models})
}

func syncRelayStationAccountModelWhitelist(c *gin.Context, d *Deps) {
	stationID, accountID, ok := relayStationAccountIDs(c)
	if !ok {
		return
	}
	models, err := d.Relay.SyncAccountModelWhitelist(c.Request.Context(), stationID, accountID)
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": models})
}

func clearRelayStationAccountModelWhitelist(c *gin.Context, d *Deps) {
	stationID, accountID, ok := relayStationAccountIDs(c)
	if !ok {
		return
	}
	models, err := d.Relay.ClearAccountModelWhitelist(c.Request.Context(), stationID, accountID)
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": models})
}

type relayAccountModelRemoveInput struct {
	ModelIDs []string `json:"model_ids"`
}

func removeRelayStationAccountModels(c *gin.Context, d *Deps) {
	stationID, accountID, ok := relayStationAccountIDs(c)
	if !ok {
		return
	}
	var in relayAccountModelRemoveInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	models, err := d.Relay.RemoveAccountModels(c.Request.Context(), stationID, accountID, in.ModelIDs)
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": models})
}

type relayAccountModelTestInput struct {
	RemoveUnavailable bool `json:"remove_unavailable"`
	Concurrency       int  `json:"concurrency"`
}

func testRelayStationAccountModels(c *gin.Context, d *Deps) {
	stationID, accountID, ok := relayStationAccountIDs(c)
	if !ok {
		return
	}
	var in relayAccountModelTestInput
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&in); err != nil {
			fail(c, http.StatusBadRequest, err)
			return
		}
	}
	result, err := d.Relay.TestAccountModels(c.Request.Context(), stationID, accountID, in.RemoveUnavailable, in.Concurrency)
	if err != nil {
		fail(c, http.StatusBadGateway, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func relayStationAccountIDs(c *gin.Context) (uint, int64, bool) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return 0, 0, false
	}
	accountID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || accountID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("账号 ID 无效"))
		return 0, 0, false
	}
	return stationID, accountID, true
}

func relayStationGroupModels(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	groupID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || groupID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("分组 ID 无效"))
		return
	}
	models, err := d.Relay.GroupModels(c.Request.Context(), stationID, groupID)
	if err != nil {
		failRelayGroupDependency(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": models})
}

func relayStationTestGroup(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	groupID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || groupID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("分组 ID 无效"))
		return
	}
	var in relayGroupTestInput
	if err := c.ShouldBindJSON(&in); err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	in.Model = strings.TrimSpace(in.Model)
	if in.Model == "" {
		fail(c, http.StatusBadRequest, errors.New("请选择测试模型"))
		return
	}
	if in.Count < 1 || in.Count > 10 {
		fail(c, http.StatusBadRequest, errors.New("调用次数必须是 1 到 10 次"))
		return
	}
	result, err := d.Relay.TestGroup(c.Request.Context(), stationID, groupID, in.Model, in.Count)
	if err != nil {
		failRelayGroupDependency(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

func failRelayGroupDependency(c *gin.Context, err error) {
	if errors.Is(err, relay.ErrGroupAdminAPIKeyMissing) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"code":  "group_admin_api_key_missing",
			"error": err.Error(),
		})
		return
	}
	fail(c, http.StatusBadGateway, err)
}

func relayAdjustmentGroupNames(ids []int64, groups []storage.RelayGroup) []string {
	nameByID := make(map[int64]string, len(groups))
	for _, group := range groups {
		nameByID[group.ExternalID] = group.Name
	}
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		if name := strings.TrimSpace(nameByID[id]); name != "" {
			names = append(names, name)
		} else {
			names = append(names, fmt.Sprintf("#%d", id))
		}
	}
	return names
}

func stationSummary(station *storage.RelayStation) relayStationSummary {
	return relayStationSummary{
		ID: station.ID, Name: station.Name, BaseURL: station.BaseURL, APIKeyConfigured: station.APIKeyCipher != "",
		AutoAdjustEnabled: station.AutoAdjustEnabled, AutoAdjustNoProfitEnabled: station.AutoAdjustNoProfitEnabled,
		AutoPriorityEnabled: station.AutoPriorityEnabled, AutoPriorityRecallEnabled: station.AutoPriorityRecallEnabled,
		AutoPriorityRecallMinutes:       station.AutoPriorityRecallMinutes,
		NewAccountModelTypeMatchMode:    station.NewAccountModelTypeMatchMode,
		NewAccountModelTypeMatchPattern: station.NewAccountModelTypeMatchPattern,
		LastSyncedAt:                    station.LastSyncedAt, LastError: station.LastError,
	}
}

func groupOption(group storage.RelayGroup) relayGroupOption {
	var modelTypes []string
	if strings.TrimSpace(group.ModelTypesJSON) != "" {
		_ = json.Unmarshal([]byte(group.ModelTypesJSON), &modelTypes)
	}
	return relayGroupOption{
		ExternalID: group.ExternalID, Name: group.Name, Platform: group.Platform,
		Status: group.Status, IsExclusive: group.IsExclusive, RequireOAuthOnly: group.RequireOAuthOnly, ModelTypes: modelTypes, RateMultiplier: group.RateMultiplier,
	}
}

func groupOptions(groups []storage.RelayGroup) []relayGroupOption {
	options := make([]relayGroupOption, 0, len(groups))
	for _, group := range groups {
		options = append(options, groupOption(group))
	}
	return options
}
