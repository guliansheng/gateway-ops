// Package relay imports the read-only relay-station view exposed by Sub2API.
package relay

import (
	"context"
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"golang.org/x/sync/singleflight"
)

const requestTimeout = 45 * time.Second

// Allow large paginated account lists while bounding untrusted admin JSON.
const maxRemoteJSONResponseBytes = 16 << 20

var errRemoteJSONResponseTooLarge = errors.New("remote JSON response exceeds 16 MiB limit")

// Latency samples are optional telemetry. A short snapshot interval must not
// fan out one usage request per account on every tick and overload Sub2API.
const latencyCacheTTL = 5 * time.Minute
const latencySampleLimit = 60

const (
	ipLocationEndpoint = "http://ip-api.com/batch?fields=status,message,query,countryCode,regionName,city"
	ipLocationTTL      = 24 * time.Hour
	ipLocationErrorTTL = time.Hour
)

// 公开帮助页带着 user_id 反复来问用户邮箱，命中率必须高一点：
// 成功结果缓存 1 分钟，查不到 / 上游报错只缓存 15 秒，条数封顶防止公开接口把内存撑大。
const (
	userEmailTTL      = time.Minute
	userEmailErrorTTL = 15 * time.Second
	userEmailCacheCap = 1024
)

// ErrGroupAdminAPIKeyMissing indicates that the selected group has no usable
// administrator API key. Callers can map this configuration error to a
// client-facing status instead of presenting it as an upstream 502.
var ErrGroupAdminAPIKeyMissing = errors.New("管理员未在 API 密钥中创建并启用当前分组的管理员密钥，请创建并绑定该分组；也可使用未绑定分组的全局管理员密钥")

type Service struct {
	stations        *storage.RelayStations
	cipher          *crypto.Cipher
	channels        *storage.Channels
	rates           *storage.Rates
	client          *http.Client
	adminReadLogger *slog.Logger
	// Zero uses the production send interval. Pagination/decoding unit fixtures
	// can set a tiny interval independently of the real HTTP pacing tests.
	adminReadInterval              time.Duration
	adminReadFairness              adminReadFairnessState
	usageMu                        sync.Mutex
	usageCache                     map[string]usageCacheEntry
	userUsageCache                 map[string]userUsageCacheEntry
	ipLocationMu                   sync.Mutex
	ipLocationCache                map[string]ipLocationCacheEntry
	latencyMu                      sync.Mutex
	latencyCache                   map[string]latencyCacheEntry
	accountTrafficMu               sync.Mutex
	accountTrafficNextRead         map[string]time.Time
	channelStatisticsBudgetMu      sync.Mutex
	channelStatisticsNextRead      map[string]time.Time
	channelStatisticsCollectionMu  sync.Mutex
	channelStatisticsCollection    *channelStatisticsCollectionLease
	channelStatisticsWaiting       [2][]*channelStatisticsCollectionWaiter
	channelStatisticsTodayRuns     int
	accountModelFlights            singleflight.Group
	stationWorkMu                  sync.Mutex
	stationWork                    map[uint]*relayStationGate
	stationSourceRevisions         map[uint]uint64
	stationProbeMu                 sync.Mutex
	stationProbes                  map[uint]*relayStationGate
	snapshotWorkMu                 sync.Mutex
	snapshotWork                   map[uint]*relaySnapshotWork
	snapshotWorkSlots              chan struct{}
	groupDegradationDueMu          sync.Mutex
	newAccountCacheMu              sync.Mutex
	newAccountDegradationMu        sync.Mutex
	manualDegradationSlots         [3]sync.Mutex
	scheduledDegradationSlots      [2]sync.Mutex
	publicMonitorConfigMu          sync.RWMutex // local config commits exclude captures/saves; never upstream I/O
	publicMonitorMu                sync.Mutex
	publicMonitorCache             map[string]publicMonitorCacheEntry
	publicMonitorSnapshotStore     publicMonitorSnapshotStore
	publicMonitorSnapshotMissUntil map[string]time.Time
	publicMonitorSnapshotFlights   singleflight.Group
	publicMonitorSnapshotPruneMu   sync.Mutex
	publicMonitorSnapshotPrunedAt  time.Time
	publicMonitorFlights           singleflight.Group
	publicMonitorRevisions         map[uint]uint64
	publicMonitorScopes            map[uint]string
	publicMonitorSources           map[uint]string // private source hashes, not credentials or input payloads
	publicMonitorVisited           map[string]time.Time
	publicMonitorWarmRanges        map[uint]int
	publicMonitorRefreshes         map[string]*publicMonitorRefresh
	monitorWarmMu                  sync.Mutex
	monitorWarmCursor              uint
	monitorBackgroundMu            sync.Mutex
	monitorBackgroundContext       context.Context
	monitorBackgroundCancel        context.CancelFunc
	monitorBackgroundStopped       bool
	monitorBackgroundWorkers       sync.WaitGroup
	monitorWindowMu                sync.Mutex
	monitorWindows                 map[string]monitorWindowSnapshot
	monitorStationShardMu          sync.Mutex
	monitorStationShards           map[string]monitorStationDayShard
	monitorStationShardCursors     map[string]*monitorStationShardCursor
	monitorPageOnce                sync.Once
	monitorPageSlots               chan struct{}
	monitorStatisticsStore         monitorStatisticsStore
	monitorStatisticsMu            sync.Mutex
	monitorStatisticsRunning       map[uint]bool
	monitorStatisticsCursors       map[string]string
	monitorStatisticsGroups        map[string]int64
	monitorStatisticsScoped        map[string]time.Time
	monitorStatisticsPrunedAt      time.Time
	monitorRecoveryMu              sync.Mutex
	monitorRecoveryCursors         map[string]monitorRecoveryState
	monitorSourceMu                sync.Mutex
	monitorSourceCooldowns         map[string]time.Time
	monitorBootstrapMu             sync.Mutex
	monitorBootstraps              map[string]*monitorBootstrap
	publicPricingMu                sync.Mutex
	publicPricingConfigMu          sync.Mutex
	publicPricingSyncInputs        map[uint]string          // protected by publicPricingConfigMu
	publicPricingDiscoveryInputs   map[uint]map[uint]string // protected by publicPricingConfigMu
	publicPricingDirectories       map[uint]map[uint]publicPricingDirectory
	publicPricingCompletedInputs   map[uint]map[uint]string
	publicPricingDependencies      map[uint]map[uint]publicPricingDependency
	publicPricingInvalidated       map[uint]bool // protected by publicPricingMu
	publicPricingBaseMu            sync.Mutex
	publicPricingBaseCache         map[publicPricingBaseCacheKey]publicPricingBaseCacheEntry
	publicPricingBaseBytes         int
	publicPricingCache             map[uint]publicModelPricingCacheEntry
	publicPricingSnapshotStore     publicPricingSnapshotStore
	publicPricingRefreshes         map[uint]*publicPricingRefresh
	publicPricingWarmMu            sync.Mutex
	publicPricingWarmCursor        uint
	publicPricingRevisions         map[uint]uint64
	publicPricingSnapshotPrunedAt  time.Time
	publicPricingActiveRefreshes   int
	userEmailMu                    sync.Mutex
	userEmailCache                 map[string]userEmailCacheEntry
	userRiskMu                     sync.Mutex
	userRiskCache                  map[string]userRiskCacheEntry
	// usageSync records the Sub2API charge of a finished detection run. It is
	// wired by NewService so unit tests that build a bare Service never issue
	// background SQL against a scripted driver.
	usageSync             func(context.Context, degradationUsageJob)
	accountFinancialStore accountFinancialHistoryStore
	// Short local source/mirror/financial projection lock. Never hold during
	// upstream I/O. Lock order: station gate -> publicPricingConfigMu -> this.
	accountFinancialMu sync.Mutex
}

func NewService(stations *storage.RelayStations, cipher *crypto.Cipher, deps ...any) *Service {
	var channels *storage.Channels
	var rates *storage.Rates
	if len(deps) > 0 {
		channels, _ = deps[0].(*storage.Channels)
	}
	if len(deps) > 1 {
		rates, _ = deps[1].(*storage.Rates)
	}
	service := &Service{
		stations: stations,
		cipher:   cipher,
		channels: channels,
		rates:    rates,
		client: &http.Client{
			Timeout: requestTimeout,
			// Custom x-api-key headers are copied to redirect targets by net/http.
			// Keep every request at its configured endpoint, including same-host redirects.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		usageCache:         make(map[string]usageCacheEntry),
		userUsageCache:     make(map[string]userUsageCacheEntry),
		latencyCache:       make(map[string]latencyCacheEntry),
		ipLocationCache:    make(map[string]ipLocationCacheEntry),
		publicMonitorCache: make(map[string]publicMonitorCacheEntry),
		publicPricingCache: make(map[uint]publicModelPricingCacheEntry),
		userRiskCache:      make(map[string]userRiskCacheEntry),
	}
	service.usageSync = service.syncDegradationUsage
	return service
}

type CreateInput struct {
	Name    string
	BaseURL string
	APIKey  string
}

var ErrInvalidBatchCloneInput = errors.New("批量新增账号参数无效")

const (
	maxBatchCloneGroups   = 100
	maxBatchClonePerGroup = 100
	maxBatchCloneAccounts = 300
)

type BatchCloneInput struct {
	Groups []BatchCloneGroup `json:"groups"`
}

type BatchCloneGroup struct {
	SourceAccountExternalID int64               `json:"source_account_external_id"`
	Accounts                []BatchCloneAccount `json:"accounts"`
}

type BatchCloneAccount struct {
	Name      string `json:"name"`
	APIKey    string `json:"api_key"`
	BaseURL   string `json:"base_url"`
	ModelType string `json:"model_type"`
}

type BatchCloneResult struct {
	Requested int                    `json:"requested"`
	Succeeded int                    `json:"succeeded"`
	Failed    int                    `json:"failed"`
	Results   []BatchCloneResultItem `json:"results"`
	SyncError string                 `json:"sync_error,omitempty"`
}

type BatchCloneResultItem struct {
	SourceAccountExternalID int64  `json:"source_account_external_id"`
	SourceAccountName       string `json:"source_account_name"`
	Name                    string `json:"name"`
	ExternalID              int64  `json:"external_id,omitempty"`
	Success                 bool   `json:"success"`
	Error                   string `json:"error,omitempty"`
}

type UpdateInput struct {
	Name                            *string
	BaseURL                         *string
	APIKey                          *string
	AutoAdjustEnabled               *bool
	AutoAdjustNoProfitEnabled       *bool
	AutoPriorityEnabled             *bool
	AutoPriorityRecallEnabled       *bool
	AutoPriorityRecallMinutes       *int
	NewAccountModelTypeMatchMode    *string
	NewAccountModelTypeMatchPattern *string
}

type GroupUpdateInput struct {
	Name                *string
	Description         *string
	RateMultiplier      *float64
	IsExclusive         *bool
	Status              *string
	ModelTypes          *[]string
	MonitorEnabled      *bool
	ModelPricingEnabled *bool
}

type GroupSortOrderUpdate struct {
	ID        int64 `json:"id"`
	SortOrder int   `json:"sort_order"`
}

type AccountUsageStats struct {
	TotalTokens int64   `json:"total_tokens"`
	UserCharge  float64 `json:"user_charge"`
	// AccountCost is recalculated from BaseCost and the account's current
	// effective cost multiplier by UsageStats.
	AccountCost      float64 `json:"account_cost"`
	AccountCostKnown bool    `json:"-"`
	// BaseCost is Sub2API's raw model cost before the account multiplier. It is
	// used when an explicit channel-group binding supplies the missing account
	// multiplier and Sub2API has not materialized account_cost yet.
	BaseCost float64 `json:"-"`
	Requests int64   `json:"requests"`
}

type UsageSummary struct {
	Accounts       map[int64]AccountUsageStats
	TotalTokens    int64
	UserCharge     float64
	FailedAccounts int
}

type ChannelUserChargeTotal struct {
	UserCharge          float64
	MatchedAccountCount int
	Complete            bool
}

type ChannelCostTotal struct {
	Cost                float64
	MatchedAccountCount int
	Complete            bool
}

type usageCacheEntry struct {
	ExpiresAt time.Time
	Summary   UsageSummary
}

type userUsageCacheEntry struct {
	ExpiresAt   time.Time
	Usage       map[int64]UserUsageStats
	FailedUsers int
}

type ipLocationCacheEntry struct {
	ExpiresAt time.Time
	Location  string
}

type latencyCacheEntry struct {
	ExpiresAt time.Time
}

// userEmailCacheEntry 缓存「站点 + 上游用户 ID → 邮箱」，空邮箱同样占位，
// 这样查不到的 user_id 也不会每次都去麻烦上游。
type userEmailCacheEntry struct {
	ExpiresAt time.Time
	Email     string
}

type UserUsageStats struct {
	TotalTokens int64
	UserCharge  float64
}

type UserListQuery struct {
	Page           int
	PageSize       int
	Search         string
	RangeName      string
	Since          time.Time
	SortBy         string
	SortOrder      string
	RiskLevel      string
	RegistrationIP string
}

type UserManagementItem struct {
	ID                     int64      `json:"id"`
	Email                  string     `json:"email"`
	Username               string     `json:"username"`
	Role                   string     `json:"role"`
	Balance                float64    `json:"balance"`
	Usage                  float64    `json:"usage"`
	UsageTotalTokens       int64      `json:"usage_total_tokens"`
	Concurrency            int        `json:"concurrency"`
	CurrentConcurrency     int        `json:"current_concurrency"`
	RPMLimit               int        `json:"rpm_limit"`
	Status                 string     `json:"status"`
	LastUsedAt             *time.Time `json:"last_used_at,omitempty"`
	CreatedAt              time.Time  `json:"created_at"`
	RegistrationIP         string     `json:"registration_ip,omitempty"`
	RegistrationIPCount    int        `json:"registration_ip_count"`
	RegistrationBurstCount int        `json:"registration_burst_count"`
	RiskScore              int        `json:"risk_score"`
	RiskLevel              string     `json:"risk_level"`
	RiskReasons            []string   `json:"risk_reasons,omitempty"`
}

type UserManagementPage struct {
	Items            []UserManagementItem `json:"items"`
	Total            int                  `json:"total"`
	TotalBalance     float64              `json:"total_balance"`
	Page             int                  `json:"page"`
	PageSize         int                  `json:"page_size"`
	Pages            int                  `json:"pages"`
	Range            string               `json:"range"`
	Complete         bool                 `json:"complete"`
	FailedUsers      int                  `json:"failed_users"`
	RiskDataComplete bool                 `json:"risk_data_complete"`
}

type UserDeleteResult struct {
	Affected      int     `json:"affected"`
	SkippedAdmins int     `json:"skipped_admins"`
	Failed        []int64 `json:"failed"`
}

type UserBatchLimitsInput struct {
	UserIDs     []int64
	Concurrency *int
	RPMLimit    *int
}

func (s *Service) Create(in CreateInput) (*storage.RelayStation, error) {
	name := strings.TrimSpace(in.Name)
	baseURL, err := normalizeBaseURL(in.BaseURL)
	if err != nil {
		return nil, err
	}
	if name == "" || strings.TrimSpace(in.APIKey) == "" {
		return nil, errors.New("名称和管理员 API Key 不能为空")
	}
	key, err := s.cipher.Encrypt(strings.TrimSpace(in.APIKey))
	if err != nil {
		return nil, fmt.Errorf("encrypt admin API key: %w", err)
	}
	station := &storage.RelayStation{
		Name: name, BaseURL: baseURL, APIKeyCipher: key,
		NewAccountModelTypeMatchMode: "keyword",
	}
	if err := s.stations.Create(station); err != nil {
		return nil, err
	}
	return station, nil
}

func (s *Service) Update(id uint, in UpdateInput) (*storage.RelayStation, error) {
	probeUnlock, err := s.lockStationProbe(context.Background(), id)
	if err != nil {
		return nil, err
	}
	defer probeUnlock()
	unlock, err := s.lockStation(context.Background(), id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	s.publicPricingConfigMu.Lock()
	defer s.publicPricingConfigMu.Unlock()
	station, err := s.stations.FindByID(id)
	if err != nil {
		return nil, err
	}
	previousMonitorSource := publicMonitorSourceScope(*station)
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if name == "" {
			return nil, errors.New("名称不能为空")
		}
		station.Name = name
	}
	if in.BaseURL != nil {
		baseURL, err := normalizeBaseURL(*in.BaseURL)
		if err != nil {
			return nil, err
		}
		if accountFinancialSourceKey(baseURL) != accountFinancialSourceKey(station.BaseURL) && s.accountFinancialStore != nil {
			// Capture the old source before the endpoint changes. A mismatched
			// marker means it was already switched and must not be observed again.
			if s.checkAccountFinancialSource(*station) == nil {
				if err := s.observeStationFinancialBindings(context.Background(), id); err != nil {
					return nil, errors.New("保存原中转站历史财务关联失败，来源未修改")
				}
				station.FinancialSourceKey = accountFinancialSourceKey(station.BaseURL)
			}
		}
		station.BaseURL = baseURL
	}
	if in.APIKey != nil && strings.TrimSpace(*in.APIKey) != "" {
		key, err := s.cipher.Encrypt(strings.TrimSpace(*in.APIKey))
		if err != nil {
			return nil, fmt.Errorf("encrypt admin API key: %w", err)
		}
		station.APIKeyCipher = key
	}
	if in.AutoAdjustEnabled != nil {
		station.AutoAdjustEnabled = *in.AutoAdjustEnabled
	}
	if in.AutoAdjustNoProfitEnabled != nil {
		station.AutoAdjustNoProfitEnabled = *in.AutoAdjustNoProfitEnabled
	}
	if in.AutoPriorityEnabled != nil {
		station.AutoPriorityEnabled = *in.AutoPriorityEnabled
	}
	if in.AutoPriorityRecallEnabled != nil {
		station.AutoPriorityRecallEnabled = *in.AutoPriorityRecallEnabled
	}
	if in.AutoPriorityRecallMinutes != nil {
		if *in.AutoPriorityRecallMinutes < 15 || *in.AutoPriorityRecallMinutes > 10080 {
			return nil, errors.New("优先级回调时间必须在 15 分钟到 7 天之间")
		}
		station.AutoPriorityRecallMinutes = *in.AutoPriorityRecallMinutes
	}
	if in.NewAccountModelTypeMatchMode != nil || in.NewAccountModelTypeMatchPattern != nil {
		mode := station.NewAccountModelTypeMatchMode
		pattern := station.NewAccountModelTypeMatchPattern
		if in.NewAccountModelTypeMatchMode != nil {
			mode = strings.ToLower(strings.TrimSpace(*in.NewAccountModelTypeMatchMode))
		}
		if in.NewAccountModelTypeMatchPattern != nil {
			pattern = strings.TrimSpace(*in.NewAccountModelTypeMatchPattern)
		}
		if mode == "" {
			mode = "keyword"
		}
		if err := storage.ValidateNewAccountModelTypeMatch(mode, pattern); err != nil {
			return nil, err
		}
		station.NewAccountModelTypeMatchMode = mode
		station.NewAccountModelTypeMatchPattern = pattern
	}
	s.publicMonitorConfigMu.Lock()
	defer s.publicMonitorConfigMu.Unlock()
	s.accountFinancialMu.Lock()
	err = s.stations.Update(station)
	s.accountFinancialMu.Unlock()
	if err != nil {
		return nil, err
	}
	s.advanceStationSourceRevision(id)
	// Observe every committed source/credential change, including A -> B -> A,
	// before an earlier group's result can attempt to publish again.
	if config, loadErr := s.loadPublicPricingConfig(context.Background(), id); loadErr == nil {
		s.observePublicPricingDependencies(config)
	} else {
		s.invalidatePublicPricingDependencies(id)
	}
	s.invalidatePublicModelPricing(id)
	if previousMonitorSource != publicMonitorSourceScope(*station) {
		s.invalidatePublicMonitor(id)
	}
	return station, nil
}

func (s *Service) Delete(id uint) error {
	probeUnlock, err := s.lockStationProbe(context.Background(), id)
	if err != nil {
		return err
	}
	defer probeUnlock()
	unlock, err := s.lockStation(context.Background(), id)
	if err != nil {
		return err
	}
	defer unlock()
	s.publicPricingConfigMu.Lock()
	defer s.publicPricingConfigMu.Unlock()
	s.publicMonitorConfigMu.Lock()
	defer s.publicMonitorConfigMu.Unlock()
	s.accountFinancialMu.Lock()
	err = s.stations.Delete(id)
	s.accountFinancialMu.Unlock()
	if err != nil {
		return err
	}
	s.advanceStationSourceRevision(id)
	delete(s.publicPricingSyncInputs, id)
	s.invalidatePublicModelPricing(id)
	s.publicMonitorMu.Lock()
	s.invalidatePublicMonitorLocked(id)
	delete(s.publicMonitorScopes, id)
	delete(s.publicMonitorSources, id)
	s.publicMonitorMu.Unlock()
	return nil
}

// DeleteAccount removes the real Sub2API account and refreshes the remaining
// snapshot without a billing probe. Production Services preserve financial
// attribution before deletion and keep it independent of the live account list.
// The local lookup protects against deleting an ID from a different station.
func (s *Service) DeleteAccount(ctx context.Context, stationID uint, externalID int64) error {
	probeUnlock, err := s.lockStationProbe(ctx, stationID)
	if err != nil {
		return err
	}
	defer probeUnlock()
	unlock, err := s.lockStation(ctx, stationID)
	if err != nil {
		return err
	}
	defer unlock()
	if externalID <= 0 {
		return errors.New("无效的账号 ID")
	}
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return err
	}
	if _, err := s.stations.FindAccountByExternalID(stationID, externalID); err != nil {
		return errors.New("账号不存在或快照已过期，请先刷新后重试")
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return fmt.Errorf("decrypt admin API key: %w", err)
	}
	if err := s.observeStationFinancialBindings(ctx, stationID); err != nil {
		return errors.New("保存账号历史财务关联失败，未执行删除")
	}
	endpoint := fmt.Sprintf("%s/api/v1/admin/accounts/%d", station.BaseURL, externalID)
	if err := s.deleteRemote(ctx, endpoint, apiKey); err != nil {
		return fmt.Errorf("删除中转站账号失败: %w", err)
	}
	s.advanceStationSourceRevision(stationID)
	if err := s.markAccountFinancialDeleted(ctx, *station, externalID); err != nil {
		return errors.New("账号已从中转站删除，但保存本地删除标记失败；历史财务关联已保留")
	}
	if s.accountFinancialStore == nil {
		if err := s.stations.DeleteCostOverride(stationID, externalID); err != nil {
			return fmt.Errorf("账号已从中转站删除，但清理本地成本覆盖失败: %w", err)
		}
	}
	if err := s.syncSnapshotLocked(ctx, stationID); err != nil {
		return fmt.Errorf("账号已从中转站删除，但刷新本地快照失败: %w", err)
	}
	return nil
}

// BatchCloneAccounts duplicates each requested source account independently.
// The remote duplicate endpoint creates the account first; the following PUT
// only changes the requested name, API key, Base URL, active state, and
// disabled scheduling state.
// ModelType is a GatewayOps-local binding and is persisted after the remote
// snapshot has been refreshed; it is never sent to Sub2API.
func (s *Service) BatchCloneAccounts(ctx context.Context, stationID uint, in BatchCloneInput) (BatchCloneResult, error) {
	if err := validateBatchCloneInput(in); err != nil {
		return BatchCloneResult{}, err
	}

	result := BatchCloneResult{Results: make([]BatchCloneResultItem, 0, countBatchCloneAccounts(in))}
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return BatchCloneResult{}, err
	}
	localAccounts, err := s.stations.ListAccounts(stationID)
	if err != nil {
		return BatchCloneResult{}, fmt.Errorf("读取中转站账号快照失败: %w", err)
	}
	localNames := make(map[int64]string, len(localAccounts))
	localIDs := make(map[int64]struct{}, len(localAccounts))
	modelTypeUpdates := make(map[string][]int64)
	// clonedIDs 记录本次真正克隆成功的账号，用于同步后补做模型类型与规则组绑定。
	clonedIDs := make([]int64, 0, countBatchCloneAccounts(in))
	for _, account := range localAccounts {
		localNames[account.ExternalID] = account.Name
		localIDs[account.ExternalID] = struct{}{}
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return BatchCloneResult{}, fmt.Errorf("decrypt admin API key: %w", err)
	}
	remoteAccounts, err := s.fetchAccounts(ctx, station.BaseURL, apiKey)
	if err != nil {
		return BatchCloneResult{}, err
	}
	remoteByID := make(map[int64]remoteAccount, len(remoteAccounts))
	for _, account := range remoteAccounts {
		remoteByID[account.ID] = account
	}

	for _, group := range in.Groups {
		source, sourceOK := remoteByID[group.SourceAccountExternalID]
		sourceName := strings.TrimSpace(localNames[group.SourceAccountExternalID])
		if sourceOK && strings.TrimSpace(source.Name) != "" {
			sourceName = strings.TrimSpace(source.Name)
		}
		if sourceName == "" {
			sourceName = fmt.Sprintf("账号 #%d", group.SourceAccountExternalID)
		}
		var sourceErr error
		if _, exists := localIDs[group.SourceAccountExternalID]; !exists {
			sourceErr = errors.New("源账号不存在或快照已过期，请先刷新后重试")
		} else if !sourceOK {
			sourceErr = errors.New("远端源账号不存在或已被删除，请先刷新后重试")
		} else if source.ParentAccountID != nil {
			sourceErr = errors.New("影子账号不支持克隆，请选择其母账号")
		} else if !batchCloneAccountTypeAllowed(source.Type) {
			sourceErr = errors.New("该账号类型不支持克隆，请选择 API Key、上游、Bedrock 或服务账号")
		}

		for _, requested := range group.Accounts {
			name := strings.TrimSpace(requested.Name)
			if name == "" {
				name = sourceName
			}
			item := BatchCloneResultItem{
				SourceAccountExternalID: group.SourceAccountExternalID,
				SourceAccountName:       sourceName,
				Name:                    name,
			}
			result.Requested++
			if sourceErr != nil {
				item.Error = sourceErr.Error()
				result.Failed++
				result.Results = append(result.Results, item)
				continue
			}

			idempotencyKey, keyErr := newBatchCloneIdempotencyKey()
			if keyErr != nil {
				item.Error = sanitizeBatchCloneError(keyErr, requested.APIKey, apiKey)
				result.Failed++
				result.Results = append(result.Results, item)
				continue
			}
			cloned, cloneErr := s.duplicateRemote(ctx, station.BaseURL, apiKey, source.ID, idempotencyKey)
			if cloneErr != nil {
				item.Error = sanitizeBatchCloneError(cloneErr, requested.APIKey, apiKey)
				result.Failed++
				result.Results = append(result.Results, item)
				continue
			}
			if cloned != nil {
				item.ExternalID = cloned.ID
			}
			if item.ExternalID <= 0 {
				item.Error = "远端克隆账号响应缺少有效账号 ID"
				result.Failed++
				result.Results = append(result.Results, item)
				continue
			}

			body := batchCloneUpdateBody(&source, cloned, name, strings.TrimSpace(requested.APIKey), strings.TrimSpace(requested.BaseURL))
			if err := s.put(ctx, fmt.Sprintf("%s/api/v1/admin/accounts/%d", station.BaseURL, item.ExternalID), apiKey, body); err != nil {
				item.Error = sanitizeBatchCloneError(err, requested.APIKey, apiKey)
				result.Failed++
				result.Results = append(result.Results, item)
				continue
			}
			item.Success = true
			clonedIDs = append(clonedIDs, item.ExternalID)
			if modelType := strings.ToLower(strings.TrimSpace(requested.ModelType)); modelType != "" {
				modelTypeUpdates[modelType] = append(modelTypeUpdates[modelType], item.ExternalID)
			}
			result.Succeeded++
			result.Results = append(result.Results, item)
		}
	}

	var syncErrors []string
	if err := s.SyncSnapshot(ctx, stationID); err != nil {
		syncErrors = append(syncErrors, sanitizeBatchCloneError(err, apiKey))
		if len(modelTypeUpdates) > 0 {
			// 新账号还没进入本地快照，这时写模型类型不会命中任何行，必须如实告知调用方。
			syncErrors = append(syncErrors, "本地快照刷新失败，新增账号的模型类型未保存")
		}
	} else {
		for modelType, accountIDs := range modelTypeUpdates {
			if err := s.stations.SetAccountModelTypes(stationID, accountIDs, modelType); err != nil {
				syncErrors = append(syncErrors, fmt.Sprintf("保存新增账号模型类型失败: %v", err))
			}
		}
		// 动态监测的分组关联靠 SeenAccounts 判断“首次出现”，而同步已把本批账号记为已见过；
		// 这里用明确的克隆结果补一次入组，避免冷启动或分组关联缺失时永久漏掉。
		if err := s.AssignNewAccountsToRuleGroups(stationID, clonedIDs); err != nil {
			syncErrors = append(syncErrors, fmt.Sprintf("新增账号加入动态监测规则组失败: %v", err))
		}
	}
	if len(syncErrors) > 0 {
		result.SyncError = strings.Join(syncErrors, "；")
	}
	return result, nil
}

func validateBatchCloneInput(in BatchCloneInput) error {
	if len(in.Groups) == 0 || len(in.Groups) > maxBatchCloneGroups {
		return fmt.Errorf("%w：groups 必须包含 1 到 %d 个源账号分组", ErrInvalidBatchCloneInput, maxBatchCloneGroups)
	}
	seenSources := make(map[int64]struct{}, len(in.Groups))
	total := 0
	for _, group := range in.Groups {
		if group.SourceAccountExternalID <= 0 {
			return fmt.Errorf("%w：源账号 ID 无效", ErrInvalidBatchCloneInput)
		}
		if _, exists := seenSources[group.SourceAccountExternalID]; exists {
			return fmt.Errorf("%w：源账号不能重复选择", ErrInvalidBatchCloneInput)
		}
		seenSources[group.SourceAccountExternalID] = struct{}{}
		if len(group.Accounts) == 0 || len(group.Accounts) > maxBatchClonePerGroup {
			return fmt.Errorf("%w：每个源账号必须包含 1 到 %d 个新账号", ErrInvalidBatchCloneInput, maxBatchClonePerGroup)
		}
		total += len(group.Accounts)
		if total > maxBatchCloneAccounts {
			return fmt.Errorf("%w：一次最多新增 %d 个账号", ErrInvalidBatchCloneInput, maxBatchCloneAccounts)
		}
		for _, account := range group.Accounts {
			if strings.TrimSpace(account.APIKey) == "" {
				return fmt.Errorf("%w：API Key 不能为空", ErrInvalidBatchCloneInput)
			}
			if len([]rune(strings.TrimSpace(account.Name))) > 255 {
				return fmt.Errorf("%w：账号名称不能超过 255 个字符", ErrInvalidBatchCloneInput)
			}
			if len(account.APIKey) > 4096 {
				return fmt.Errorf("%w：API Key 过长", ErrInvalidBatchCloneInput)
			}
			if len([]rune(strings.TrimSpace(account.BaseURL))) > 1024 {
				return fmt.Errorf("%w：Base URL 不能超过 1024 个字符", ErrInvalidBatchCloneInput)
			}
			if len([]rune(strings.TrimSpace(account.ModelType))) > 64 {
				return fmt.Errorf("%w：模型类型不能超过 64 个字符", ErrInvalidBatchCloneInput)
			}
		}
	}
	return nil
}

func countBatchCloneAccounts(in BatchCloneInput) int {
	total := 0
	for _, group := range in.Groups {
		total += len(group.Accounts)
	}
	return total
}

func newBatchCloneIdempotencyKey() (string, error) {
	raw := make([]byte, 16)
	if _, err := crand.Read(raw); err != nil {
		return "", err
	}
	return "gatewayops-account-duplicate-" + hex.EncodeToString(raw), nil
}

func batchCloneAccountTypeAllowed(accountType string) bool {
	switch strings.ToLower(strings.TrimSpace(accountType)) {
	case "apikey", "upstream", "bedrock", "service_account":
		return true
	default:
		return false
	}
}

func batchCloneUpdateBody(source, cloned *remoteAccount, name, apiKey, baseURL string) map[string]any {
	raw := map[string]any{}
	if cloned != nil && len(cloned.Credentials.Raw) > 0 {
		raw = cloned.Credentials.Raw
	} else if source != nil {
		raw = source.Credentials.Raw
	}
	credentials := make(map[string]any, len(raw)+1)
	for key, value := range raw {
		credentials[key] = value
	}
	credentials["api_key"] = apiKey
	if strings.TrimSpace(baseURL) != "" {
		credentials["base_url"] = strings.TrimSpace(baseURL)
	}
	return map[string]any{
		"name":        name,
		"credentials": credentials,
		"status":      "active",
		"schedulable": false,
	}
}

func sanitizeBatchCloneError(err error, credentials ...string) string {
	message := strings.TrimSpace(err.Error())
	for _, credential := range credentials {
		if credential = strings.TrimSpace(credential); credential != "" {
			message = strings.ReplaceAll(message, credential, "[已隐藏]")
		}
	}
	if message == "" {
		return "批量新增账号失败"
	}
	return message
}

// DeleteAllAccounts removes every account in one remote workflow and refreshes
// the local snapshot once at the end.
func (s *Service) DeleteAllAccounts(ctx context.Context, stationID uint) (int, error) {
	probeUnlock, err := s.lockStationProbe(ctx, stationID)
	if err != nil {
		return 0, err
	}
	defer probeUnlock()
	unlock, err := s.lockStation(ctx, stationID)
	if err != nil {
		return 0, err
	}
	defer unlock()
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return 0, err
	}
	accounts, err := s.stations.ListAccounts(stationID)
	if err != nil {
		return 0, err
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return 0, fmt.Errorf("decrypt admin API key: %w", err)
	}
	if err := s.observeStationFinancialBindings(ctx, stationID); err != nil {
		return 0, errors.New("保存账号历史财务关联失败，未执行删除")
	}
	deleted := 0
	for _, account := range accounts {
		if err := s.deleteRemote(ctx, fmt.Sprintf("%s/api/v1/admin/accounts/%d", station.BaseURL, account.ExternalID), apiKey); err != nil {
			return deleted, fmt.Errorf("删除账号“%s”失败: %w", account.Name, err)
		}
		deleted++
		s.advanceStationSourceRevision(stationID)
		if err := s.markAccountFinancialDeleted(ctx, *station, account.ExternalID); err != nil {
			return deleted, errors.New("账号已从中转站删除，但保存本地删除标记失败；历史财务关联已保留")
		}
		if s.accountFinancialStore == nil {
			if err := s.stations.DeleteCostOverride(stationID, account.ExternalID); err != nil {
				return deleted, fmt.Errorf("清理账号“%s”成本覆盖失败: %w", account.Name, err)
			}
		}
	}
	if err := s.syncSnapshotLocked(ctx, stationID); err != nil {
		return deleted, fmt.Errorf("账号已删除，但刷新本地快照失败: %w", err)
	}
	return deleted, nil
}

// DeleteGroup removes the real Sub2API group and then refreshes account/group
// assignments so the Hub mirrors any cascading changes made by Sub2API.
func (s *Service) DeleteGroup(ctx context.Context, stationID uint, externalID int64) error {
	if externalID <= 0 {
		return errors.New("无效的分组 ID")
	}
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return err
	}
	if _, err := s.stations.FindGroupByExternalID(stationID, externalID); err != nil {
		return errors.New("分组不存在或快照已过期，请先刷新后重试")
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return fmt.Errorf("decrypt admin API key: %w", err)
	}
	endpoint := fmt.Sprintf("%s/api/v1/admin/groups/%d", station.BaseURL, externalID)
	if err := s.deleteRemote(ctx, endpoint, apiKey); err != nil {
		return fmt.Errorf("删除中转站分组失败: %w", err)
	}
	if err := s.SyncSnapshot(ctx, stationID); err != nil {
		return fmt.Errorf("分组已从中转站删除，但刷新本地快照失败: %w", err)
	}
	return nil
}

// DeleteAllGroups removes every group in one remote workflow and refreshes the
// local snapshot once at the end.
func (s *Service) DeleteAllGroups(ctx context.Context, stationID uint) (int, error) {
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return 0, err
	}
	groups, err := s.stations.ListGroups(stationID)
	if err != nil {
		return 0, err
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return 0, fmt.Errorf("decrypt admin API key: %w", err)
	}
	deleted := 0
	for _, group := range groups {
		if err := s.deleteRemote(ctx, fmt.Sprintf("%s/api/v1/admin/groups/%d", station.BaseURL, group.ExternalID), apiKey); err != nil {
			return deleted, fmt.Errorf("删除分组“%s”失败: %w", group.Name, err)
		}
		deleted++
	}
	if err := s.SyncSnapshot(ctx, stationID); err != nil {
		return deleted, fmt.Errorf("分组已删除，但刷新本地快照失败: %w", err)
	}
	return deleted, nil
}

// UpdateGroup applies the same partial-update contract used by Sub2API's group
// management page, then refreshes only the affected local group snapshot.
func (s *Service) UpdateGroup(ctx context.Context, stationID uint, externalID int64, in GroupUpdateInput) (*storage.RelayGroup, error) {
	if externalID <= 0 {
		return nil, errors.New("无效的分组 ID")
	}
	if in.Name == nil && in.Description == nil && in.RateMultiplier == nil && in.IsExclusive == nil && in.Status == nil && in.ModelTypes == nil && in.MonitorEnabled == nil && in.ModelPricingEnabled == nil {
		return nil, errors.New("至少需要修改一个分组字段")
	}
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return nil, err
	}
	group, err := s.stations.FindGroupByExternalID(stationID, externalID)
	if err != nil {
		return nil, err
	}
	previousModelTypesJSON := group.ModelTypesJSON
	body, err := applyGroupUpdate(group, in)
	if err != nil {
		return nil, err
	}
	if len(body) > 0 {
		apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
		if err != nil {
			return nil, fmt.Errorf("decrypt admin API key: %w", err)
		}
		endpoint := fmt.Sprintf("%s/api/v1/admin/groups/%d", station.BaseURL, externalID)
		if err := s.put(ctx, endpoint, apiKey, body); err != nil {
			return nil, fmt.Errorf("更新中转站分组失败: %w", err)
		}
	}
	// Only serialize the local commit; remote reads/writes must not block
	// public snapshot GETs or a collector's configuration capture.
	s.publicPricingConfigMu.Lock()
	defer s.publicPricingConfigMu.Unlock()
	s.publicMonitorConfigMu.Lock()
	defer s.publicMonitorConfigMu.Unlock()
	group.SyncedAt = time.Now().UTC()
	oldModelType, newModelType, syncAccountModelType := modelTypeSyncPair(previousModelTypesJSON, group.ModelTypesJSON)
	if syncAccountModelType {
		if err := s.stations.UpdateGroupAndSyncAccountModelType(group, oldModelType, newModelType); err != nil {
			return nil, err
		}
	} else if err := s.stations.UpdateGroup(group); err != nil {
		return nil, err
	}
	// Observe the committed inputs, not an earlier object's enabled flag. Another
	// update may have committed while the upstream PUT was in flight (A -> B -> A).
	// Unchanged/display-only inputs retain the revision, retry and running work.
	s.observePublicMonitorConfiguration(ctx, stationID)
	if config, loadErr := s.loadPublicPricingConfig(ctx, stationID); loadErr == nil {
		s.observePublicPricingDependencies(config)
	} else {
		s.invalidatePublicPricingDependencies(stationID)
	}
	s.invalidatePublicModelPricing(stationID)
	return group, nil
}

// UpdateGroupSortOrders forwards a complete ordering to Sub2API and mirrors it locally.
func (s *Service) UpdateGroupSortOrders(ctx context.Context, stationID uint, updates []GroupSortOrderUpdate) error {
	if len(updates) == 0 {
		return errors.New("排序列表不能为空")
	}
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return err
	}
	groups, err := s.stations.ListGroups(stationID)
	if err != nil {
		return err
	}
	local, err := validateGroupSortOrderUpdates(groups, updates)
	if err != nil {
		return err
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return fmt.Errorf("decrypt admin API key: %w", err)
	}
	if err := s.put(ctx, station.BaseURL+"/api/v1/admin/groups/sort-order", apiKey, map[string]any{"updates": updates}); err != nil {
		return fmt.Errorf("更新中转站分组排序失败: %w", err)
	}
	return s.stations.UpdateGroupSortOrders(stationID, local)
}

func validateGroupSortOrderUpdates(groups []storage.RelayGroup, updates []GroupSortOrderUpdate) (map[int64]int, error) {
	if len(groups) != len(updates) {
		return nil, errors.New("排序列表必须包含当前站点的全部分组")
	}
	known := make(map[int64]struct{}, len(groups))
	for _, group := range groups {
		known[group.ExternalID] = struct{}{}
	}
	seen := make(map[int64]struct{}, len(updates))
	orders := make(map[int]int64, len(updates))
	local := make(map[int64]int, len(updates))
	for _, update := range updates {
		if update.ID <= 0 || update.SortOrder < 0 {
			return nil, errors.New("分组排序参数无效")
		}
		if _, ok := known[update.ID]; !ok {
			return nil, errors.New("排序列表包含未知分组")
		}
		if _, ok := seen[update.ID]; ok {
			return nil, errors.New("排序列表包含重复分组")
		}
		seen[update.ID] = struct{}{}
		if _, ok := orders[update.SortOrder]; ok {
			return nil, errors.New("分组排序值不能重复")
		}
		orders[update.SortOrder] = update.ID
		local[update.ID] = update.SortOrder
	}
	return local, nil
}

// modelTypeSyncPair returns a deterministic account binding transition. A
// group with multiple model types cannot be represented by RelayAccount's
// single model_type field, so those changes remain an explicit manual action.
func modelTypeSyncPair(previousJSON, nextJSON string) (oldType, newType string, ok bool) {
	parse := func(raw string) (string, bool) {
		var values []string
		if strings.TrimSpace(raw) != "" {
			if err := json.Unmarshal([]byte(raw), &values); err != nil {
				return "", false
			}
		}
		seen := make(map[string]struct{}, len(values))
		unique := make([]string, 0, len(values))
		for _, value := range values {
			value = strings.ToLower(strings.TrimSpace(value))
			if value == "" {
				continue
			}
			if _, exists := seen[value]; exists {
				continue
			}
			seen[value] = struct{}{}
			unique = append(unique, value)
		}
		if len(unique) > 1 {
			return "", false
		}
		if len(unique) == 0 {
			return "", true
		}
		return unique[0], true
	}
	oldType, oldOK := parse(previousJSON)
	newType, newOK := parse(nextJSON)
	return oldType, newType, oldOK && newOK && oldType != newType
}

func applyGroupUpdate(group *storage.RelayGroup, in GroupUpdateInput) (map[string]any, error) {
	body := make(map[string]any, 5)
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if name == "" {
			return nil, errors.New("分组名称不能为空")
		}
		group.Name = name
		body["name"] = name
	}
	if in.Description != nil {
		description := strings.TrimSpace(*in.Description)
		group.Description = description
		body["description"] = description
	}
	if in.RateMultiplier != nil {
		if *in.RateMultiplier < 0 || math.IsNaN(*in.RateMultiplier) || math.IsInf(*in.RateMultiplier, 0) {
			return nil, errors.New("分组倍率必须是非负数")
		}
		group.RateMultiplier = *in.RateMultiplier
		body["rate_multiplier"] = *in.RateMultiplier
	}
	if in.IsExclusive != nil {
		group.IsExclusive = *in.IsExclusive
		// Match monitoring defaults on a visibility change; both toggles remain local.
		group.MonitorEnabled = !*in.IsExclusive
		group.ModelPricingEnabled = !*in.IsExclusive
		body["is_exclusive"] = *in.IsExclusive
	}
	if in.Status != nil {
		status := strings.ToLower(strings.TrimSpace(*in.Status))
		if status != "active" && status != "inactive" {
			return nil, errors.New("分组状态只支持 active 或 inactive")
		}
		group.Status = status
		body["status"] = status
	}
	if in.ModelTypes != nil {
		seen := make(map[string]struct{}, len(*in.ModelTypes))
		values := make([]string, 0, len(*in.ModelTypes))
		for _, value := range *in.ModelTypes {
			value = strings.ToLower(strings.TrimSpace(value))
			if value == "" {
				continue
			}
			if _, ok := seen[value]; ok {
				continue
			}
			seen[value] = struct{}{}
			values = append(values, value)
		}
		sort.Strings(values)
		encoded, err := json.Marshal(values)
		if err != nil {
			return nil, err
		}
		group.ModelTypesJSON = string(encoded)
		// Model types are a Hub-side constraint; Sub2API has no corresponding field.
	}
	if in.MonitorEnabled != nil && in.IsExclusive == nil {
		group.MonitorEnabled = *in.MonitorEnabled
		// Monitoring is Hub-side state and must not be sent to Sub2API.
	}
	if in.ModelPricingEnabled != nil && in.IsExclusive == nil {
		group.ModelPricingEnabled = *in.ModelPricingEnabled
		// Model pricing visibility is Hub-side state and must not be sent to Sub2API.
	}
	return body, nil
}

type remoteEnvelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func decodeRemoteEnvelope(body io.Reader, envelope *remoteEnvelope) error {
	// Read one extra byte so a valid prefix or trailing whitespace cannot hide
	// an oversized response, even when Content-Length is absent or misleading.
	payload, err := io.ReadAll(io.LimitReader(body, maxRemoteJSONResponseBytes+1))
	if err != nil {
		return err
	}
	if len(payload) > maxRemoteJSONResponseBytes {
		return errRemoteJSONResponseTooLarge
	}
	return json.Unmarshal(payload, envelope)
}

type remoteGroup struct {
	ID                   int64                     `json:"id"`
	Name                 string                    `json:"name"`
	Description          string                    `json:"description"`
	Platform             string                    `json:"platform"`
	Status               string                    `json:"status"`
	IsExclusive          bool                      `json:"is_exclusive"`
	RequireOAuthOnly     bool                      `json:"require_oauth_only"`
	SortOrder            int                       `json:"sort_order"`
	RateMultiplier       float64                   `json:"rate_multiplier"`
	AllowImageGeneration bool                      `json:"allow_image_generation"`
	ImageRateIndependent bool                      `json:"image_rate_independent"`
	ImageRateMultiplier  float64                   `json:"image_rate_multiplier"`
	ImagePrice1K         *float64                  `json:"image_price_1k"`
	ImagePrice2K         *float64                  `json:"image_price_2k"`
	ImagePrice4K         *float64                  `json:"image_price_4k"`
	ModelAllowlist       remoteGroupModelAllowlist `json:"model_allowlist"`
}

// remoteAccount 是 Sub2API 管理端账户列表的最小稳定字段集。group_ids 由
// PUT /api/v1/admin/accounts/:id 使用，rate_multiplier 是账号接入上游的成本倍率。
type remoteAccount struct {
	ID                 int64                    `json:"id"`
	ParentAccountID    *int64                   `json:"parent_account_id"`
	Name               string                   `json:"name"`
	Credentials        remoteAccountCredentials `json:"credentials"`
	Platform           string                   `json:"platform"`
	Type               string                   `json:"type"`
	Status             string                   `json:"status"`
	Schedulable        bool                     `json:"schedulable"`
	Concurrency        int                      `json:"concurrency"`
	CurrentConcurrency int                      `json:"current_concurrency"`
	Priority           int                      `json:"priority"`
	CreatedAt          *time.Time               `json:"created_at"`
	LastUsedAt         *time.Time               `json:"last_used_at"`
	RateMultiplier     *float64                 `json:"rate_multiplier"`
	GroupIDs           []int64                  `json:"group_ids"`
	Extra              map[string]any           `json:"extra"`
}

type remoteAccountCredentials struct {
	BaseURL            string         `json:"base_url"`
	PoolMode           bool           `json:"pool_mode"`
	PoolModeRetryCount *int           `json:"pool_mode_retry_count"`
	Raw                map[string]any `json:"-"`
}

func (c *remoteAccountCredentials) UnmarshalJSON(data []byte) error {
	type alias remoteAccountCredentials
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	decoded.Raw = raw
	*c = remoteAccountCredentials(decoded)
	return nil
}

func remoteAccountPlan(account remoteAccount) string {
	keys := []string{"plan_type", "account_type", "subscription_type", "chatgpt_plan_type"}
	for _, key := range keys {
		if value := strings.TrimSpace(fmt.Sprint(account.Extra[key])); value != "" && value != "<nil>" {
			return strings.ToLower(value)
		}
	}
	return "unknown"
}

func accountPoolModeRetryCount(account remoteAccount) int {
	if account.Credentials.PoolModeRetryCount != nil && *account.Credentials.PoolModeRetryCount >= 0 {
		return *account.Credentials.PoolModeRetryCount
	}
	return 3
}

func upstreamProbeCost(extra map[string]any) (*float64, *time.Time) {
	probe, ok := extra["upstream_billing_probe"].(map[string]any)
	if !ok || strings.ToLower(strings.TrimSpace(fmt.Sprint(probe["status"]))) != "ok" {
		return nil, nil
	}
	data, ok := probe["data"].(map[string]any)
	if !ok {
		return nil, nil
	}
	raw, ok := data["resolved_rate_multiplier"]
	if !ok {
		return nil, nil
	}
	var cost float64
	switch value := raw.(type) {
	case float64:
		cost = value
	case float32:
		cost = float64(value)
	case int:
		cost = float64(value)
	default:
		return nil, nil
	}
	if cost < 0 || cost != cost {
		return nil, nil
	}
	var observed *time.Time
	for _, key := range []string{"observed_at", "received_at"} {
		if value, ok := data[key].(string); ok {
			if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
				parsed = parsed.UTC()
				observed = &parsed
				break
			}
		}
	}
	if observed == nil {
		if value, ok := probe["received_at"].(string); ok {
			if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
				parsed = parsed.UTC()
				observed = &parsed
			}
		}
	}
	return &cost, observed
}

// retainLastProbeCost keeps a transient upstream probe failure from turning a
// previously known cost into an unknown cost. The original observation time
// remains unchanged so callers can still see that the retained value is old.
func retainLastProbeCost(cost *float64, observed *time.Time, previous storage.RelayAccount) (*float64, *time.Time) {
	if previous.RateMultiplier == nil || previous.RateSource != "upstream_probe" || *previous.RateMultiplier < 0 {
		return cost, observed
	}
	// An inventory read may have started before a concurrent billing probe.
	// Never replace its newer confirmed cost with an older or undated result.
	if cost != nil && (previous.RateObservedAt == nil || (observed != nil && !observed.Before(*previous.RateObservedAt))) {
		return cost, observed
	}
	value := *previous.RateMultiplier
	return &value, previous.RateObservedAt
}

type remoteChannel struct {
	ID                         int64                        `json:"id"`
	Name                       string                       `json:"name"`
	Description                string                       `json:"description"`
	Status                     string                       `json:"status"`
	GroupIDs                   []int64                      `json:"group_ids"`
	BillingModelSource         string                       `json:"billing_model_source"`
	RestrictModels             bool                         `json:"restrict_models"`
	ModelMapping               map[string]map[string]string `json:"model_mapping"`
	ModelPricing               []remoteModelPricing         `json:"model_pricing"`
	ApplyPricingToAccountStats bool                         `json:"apply_pricing_to_account_stats"`
	AccountStatsPricingRules   []remotePricingRule          `json:"account_stats_pricing_rules"`
}

type remoteModelPricing struct {
	ID               int64    `json:"id"`
	Platform         string   `json:"platform"`
	Models           []string `json:"models"`
	BillingMode      string   `json:"billing_mode"`
	InputPrice       *float64 `json:"input_price"`
	OutputPrice      *float64 `json:"output_price"`
	CacheWritePrice  *float64 `json:"cache_write_price"`
	CacheReadPrice   *float64 `json:"cache_read_price"`
	ImageInputPrice  *float64 `json:"image_input_price"`
	ImageOutputPrice *float64 `json:"image_output_price"`
	PerRequestPrice  *float64 `json:"per_request_price"`
	Intervals        []any    `json:"intervals"`
	FastMultiplier   *float64 `json:"fast_multiplier"`
	FlexMultiplier   *float64 `json:"flex_multiplier"`
	TimePricing      any      `json:"time_pricing"`
}

type remotePricingRule struct {
	ID         int64                `json:"id"`
	Name       string               `json:"name"`
	GroupIDs   []int64              `json:"group_ids"`
	AccountIDs []int64              `json:"account_ids"`
	Pricing    []remoteModelPricing `json:"pricing"`
}

type channelPricingSnapshot struct {
	BillingModelSource         string                       `json:"billing_model_source,omitempty"`
	RestrictModels             bool                         `json:"restrict_models"`
	ModelMapping               map[string]map[string]string `json:"model_mapping,omitempty"`
	ModelPricing               []remoteModelPricing         `json:"model_pricing,omitempty"`
	ApplyPricingToAccountStats bool                         `json:"apply_pricing_to_account_stats"`
	AccountStatsPricingRules   []remotePricingRule          `json:"account_stats_pricing_rules,omitempty"`
}

type remotePage struct {
	Items    []remoteChannel `json:"items"`
	Page     int             `json:"page"`
	Pages    int             `json:"pages"`
	PageSize int             `json:"page_size"`
}

type remoteAccountPage struct {
	Items    []remoteAccount `json:"items"`
	Page     int             `json:"page"`
	Pages    int             `json:"pages"`
	PageSize int             `json:"page_size"`
}

type remoteUser struct {
	ID                 int64      `json:"id"`
	Username           string     `json:"username"`
	Email              string     `json:"email"`
	Role               string     `json:"role"`
	Balance            float64    `json:"balance"`
	Concurrency        int        `json:"concurrency"`
	CurrentConcurrency int        `json:"current_concurrency"`
	RPMLimit           int        `json:"rpm_limit"`
	Status             string     `json:"status"`
	LastUsedAt         *time.Time `json:"last_used_at"`
	CreatedAt          time.Time  `json:"created_at"`
	Notes              string     `json:"notes"`
	DeletedAt          *time.Time `json:"deleted_at"`
}

type remoteUserPage struct {
	Items    []remoteUser `json:"items"`
	Total    int          `json:"total"`
	Page     int          `json:"page"`
	Pages    int          `json:"pages"`
	PageSize int          `json:"page_size"`
}

type remoteAuditLog struct {
	ID                int64           `json:"id"`
	CreatedAt         time.Time       `json:"created_at"`
	Action            string          `json:"action"`
	ClientIP          string          `json:"client_ip"`
	StatusCode        int             `json:"status_code"`
	RequestBody       json.RawMessage `json:"request_body"`
	DetailUnavailable bool            `json:"-"`
	SourceIPConflict  bool            `json:"-"`
	SourceConflict    bool            `json:"-"`
	SourceVerified    bool            `json:"-"` // original list/detail fields, not synthesized cache values
	DetailFetchedAt   *time.Time      `json:"-"`
	LastErrorCode     string          `json:"-"`
}

type remoteAuditLogPage struct {
	Items    []remoteAuditLog `json:"items"`
	Total    int              `json:"total"`
	Page     int              `json:"page"`
	Pages    int              `json:"pages"`
	PageSize int              `json:"page_size"`
}

type remoteUserRankingItem struct {
	UserID     int64   `json:"user_id"`
	ActualCost float64 `json:"actual_cost"`
	Requests   int64   `json:"requests"`
	Tokens     int64   `json:"tokens"`
}

type remoteUserRanking struct {
	Ranking         []remoteUserRankingItem `json:"ranking"`
	TotalActualCost float64                 `json:"total_actual_cost"`
	TotalRequests   int64                   `json:"total_requests"`
	TotalTokens     int64                   `json:"total_tokens"`
}

type remoteBatchUpdateResult struct {
	Affected int `json:"affected"`
}

type remoteRequestType string

func (value *remoteRequestType) UnmarshalJSON(data []byte) error {
	raw := strings.TrimSpace(string(data))
	if raw == "null" {
		*value = ""
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		*value = remoteRequestType(text)
		return nil
	}
	number, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid request_type %s", raw)
	}
	*value = remoteRequestType(strconv.FormatInt(number, 10))
	return nil
}

type remoteUsage struct {
	ID                    int64             `json:"id"`
	RequestID             string            `json:"request_id"`
	ClientRequestID       string            `json:"client_request_id"`
	AccountID             int64             `json:"account_id"`
	AccountName           string            `json:"account_name"`
	UserID                int64             `json:"user_id"`
	UserName              string            `json:"user_name"`
	UserEmail             string            `json:"user_email"`
	IPAddress             string            `json:"ip_address"`
	GroupID               int64             `json:"group_id"`
	GroupName             string            `json:"group_name"`
	FirstTokenMS          int64             `json:"first_token_ms"`
	DurationMS            int64             `json:"duration_ms"`
	CreatedAt             string            `json:"created_at"`
	Model                 string            `json:"model"`
	RequestedModel        string            `json:"requested_model"`
	RequestType           remoteRequestType `json:"request_type"`
	Stream                bool              `json:"stream"`
	InputTokens           int64             `json:"input_tokens"`
	OutputTokens          int64             `json:"output_tokens"`
	CacheReadTokens       int64             `json:"cache_read_tokens"`
	CacheCreationTokens   int64             `json:"cache_creation_tokens"`
	CacheCreation5mTokens int64             `json:"cache_creation_5m_tokens"`
	CacheCreation1hTokens int64             `json:"cache_creation_1h_tokens"`
	CacheTTLOverridden    bool              `json:"cache_ttl_overridden"`
	ActualCost            float64           `json:"actual_cost"`
	TotalCost             float64           `json:"total_cost"`
}

type remoteUsagePage struct {
	Items    []remoteUsage `json:"items"`
	Total    int           `json:"total"`
	Page     int           `json:"page"`
	Pages    int           `json:"pages"`
	PageSize int           `json:"page_size"`
}

type remoteUsageStats struct {
	TotalTokens      int64   `json:"total_tokens"`
	TotalCost        float64 `json:"total_cost"`
	TotalActualCost  float64 `json:"total_actual_cost"`
	TotalAccountCost float64 `json:"total_account_cost"`
	TotalRequests    int64   `json:"total_requests"`
	RequestCount     int64   `json:"request_count"`
	// 缓存命中率所需：Sub2API 的 input_tokens 不含缓存部分，
	// 因此缓存命中率 = 缓存读 /（输入 + 缓存读 + 缓存写）。
	TotalInputTokens         int64 `json:"total_input_tokens"`
	TotalCacheReadTokens     int64 `json:"total_cache_read_tokens"`
	TotalCacheCreationTokens int64 `json:"total_cache_creation_tokens"`
}

type RecentUsageItem struct {
	ID                    int64     `json:"id"`
	UserID                int64     `json:"user_id"`
	UserEmail             string    `json:"user_email"`
	UserName              string    `json:"user_name"`
	IPAddress             string    `json:"ip_address"`
	IPLocation            string    `json:"ip_location"`
	GroupID               int64     `json:"group_id"`
	GroupName             string    `json:"group_name"`
	AccountID             int64     `json:"account_id"`
	AccountName           string    `json:"account_name"`
	Model                 string    `json:"model"`
	RequestType           string    `json:"request_type"`
	InputTokens           int64     `json:"input_tokens"`
	OutputTokens          int64     `json:"output_tokens"`
	CacheReadTokens       int64     `json:"cache_read_tokens"`
	CacheCreationTokens   int64     `json:"cache_creation_tokens"`
	CacheCreation5mTokens int64     `json:"cache_creation_5m_tokens"`
	CacheCreation1hTokens int64     `json:"cache_creation_1h_tokens"`
	CacheTTLOverridden    bool      `json:"cache_ttl_overridden"`
	UserCharge            float64   `json:"user_charge"`
	OriginalCost          float64   `json:"original_cost"`
	FirstTokenMS          int64     `json:"first_token_ms"`
	DurationMS            int64     `json:"duration_ms"`
	CreatedAt             time.Time `json:"created_at"`
}

type UserBalanceHistoryItem struct {
	ID           int64      `json:"id"`
	Type         string     `json:"type"`
	Value        float64    `json:"value"`
	Notes        string     `json:"notes"`
	Code         string     `json:"code"`
	UsedAt       *time.Time `json:"used_at"`
	CreatedAt    time.Time  `json:"created_at"`
	ValidityDays *int       `json:"validity_days,omitempty"`
	Group        *struct {
		Name string `json:"name"`
	} `json:"group,omitempty"`
}

type UserBalanceHistory struct {
	User           remoteUser               `json:"user"`
	Items          []UserBalanceHistoryItem `json:"items"`
	Page           int                      `json:"page"`
	Pages          int                      `json:"pages"`
	Total          int                      `json:"total"`
	TotalRecharged float64                  `json:"total_recharged"`
}

type AccountTestResult struct {
	StatusCode int    `json:"status_code"`
	DurationMS int64  `json:"duration_ms"`
	Output     string `json:"output"`
}

type GroupTestCallResult struct {
	Index      int    `json:"index"`
	Success    bool   `json:"success"`
	StatusCode int    `json:"status_code"`
	DurationMS int64  `json:"duration_ms"`
	Output     string `json:"output"`
}

type GroupTestResult struct {
	Model     string                `json:"model"`
	Requested int                   `json:"requested"`
	Succeeded int                   `json:"succeeded"`
	Failed    int                   `json:"failed"`
	Results   []GroupTestCallResult `json:"results"`
}

func (s *Service) AccountModels(ctx context.Context, stationID uint, accountID int64) ([]string, error) {
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return nil, err
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return nil, fmt.Errorf("decrypt admin API key: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/api/v1/admin/accounts/%d/models", strings.TrimRight(station.BaseURL, "/"), accountID)
	flightKey := fmt.Sprintf("%x", sha256.Sum256([]byte(endpoint+"\x00"+apiKey)))
	result := s.accountModelFlights.DoChan(flightKey, func() (any, error) {
		lifecycle, done, ok := s.beginMonitorBackgroundWork()
		if !ok {
			return nil, context.Canceled
		}
		defer done()
		workCtx, cancel := context.WithTimeout(lifecycle, requestTimeout)
		defer cancel()
		var raw json.RawMessage
		if err := s.getRetry(workCtx, endpoint, apiKey, &raw); err != nil {
			return nil, err
		}
		models := extractAccountModelIDs(raw)
		if len(models) == 0 {
			return nil, ErrAccountModelsUnavailable
		}
		return models, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case loaded := <-result:
		if loaded.Err != nil {
			return nil, loaded.Err
		}
		return append([]string(nil), loaded.Val.([]string)...), nil
	}
}

func extractAccountModelIDs(raw json.RawMessage) []string {
	seen := make(map[string]struct{})
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value != "" {
			seen[value] = struct{}{}
		}
	}
	var stringsList []string
	if json.Unmarshal(raw, &stringsList) == nil {
		for _, value := range stringsList {
			add(value)
		}
	}
	var objects []map[string]any
	if json.Unmarshal(raw, &objects) == nil {
		for _, item := range objects {
			for _, key := range []string{"id", "model_id", "name", "value"} {
				if value, ok := item[key].(string); ok {
					add(value)
					break
				}
			}
		}
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(raw, &envelope) == nil {
		for _, key := range []string{"models", "items", "data"} {
			if nested := envelope[key]; len(nested) > 0 {
				for _, value := range extractAccountModelIDs(nested) {
					add(value)
				}
			}
		}
	}
	models := make([]string, 0, len(seen))
	for value := range seen {
		models = append(models, value)
	}
	sort.Strings(models)
	return models
}

type AccountModelTestItem struct {
	ModelID     string `json:"model_id"`
	Success     bool   `json:"success"`
	Unavailable bool   `json:"unavailable"`
	StatusCode  int    `json:"status_code"`
	DurationMS  int64  `json:"duration_ms"`
	Output      string `json:"output"`
}

type AccountModelTestResult struct {
	Requested     int                    `json:"requested"`
	Concurrency   int                    `json:"concurrency"`
	Succeeded     int                    `json:"succeeded"`
	Failed        int                    `json:"failed"`
	RemovedModels []string               `json:"removed_models"`
	Results       []AccountModelTestItem `json:"results"`
}

const (
	defaultAccountModelTestConcurrency = 5
	maxAccountModelTestConcurrency     = 20
)

func normalizeAccountModelTestConcurrency(concurrency int) int {
	if concurrency <= 0 {
		return defaultAccountModelTestConcurrency
	}
	if concurrency > maxAccountModelTestConcurrency {
		return maxAccountModelTestConcurrency
	}
	return concurrency
}

func accountModelTestWorkerCount(concurrency, modelCount int) int {
	if modelCount <= 0 {
		return 0
	}
	workers := normalizeAccountModelTestConcurrency(concurrency)
	if workers > modelCount {
		return modelCount
	}
	return workers
}

func runAccountModelTests(ctx context.Context, models []string, concurrency int, test func(context.Context, string) AccountModelTestItem) []AccountModelTestItem {
	results := make([]AccountModelTestItem, len(models))
	workers := accountModelTestWorkerCount(concurrency, len(models))
	jobs := make(chan int, len(models))
	for index := range models {
		jobs <- index
	}
	close(jobs)
	var wait sync.WaitGroup
	for range workers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for index := range jobs {
				results[index] = test(ctx, models[index])
			}
		}()
	}
	wait.Wait()
	return results
}

func accountModelWhitelist(credentials map[string]any) []string {
	mapping, _ := credentials["model_mapping"].(map[string]any)
	models := make([]string, 0, len(mapping))
	for source, targetValue := range mapping {
		target, ok := targetValue.(string)
		if ok && source != "" && source == target {
			models = append(models, source)
		}
	}
	sort.Strings(models)
	return models
}

func updateAccountModelMapping(credentials map[string]any, add, remove []string, clear bool) map[string]any {
	updated := make(map[string]any, len(credentials)+1)
	for key, value := range credentials {
		updated[key] = value
	}
	mapping := make(map[string]any)
	if current, ok := credentials["model_mapping"].(map[string]any); ok {
		for key, value := range current {
			mapping[key] = value
		}
	} else if current, ok := credentials["model_mapping"].(map[string]string); ok {
		for key, value := range current {
			mapping[key] = value
		}
	}
	removeSet := make(map[string]struct{}, len(remove))
	for _, model := range remove {
		removeSet[strings.TrimSpace(model)] = struct{}{}
	}
	if clear {
		for source, value := range mapping {
			if target, ok := value.(string); ok && source == target {
				delete(mapping, source)
			}
		}
	} else {
		for source, value := range mapping {
			if target, ok := value.(string); ok && source == target {
				if _, exists := removeSet[source]; exists {
					delete(mapping, source)
				}
			}
		}
	}
	for _, model := range add {
		model = strings.TrimSpace(model)
		if model != "" {
			mapping[model] = model
		}
	}
	if len(mapping) == 0 {
		delete(updated, "model_mapping")
	} else {
		updated["model_mapping"] = mapping
	}
	return updated
}

func accountTestOutputHasError(output string) bool {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.EqualFold(line, "event: error") || strings.EqualFold(line, "event: response.failed") || strings.EqualFold(line, "event: response.error") {
			return true
		}
		if strings.HasPrefix(line, "data:") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
		var payload map[string]json.RawMessage
		if json.Unmarshal([]byte(line), &payload) == nil {
			if raw, ok := payload["error"]; ok && len(raw) > 0 && string(raw) != "null" && string(raw) != `""` {
				return true
			}
			if event, ok := payload["type"]; ok {
				var eventType string
				if json.Unmarshal(event, &eventType) == nil && (eventType == "error" || eventType == "response.failed" || eventType == "response.error") {
					return true
				}
			}
		}
	}
	return false
}

func accountModelUnavailable(result AccountTestResult) bool {
	statusCanContainModelFailure := result.StatusCode == http.StatusBadRequest || result.StatusCode == http.StatusNotFound || result.StatusCode == http.StatusUnprocessableEntity
	if result.StatusCode >= 200 && result.StatusCode < 300 {
		statusCanContainModelFailure = accountTestOutputHasError(result.Output)
	}
	if !statusCanContainModelFailure {
		return false
	}
	message := strings.ToLower(result.Output)
	for _, marker := range []string{
		"model not found", "unknown model", "model does not exist", "model doesn't exist",
		"unsupported model", "model is not supported", "model not supported",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func (s *Service) accountAdminTarget(ctx context.Context, stationID uint, accountID int64) (*storage.RelayStation, string, *remoteAccount, error) {
	if accountID <= 0 {
		return nil, "", nil, errors.New("账号 ID 无效")
	}
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return nil, "", nil, err
	}
	if _, err := s.stations.FindAccountByExternalID(stationID, accountID); err != nil {
		return nil, "", nil, errors.New("账号不存在或快照已过期，请先刷新后重试")
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return nil, "", nil, fmt.Errorf("decrypt admin API key: %w", err)
	}
	account, err := s.fetchAccount(ctx, station.BaseURL, apiKey, accountID)
	if err != nil {
		return nil, "", nil, err
	}
	return station, apiKey, account, nil
}

func (s *Service) AccountModelWhitelist(ctx context.Context, stationID uint, accountID int64) ([]string, error) {
	_, _, account, err := s.accountAdminTarget(ctx, stationID, accountID)
	if err != nil {
		return nil, err
	}
	return accountModelWhitelist(account.Credentials.Raw), nil
}

func (s *Service) updateAccountModelWhitelist(ctx context.Context, stationID uint, accountID int64, add, remove []string, clear bool) ([]string, error) {
	station, apiKey, account, err := s.accountAdminTarget(ctx, stationID, accountID)
	if err != nil {
		return nil, err
	}
	credentials := updateAccountModelMapping(account.Credentials.Raw, add, remove, clear)
	endpoint := fmt.Sprintf("%s/api/v1/admin/accounts/%d", strings.TrimRight(station.BaseURL, "/"), accountID)
	if err := s.put(ctx, endpoint, apiKey, map[string]any{"credentials": credentials}); err != nil {
		return nil, fmt.Errorf("更新账号模型列表失败: %w", err)
	}
	return accountModelWhitelist(credentials), nil
}

func (s *Service) ClearAccountModelWhitelist(ctx context.Context, stationID uint, accountID int64) ([]string, error) {
	return s.updateAccountModelWhitelist(ctx, stationID, accountID, nil, nil, true)
}

func (s *Service) RemoveAccountModel(ctx context.Context, stationID uint, accountID int64, modelID string) ([]string, error) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil, errors.New("模型 ID 不能为空")
	}
	return s.updateAccountModelWhitelist(ctx, stationID, accountID, nil, []string{modelID}, false)
}

func (s *Service) RemoveAccountModels(ctx context.Context, stationID uint, accountID int64, modelIDs []string) ([]string, error) {
	if len(modelIDs) == 0 {
		return nil, errors.New("请选择要移除的模型")
	}
	return s.updateAccountModelWhitelist(ctx, stationID, accountID, nil, modelIDs, false)
}

func (s *Service) SyncAccountModelWhitelist(ctx context.Context, stationID uint, accountID int64) ([]string, error) {
	station, apiKey, _, err := s.accountAdminTarget(ctx, stationID, accountID)
	if err != nil {
		return nil, err
	}
	baseURL := strings.TrimRight(station.BaseURL, "/")
	var syncData json.RawMessage
	if err := s.post(ctx, fmt.Sprintf("%s/api/v1/admin/accounts/%d/models/sync-upstream", baseURL, accountID), apiKey, map[string]any{}, &syncData); err != nil {
		return nil, fmt.Errorf("同步账号上游模型失败: %w", err)
	}
	models := extractAccountModelIDs(syncData)
	if len(models) == 0 {
		endpoint := fmt.Sprintf("%s/api/v1/admin/accounts/%d/models", baseURL, accountID)
		var raw json.RawMessage
		if err := s.get(ctx, endpoint, apiKey, &raw); err != nil {
			return nil, fmt.Errorf("同步成功但读取模型目录失败: %w", err)
		}
		models = extractAccountModelIDs(raw)
	}
	return s.updateAccountModelWhitelist(ctx, stationID, accountID, models, nil, false)
}

func (s *Service) TestAccountModels(ctx context.Context, stationID uint, accountID int64, removeUnavailable bool, concurrency int) (AccountModelTestResult, error) {
	models, err := s.AccountModelWhitelist(ctx, stationID, accountID)
	if err != nil {
		return AccountModelTestResult{}, err
	}
	result := AccountModelTestResult{Requested: len(models), Concurrency: accountModelTestWorkerCount(concurrency, len(models)), RemovedModels: make([]string, 0), Results: make([]AccountModelTestItem, 0, len(models))}
	if len(models) == 0 {
		return result, nil
	}
	items := runAccountModelTests(ctx, models, result.Concurrency, func(ctx context.Context, modelID string) AccountModelTestItem {
		probe, probeErr := s.TestAccount(ctx, stationID, accountID, modelID, "regular")
		modelError := accountTestOutputHasError(probe.Output)
		output := probe.Output
		if probeErr != nil && strings.TrimSpace(output) == "" {
			output = probeErr.Error()
		}
		item := AccountModelTestItem{ModelID: modelID, StatusCode: probe.StatusCode, DurationMS: probe.DurationMS, Output: output, Unavailable: accountModelUnavailable(probe)}
		item.Success = probeErr == nil && probe.StatusCode >= 200 && probe.StatusCode < 300 && !modelError
		return item
	})
	unavailableModels := make([]string, 0)
	for _, item := range items {
		result.Results = append(result.Results, item)
		if item.Success {
			result.Succeeded++
		} else {
			result.Failed++
		}
		if item.Unavailable {
			unavailableModels = append(unavailableModels, item.ModelID)
		}
	}
	if removeUnavailable && len(unavailableModels) > 0 {
		if _, err := s.RemoveAccountModels(ctx, stationID, accountID, unavailableModels); err != nil {
			return result, fmt.Errorf("模型测试完成，但移除不可用模型失败: %w", err)
		}
		result.RemovedModels = unavailableModels
	}
	return result, nil
}

// UsageStats aggregates Sub2API's actual user charge and token count for every
// account. Results are cached briefly because the relay account view refreshes
// regularly, while the source aggregation is read-only but relatively expensive.
func (s *Service) UsageStats(ctx context.Context, stationID uint, rangeName string, since time.Time) (UsageSummary, error) {
	accounts, err := s.stations.ListAccounts(stationID)
	if err != nil {
		return UsageSummary{}, err
	}
	accountIDs := make([]int64, 0, len(accounts))
	for _, account := range accounts {
		accountIDs = append(accountIDs, account.ExternalID)
	}
	usage, err := s.usageStatsForAccountIDs(ctx, stationID, rangeName, since, accountIDs)
	if err != nil {
		return usage, err
	}
	multipliers, err := s.currentAccountCostMultipliers(stationID, accounts)
	if err != nil {
		return usage, err
	}
	for accountID, stats := range usage.Accounts {
		multiplier, ok := multipliers[accountID]
		stats.AccountCostKnown = ok
		if ok {
			stats.AccountCost = stats.BaseCost * multiplier
		} else {
			stats.AccountCost = 0
		}
		usage.Accounts[accountID] = stats
	}
	return usage, nil
}

// usageStatsForAccountIDs reads interval usage only for the specified remote
// accounts. Channel metrics use this narrower path so a few explicit cost
// bindings never trigger a fan-out over every account in a relay station.
func (s *Service) usageStatsForAccountIDs(ctx context.Context, stationID uint, rangeName string, since time.Time, accountIDs []int64) (UsageSummary, error) {
	s.accountFinancialMu.Lock()
	station, err := s.stations.FindByIDContext(ctx, stationID)
	if err == nil {
		err = s.checkAccountFinancialSource(*station)
	}
	s.accountFinancialMu.Unlock()
	if err != nil {
		return UsageSummary{}, err
	}
	return s.usageStatsForStationAccountIDs(ctx, *station, rangeName, since, accountIDs)
}

// The caller freezes the endpoint and attribution in one local projection. Never
// reread an endpoint after that projection: a source edit may have happened.
func (s *Service) usageStatsForStationAccountIDs(ctx context.Context, station storage.RelayStation, rangeName string, since time.Time, accountIDs []int64) (UsageSummary, error) {
	accountIDs = normalizedUsageAccountIDs(accountIDs)
	result := UsageSummary{Accounts: make(map[int64]AccountUsageStats, len(accountIDs))}
	if len(accountIDs) == 0 {
		return result, nil
	}
	cacheKey := stationUsageCacheKey(station, accountUsageCacheKey(station.ID, rangeName, since, accountIDs))
	s.usageMu.Lock()
	if cached, ok := s.usageCache[cacheKey]; ok && time.Now().Before(cached.ExpiresAt) {
		s.usageMu.Unlock()
		return cached.Summary, nil
	}
	s.usageMu.Unlock()

	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return UsageSummary{}, fmt.Errorf("decrypt admin API key: %w", err)
	}

	type usageResult struct {
		id    int64
		stats AccountUsageStats
		err   error
	}
	jobs := make(chan int64)
	results := make(chan usageResult)
	workers := 8
	if len(accountIDs) < workers {
		workers = len(accountIDs)
	}
	until := usageRangeEnd(rangeName, since, time.Now())
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for accountID := range jobs {
				var remote remoteUsageStats
				endpoint := usageStatsEndpoint(station.BaseURL, accountID, since, until)
				err := s.get(ctx, endpoint, apiKey, &remote)
				requests := remote.TotalRequests
				if requests == 0 {
					requests = remote.RequestCount
				}
				results <- usageResult{id: accountID, stats: AccountUsageStats{TotalTokens: remote.TotalTokens, UserCharge: remote.TotalActualCost, AccountCost: remote.TotalAccountCost, BaseCost: remote.TotalCost, Requests: requests}, err: err}
			}
		}()
	}
	go func() {
		for _, accountID := range accountIDs {
			jobs <- accountID
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()
	for item := range results {
		if item.err != nil {
			result.FailedAccounts++
			continue
		}
		result.Accounts[item.id] = item.stats
		result.TotalTokens += item.stats.TotalTokens
		result.UserCharge += item.stats.UserCharge
	}
	if result.FailedAccounts == len(accountIDs) {
		return result, errors.New("读取中转站账号消费统计失败")
	}
	s.usageMu.Lock()
	s.usageCache[cacheKey] = usageCacheEntry{ExpiresAt: time.Now().Add(time.Minute), Summary: result}
	s.usageMu.Unlock()
	return result, nil
}

// ChannelUsageTotal contains both sides of a channel's interval usage. Both
// values are calculated from the same explicit account-to-channel cost
// bindings so a channel cannot show cost for one account set and revenue for
// another set.
type ChannelUsageTotal struct {
	Cost                float64
	CostBasis           string
	UserCharge          float64
	MatchedAccountCount int
	Complete            bool
}

// ChannelUsageTotals aggregates interval usage by channel. An explicit
// channel-group cost binding always wins; otherwise an account is attributed
// to the uniquely matching monitored channel based on its Base URL. Both cost
// and user charge use this exact same account-to-channel mapping. Accounts the
// operator excluded from user-charge statistics keep their cost but are left
// out of the user-charge side, so every user-charge view agrees with the KPI.
func (s *Service) ChannelUsageTotals(ctx context.Context, channels []storage.Channel, rangeName string, since time.Time) (map[uint]ChannelUsageTotal, error) {
	return s.channelUsageTotals(ctx, channels, rangeName, since, false)
}

// MonitoredChannelUsageTotals retains paused channels in URL/binding resolution
// while fetching usage only for enabled channels. This avoids both unnecessary
// upstream requests and reattributing a paused channel's accounts to another one.
func (s *Service) MonitoredChannelUsageTotals(ctx context.Context, channels []storage.Channel, rangeName string, since time.Time) (map[uint]ChannelUsageTotal, error) {
	return s.channelUsageTotals(ctx, channels, rangeName, since, true)
}

func (s *Service) channelUsageTotals(ctx context.Context, channels []storage.Channel, rangeName string, since time.Time, monitoredOnly bool) (map[uint]ChannelUsageTotal, error) {
	if len(channels) == 0 {
		return map[uint]ChannelUsageTotal{}, nil
	}
	projection, err := s.readChannelFinancialMetricInputs(ctx, channels, true)
	if err != nil {
		return nil, err
	}
	stations, candidates, rateByChannel := projection.stations, projection.candidates, projection.rates
	accountsByStation, overridesByStation, financialByStation := projection.accounts, projection.overrides, projection.history
	totals := make(map[uint]ChannelUsageTotal, len(channels))
	basisEntries := make(map[uint][]channelUsageCostBasisEntry, len(channels))
	for _, channel := range channels {
		totals[channel.ID] = ChannelUsageTotal{Complete: true}
	}
	for _, station := range stations {
		input := channelStatisticsStation{id: station.ID, baseURL: station.BaseURL, accounts: accountsByStation[station.ID], overrides: overridesByStation[station.ID], financialBindings: financialByStation[station.ID]}
		excluded := stationFinancialExclusions(input)
		bindings := channelStatisticsStationBindings(candidates, input, rateByChannel)
		bindings = requestedChannelUsageBindings(channels, bindings)
		if monitoredOnly {
			bindings = monitoredChannelUsageBindings(channels, bindings)
		}
		if len(bindings) == 0 {
			continue
		}
		accountIDs := make([]int64, 0, len(bindings))
		for accountID := range bindings {
			accountIDs = append(accountIDs, accountID)
		}
		usage, usageErr := s.usageStatsForStationAccountIDs(ctx, station, rangeName, since, accountIDs)
		for accountID, binding := range bindings {
			channelID := binding.ChannelID
			total, exists := totals[channelID]
			if !exists {
				continue
			}
			total.MatchedAccountCount++
			stats, ok := usage.Accounts[accountID]
			if usageErr != nil || !ok {
				total.Complete = false
			} else {
				cost, multiplierBits, usesAccountCost := channelBoundAccountCostCalculation(stats, binding)
				if !validChannelUsageAmount(stats.UserCharge) || !validChannelUsageAmount(stats.BaseCost) || !validChannelUsageAmount(stats.AccountCost) || !validChannelUsageAmount(cost) {
					total.Complete = false
					totals[channelID] = total
					continue
				}
				total.Cost += cost
				// 运营标记为“不计入用户扣费统计”的账号只从收入侧剔除：成本、
				// 账号归属和完整性判定保持原样，余额结算与利润判断不受影响。
				if _, isExcluded := excluded[accountID]; !isExcluded {
					total.UserCharge += stats.UserCharge
				}
				basisEntries[channelID] = append(basisEntries[channelID], channelUsageCostBasisEntry{
					RelayStationID: station.ID, RelayAccountExternalID: accountID,
					MultiplierBits: multiplierBits, UsesAccountCost: usesAccountCost,
				})
			}
			totals[channelID] = total
		}
	}
	for channelID, total := range totals {
		total.CostBasis = channelUsageCostBasis(basisEntries[channelID])
		totals[channelID] = total
	}
	return totals, nil
}

// ChannelLatencyTrends returns the latest latency samples for each monitored
// channel. Samples are read from the account snapshots populated by sync, then
// attributed with the same explicit-binding/automatic-URL rules as cost and
// user-charge metrics.
func (s *Service) ChannelLatencyTrends(channels []storage.Channel, limit int) (map[uint][]storage.RelayLatencySample, error) {
	if limit <= 0 || limit > latencySampleLimit {
		limit = latencySampleLimit
	}
	result := make(map[uint][]storage.RelayLatencySample, len(channels))
	if len(channels) == 0 {
		return result, nil
	}
	for _, channel := range channels {
		result[channel.ID] = []storage.RelayLatencySample{}
	}
	candidates, err := s.channelBindingCandidates(context.Background(), channels)
	if err != nil {
		return nil, err
	}
	ratesByChannel, err := s.channelMetricRates(candidates)
	if err != nil {
		return nil, err
	}
	stations, err := s.stations.List()
	if err != nil {
		return nil, err
	}
	accountsByStation, overridesByStation, err := s.channelMetricSnapshots(stations)
	if err != nil {
		return nil, err
	}
	for _, station := range stations {
		accounts, overrides := accountsByStation[station.ID], overridesByStation[station.ID]
		bindings := channelStatisticsStationBindings(candidates, channelStatisticsStation{id: station.ID, accounts: accounts, overrides: overrides}, ratesByChannel)
		bindings = requestedChannelUsageBindings(channels, bindings)
		for _, account := range accounts {
			binding, ok := bindings[account.ExternalID]
			if !ok {
				continue
			}
			var samples []storage.RelayLatencySample
			if strings.TrimSpace(account.LatencySamplesJSON) == "" || json.Unmarshal([]byte(account.LatencySamplesJSON), &samples) != nil {
				continue
			}
			for i := range samples {
				if strings.TrimSpace(samples[i].Platform) == "" {
					samples[i].Platform = account.Platform
				}
				if binding.Multiplier != nil {
					value := *binding.Multiplier
					samples[i].ChannelGroupMultiplier = &value
				}
			}
			result[binding.ChannelID] = append(result[binding.ChannelID], samples...)
		}
	}
	for channelID, samples := range result {
		result[channelID] = limitLatencySamplesPerModel(samples, limit)
	}
	return result, nil
}

// limitLatencySamplesPerModel preserves a recent window for every model. A
// channel can serve many models, so trimming the combined slice would hide
// quieter models behind a busy one.
func limitLatencySamplesPerModel(samples []storage.RelayLatencySample, limit int) []storage.RelayLatencySample {
	if limit <= 0 {
		limit = latencySampleLimit
	}
	ordered := append([]storage.RelayLatencySample(nil), samples...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].CreatedAt.After(ordered[j].CreatedAt)
	})
	counts := make(map[string]int)
	result := make([]storage.RelayLatencySample, 0, len(ordered))
	for _, sample := range ordered {
		model := strings.TrimSpace(sample.Model)
		if model == "" {
			model = "__unknown__"
		}
		if counts[model] >= limit {
			continue
		}
		counts[model]++
		result = append(result, sample)
	}
	return result
}

type channelUsageCostBinding struct {
	ChannelID  uint
	Mode       string
	GroupName  string
	Multiplier *float64
}

func validChannelUsageAmount(value float64) bool {
	return value >= 0 && !math.IsNaN(value) && !math.IsInf(value, 0)
}

func monitoredChannelUsageBindings(channels []storage.Channel, bindings map[int64]channelUsageCostBinding) map[int64]channelUsageCostBinding {
	enabled := make(map[uint]bool, len(channels))
	for _, channel := range channels {
		enabled[channel.ID] = channel.MonitorEnabled
	}
	for accountID, binding := range bindings {
		if !enabled[binding.ChannelID] {
			delete(bindings, accountID)
		}
	}
	return bindings
}

// resolveChannelUsageCostBindings returns the channel and, when available, the
// multiplier that should be used to derive account cost. Explicit bindings are
// durable operator decisions; URL matching is retained only for automatic
// channels that have no explicit binding.
func resolveChannelUsageCostBindings(channels []storage.Channel, accounts []storage.RelayAccount, overrides []storage.RelayAccountCostOverride, ratesByChannel map[uint][]storage.RateSnapshot) map[int64]channelUsageCostBinding {
	channelByID := make(map[uint]struct{}, len(channels))
	for _, channel := range channels {
		channelByID[channel.ID] = struct{}{}
	}

	accountByID := make(map[int64]storage.RelayAccount, len(accounts))
	for _, account := range accounts {
		accountByID[account.ExternalID] = account
	}
	result := make(map[int64]channelUsageCostBinding)
	explicitAccounts := make(map[int64]struct{})
	for _, override := range overrides {
		if (override.Mode != "channel_group" && override.Mode != "auto_link") || override.MonitorChannelID == nil || strings.TrimSpace(override.UpstreamGroup) == "" {
			continue
		}
		if override.Mode == "auto_link" {
			// Derived links must still match the current full endpoint. A stored
			// parent-domain match must not bypass the current attribution rules.
			account, exists := accountByID[override.RelayAccountExternalID]
			if !exists || !automaticCostOverrideMatchesAccount(override, account, channels) {
				continue
			}
		}
		explicitAccounts[override.RelayAccountExternalID] = struct{}{}
		if _, exists := channelByID[*override.MonitorChannelID]; !exists {
			continue
		}
		binding := channelUsageCostBinding{ChannelID: *override.MonitorChannelID, Mode: override.Mode, GroupName: strings.TrimSpace(override.UpstreamGroup)}
		for _, rate := range ratesByChannel[*override.MonitorChannelID] {
			if rate.ModelName == override.UpstreamGroup && validChannelUsageAmount(rate.Ratio) && (override.Mode != "auto_link" || automaticCostOverrideRateMatches(override, rate)) {
				value := rate.Ratio
				binding.Multiplier = &value
				break
			}
		}
		result[override.RelayAccountExternalID] = binding
	}

	for _, account := range accounts {
		if _, explicit := explicitAccounts[account.ExternalID]; explicit {
			continue
		}
		channelID, ok := uniqueAutomaticChannelForAccountBaseURL(channels, account.BaseURL)
		if ok {
			binding := channelUsageCostBinding{ChannelID: channelID}
			if account.RateMultiplier != nil && *account.RateMultiplier >= 0 && strings.TrimSpace(account.RateSource) != "" {
				value := *account.RateMultiplier
				binding.Multiplier = &value
			}
			for _, rate := range ratesByChannel[channelID] {
				if rate.Source == storage.RateSnapshotSourceRelayAccount && rate.RelayStationID != nil && *rate.RelayStationID == account.RelayStationID && rate.RelayAccountExternalID != nil && *rate.RelayAccountExternalID == account.ExternalID {
					binding.GroupName = strings.TrimSpace(rate.ModelName)
					if binding.Multiplier == nil && validChannelUsageAmount(rate.Ratio) {
						value := rate.Ratio
						binding.Multiplier = &value
					}
					break
				}
			}
			if binding.GroupName == "" && binding.Multiplier != nil {
				for _, rate := range ratesByChannel[channelID] {
					if rate.Source != storage.RateSnapshotSourceRelayAccount && validChannelUsageAmount(rate.Ratio) && math.Abs(rate.Ratio-*binding.Multiplier) < 1e-9 {
						binding.GroupName = strings.TrimSpace(rate.ModelName)
						break
					}
				}
			}
			result[account.ExternalID] = binding
		}
	}
	return result
}

func channelBoundAccountCost(stats AccountUsageStats, binding channelUsageCostBinding) float64 {
	cost, _, _ := channelBoundAccountCostCalculation(stats, binding)
	return cost
}

func channelBoundAccountCostCalculation(stats AccountUsageStats, binding channelUsageCostBinding) (cost float64, multiplierBits uint64, usesAccountCost bool) {
	if binding.Multiplier != nil && *binding.Multiplier >= 0 {
		// The selected channel group (including an auto-linked relay account
		// group) is the source of truth for account cost. Sub2API's aggregate
		// account_cost may still use its default multiplier of 1 when the relay
		// account declaration is unavailable there, so do not prefer it over the
		// explicit binding.
		if stats.BaseCost > 0 || stats.AccountCost == 0 {
			return stats.BaseCost * *binding.Multiplier, math.Float64bits(*binding.Multiplier), false
		}
	}
	return stats.AccountCost, 0, true
}

type channelUsageCostBasisEntry struct {
	RelayStationID         uint
	RelayAccountExternalID int64
	MultiplierBits         uint64
	UsesAccountCost        bool
}

func channelUsageCostBasis(entries []channelUsageCostBasisEntry) string {
	if len(entries) == 0 {
		return ""
	}
	ordered := append([]channelUsageCostBasisEntry(nil), entries...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].RelayStationID != ordered[j].RelayStationID {
			return ordered[i].RelayStationID < ordered[j].RelayStationID
		}
		return ordered[i].RelayAccountExternalID < ordered[j].RelayAccountExternalID
	})
	hash := sha256.New()
	var encoded [25]byte
	for _, entry := range ordered {
		binary.BigEndian.PutUint64(encoded[0:8], uint64(entry.RelayStationID))
		binary.BigEndian.PutUint64(encoded[8:16], uint64(entry.RelayAccountExternalID))
		binary.BigEndian.PutUint64(encoded[16:24], entry.MultiplierBits)
		encoded[24] = 0
		if entry.UsesAccountCost {
			encoded[24] = 1
		}
		_, _ = hash.Write(encoded[:])
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

// resolveChannelUsageBindings returns the accounting channel for each relay
// account. An explicit channel_group binding takes priority over Base URL
// matching. Base URL matching is used only when exactly one channel matches,
// so an ambiguous shared endpoint cannot be counted twice.
func resolveChannelUsageBindings(channels []storage.Channel, accounts []storage.RelayAccount, overrides []storage.RelayAccountCostOverride) map[int64]uint {
	bindings := resolveChannelUsageCostBindings(channels, accounts, overrides, nil)
	result := make(map[int64]uint, len(bindings))
	for accountID, binding := range bindings {
		result[accountID] = binding.ChannelID
	}
	return result
}

// Manual channels are attributed only through a durable account binding. URL
// fallback remains available for automatically monitored channels, whose
// upstream account ownership has always been inferred from the endpoint.
func uniqueAutomaticChannelForAccountBaseURL(channels []storage.Channel, accountBaseURL string) (uint, bool) {
	automatic := make([]storage.Channel, 0, len(channels))
	for _, channel := range channels {
		if channel.BalanceMode != storage.BalanceModeManual {
			automatic = append(automatic, channel)
		}
	}
	return uniqueChannelForAccountBaseURL(automatic, accountBaseURL)
}

func uniqueChannelForAccountBaseURL(channels []storage.Channel, accountBaseURL string) (uint, bool) {
	var matchedID uint
	for _, channel := range channels {
		if !channelMatchesAccountBaseURL(channel, accountBaseURL) {
			continue
		}
		if matchedID != 0 {
			return 0, false
		}
		matchedID = channel.ID
	}
	return matchedID, matchedID != 0
}

// ChannelUserChargeTotals returns interval user charges for the same account
// bindings used by ChannelCostTotals.
func (s *Service) ChannelUserChargeTotals(ctx context.Context, channels []storage.Channel, rangeName string, since time.Time) (map[uint]ChannelUserChargeTotal, error) {
	usage, err := s.ChannelUsageTotals(ctx, channels, rangeName, since)
	if err != nil {
		return nil, err
	}
	totals := make(map[uint]ChannelUserChargeTotal, len(usage))
	for channelID, item := range usage {
		totals[channelID] = ChannelUserChargeTotal{UserCharge: item.UserCharge, MatchedAccountCount: item.MatchedAccountCount, Complete: item.Complete}
	}
	return totals, nil
}

// ChannelCostTotals aggregates interval upstream account cost for account
// overrides bound to a monitored channel group.
func (s *Service) ChannelCostTotals(ctx context.Context, channels []storage.Channel, rangeName string, since time.Time) (map[uint]ChannelCostTotal, error) {
	usage, err := s.ChannelUsageTotals(ctx, channels, rangeName, since)
	if err != nil {
		return nil, err
	}
	totals := make(map[uint]ChannelCostTotal, len(usage))
	for channelID, item := range usage {
		totals[channelID] = ChannelCostTotal{Cost: item.Cost, MatchedAccountCount: item.MatchedAccountCount, Complete: item.Complete}
	}
	return totals, nil
}

// Cache scope changes for endpoint and credential edits. Older in-flight reads
// can only fill their own scope and can never be reused for the new source.
func stationUsageCacheKey(station storage.RelayStation, key string) string {
	sum := sha256.Sum256([]byte(accountFinancialSourceKey(station.BaseURL) + "\n" + station.APIKeyCipher))
	return key + ":" + hex.EncodeToString(sum[:])
}

func usageCacheKey(kind string, stationID uint, rangeName string, since time.Time) string {
	return fmt.Sprintf("%s:%d:%s:%s", kind, stationID, rangeName, usageSinceKey(since))
}

func accountUsageCacheKey(stationID uint, rangeName string, since time.Time, accountIDs []int64) string {
	parts := make([]string, 0, len(accountIDs))
	for _, accountID := range normalizedUsageAccountIDs(accountIDs) {
		parts = append(parts, strconv.FormatInt(accountID, 10))
	}
	return usageCacheKey("accounts:"+strings.Join(parts, ","), stationID, rangeName, since)
}

func normalizedUsageAccountIDs(accountIDs []int64) []int64 {
	unique := make(map[int64]struct{}, len(accountIDs))
	for _, accountID := range accountIDs {
		if accountID > 0 {
			unique[accountID] = struct{}{}
		}
	}
	result := make([]int64, 0, len(unique))
	for accountID := range unique {
		result = append(result, accountID)
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result
}

func usageSinceKey(since time.Time) string {
	if since.IsZero() {
		return "all"
	}
	return since.UTC().Format(time.RFC3339Nano)
}

type normalizedServiceURL struct {
	host string
	port string
	path string
}

func normalizeServiceURL(raw string) (normalizedServiceURL, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return normalizedServiceURL{}, false
	}
	if !strings.Contains(value, "://") {
		value = "https://" + value
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" {
		return normalizedServiceURL{}, false
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	port := parsed.Port()
	if (strings.EqualFold(parsed.Scheme, "https") && port == "443") || (strings.EqualFold(parsed.Scheme, "http") && port == "80") {
		port = ""
	}
	path := strings.Trim(strings.TrimSpace(parsed.EscapedPath()), "/")
	return normalizedServiceURL{host: host, port: port, path: path}, true
}

func channelSiteMatchesAccountBaseURL(siteURL, accountBaseURL string) bool {
	site, siteOK := normalizeServiceURL(siteURL)
	account, accountOK := normalizeServiceURL(accountBaseURL)
	if !siteOK || !accountOK || !serviceHostsMatch(site.host, account.host) || site.port != account.port {
		return false
	}
	if site.path == "" || account.path == "" || site.path == account.path {
		return true
	}
	return strings.HasPrefix(site.path, account.path+"/") || strings.HasPrefix(account.path, site.path+"/")
}

// Automatic attribution requires the entire normalized hostname. A parent,
// sibling, or similarly named domain is a different channel. Operators can
// still select an explicit channel_group when endpoints intentionally differ.
func serviceHostsMatch(left, right string) bool {
	left = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(left)), ".")
	right = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(right)), ".")
	return left != "" && left == right
}

func (s *Service) RecentUsage(ctx context.Context, stationID uint, limit int) ([]RecentUsageItem, error) {
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return nil, err
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return nil, fmt.Errorf("decrypt admin API key: %w", err)
	}
	var page remoteUsagePage
	endpoint := fmt.Sprintf("%s/api/v1/admin/usage?page=1&page_size=%d", station.BaseURL, limit)
	if err := s.get(ctx, endpoint, apiKey, &page); err != nil {
		return nil, err
	}
	users := make(map[int64]remoteUser)
	for pageNumber := 1; pageNumber <= 100; pageNumber++ {
		var userPage remoteUserPage
		userEndpoint := fmt.Sprintf("%s/api/v1/admin/users?page=%d&page_size=100", station.BaseURL, pageNumber)
		if err := s.get(ctx, userEndpoint, apiKey, &userPage); err != nil {
			break
		}
		for _, user := range userPage.Items {
			users[user.ID] = user
		}
		if len(userPage.Items) == 0 || userPage.Pages <= pageNumber {
			break
		}
	}
	groups, _ := s.stations.ListGroups(stationID)
	groupNames := make(map[int64]string, len(groups))
	for _, group := range groups {
		groupNames[group.ExternalID] = group.Name
	}
	accounts, _ := s.stations.ListAccounts(stationID)
	accountNames := make(map[int64]string, len(accounts))
	for _, account := range accounts {
		accountNames[account.ExternalID] = account.Name
	}
	locations := s.resolveIPLocations(ctx, page.Items)
	items := make([]RecentUsageItem, 0, len(page.Items))
	for _, usage := range page.Items {
		created, err := time.Parse(time.RFC3339Nano, usage.CreatedAt)
		if err != nil {
			continue
		}
		model := strings.TrimSpace(usage.RequestedModel)
		if model == "" {
			model = usage.Model
		}
		user := users[usage.UserID]
		userName := strings.TrimSpace(usage.UserName)
		if userName == "" {
			userName = strings.TrimSpace(user.Username)
		}
		userEmail := strings.TrimSpace(user.Email)
		if userName == "" {
			userName = userEmail
		}
		groupName := strings.TrimSpace(usage.GroupName)
		if groupName == "" {
			groupName = groupNames[usage.GroupID]
		}
		accountName := strings.TrimSpace(usage.AccountName)
		if accountName == "" {
			accountName = accountNames[usage.AccountID]
		}
		ipAddress, localLocation := normalizeUsageIPAddress(usage.IPAddress)
		ipLocation := localLocation
		if ipLocation == "" {
			ipLocation = locations[ipAddress]
		}
		items = append(items, RecentUsageItem{ID: usage.ID, UserID: usage.UserID, UserEmail: userEmail, UserName: userName,
			IPAddress: ipAddress, IPLocation: ipLocation,
			GroupID: usage.GroupID, GroupName: groupName, AccountID: usage.AccountID, AccountName: accountName,
			Model: model, RequestType: string(usage.RequestType), InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens,
			CacheReadTokens: usage.CacheReadTokens, CacheCreationTokens: usage.CacheCreationTokens,
			CacheCreation5mTokens: usage.CacheCreation5mTokens, CacheCreation1hTokens: usage.CacheCreation1hTokens,
			CacheTTLOverridden: usage.CacheTTLOverridden,
			UserCharge:         usage.ActualCost, OriginalCost: usage.TotalCost,
			FirstTokenMS: usage.FirstTokenMS, DurationMS: usage.DurationMS, CreatedAt: created.UTC()})
	}
	return items, nil
}

type ipLocationResponse struct {
	Status      string `json:"status"`
	Query       string `json:"query"`
	CountryCode string `json:"countryCode"`
	RegionName  string `json:"regionName"`
	City        string `json:"city"`
}

func (s *Service) resolveIPLocations(ctx context.Context, usages []remoteUsage) map[string]string {
	result := make(map[string]string)
	missing := make([]string, 0)
	seen := make(map[string]struct{})
	now := time.Now()

	s.ipLocationMu.Lock()
	for _, usage := range usages {
		ipAddress, localLocation := normalizeUsageIPAddress(usage.IPAddress)
		if ipAddress == "" || localLocation != "" {
			continue
		}
		if cached, ok := s.ipLocationCache[ipAddress]; ok && cached.ExpiresAt.After(now) {
			result[ipAddress] = cached.Location
			continue
		}
		if _, ok := seen[ipAddress]; !ok {
			seen[ipAddress] = struct{}{}
			missing = append(missing, ipAddress)
		}
	}
	s.ipLocationMu.Unlock()
	if len(missing) == 0 {
		return result
	}

	payload, err := json.Marshal(missing)
	if err != nil {
		return result
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(lookupCtx, http.MethodPost, ipLocationEndpoint, strings.NewReader(string(payload)))
	if err != nil {
		return result
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		s.cacheIPLocationFailures(missing, now)
		return result
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s.cacheIPLocationFailures(missing, now)
		return result
	}
	var responses []ipLocationResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&responses); err != nil {
		s.cacheIPLocationFailures(missing, now)
		return result
	}
	resolved := make(map[string]string, len(responses))
	for _, item := range responses {
		ipAddress, localLocation := normalizeUsageIPAddress(item.Query)
		if ipAddress == "" || localLocation != "" || item.Status != "success" {
			continue
		}
		resolved[ipAddress] = formatIPLocation(item.CountryCode, item.RegionName, item.City)
	}

	s.ipLocationMu.Lock()
	for _, ipAddress := range missing {
		location := resolved[ipAddress]
		ttl := ipLocationTTL
		if location == "" {
			ttl = ipLocationErrorTTL
		}
		s.ipLocationCache[ipAddress] = ipLocationCacheEntry{ExpiresAt: now.Add(ttl), Location: location}
		result[ipAddress] = location
	}
	s.ipLocationMu.Unlock()
	return result
}

func (s *Service) cacheIPLocationFailures(ipAddresses []string, now time.Time) {
	s.ipLocationMu.Lock()
	defer s.ipLocationMu.Unlock()
	for _, ipAddress := range ipAddresses {
		s.ipLocationCache[ipAddress] = ipLocationCacheEntry{ExpiresAt: now.Add(ipLocationErrorTTL)}
	}
}

func normalizeUsageIPAddress(value string) (string, string) {
	value = strings.TrimSpace(strings.Split(value, ",")[0])
	if value == "" {
		return "", ""
	}
	address, err := netip.ParseAddr(strings.Trim(value, "[]"))
	if err != nil {
		if host, _, splitErr := net.SplitHostPort(value); splitErr == nil {
			address, err = netip.ParseAddr(strings.Trim(host, "[]"))
		}
	}
	if err != nil {
		return value, "无效地址"
	}
	address = address.Unmap()
	switch {
	case address.IsLoopback():
		return address.String(), "本机地址"
	case address.IsPrivate():
		return address.String(), "内网地址"
	case address.IsLinkLocalUnicast(), address.IsLinkLocalMulticast():
		return address.String(), "链路本地地址"
	case address.IsUnspecified():
		return address.String(), "未指定地址"
	default:
		return address.String(), ""
	}
}

func formatIPLocation(countryCode, regionName, city string) string {
	parts := make([]string, 0, 3)
	for _, value := range []string{countryCode, regionName, city} {
		value = strings.TrimSpace(value)
		if value != "" && (len(parts) == 0 || parts[len(parts)-1] != value) {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, " · ")
}

// Users returns a complete, range-aware user view. Sub2API can sort persisted
// user columns server-side, but range usage and live concurrency require a
// merged full-result sort before this service applies pagination.
func (s *Service) Users(ctx context.Context, stationID uint, query UserListQuery) (UserManagementPage, error) {
	if query.Page < 1 {
		query.Page = 1
	}
	if query.PageSize < 1 || query.PageSize > 100 {
		query.PageSize = 50
	}
	query.Search = strings.TrimSpace(query.Search)
	query.RangeName = strings.TrimSpace(query.RangeName)
	query.RiskLevel = strings.ToLower(strings.TrimSpace(query.RiskLevel))
	query.RegistrationIP = strings.TrimSpace(query.RegistrationIP)
	if query.RegistrationIP != "" {
		if normalized, _ := normalizeUsageIPAddress(query.RegistrationIP); normalized != "" {
			query.RegistrationIP = normalized
		}
	}
	if query.RangeName == "" {
		query.RangeName = "today"
	}

	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return UserManagementPage{}, err
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return UserManagementPage{}, fmt.Errorf("decrypt admin API key: %w", err)
	}
	allUsers, err := s.fetchUsers(ctx, station.BaseURL, apiKey, "")
	if err != nil {
		return UserManagementPage{}, err
	}
	totalBalance := 0.0
	for _, user := range allUsers {
		if strings.EqualFold(strings.TrimSpace(user.Role), "admin") {
			continue
		}
		totalBalance += user.Balance
	}
	users := filterUsersBySearch(allUsers, query.Search)
	usage, failedUsers := s.userUsage(ctx, stationID, station.BaseURL, apiKey, users, query.RangeName, query.Since)
	registrationIPs, auditComplete, _ := s.registrationIPsForStation(ctx, stationID, station.BaseURL, apiKey, allUsers)
	riskConfig := ParseUserRiskConfig(station.UserRiskConfigJSON)
	riskSignals, usageRiskComplete := s.userRiskSignals(ctx, stationID, station.BaseURL, apiKey, riskConfig)
	riskDataComplete := auditComplete && usageRiskComplete && failedUsers == 0

	items := make([]UserManagementItem, 0, len(users))
	for _, user := range users {
		userUsage := usage[user.ID]
		item := UserManagementItem{
			ID: user.ID, Email: user.Email, Username: user.Username, Role: user.Role,
			Balance: user.Balance, Usage: userUsage.UserCharge, UsageTotalTokens: userUsage.TotalTokens, Concurrency: user.Concurrency,
			CurrentConcurrency: user.CurrentConcurrency, RPMLimit: user.RPMLimit, Status: user.Status,
			LastUsedAt: user.LastUsedAt, CreatedAt: user.CreatedAt,
		}
		info := registrationIPs[user.ID]
		item.RegistrationIP = info.IP
		item.RegistrationIPCount = info.Count
		item.RegistrationBurstCount = info.BurstCount
		item.RiskScore, item.RiskLevel, item.RiskReasons = scoreUserRisk(user, info, userUsage, riskSignals, riskConfig)
		items = append(items, item)
	}
	if query.RegistrationIP != "" {
		filtered := items[:0]
		for _, item := range items {
			if item.RegistrationIP == query.RegistrationIP {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	if level := strings.ToLower(strings.TrimSpace(query.RiskLevel)); level != "" && level != "all" {
		filtered := items[:0]
		for _, item := range items {
			if item.RiskLevel == level {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	sortUserManagementItems(items, query.SortBy, query.SortOrder)

	total := len(items)
	pages := (total + query.PageSize - 1) / query.PageSize
	if pages < 1 {
		pages = 1
	}
	if query.Page > pages {
		query.Page = pages
	}
	start := (query.Page - 1) * query.PageSize
	if start > total {
		start = total
	}
	end := start + query.PageSize
	if end > total {
		end = total
	}
	return UserManagementPage{
		Items: items[start:end], Total: total, TotalBalance: totalBalance, Page: query.Page, PageSize: query.PageSize, Pages: pages,
		Range: query.RangeName, Complete: failedUsers == 0, FailedUsers: failedUsers, RiskDataComplete: riskDataComplete,
	}, nil
}

type registrationIPInfo struct {
	IP         string
	Count      int
	BurstCount int
	ExactMatch bool
	// SourceVerified is separate from score inputs: legacy cache may still be
	// used for scoring, but never creates new confirmed association evidence.
	SourceVerified bool
	AuditLogIDs    []int64
	MatchStatus    string
	Incomplete     bool
}

const registrationAuditMaxPages = 100
const registrationAuditCacheReuseTTL = 5 * time.Minute

type registrationIPScan struct {
	Info                  map[int64]registrationIPInfo
	Audits                []remoteAuditLog
	Complete              bool
	AuditSnapshotComplete bool
	// ActionComplete is deliberately stricter than display/cache completeness.
	// It only certifies the observed single-page response, not a cross-resource
	// identity snapshot or an immutable upstream audit snapshot.
	ActionComplete bool
	StartedAt      time.Time
}

// registrationIPs keeps the narrow, side-effect-free helper used by unit
// fixtures. Production callers use registrationIPsForStation so a successful
// scan is also published to the local, minimal audit projection.
func (s *Service) registrationIPs(ctx context.Context, baseURL, apiKey string, users []remoteUser) (map[int64]registrationIPInfo, bool) {
	scan := s.registrationIPsScan(ctx, baseURL, apiKey, users)
	return scan.Info, scan.Complete
}

func (s *Service) registrationIPsForStation(ctx context.Context, stationID uint, baseURL, apiKey string, users []remoteUser) (map[int64]registrationIPInfo, bool, bool) {
	var cached []storage.RelayRegistrationAuditEvidence
	if s != nil && s.stations != nil && stationID > 0 {
		rows, err := s.stations.ListRegistrationAuditEvidence(ctx, stationID)
		if err == nil {
			cached = rows
			if info, ok := registrationIPsFromCache(stationID, apiKey, users, cached, time.Now().UTC()); ok {
				// Existing cache rows contain no proof that the audit listing was a
				// single consistent snapshot, even when every source is verified.
				return info, true, false
			}
		}
	}
	scan := s.registrationIPsScanWithCache(ctx, baseURL, apiKey, users, cached)
	if s == nil || s.stations == nil || stationID == 0 || scan.StartedAt.IsZero() {
		return scan.Info, false, false
	}
	rows := registrationAuditEvidenceRows(stationID, apiKey, users, scan)
	if err := s.stations.ReplaceRegistrationAuditEvidence(ctx, stationID, scan.StartedAt, scan.AuditSnapshotComplete, rows); err != nil {
		return scan.Info, false, false
	}
	return scan.Info, scan.Complete, scan.ActionComplete
}

// registrationIPsScan accepts only exact email matches from successful
// registration audits. Creation time narrows which detail records to request,
// but never proves ownership; ambiguous emails and unavailable details stay
// incomplete. It also retains a minimal in-memory audit list for the cache
// publisher; request bodies never leave this function.
func (s *Service) registrationIPsScan(ctx context.Context, baseURL, apiKey string, users []remoteUser) registrationIPScan {
	return s.registrationIPsScanWithCache(ctx, baseURL, apiKey, users, nil)
}

func (s *Service) registrationIPsScanWithCache(ctx context.Context, baseURL, apiKey string, users []remoteUser, cached []storage.RelayRegistrationAuditEvidence) registrationIPScan {
	startedAt := time.Now().UTC()
	retryAfterByAuditID := make(map[int64]storage.RelayRegistrationAuditEvidence)
	for _, row := range cached {
		if row.AuditLogID > 0 && row.MatchStatus == "detail_unavailable" && row.RetryAfter != nil {
			retryAfterByAuditID[row.AuditLogID] = row
		}
	}
	result := make(map[int64]registrationIPInfo, len(users))
	usersByEmail := make(map[string][]remoteUser, len(users))
	for _, user := range users {
		result[user.ID] = registrationIPInfo{MatchStatus: "missing_email", Incomplete: true}
		if email := normalizeRiskEmail(user.Email); email != "" {
			usersByEmail[email] = append(usersByEmail[email], user)
		}
	}

	logs := make([]remoteAuditLog, 0, 200)
	complete := true
	auditSnapshotComplete := true
	actionPageComplete := true
	seenAuditIDs := make(map[int64]struct{})
	for page := 1; page <= registrationAuditMaxPages; page++ {
		var auditPage remoteAuditLogPage
		endpoint := fmt.Sprintf("%s/api/v1/admin/audit-logs?action=auth.register&page=%d&page_size=200", strings.TrimRight(baseURL, "/"), page)
		if err := s.get(ctx, endpoint, apiKey, &auditPage); err != nil {
			complete = false
			auditSnapshotComplete = false
			actionPageComplete = false
			break
		}
		// Count equality cannot certify multiple mutable pages. Require one
		// explicit page whose metadata covers the entire observed list. This
		// still does not prove a shared identity/audit snapshot across requests.
		if page != 1 || auditPage.Page != 1 || auditPage.Pages != 1 || auditPage.Total != len(auditPage.Items) || len(auditPage.Items) > 200 {
			actionPageComplete = false
		}
		for _, item := range auditPage.Items {
			if item.ID <= 0 {
				complete = false
				auditSnapshotComplete = false
				continue
			}
			if _, exists := seenAuditIDs[item.ID]; exists {
				complete = false
				auditSnapshotComplete = false
				continue
			}
			seenAuditIDs[item.ID] = struct{}{}
			logs = append(logs, item)
		}
		if len(auditPage.Items) == 0 {
			if (auditPage.Total > 0 && len(logs) < auditPage.Total) || (auditPage.Pages > 0 && page < auditPage.Pages) {
				complete = false
				auditSnapshotComplete = false
			}
			break
		}
		if auditPage.Pages > 0 && page >= auditPage.Pages {
			if auditPage.Total > 0 && len(logs) < auditPage.Total {
				complete = false
				auditSnapshotComplete = false
			}
			break
		}
		if auditPage.Total > 0 && len(logs) >= auditPage.Total {
			break
		}
		if auditPage.Pages <= 0 && auditPage.Total <= 0 && len(auditPage.Items) < 200 {
			break
		}
		if page == registrationAuditMaxPages {
			complete = false
			auditSnapshotComplete = false
		}
	}

	// List endpoints may omit request_body. Bound detail fan-out so large audit
	// snapshots do not serialize thousands of upstream round trips or flood it.
	const detailWorkers = 8
	jobs := make(chan int)
	var workers sync.WaitGroup
	workerCount := detailWorkers
	if len(logs) < workerCount {
		workerCount = len(logs)
	}
	for worker := 0; worker < workerCount; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range jobs {
				if auditRegistrationEmail(logs[index].RequestBody) != "" || logs[index].ID <= 0 {
					continue
				}
				listLog := logs[index]
				if cached, ok := retryAfterByAuditID[listLog.ID]; ok && cached.RetryAfter != nil && time.Now().Before(*cached.RetryAfter) {
					logs[index].DetailUnavailable = true
					logs[index].LastErrorCode = cached.LastErrorCode
					if logs[index].LastErrorCode == "" {
						logs[index].LastErrorCode = "detail_fetch_failed"
					}
					continue
				}
				var detail remoteAuditLog
				endpoint := fmt.Sprintf("%s/api/v1/admin/audit-logs/%d", strings.TrimRight(baseURL, "/"), listLog.ID)
				if err := s.get(ctx, endpoint, apiKey, &detail); err != nil {
					logs[index].DetailUnavailable = true
					logs[index].LastErrorCode = "detail_fetch_failed"
					continue
				}
				fetchedAt := time.Now().UTC()
				detail.DetailFetchedAt = &fetchedAt
				if detail.ID != 0 && detail.ID != listLog.ID {
					logs[index].DetailFetchedAt = detail.DetailFetchedAt
					logs[index].DetailUnavailable = true
					logs[index].LastErrorCode = "detail_id_mismatch"
					continue
				}
				detailIDVerified := detail.ID == listLog.ID
				timeConsistent := listLog.CreatedAt.IsZero() || detail.CreatedAt.IsZero() || listLog.CreatedAt.Equal(detail.CreatedAt)
				if detail.ID == 0 {
					detail.ID = listLog.ID
				}
				if listLog.Action != "" && detail.Action != "" && listLog.Action != detail.Action {
					detail.SourceConflict = true
				}
				if listLog.StatusCode != 0 && detail.StatusCode != 0 && listLog.StatusCode != detail.StatusCode {
					detail.SourceConflict = true
				}
				if detail.CreatedAt.IsZero() {
					detail.CreatedAt = listLog.CreatedAt
				}
				if detail.Action == "" {
					detail.Action = listLog.Action
				}
				if detail.StatusCode == 0 {
					detail.StatusCode = listLog.StatusCode
				}
				listIP := userRiskAssociationIP(listLog.ClientIP)
				detailIP := userRiskAssociationIP(detail.ClientIP)
				if listIP != "" && detailIP != "" && listIP != detailIP {
					detail.SourceIPConflict = true
				}
				if detail.ClientIP == "" {
					detail.ClientIP = listLog.ClientIP
				}
				// These fields came from at least one original response, not from
				// the cache publisher's former fallbacks. Conflicting raw values
				// are never provenance for a newly reconstructed association.
				detail.SourceVerified = detailIDVerified && timeConsistent && !detail.CreatedAt.IsZero() && !detail.CreatedAt.After(time.Now().UTC()) && detail.Action == "auth.register" && detail.StatusCode >= 200 && detail.StatusCode < 300 && !detail.SourceConflict && !detail.SourceIPConflict && userRiskAssociationIP(detail.ClientIP) != "" && auditRegistrationEmail(detail.RequestBody) != ""
				logs[index] = detail
			}
		}()
	}
	for index := range logs {
		if auditRegistrationEmail(logs[index].RequestBody) == "" && logs[index].ID > 0 {
			jobs <- index
		}
	}
	close(jobs)
	workers.Wait()
	for _, log := range logs {
		if log.DetailUnavailable {
			complete = false
			auditSnapshotComplete = false
		}
		// Unverified records with no matchable email can still represent a
		// missing contributor; do not infer absence from an incomplete detail.
		if !log.SourceVerified {
			actionPageComplete = false
		}
	}

	type matchedRegistration struct {
		log remoteAuditLog
		ip  string
	}
	matched := make(map[int64][]matchedRegistration, len(users))
	taintedOwners := make(map[int64]bool)
	for _, log := range logs {
		if log.DetailUnavailable {
			continue
		}
		email := auditRegistrationEmail(log.RequestBody)
		if email == "" {
			continue
		}
		owners := usersByEmail[email]
		if len(owners) == 0 {
			continue
		}
		if log.SourceConflict || log.SourceIPConflict {
			for _, owner := range owners {
				taintedOwners[owner.ID] = true
				entry := result[owner.ID]
				entry.MatchStatus = "source_conflict"
				entry.Incomplete = true
				result[owner.ID] = entry
			}
			complete = false
			continue
		}
		if log.StatusCode < 200 || log.StatusCode >= 300 {
			continue
		}
		ip := userRiskAssociationIP(log.ClientIP)
		if ip == "" {
			for _, owner := range owners {
				taintedOwners[owner.ID] = true
				entry := result[owner.ID]
				entry.MatchStatus = "invalid_ip"
				entry.Incomplete = true
				result[owner.ID] = entry
			}
			complete = false
			continue
		}
		if len(owners) != 1 {
			for _, owner := range owners {
				taintedOwners[owner.ID] = true
				entry := result[owner.ID]
				entry.MatchStatus = "ambiguous"
				entry.Incomplete = true
				result[owner.ID] = entry
			}
			complete = false
			continue
		}
		matched[owners[0].ID] = append(matched[owners[0].ID], matchedRegistration{log: log, ip: ip})
	}

	ipUsers := make(map[string]map[int64]struct{})
	burstUsers := make(map[string]map[int64]map[int64]struct{})
	uniqueUserIP := make(map[int64]string, len(matched))
	for userID, records := range matched {
		if taintedOwners[userID] {
			continue
		}
		ips := make(map[string]struct{})
		for _, record := range records {
			ips[record.ip] = struct{}{}
		}
		if len(ips) != 1 {
			taintedOwners[userID] = true
			entry := result[userID]
			entry.MatchStatus = "source_conflict"
			entry.Incomplete = true
			entry.ExactMatch = false
			complete = false
			result[userID] = entry
			continue
		}
		for ip := range ips {
			uniqueUserIP[userID] = ip
			if ipUsers[ip] == nil {
				ipUsers[ip] = make(map[int64]struct{})
			}
			ipUsers[ip][userID] = struct{}{}
		}
	}
	for userID, records := range matched {
		ip := uniqueUserIP[userID]
		if ip == "" {
			continue
		}
		for _, record := range records {
			minute := record.log.CreatedAt.Truncate(time.Minute).Unix()
			if burstUsers[ip] == nil {
				burstUsers[ip] = make(map[int64]map[int64]struct{})
			}
			if burstUsers[ip][minute] == nil {
				burstUsers[ip][minute] = make(map[int64]struct{})
			}
			burstUsers[ip][minute][userID] = struct{}{}
		}
	}
	for userID, entry := range result {
		records := matched[userID]
		ip := uniqueUserIP[userID]
		if ip != "" {
			entry.IP = ip
			entry.Count = len(ipUsers[ip])
			entry.ExactMatch = true
			entry.SourceVerified = len(records) > 0
			entry.Incomplete = false
			entry.MatchStatus = "confirmed"
			for _, record := range records {
				if !record.log.SourceVerified {
					entry.SourceVerified = false
				}
				if record.ip == ip && record.log.ID > 0 {
					entry.AuditLogIDs = append(entry.AuditLogIDs, record.log.ID)
				}
			}
			entry.AuditLogIDs = uniquePositiveIDs(entry.AuditLogIDs)
			for _, ids := range burstUsers[ip] {
				if len(ids) > entry.BurstCount {
					entry.BurstCount = len(ids)
				}
			}
		} else if entry.MatchStatus == "missing_email" {
			if hasUnavailableDetail(logs) {
				entry.MatchStatus = "detail_unavailable"
			}
			entry.Incomplete = true
			complete = false
		}
		result[userID] = entry
	}

	for userID, entry := range result {
		if !entry.ExactMatch || entry.Incomplete {
			complete = false
		}
		result[userID] = entry
	}
	if !auditSnapshotComplete {
		complete = false
		for userID, entry := range result {
			if entry.ExactMatch {
				entry.IP = ""
				entry.Count = 0
				entry.BurstCount = 0
				entry.ExactMatch = false
				entry.AuditLogIDs = nil
				entry.MatchStatus = "incomplete_scan"
				entry.Incomplete = true
				result[userID] = entry
			}
		}
	}
	return registrationIPScan{
		Info: result, Audits: logs, Complete: complete,
		AuditSnapshotComplete: auditSnapshotComplete,
		ActionComplete:        actionPageComplete && auditSnapshotComplete,
		StartedAt:             startedAt,
	}
}

func hasUnavailableDetail(logs []remoteAuditLog) bool {
	for _, log := range logs {
		if log.DetailUnavailable {
			return true
		}
	}
	return false
}

// registrationIPsFromCache reuses only a fresh, complete snapshot whose keyed
// email fingerprints still match every currently listed account.
func registrationIPsFromCache(stationID uint, apiKey string, users []remoteUser, rows []storage.RelayRegistrationAuditEvidence, now time.Time) (map[int64]registrationIPInfo, bool) {
	if stationID == 0 || len(rows) == 0 {
		return nil, false
	}
	var watermark *storage.RelayRegistrationAuditEvidence
	userIDs := make(map[int64]struct{}, len(users))
	ownersByFingerprint := make(map[string][]int64, len(users))
	result := make(map[int64]registrationIPInfo, len(users))
	for _, user := range users {
		if user.ID <= 0 {
			return nil, false
		}
		if _, exists := userIDs[user.ID]; exists {
			return nil, false
		}
		userIDs[user.ID] = struct{}{}
		result[user.ID] = registrationIPInfo{MatchStatus: "missing_email", Incomplete: true}
		email := normalizeRiskEmail(user.Email)
		if email == "" {
			return nil, false
		}
		fingerprint := registrationAuditEmailFingerprint(stationID, apiKey, email)
		ownersByFingerprint[fingerprint] = append(ownersByFingerprint[fingerprint], user.ID)
	}
	for index := range rows {
		row := &rows[index]
		if row.RelayStationID != stationID {
			return nil, false
		}
		if row.AuditLogID == 0 {
			if watermark != nil {
				return nil, false
			}
			watermark = row
			continue
		}
		if row.AuditLogID < 0 {
			return nil, false
		}
	}
	if watermark == nil || !watermark.ScanComplete || now.Before(watermark.LastSeenAt) || now.Sub(watermark.LastSeenAt) > registrationAuditCacheReuseTTL {
		return nil, false
	}
	type cachedMatch struct {
		ip             string
		createdAt      time.Time
		auditID        int64
		sourceVerified bool
	}
	matches := make(map[int64][]cachedMatch, len(users))
	for _, row := range rows {
		if row.AuditLogID <= 0 || !row.ScanComplete || row.EmailFingerprint == "" {
			continue
		}
		owners := ownersByFingerprint[row.EmailFingerprint]
		if len(owners) == 0 {
			continue
		}
		if row.MatchStatus == "unsuccessful" {
			continue
		}
		if len(owners) != 1 || row.MatchStatus != "confirmed" || row.MatchedUserID != owners[0] || (row.Action != "" && row.Action != "auth.register") || row.StatusCode < 200 || row.StatusCode >= 300 {
			return nil, false
		}
		ip := userRiskAssociationIP(row.ClientIP)
		if ip == "" {
			return nil, false
		}
		verified := row.SourceVerified && row.Action == "auth.register" && !row.AuditCreatedAt.IsZero() && !row.AuditCreatedAt.After(now) && row.DetailFetchedAt != nil && !row.DetailFetchedAt.IsZero()
		// Preserve the old score-only minute fallback without writing a made-up
		// audit timestamp or treating it as verified association provenance.
		createdAt := row.AuditCreatedAt
		if createdAt.IsZero() {
			createdAt = row.LastSeenAt
		}
		matches[owners[0]] = append(matches[owners[0]], cachedMatch{ip: ip, createdAt: createdAt, auditID: row.AuditLogID, sourceVerified: verified})
	}
	ipUsers := make(map[string]map[int64]struct{})
	burstUsers := make(map[string]map[int64]map[int64]struct{})
	ipsByUser := make(map[int64]map[string]struct{}, len(users))
	for userID, records := range matches {
		if len(records) == 0 {
			return nil, false
		}
		ips := make(map[string]struct{})
		for _, record := range records {
			ips[record.ip] = struct{}{}
		}
		if len(ips) != 1 {
			return nil, false
		}
		ipsByUser[userID] = ips
		ip := records[0].ip
		if ipUsers[ip] == nil {
			ipUsers[ip] = make(map[int64]struct{})
		}
		ipUsers[ip][userID] = struct{}{}
		verified := len(records) > 0
		for _, record := range records {
			verified = verified && record.sourceVerified
			minute := record.createdAt.Truncate(time.Minute).Unix()
			if burstUsers[ip] == nil {
				burstUsers[ip] = make(map[int64]map[int64]struct{})
			}
			if burstUsers[ip][minute] == nil {
				burstUsers[ip][minute] = make(map[int64]struct{})
			}
			burstUsers[ip][minute][userID] = struct{}{}
			entry := result[userID]
			entry.AuditLogIDs = append(entry.AuditLogIDs, record.auditID)
			result[userID] = entry
		}
		entry := result[userID]
		entry.SourceVerified = verified
		result[userID] = entry
	}
	for userID := range userIDs {
		ips := ipsByUser[userID]
		if len(ips) != 1 {
			return nil, false
		}
		var ip string
		for candidate := range ips {
			ip = candidate
		}
		entry := result[userID]
		entry.IP = ip
		entry.Count = len(ipUsers[ip])
		entry.ExactMatch = true
		entry.Incomplete = false
		entry.MatchStatus = "confirmed"
		entry.AuditLogIDs = uniquePositiveIDs(entry.AuditLogIDs)
		for _, ids := range burstUsers[ip] {
			if len(ids) > entry.BurstCount {
				entry.BurstCount = len(ids)
			}
		}
		result[userID] = entry
	}
	return result, true
}

// registrationAuditEvidenceRows converts the transient remote response into a
// minimal local projection. The request body is consumed only in memory; the
// cache receives a keyed digest and a bounded status, never an email or body.
func registrationAuditEvidenceRows(stationID uint, apiKey string, users []remoteUser, scan registrationIPScan) []storage.RelayRegistrationAuditEvidence {
	if stationID == 0 {
		return nil
	}
	owners := make(map[string][]remoteUser, len(users))
	for _, user := range users {
		if email := normalizeRiskEmail(user.Email); email != "" {
			owners[email] = append(owners[email], user)
		}
	}
	confirmedByAudit := make(map[int64]int64)
	for userID, info := range scan.Info {
		if info.MatchStatus != "confirmed" || !info.ExactMatch || info.Incomplete {
			continue
		}
		for _, auditID := range info.AuditLogIDs {
			if auditID > 0 {
				confirmedByAudit[auditID] = userID
			}
		}
	}
	rows := make([]storage.RelayRegistrationAuditEvidence, 0, len(scan.Audits))
	for _, log := range scan.Audits {
		if log.ID <= 0 {
			continue
		}
		row := storage.RelayRegistrationAuditEvidence{
			RelayStationID: stationID,
			AuditLogID:     log.ID,
			Action:         log.Action,
			AuditCreatedAt: log.CreatedAt,
			StatusCode:     log.StatusCode,
			SourceVerified: log.SourceVerified,
			MatchStatus:    "unmatched",
			LastSeenAt:     scan.StartedAt,
		}
		row.ClientIP = userRiskAssociationIP(log.ClientIP)
		if log.DetailFetchedAt != nil {
			value := log.DetailFetchedAt.UTC()
			row.DetailFetchedAt = &value
		}
		email := auditRegistrationEmail(log.RequestBody)
		if email != "" {
			row.EmailFingerprint = registrationAuditEmailFingerprint(stationID, apiKey, email)
		}
		switch {
		case log.DetailUnavailable:
			row.MatchStatus = "detail_unavailable"
			row.LastErrorCode = log.LastErrorCode
			if row.LastErrorCode == "" {
				row.LastErrorCode = "detail_fetch_failed"
			}
			retryAfter := scan.StartedAt.Add(5 * time.Minute)
			row.RetryAfter = &retryAfter
		case log.SourceIPConflict || log.SourceConflict:
			row.MatchStatus = "source_conflict"
		case log.StatusCode < 200 || log.StatusCode >= 300:
			row.MatchStatus = "unsuccessful"
			row.LastErrorCode = "registration_not_successful"
		case email == "":
			row.MatchStatus = "missing_email"
		case len(owners[email]) == 0:
			row.MatchStatus = "user_not_found"
		case row.ClientIP == "":

			row.MatchStatus = "invalid_ip"
		case len(owners[email]) != 1:
			row.MatchStatus = "ambiguous"
		case confirmedByAudit[log.ID] > 0:
			row.MatchStatus = "confirmed"
			row.MatchedUserID = confirmedByAudit[log.ID]
		default:
			row.MatchStatus = "source_conflict"
		}
		rows = append(rows, row)
	}
	return rows
}

func registrationAuditEmailFingerprint(stationID uint, apiKey, email string) string {
	key := []byte(fmt.Sprintf("gateway-ops/registration-email/%d\x00%s", stationID, apiKey))
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(normalizeRiskEmail(email)))
	return hex.EncodeToString(mac.Sum(nil))
}

func normalizeRiskEmail(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func auditRegistrationEmail(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var body struct {
		Email string `json:"email"`
	}
	if json.Unmarshal(raw, &body) == nil && strings.TrimSpace(body.Email) != "" {
		return normalizeRiskEmail(body.Email)
	}
	var encoded string
	if json.Unmarshal(raw, &encoded) == nil && strings.TrimSpace(encoded) != "" {
		return auditRegistrationEmail(json.RawMessage(encoded))
	}
	return ""
}

func absDuration(value time.Duration) time.Duration {
	if value < 0 {
		return -value
	}
	return value
}

// userRiskScore 保留旧签名供历史测试和外部调用兼容；新用户列表使用 scoreUserRisk。
func userRiskScore(user remoteUser, info registrationIPInfo, usage UserUsageStats) (int, string, []string) {
	score := 0
	reasons := make([]string, 0, 3)
	if info.Count >= 2 {
		score += 25
		reasons = append(reasons, fmt.Sprintf("同注册 IP：%d 个账号", info.Count))
	}
	if info.Count >= 5 {
		score += 20
	}
	if info.BurstCount >= 3 {
		score += 25
		reasons = append(reasons, fmt.Sprintf("注册突增：%d 个/分钟", info.BurstCount))
	}
	if suspiciousEmail(user.Email) {
		score += 15
		reasons = append(reasons, "疑似机器注册邮箱")
	}
	if time.Since(user.CreatedAt) <= 24*time.Hour && usage.TotalTokens == 0 {
		score += 5
		reasons = append(reasons, "新账号暂无 API 请求")
	}
	level := "normal"
	switch {
	case score >= 80:
		level = "high"
	case score >= 50:
		level = "medium"
	case score >= 25:
		level = "low"
	}
	return score, level, reasons
}

func suspiciousEmail(email string) bool {
	value := strings.ToLower(strings.TrimSpace(email))
	if !strings.HasSuffix(value, "@gmail.com") {
		return false
	}
	local := strings.TrimSuffix(value, "@gmail.com")
	parts := strings.FieldsFunc(local, func(r rune) bool { return r == '.' || r == '_' })
	if len(parts) != 2 || len(parts[0]) < 2 || len(parts[1]) < 2 {
		return false
	}
	for _, r := range parts[1] {
		if r < '0' || r > '9' {
			continue
		}
		return len(parts[1]) >= 5
	}
	return false
}

func filterUsersBySearch(users []remoteUser, search string) []remoteUser {
	search = strings.ToLower(strings.TrimSpace(search))
	if search == "" {
		return users
	}
	filtered := make([]remoteUser, 0, len(users))
	for _, user := range users {
		if strings.Contains(strings.ToLower(user.Username), search) || strings.Contains(strings.ToLower(user.Email), search) {
			filtered = append(filtered, user)
		}
	}
	return filtered
}

func (s *Service) fetchUsers(ctx context.Context, baseURL, apiKey, search string) ([]remoteUser, error) {
	users, _, err := s.fetchUsersWithCompleteness(ctx, baseURL, apiKey, search)
	return users, err
}

// fetchUsersWithCompleteness preserves the ordinary listing behavior, but only
// certifies a single consistent page for automatic action. Multiple upstream
// pages lack an immutable snapshot token and cannot prove a complete current
// contributor set, even when their totals happen to agree.
func (s *Service) fetchUsersWithCompleteness(ctx context.Context, baseURL, apiKey, search string) ([]remoteUser, bool, error) {
	users := make([]remoteUser, 0, 128)
	complete := true
	seenIDs := make(map[int64]struct{})
	for pageNumber := 1; pageNumber <= 1000; pageNumber++ {
		query := url.Values{}
		query.Set("page", strconv.Itoa(pageNumber))
		query.Set("page_size", "500")
		query.Set("sort_by", "id")
		query.Set("sort_order", "asc")
		if search != "" {
			query.Set("search", search)
		}
		var page remoteUserPage
		endpoint := strings.TrimRight(baseURL, "/") + "/api/v1/admin/users?" + query.Encode()
		var fetchErr error
		for attempt := 0; attempt < 2; attempt++ {
			fetchErr = s.get(ctx, endpoint, apiKey, &page)
			if fetchErr == nil {
				break
			}
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			if attempt == 0 {
				select {
				case <-time.After(250 * time.Millisecond):
				case <-ctx.Done():
					return nil, false, ctx.Err()
				}
			}
		}
		if fetchErr != nil {
			return nil, false, fmt.Errorf("读取中转站用户列表失败: %w", fetchErr)
		}
		// Certification is deliberately stricter than the display listing. A
		// zero/missing count with non-empty items, duplicate IDs, or more than
		// one page cannot prove all current contributors were observed.
		if pageNumber != 1 || page.Page != 1 || page.Pages != 1 || page.Total != len(page.Items) || len(page.Items) > 500 {
			complete = false
		}
		for _, user := range page.Items {
			if user.ID <= 0 {
				complete = false
			}
			if _, exists := seenIDs[user.ID]; exists {
				complete = false
			}
			seenIDs[user.ID] = struct{}{}
		}
		users = append(users, page.Items...)
		if len(page.Items) == 0 || (page.Pages > 0 && pageNumber >= page.Pages) || (page.Total > 0 && len(users) >= page.Total) {
			return users, complete, nil
		}
	}
	return users, false, nil
}

func (s *Service) userUsage(ctx context.Context, stationID uint, baseURL, apiKey string, users []remoteUser, rangeName string, since time.Time) (map[int64]UserUsageStats, int) {
	usage := make(map[int64]UserUsageStats, len(users))
	if len(users) == 0 {
		return usage, 0
	}
	hash := sha256.New()
	for _, user := range users {
		_, _ = fmt.Fprintf(hash, "%d,", user.ID)
	}
	cacheKey := fmt.Sprintf("users:%d:%s:%s:%x", stationID, rangeName, usageSinceKey(since), hash.Sum(nil))
	s.usageMu.Lock()
	if cached, ok := s.userUsageCache[cacheKey]; ok && time.Now().Before(cached.ExpiresAt) {
		s.usageMu.Unlock()
		return cached.Usage, cached.FailedUsers
	}
	s.usageMu.Unlock()

	until := usageRangeEnd(rangeName, since, time.Now())
	remaining := userUsageCandidates(users, rangeName, since)
	if rangeName != "24h" {
		var ranking remoteUserRanking
		if err := s.get(ctx, userRankingEndpoint(baseURL, since, until), apiKey, &ranking); err == nil {
			for _, item := range ranking.Ranking {
				if _, wanted := remaining[item.UserID]; !wanted {
					continue
				}
				usage[item.UserID] = UserUsageStats{TotalTokens: item.Tokens, UserCharge: item.ActualCost}
				delete(remaining, item.UserID)
			}
			// Sub2API caps rankings at 50 rows. Matching aggregate totals prove
			// that the returned ranking nevertheless covers the complete range.
			if userRankingComplete(ranking) {
				clear(remaining)
			}
		} else {
			// If the ranking endpoint is unavailable, favor correctness over
			// the last-used optimization and verify every requested user.
			remaining = make(map[int64]struct{}, len(users))
			for _, user := range users {
				remaining[user.ID] = struct{}{}
			}
		}
	}
	failedUsers := s.fetchUserUsageStats(ctx, baseURL, apiKey, since, until, remaining, usage)
	if failedUsers < len(users) {
		s.usageMu.Lock()
		s.userUsageCache[cacheKey] = userUsageCacheEntry{ExpiresAt: time.Now().Add(time.Minute), Usage: usage, FailedUsers: failedUsers}
		s.usageMu.Unlock()
	}
	return usage, failedUsers
}

func userUsageCandidates(users []remoteUser, rangeName string, since time.Time) map[int64]struct{} {
	candidates := make(map[int64]struct{})
	for _, user := range users {
		if user.LastUsedAt == nil {
			continue
		}
		if rangeName == "all" || since.IsZero() || !user.LastUsedAt.Before(since) {
			candidates[user.ID] = struct{}{}
		}
	}
	return candidates
}

func userRankingComplete(ranking remoteUserRanking) bool {
	var tokens int64
	var actualCost float64
	for _, item := range ranking.Ranking {
		tokens += item.Tokens
		actualCost += item.ActualCost
	}
	costScale := math.Max(1, math.Max(math.Abs(actualCost), math.Abs(ranking.TotalActualCost)))
	return tokens == ranking.TotalTokens && math.Abs(actualCost-ranking.TotalActualCost) <= costScale*1e-9
}

func (s *Service) fetchUserUsageStats(ctx context.Context, baseURL, apiKey string, since, until time.Time, userIDs map[int64]struct{}, usage map[int64]UserUsageStats) int {
	if len(userIDs) == 0 {
		return 0
	}
	type usageResult struct {
		userID int64
		usage  UserUsageStats
		err    error
	}
	jobs := make(chan int64)
	results := make(chan usageResult)
	workers := 8
	if len(userIDs) < workers {
		workers = len(userIDs)
	}
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for userID := range jobs {
				var stats remoteUsageStats
				err := s.get(ctx, userUsageStatsEndpoint(baseURL, userID, since, until), apiKey, &stats)
				select {
				case results <- usageResult{userID: userID, usage: UserUsageStats{TotalTokens: stats.TotalTokens, UserCharge: stats.TotalActualCost}, err: err}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	go func() {
		defer close(results)
		for userID := range userIDs {
			select {
			case jobs <- userID:
			case <-ctx.Done():
				close(jobs)
				wg.Wait()
				return
			}
		}
		close(jobs)
		wg.Wait()
	}()
	failedUsers := 0
	for result := range results {
		if result.err != nil {
			failedUsers++
			continue
		}
		usage[result.userID] = result.usage
	}
	return failedUsers
}

func sortUserManagementItems(items []UserManagementItem, sortBy, sortOrder string) {
	sortBy = strings.ToLower(strings.TrimSpace(sortBy))
	switch sortBy {
	case "id", "balance", "usage", "risk_score", "registration_ip_count", "current_concurrency", "last_used_at", "created_at":
	default:
		sortBy = "balance"
	}
	descending := !strings.EqualFold(strings.TrimSpace(sortOrder), "asc")
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if sortBy == "last_used_at" {
			if a.LastUsedAt == nil || b.LastUsedAt == nil {
				if a.LastUsedAt == nil && b.LastUsedAt == nil {
					return a.ID < b.ID
				}
				return a.LastUsedAt != nil
			}
			if a.LastUsedAt.Equal(*b.LastUsedAt) {
				return a.ID < b.ID
			}
			if descending {
				return a.LastUsedAt.After(*b.LastUsedAt)
			}
			return a.LastUsedAt.Before(*b.LastUsedAt)
		}
		comparison := 0
		switch sortBy {
		case "id":
			comparison = cmpInt64(a.ID, b.ID)
		case "balance":
			comparison = cmpFloat64(a.Balance, b.Balance)
		case "usage":
			comparison = cmpFloat64(a.Usage, b.Usage)
		case "risk_score":
			comparison = cmpInt64(int64(a.RiskScore), int64(b.RiskScore))
		case "registration_ip_count":
			comparison = cmpInt64(int64(a.RegistrationIPCount), int64(b.RegistrationIPCount))
		case "current_concurrency":
			comparison = cmpInt64(int64(a.CurrentConcurrency), int64(b.CurrentConcurrency))
		case "created_at":
			comparison = cmpTime(a.CreatedAt, b.CreatedAt)
		}
		if comparison == 0 {
			return a.ID < b.ID
		}
		if descending {
			return comparison > 0
		}
		return comparison < 0
	})
}

func cmpInt64(a, b int64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func cmpFloat64(a, b float64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func cmpTime(a, b time.Time) int {
	if a.Before(b) {
		return -1
	}
	if a.After(b) {
		return 1
	}
	return 0
}

func (s *Service) UpdateUserStatus(ctx context.Context, stationID uint, userID int64, status string) error {
	status = strings.ToLower(strings.TrimSpace(status))
	if userID <= 0 || (status != "active" && status != "disabled") {
		return errors.New("用户状态参数无效")
	}
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return err
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return fmt.Errorf("decrypt admin API key: %w", err)
	}
	endpoint := fmt.Sprintf("%s/api/v1/admin/users/%d", station.BaseURL, userID)
	if err := s.put(ctx, endpoint, apiKey, map[string]any{"status": status}); err != nil {
		return fmt.Errorf("更新中转站用户状态失败: %w", err)
	}
	return nil
}

func (s *Service) UpdateUserLimits(ctx context.Context, stationID uint, input UserBatchLimitsInput) (int, error) {
	if len(input.UserIDs) == 0 || len(input.UserIDs) > 500 {
		return 0, errors.New("user_ids 必须包含 1 到 500 个用户")
	}
	if input.Concurrency == nil && input.RPMLimit == nil {
		return 0, errors.New("至少需要设置并发数或每分钟请求数")
	}
	if input.Concurrency != nil && *input.Concurrency < 0 {
		return 0, errors.New("并发数不能小于 0")
	}
	if input.RPMLimit != nil && *input.RPMLimit < 0 {
		return 0, errors.New("每分钟请求数不能小于 0")
	}
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return 0, err
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return 0, fmt.Errorf("decrypt admin API key: %w", err)
	}
	body := map[string]any{"user_ids": input.UserIDs, "all": false}
	if input.Concurrency != nil {
		body["concurrency"] = *input.Concurrency
	}
	if input.RPMLimit != nil {
		body["rpm_limit"] = *input.RPMLimit
	}
	var result remoteBatchUpdateResult
	if err := s.post(ctx, station.BaseURL+"/api/v1/admin/users/batch-limits", apiKey, body, &result); err != nil {
		return 0, fmt.Errorf("批量更新中转站用户限额失败: %w", err)
	}
	return result.Affected, nil
}

// DeleteUsers soft-deletes remote users through the Sub2API admin endpoint.
// Admin accounts are never sent to the remote API.
func (s *Service) DeleteUsers(ctx context.Context, stationID uint, userIDs []int64) (UserDeleteResult, error) {
	if len(userIDs) == 0 || len(userIDs) > 300 {
		return UserDeleteResult{}, errors.New("user_ids 必须包含 1 到 300 个用户")
	}
	unique := make([]int64, 0, len(userIDs))
	seen := make(map[int64]struct{}, len(userIDs))
	for _, id := range userIDs {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return UserDeleteResult{}, errors.New("没有有效的用户 ID")
	}
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return UserDeleteResult{}, err
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return UserDeleteResult{}, fmt.Errorf("decrypt admin API key: %w", err)
	}
	admins := make(map[int64]struct{})
	for page := 1; page <= 1000; page++ {
		var users remoteUserPage
		endpoint := fmt.Sprintf("%s/api/v1/admin/users?page=%d&page_size=500&sort_by=id&sort_order=asc", strings.TrimRight(station.BaseURL, "/"), page)
		if err := s.get(ctx, endpoint, apiKey, &users); err != nil {
			return UserDeleteResult{}, fmt.Errorf("读取用户角色失败: %w", err)
		}
		for _, user := range users.Items {
			if strings.EqualFold(strings.TrimSpace(user.Role), "admin") {
				admins[user.ID] = struct{}{}
			}
		}
		if len(users.Items) == 0 || (users.Pages > 0 && page >= users.Pages) || (users.Total > 0 && page*500 >= users.Total) {
			break
		}
	}
	result := UserDeleteResult{Failed: make([]int64, 0)}
	for _, id := range unique {
		if _, ok := admins[id]; ok {
			result.SkippedAdmins++
			continue
		}
		if err := s.deleteRemote(ctx, fmt.Sprintf("%s/api/v1/admin/users/%d", strings.TrimRight(station.BaseURL, "/"), id), apiKey); err != nil {
			result.Failed = append(result.Failed, id)
			continue
		}
		result.Affected++
	}
	return result, nil
}

func (s *Service) UserBalanceHistory(ctx context.Context, stationID uint, userID int64, page, pageSize int, kind string) (UserBalanceHistory, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 50 {
		pageSize = 15
	}
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return UserBalanceHistory{}, err
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return UserBalanceHistory{}, fmt.Errorf("decrypt admin API key: %w", err)
	}
	var user remoteUser
	if err := s.get(ctx, fmt.Sprintf("%s/api/v1/admin/users/%d", station.BaseURL, userID), apiKey, &user); err != nil {
		return UserBalanceHistory{}, err
	}
	var result UserBalanceHistory
	result.User = user
	endpoint := fmt.Sprintf("%s/api/v1/admin/users/%d/balance-history?page=%d&page_size=%d", station.BaseURL, userID, page, pageSize)
	if strings.TrimSpace(kind) != "" {
		endpoint += "&type=" + url.QueryEscape(strings.TrimSpace(kind))
	}
	if err := s.get(ctx, endpoint, apiKey, &result); err != nil {
		return UserBalanceHistory{}, err
	}
	result.User = user
	return result, nil
}

// UserEmail 按上游用户 ID 读取邮箱：公开帮助页带 user_id 来给留言名称预填。
// 这条路径谁都能访问，所以结果做 TTL 缓存 + 条数上限：
// 命中缓存不打上游，查不到的 ID 也短缓存，避免公开接口把上游管理接口当放大器。
func (s *Service) UserEmail(ctx context.Context, stationID uint, userID int64) (string, error) {
	if userID <= 0 {
		return "", errors.New("用户 ID 无效")
	}
	key := fmt.Sprintf("%d:%d", stationID, userID)
	now := time.Now()
	s.userEmailMu.Lock()
	cached, ok := s.userEmailCache[key]
	s.userEmailMu.Unlock()
	if ok && cached.ExpiresAt.After(now) {
		return cached.Email, nil
	}

	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return "", err
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return "", fmt.Errorf("decrypt admin API key: %w", err)
	}
	var user remoteUser
	endpoint := fmt.Sprintf("%s/api/v1/admin/users/%d", strings.TrimRight(station.BaseURL, "/"), userID)
	if err := s.get(ctx, endpoint, apiKey, &user); err != nil {
		s.cacheUserEmail(key, "", time.Now(), userEmailErrorTTL)
		return "", fmt.Errorf("读取中转站用户失败: %w", err)
	}
	email := strings.TrimSpace(user.Email)
	ttl := userEmailTTL
	if email == "" {
		ttl = userEmailErrorTTL
	}
	s.cacheUserEmail(key, email, time.Now(), ttl)
	return email, nil
}

// cacheUserEmail 写入邮箱缓存；缓存打满时先清过期项，仍满则放弃写入。
func (s *Service) cacheUserEmail(key, email string, now time.Time, ttl time.Duration) {
	s.userEmailMu.Lock()
	defer s.userEmailMu.Unlock()
	if len(s.userEmailCache) >= userEmailCacheCap {
		for itemKey, entry := range s.userEmailCache {
			if !entry.ExpiresAt.After(now) {
				delete(s.userEmailCache, itemKey)
			}
		}
		if len(s.userEmailCache) >= userEmailCacheCap {
			return
		}
	}
	s.userEmailCache[key] = userEmailCacheEntry{ExpiresAt: now.Add(ttl), Email: email}
}

func (s *Service) TestAccount(ctx context.Context, stationID uint, accountID int64, modelID, mode string) (AccountTestResult, error) {
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return AccountTestResult{}, err
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return AccountTestResult{}, fmt.Errorf("decrypt admin API key: %w", err)
	}
	endpoint := fmt.Sprintf("%s/api/v1/admin/accounts/%d/test", station.BaseURL, accountID)
	var body io.Reader
	if modelID != "" || mode != "" {
		encoded, _ := json.Marshal(map[string]any{"model_id": modelID, "mode": mode})
		body = strings.NewReader(string(encoded))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return AccountTestResult{}, err
	}
	req.Header.Set("Accept", "text/event-stream, application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("x-api-key", apiKey)
	startedAt := time.Now()
	resp, err := s.client.Do(req)
	if err != nil {
		return AccountTestResult{}, err
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if readErr != nil {
		return AccountTestResult{}, readErr
	}
	result := AccountTestResult{StatusCode: resp.StatusCode, DurationMS: time.Since(startedAt).Milliseconds(), Output: string(data)}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return result, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return result, nil
}

type remoteGroupAPIKey struct {
	Key     string      `json:"key"`
	Status  string      `json:"status"`
	GroupID *int64      `json:"group_id"`
	User    *remoteUser `json:"user"`
}

type remoteGroupAPIKeyPage struct {
	Items []remoteGroupAPIKey `json:"items"`
	Page  int                 `json:"page"`
	Pages int                 `json:"pages"`
}

func (s *Service) GroupModels(ctx context.Context, stationID uint, groupID int64) ([]string, error) {
	station, gatewayKey, err := s.groupGatewayCredential(ctx, stationID, groupID)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, station.BaseURL+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+gatewayKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("读取分组模型失败: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("读取分组模型失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := sanitizeGatewayMessage(gatewayResponseMessage(data), gatewayKey)
		return nil, fmt.Errorf("读取分组模型失败（HTTP %d）: %s", resp.StatusCode, message)
	}
	models := extractAccountModelIDs(json.RawMessage(data))
	if len(models) == 0 {
		return nil, errors.New("该分组没有可用模型")
	}
	return models, nil
}

// groupModelsForPricing differs from the interactive GroupModels endpoint: a
// valid empty directory is authoritative for public pricing and clears old rows.
func (s *Service) groupModelsForPricing(ctx context.Context, stationID uint, groupID int64) ([]string, error) {
	station, gatewayKey, err := s.groupGatewayCredential(ctx, stationID, groupID)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(station.BaseURL, "/") + "/v1/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+gatewayKey)
	release, err := s.acquireAdminRead(ctx, endpoint, gatewayKey)
	if err != nil {
		return nil, err
	}
	defer release()
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("读取分组模型失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		s.recordAdminReadRateLimit(endpoint, gatewayKey, resp.Header.Get("Retry-After"), "pricing")
		return nil, &UpstreamRateLimitError{RetryAfter: s.monitorSourceCooldownRemaining(endpoint, gatewayKey)}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("读取分组模型失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := sanitizeGatewayMessage(gatewayResponseMessage(data), gatewayKey)
		return nil, fmt.Errorf("读取分组模型失败（HTTP %d）: %s", resp.StatusCode, message)
	}
	models, err := extractPricingModelIDs(data)
	if err != nil {
		return nil, fmt.Errorf("读取分组模型响应无效: %w", err)
	}
	return models, nil
}

func extractPricingModelIDs(raw json.RawMessage) ([]string, error) {
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err == nil && list != nil {
		seen := make(map[string]struct{}, len(list))
		for index, item := range list {
			var model string
			if json.Unmarshal(item, &model) == nil {
				model = strings.TrimSpace(model)
			} else {
				var object map[string]json.RawMessage
				if json.Unmarshal(item, &object) == nil && object != nil {
					for _, key := range []string{"id", "model_id", "name", "value"} {
						if value := object[key]; len(value) > 0 {
							var candidate string
							if json.Unmarshal(value, &candidate) == nil && strings.TrimSpace(candidate) != "" {
								model = strings.TrimSpace(candidate)
								break
							}
						}
					}
				}
			}
			if model == "" {
				return nil, fmt.Errorf("模型列表第 %d 项没有有效模型标识", index+1)
			}
			seen[model] = struct{}{}
		}
		models := make([]string, 0, len(seen))
		for model := range seen {
			models = append(models, model)
		}
		sort.Strings(models)
		return models, nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope == nil {
		return nil, errors.New("响应必须是模型列表或包含模型列表的对象")
	}
	for _, key := range []string{"models", "items", "data"} {
		nested := envelope[key]
		if len(nested) == 0 || string(nested) == "null" {
			continue
		}
		if models, err := extractPricingModelIDs(nested); err == nil {
			return models, nil
		}
	}
	return nil, errors.New("响应中没有有效模型列表")
}

func (s *Service) TestGroup(ctx context.Context, stationID uint, groupID int64, model string, count int) (GroupTestResult, error) {
	station, gatewayKey, err := s.groupGatewayCredential(ctx, stationID, groupID)
	if err != nil {
		return GroupTestResult{}, err
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return GroupTestResult{}, errors.New("请选择测试模型")
	}
	if count < 1 || count > 10 {
		return GroupTestResult{}, errors.New("调用次数必须是 1 到 10 次")
	}

	result := GroupTestResult{Model: model, Requested: count, Results: make([]GroupTestCallResult, 0, count)}
	for index := 1; index <= count; index++ {
		call := s.testGroupCall(ctx, station.BaseURL, gatewayKey, model, index)
		result.Results = append(result.Results, call)
		if call.Success {
			result.Succeeded++
		} else {
			result.Failed++
		}
		if ctx.Err() != nil {
			break
		}
	}
	s.expirePublicMonitorDisplay(stationID)
	return result, nil
}

func (s *Service) groupGatewayCredential(ctx context.Context, stationID uint, groupID int64) (*storage.RelayStation, string, error) {
	station, key, _, err := s.groupGatewayCredentialWithOwner(ctx, stationID, groupID)
	return station, key, err
}

// groupKeyOwner is the Sub2API admin user that owns the selected group key. It
// is the requester of every detection call, never the upstream account; usage
// attribution filters by its ID to find the account that actually served.
type groupKeyOwner struct {
	UserID int64
	Label  string
}

// groupGatewayCredentialWithOwner also reports the admin user that owns the
// selected key, so usage attribution can narrow Sub2API records to its calls.
func (s *Service) groupGatewayCredentialWithOwner(ctx context.Context, stationID uint, groupID int64) (*storage.RelayStation, string, groupKeyOwner, error) {
	station, err := s.stations.FindByIDContext(ctx, stationID)
	if err != nil {
		return nil, "", groupKeyOwner{}, err
	}
	if _, err := s.stations.FindGroupByExternalIDContext(ctx, stationID, groupID); err != nil {
		return nil, "", groupKeyOwner{}, errors.New("中转站分组不存在，请先同步分组")
	}
	adminKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return nil, "", groupKeyOwner{}, fmt.Errorf("decrypt admin API key: %w", err)
	}
	for page := 1; page <= 1000; page++ {
		var keys remoteGroupAPIKeyPage
		endpoint := fmt.Sprintf("%s/api/v1/admin/groups/%d/api-keys?page=%d&page_size=100", station.BaseURL, groupID, page)
		if err := s.get(ctx, endpoint, adminKey, &keys); err != nil {
			return nil, "", groupKeyOwner{}, fmt.Errorf("查询分组的管理员 API 密钥失败: %w", err)
		}
		if key, owner := selectAdminGroupAPIKeyOwner(keys.Items, groupID); key != "" {
			return station, key, owner, nil
		}
		if len(keys.Items) == 0 || keys.Pages <= page {
			break
		}
	}
	return nil, "", groupKeyOwner{}, ErrGroupAdminAPIKeyMissing
}

func selectAdminGroupAPIKey(items []remoteGroupAPIKey, groupID int64) string {
	key, _ := selectAdminGroupAPIKeyOwner(items, groupID)
	return key
}

// selectAdminGroupAPIKeyOwner returns the active admin key of a group together
// with its owning admin user (ID plus username, falling back to the email).
func selectAdminGroupAPIKeyOwner(items []remoteGroupAPIKey, groupID int64) (string, groupKeyOwner) {
	for _, item := range items {
		if strings.TrimSpace(item.Key) == "" || !strings.EqualFold(strings.TrimSpace(item.Status), "active") || item.User == nil || !strings.EqualFold(strings.TrimSpace(item.User.Role), "admin") {
			continue
		}
		if item.GroupID != nil && *item.GroupID != groupID {
			continue
		}
		label := strings.TrimSpace(item.User.Username)
		if label == "" {
			label = strings.TrimSpace(item.User.Email)
		}
		return strings.TrimSpace(item.Key), groupKeyOwner{UserID: item.User.ID, Label: label}
	}
	return "", groupKeyOwner{}
}

func (s *Service) testGroupCall(ctx context.Context, baseURL, gatewayKey, model string, index int) GroupTestCallResult {
	payload, err := json.Marshal(map[string]any{
		"model":       model,
		"messages":    []map[string]string{{"role": "user", "content": "Reply with OK."}},
		"stream":      false,
		"temperature": 0,
	})
	if err != nil {
		return GroupTestCallResult{Index: index, Output: "构造测试请求失败"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/v1/chat/completions", strings.NewReader(string(payload)))
	if err != nil {
		return GroupTestCallResult{Index: index, Output: "构造测试请求失败"}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+gatewayKey)
	startedAt := time.Now()
	resp, err := s.client.Do(req)
	duration := time.Since(startedAt).Milliseconds()
	if err != nil {
		return GroupTestCallResult{Index: index, DurationMS: duration, Output: sanitizeGatewayMessage(err.Error(), gatewayKey)}
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if readErr != nil {
		return GroupTestCallResult{Index: index, StatusCode: resp.StatusCode, DurationMS: duration, Output: "读取测试响应失败"}
	}
	success := resp.StatusCode >= 200 && resp.StatusCode < 300
	output := gatewayResponseMessage(data)
	if success {
		if content := gatewayAssistantContent(data); content != "" {
			output = content
		}
		if strings.TrimSpace(output) == "" {
			output = "调用成功"
		}
	}
	return GroupTestCallResult{
		Index: index, Success: success, StatusCode: resp.StatusCode, DurationMS: duration,
		Output: sanitizeGatewayMessage(output, gatewayKey),
	}
}

func gatewayAssistantContent(data []byte) string {
	var response struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			Text string `json:"text"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &response) != nil || len(response.Choices) == 0 {
		return ""
	}
	if content := strings.TrimSpace(response.Choices[0].Message.Content); content != "" {
		return stripMarkdownCodeFence(content)
	}
	return stripMarkdownCodeFence(response.Choices[0].Text)
}

func stripMarkdownCodeFence(value string) string {
	value = strings.TrimSpace(value)
	if len(value) < 6 || !strings.HasPrefix(value, "```") || !strings.HasSuffix(value, "```") {
		return value
	}
	inner := value[3 : len(value)-3]
	if strings.HasPrefix(inner, "\r\n") {
		inner = inner[2:]
	} else if strings.HasPrefix(inner, "\n") {
		inner = inner[1:]
	} else if newline := strings.IndexByte(inner, '\n'); newline >= 0 {
		// A first line directly after the opening fence is the optional language tag.
		inner = inner[newline+1:]
	}
	return strings.TrimSpace(inner)
}

func gatewayResponseMessage(data []byte) string {
	var response struct {
		Message string `json:"message"`
		Error   any    `json:"error"`
	}
	if json.Unmarshal(data, &response) == nil {
		if message := strings.TrimSpace(response.Message); message != "" {
			return message
		}
		switch value := response.Error.(type) {
		case string:
			if message := strings.TrimSpace(value); message != "" {
				return message
			}
		case map[string]any:
			if message, ok := value["message"].(string); ok && strings.TrimSpace(message) != "" {
				return strings.TrimSpace(message)
			}
		}
	}
	message := strings.TrimSpace(string(data))
	if len(message) > 2000 {
		message = message[:2000] + "..."
	}
	if message == "" {
		return "无响应内容"
	}
	return message
}

func sanitizeGatewayMessage(message, credential string) string {
	message = strings.TrimSpace(message)
	if credential != "" {
		message = strings.ReplaceAll(message, credential, "[已隐藏]")
	}
	if len(message) > 2000 {
		message = message[:2000] + "..."
	}
	return message
}

// UsageTotal reads the aggregate usage directly from Sub2API. The dashboard
// only needs this total, so it should not fan out one request per account.
func (s *Service) UsageTotal(ctx context.Context, stationID uint, rangeName string, since time.Time) (UsageSummary, error) {
	s.accountFinancialMu.Lock()
	station, err := s.stations.FindByIDContext(ctx, stationID)
	if err == nil {
		err = s.checkAccountFinancialSource(*station)
	}
	s.accountFinancialMu.Unlock()
	if err != nil {
		return UsageSummary{}, err
	}
	cacheKey := stationUsageCacheKey(*station, usageCacheKey("total", stationID, rangeName, since))
	s.usageMu.Lock()
	if cached, ok := s.usageCache[cacheKey]; ok && time.Now().Before(cached.ExpiresAt) {
		s.usageMu.Unlock()
		return cached.Summary, nil
	}
	s.usageMu.Unlock()

	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return UsageSummary{}, fmt.Errorf("decrypt admin API key: %w", err)
	}
	until := usageRangeEnd(rangeName, since, time.Now())
	var remote remoteUsageStats
	if err := s.get(ctx, usageTotalEndpoint(station.BaseURL, since, until), apiKey, &remote); err != nil {
		return UsageSummary{}, err
	}
	result := UsageSummary{TotalTokens: remote.TotalTokens, UserCharge: remote.TotalActualCost}
	s.usageMu.Lock()
	s.usageCache[cacheKey] = usageCacheEntry{ExpiresAt: time.Now().Add(time.Minute), Summary: result}
	s.usageMu.Unlock()
	return result, nil
}

func usageStatsEndpoint(baseURL string, accountID int64, since, until time.Time) string {
	return usageStatsURL(baseURL, &accountID, since, until)
}

func userUsageStatsEndpoint(baseURL string, userID int64, since, until time.Time) string {
	endpoint, err := url.Parse(usageStatsURL(baseURL, nil, since, until))
	if err != nil {
		return usageStatsURL(baseURL, nil, since, until)
	}
	query := endpoint.Query()
	query.Set("user_id", strconv.FormatInt(userID, 10))
	endpoint.RawQuery = query.Encode()
	return endpoint.String()
}

func userRankingEndpoint(baseURL string, since, until time.Time) string {
	if since.IsZero() {
		since = time.Unix(0, 0).UTC()
	}
	query := url.Values{}
	query.Set("start_date", since.In(time.Local).Format("2006-01-02"))
	query.Set("end_date", until.In(time.Local).Format("2006-01-02"))
	setClosedCalendarDates(query, since, until)
	// Sub2API currently caps this endpoint at 50 rows even when a larger
	// limit is requested. Completeness is checked against its aggregate totals.
	query.Set("limit", "50")
	return strings.TrimRight(baseURL, "/") + "/api/v1/admin/dashboard/users-ranking?" + query.Encode()
}

func usageTotalEndpoint(baseURL string, since, until time.Time) string {
	return usageStatsURL(baseURL, nil, since, until)
}

func usageStatsURL(baseURL string, accountID *int64, since, until time.Time) string {
	query := url.Values{}
	// Sub2API applies its own default range when start_time is omitted. An
	// explicit epoch start is therefore required for a true "all" query.
	if since.IsZero() {
		since = time.Unix(0, 0).UTC()
	}
	query.Set("start_date", since.In(time.Local).Format("2006-01-02"))
	query.Set("start_time", since.Format(time.RFC3339))
	if !until.IsZero() {
		query.Set("end_date", until.In(time.Local).Format("2006-01-02"))
		query.Set("end_time", until.Format(time.RFC3339))
	}
	if setClosedCalendarDates(query, since, until) {
		// Sub2API's usage/stats contract consumes dates and timezone only;
		// start_time/end_time are ignored and must not imply exact filtering.
		query.Del("start_time")
		query.Del("end_time")
	}
	if accountID != nil {
		query.Set("account_id", strconv.FormatInt(*accountID, 10))
	}
	return strings.TrimRight(baseURL, "/") + "/api/v1/admin/usage/stats?" + query.Encode()
}

// Sync publishes inventory first. Billing probes keep their independent schedule;
// optional telemetry and automatic policies run in bounded background work.
func (s *Service) Sync(ctx context.Context, stationID uint) error {
	return s.SyncSnapshot(ctx, stationID)
}

// ReconcileManualChannelLinks persists the safe subset of URL matches for
// manually managed channels. A matching account must have a successfully
// probed multiplier, and an existing user-created binding always wins.
func (s *Service) ReconcileManualChannelLinks() error {
	s.accountFinancialMu.Lock()
	err := s.reconcileManualChannelLinksLocked()
	s.accountFinancialMu.Unlock()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return s.ObserveAccountFinancialHistory(ctx)
}

// Caller holds accountFinancialMu for this local read/derived-write projection.
func (s *Service) reconcileManualChannelLinksLocked() error {
	if s.channels == nil {
		return nil
	}
	channels, err := s.channels.List()
	if err != nil {
		return err
	}
	manualChannels := make([]storage.Channel, 0, len(channels))
	for _, channel := range channels {
		if channel.BalanceMode == storage.BalanceModeManual {
			manualChannels = append(manualChannels, channel)
		}
	}
	stations, err := s.stations.List()
	if err != nil {
		return err
	}
	bindings := make([]storage.AutomaticChannelAccountBinding, 0)
	for _, station := range stations {
		if s.checkAccountFinancialSource(station) != nil {
			continue
		}
		accounts, err := s.stations.ListAccounts(station.ID)
		if err != nil {
			return err
		}
		overrides, err := s.stations.ListCostOverrides(station.ID)
		if err != nil {
			return err
		}
		bindings = append(bindings, automaticManualChannelBindings(manualChannels, station, accounts, overrides)...)
	}
	sort.Slice(bindings, func(i, j int) bool {
		if bindings[i].RelayStationID != bindings[j].RelayStationID {
			return bindings[i].RelayStationID < bindings[j].RelayStationID
		}
		return bindings[i].RelayAccountExternalID < bindings[j].RelayAccountExternalID
	})
	return s.stations.ReconcileAutomaticChannelAccountBindings(bindings)
}

func automaticManualChannelBindings(channels []storage.Channel, station storage.RelayStation, accounts []storage.RelayAccount, overrides []storage.RelayAccountCostOverride) []storage.AutomaticChannelAccountBinding {
	manualOverrideByAccount := make(map[int64]struct{}, len(overrides))
	for _, override := range overrides {
		if override.Mode != "auto_link" {
			manualOverrideByAccount[override.RelayAccountExternalID] = struct{}{}
		}
	}
	bindings := make([]storage.AutomaticChannelAccountBinding, 0)
	for _, account := range accounts {
		if _, manuallyBound := manualOverrideByAccount[account.ExternalID]; manuallyBound {
			continue
		}
		if account.RateMultiplier == nil || account.RateSource != "upstream_probe" || *account.RateMultiplier < 0 {
			continue
		}
		channelID, matches := uniqueChannelForAccountBaseURL(channels, account.BaseURL)
		if !matches {
			continue
		}
		bindings = append(bindings, storage.AutomaticChannelAccountBinding{
			ChannelID: channelID, RelayStationID: station.ID, RelayStationName: station.Name,
			RelayAccountExternalID: account.ExternalID, RelayAccountName: account.Name,
			RateMultiplier: *account.RateMultiplier, RateObservedAt: account.RateObservedAt,
		})
	}
	return bindings
}

// SyncSnapshot refreshes the complete inventory without waiting for optional
// per-account telemetry, billing probes or automatic policy network requests.
func (s *Service) SyncSnapshot(ctx context.Context, stationID uint) error {
	unlock, err := s.lockStation(ctx, stationID)
	if err != nil {
		return err
	}
	defer unlock()
	return s.syncSnapshotLocked(ctx, stationID)
}

// Caller holds the station inventory gate through collection and publication.
// Deletion and endpoint edits therefore cannot be overtaken by an old mirror.
func (s *Service) syncSnapshotLocked(ctx context.Context, stationID uint) error {
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return err
	}
	sourceChanged := s.checkAccountFinancialSource(*station) != nil
	if !sourceChanged {
		if err := s.observeStationFinancialBindings(ctx, stationID); err != nil {
			return errors.New("保存账号历史财务关联失败，本地账号快照未替换")
		}
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return fmt.Errorf("decrypt admin API key: %w", err)
	}
	groups, err := s.fetchGroups(ctx, station.BaseURL, apiKey)
	if err != nil {
		_ = s.stations.SetSyncError(station.ID, err.Error())
		return err
	}
	channels, err := s.fetchChannels(ctx, station.BaseURL, apiKey)
	if err != nil {
		_ = s.stations.SetSyncError(station.ID, err.Error())
		return err
	}
	accounts, err := s.fetchAccounts(ctx, station.BaseURL, apiKey)
	if err != nil {
		_ = s.stations.SetSyncError(station.ID, err.Error())
		return err
	}
	previousAccounts, err := s.stations.ListAccounts(station.ID)
	if err != nil {
		_ = s.stations.SetSyncError(station.ID, err.Error())
		return fmt.Errorf("读取上一次账号成本快照失败: %w", err)
	}
	previousAccountByExternalID := make(map[int64]storage.RelayAccount, len(previousAccounts))
	for _, account := range previousAccounts {
		if !sourceChanged {
			previousAccountByExternalID[account.ExternalID] = account
		}
	}

	now := time.Now().UTC()
	localGroups := make([]storage.RelayGroup, 0, len(groups))
	for _, group := range groups {
		localGroups = append(localGroups, storage.RelayGroup{
			RelayStationID: station.ID, ExternalID: group.ID, Name: group.Name,
			Description: group.Description, Platform: group.Platform, Status: group.Status,
			IsExclusive:          group.IsExclusive,
			RequireOAuthOnly:     group.RequireOAuthOnly,
			SortOrder:            group.SortOrder,
			RateMultiplier:       group.RateMultiplier,
			AllowImageGeneration: group.AllowImageGeneration,
			ImageRateIndependent: group.ImageRateIndependent,
			ImageRateMultiplier:  group.ImageRateMultiplier,
			ImagePrice1K:         group.ImagePrice1K,
			ImagePrice2K:         group.ImagePrice2K,
			ImagePrice4K:         group.ImagePrice4K,
			SyncedAt:             now,
		})
	}

	localChannels := make([]storage.RelayChannel, 0, len(channels))
	for _, channel := range channels {
		pricingJSON, pricingHash, pricingModels, modelCount, ruleCount, err := channelPricing(channel)
		if err != nil {
			_ = s.stations.SetSyncError(station.ID, err.Error())
			return fmt.Errorf("整理中转站渠道 %d 定价失败: %w", channel.ID, err)
		}
		localChannels = append(localChannels, storage.RelayChannel{
			RelayStationID: station.ID, ExternalID: channel.ID, Name: channel.Name,
			Description: channel.Description, Status: channel.Status,
			BillingModelSource: channel.BillingModelSource, ApplyPricingToAccountStats: channel.ApplyPricingToAccountStats,
			PricingJSON: pricingJSON, PricingHash: pricingHash, PricingModelsJSON: pricingModels,
			PricingModelCount: modelCount, PricingRuleCount: ruleCount, SyncedAt: now,
		})
	}
	links := make([]storage.RelaySnapshotLink, 0)
	for _, channel := range channels {
		for _, groupID := range channel.GroupIDs {
			links = append(links, storage.RelaySnapshotLink{ChannelExternalID: channel.ID, GroupExternalID: groupID})
		}
	}
	localAccounts := make([]storage.RelayAccount, 0, len(accounts))
	accountLinks := make([]storage.RelayAccountSnapshotLink, 0)
	for _, account := range accounts {
		cost, observed := upstreamProbeCost(account.Extra)
		latencyJSON := ""
		if previous, ok := previousAccountByExternalID[account.ID]; ok && sameRemoteWorkAccount(account, previous) {
			cost, observed = retainLastProbeCost(cost, observed, previous)
			latencyJSON = previous.LatencySamplesJSON
		}
		localAccounts = append(localAccounts, storage.RelayAccount{
			RelayStationID: station.ID, ExternalID: account.ID, Name: account.Name,
			BaseURL:  account.Credentials.BaseURL,
			Platform: account.Platform, Type: account.Type, Status: account.Status, Schedulable: account.Schedulable,
			Concurrency: account.Concurrency, CurrentConcurrency: account.CurrentConcurrency, Priority: account.Priority,
			PoolMode: account.Credentials.PoolMode, PoolModeRetryCount: accountPoolModeRetryCount(account),
			AccountPlan: remoteAccountPlan(account), CreatedAt: account.CreatedAt, LastUsedAt: account.LastUsedAt,
			RateMultiplier: cost, RateSource: func() string {
				if cost != nil {
					return "upstream_probe"
				}
				return ""
			}(), RateObservedAt: observed, LatencySamplesJSON: latencyJSON, SyncedAt: now,
		})
		for _, groupID := range account.GroupIDs {
			accountLinks = append(accountLinks, storage.RelayAccountSnapshotLink{AccountExternalID: account.ID, GroupExternalID: groupID})
		}
	}
	// Preserve confirmed finance inputs before replacing the disposable mirror;
	// an upstream deletion may otherwise erase the only attribution evidence.
	if !sourceChanged {
		if err := s.observeStationFinancialBindings(ctx, station.ID); err != nil {
			return errors.New("保存账号历史财务关联失败，本地账号快照未替换")
		}
	}
	// Lock order: station gate -> publicPricingConfigMu -> publicPricingMu.
	// The configuration and its invalidation become one local commit relative
	// to pricing collectors, while all upstream requests stay outside this lock.
	s.publicPricingConfigMu.Lock()
	s.publicMonitorConfigMu.Lock()
	var financialSources []string
	if s.accountFinancialStore != nil {
		financialSources = []string{accountFinancialSourceKey(station.BaseURL)}
	}
	s.accountFinancialMu.Lock()
	err = s.stations.ReplaceSnapshot(station.ID, localGroups, localChannels, links, localAccounts, accountLinks, station.NewAccountModelTypeMatchMode, station.NewAccountModelTypeMatchPattern, now, financialSources...)
	s.accountFinancialMu.Unlock()
	if err != nil {
		s.publicMonitorConfigMu.Unlock()
		s.publicPricingConfigMu.Unlock()
		_ = s.stations.SetSyncError(station.ID, err.Error())
		return err
	}
	monitorGroups := make([]storage.RelayGroup, 0, len(localGroups))
	for _, group := range localGroups {
		if group.MonitorEnabled {
			monitorGroups = append(monitorGroups, group)
		}
	}
	monitorInputs := publicMonitorInputs{station: *station, groups: monitorGroups, scope: publicMonitorScope(*station, monitorGroups)}
	s.publicMonitorMu.Lock()
	s.observePublicMonitorInputsLocked(monitorInputs)
	s.publicMonitorMu.Unlock()
	s.publicMonitorConfigMu.Unlock()
	s.invalidatePublicPricingAfterSync(ctx, station.ID, groups, accounts)
	s.publicPricingConfigMu.Unlock()
	if err := s.ReconcileManualChannelLinks(); err != nil {
		_ = s.stations.SetSyncError(station.ID, err.Error())
		return fmt.Errorf("同步手动渠道账号关联失败: %w", err)
	}
	if err := s.observeStationFinancialBindingsConfirmed(ctx, station.ID, true); err != nil {
		return errors.New("账号同步完成，但更新历史财务关联失败")
	}
	s.queueSnapshotWork(relaySnapshotInput{
		station: *station, apiKey: apiKey, accounts: accounts, groups: groups, identities: localAccounts,
		revision: s.stationSourceRevision(station.ID),
	})
	return nil
}

// SyncRates probes billing declarations and updates only the local account
// multiplier fields. Snapshot membership and latency data remain untouched.
func (s *Service) SyncRates(ctx context.Context, stationID uint) error {
	probeUnlock, err := s.lockStationProbe(ctx, stationID)
	if err != nil {
		return err
	}
	defer probeUnlock()
	input, err := s.captureRateWork(ctx, stationID)
	if err != nil {
		return err
	}
	// The independent probe gate orders billing POSTs with deletion and source
	// edits. Inventory reads can proceed while these network calls are running.
	accounts, err := s.fetchAccounts(ctx, input.station.BaseURL, input.apiKey)
	if err != nil {
		return err
	}
	if err := s.probeAPIKeyAccounts(ctx, input.station.BaseURL, input.apiKey, accounts); err != nil {
		return err
	}
	if len(accounts) > 0 {
		accounts, err = s.fetchAccounts(ctx, input.station.BaseURL, input.apiKey)
		if err != nil {
			return err
		}
	}
	return s.commitRateWork(ctx, input, accounts, true)
}

func channelPricing(channel remoteChannel) (string, string, string, int, int, error) {
	snapshot := channelPricingSnapshot{
		BillingModelSource: channel.BillingModelSource, ModelPricing: channel.ModelPricing,
		RestrictModels: channel.RestrictModels, ModelMapping: channel.ModelMapping,
		ApplyPricingToAccountStats: channel.ApplyPricingToAccountStats,
		AccountStatsPricingRules:   channel.AccountStatsPricingRules,
	}
	normalizePricing(&snapshot)
	body, err := json.Marshal(snapshot)
	if err != nil {
		return "", "", "", 0, 0, err
	}
	models := make(map[string]struct{})
	collect := func(pricing []remoteModelPricing) {
		for _, item := range pricing {
			for _, model := range item.Models {
				if name := strings.TrimSpace(model); name != "" {
					models[name] = struct{}{}
				}
			}
		}
	}
	collect(snapshot.ModelPricing)
	for _, rule := range snapshot.AccountStatsPricingRules {
		collect(rule.Pricing)
	}
	modelNames := make([]string, 0, len(models))
	for model := range models {
		modelNames = append(modelNames, model)
	}
	sort.Strings(modelNames)
	modelJSON, err := json.Marshal(modelNames)
	if err != nil {
		return "", "", "", 0, 0, err
	}
	sum := sha256.Sum256(body)
	return string(body), fmt.Sprintf("%x", sum), string(modelJSON), len(modelNames), len(snapshot.AccountStatsPricingRules), nil
}

func normalizePricing(snapshot *channelPricingSnapshot) {
	normalizeItems := func(items []remoteModelPricing) {
		for i := range items {
			sort.Strings(items[i].Models)
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].ID != items[j].ID {
				return items[i].ID < items[j].ID
			}
			return strings.Join(items[i].Models, "\x00") < strings.Join(items[j].Models, "\x00")
		})
	}
	normalizeItems(snapshot.ModelPricing)
	for i := range snapshot.AccountStatsPricingRules {
		sort.Slice(snapshot.AccountStatsPricingRules[i].GroupIDs, func(a, b int) bool {
			return snapshot.AccountStatsPricingRules[i].GroupIDs[a] < snapshot.AccountStatsPricingRules[i].GroupIDs[b]
		})
		sort.Slice(snapshot.AccountStatsPricingRules[i].AccountIDs, func(a, b int) bool {
			return snapshot.AccountStatsPricingRules[i].AccountIDs[a] < snapshot.AccountStatsPricingRules[i].AccountIDs[b]
		})
		normalizeItems(snapshot.AccountStatsPricingRules[i].Pricing)
	}
	sort.Slice(snapshot.AccountStatsPricingRules, func(i, j int) bool {
		return snapshot.AccountStatsPricingRules[i].ID < snapshot.AccountStatsPricingRules[j].ID
	})
}

// SyncAll 同步所有已配置的中转站，单站失败不影响后续站点。
func (s *Service) SyncAll(ctx context.Context) (int, int, error) {
	return s.syncAll(ctx, s.Sync)
}

func (s *Service) SyncAllRates(ctx context.Context) (int, int, error) {
	return s.syncAll(ctx, s.SyncRates)
}

func (s *Service) SyncAllSnapshots(ctx context.Context) (int, int, error) {
	return s.syncAll(ctx, s.SyncSnapshot)
}

func (s *Service) syncAll(ctx context.Context, syncStation func(context.Context, uint) error) (int, int, error) {
	stations, err := s.stations.List()
	if err != nil {
		return 0, 0, err
	}
	synced, failed := 0, 0
	for _, station := range stations {
		if err := syncStation(ctx, station.ID); err != nil {
			failed++
			continue
		}
		synced++
	}
	return synced, failed, nil
}

// ProbeAccount refreshes one API Key account's declared upstream cost without
// running the station-wide probe. Account groups and latency history are left
// untouched because the operation only targets the billing declaration.
func (s *Service) ProbeAccount(ctx context.Context, stationID uint, accountExternalID int64) error {
	probeUnlock, err := s.lockStationProbe(ctx, stationID)
	if err != nil {
		return err
	}
	defer probeUnlock()
	input, err := s.captureRateWork(ctx, stationID)
	if err != nil {
		return err
	}
	var account *storage.RelayAccount
	for i := range input.identities {
		if input.identities[i].ExternalID == accountExternalID {
			account = &input.identities[i]
			break
		}
	}
	if account == nil {
		return errors.New("中转站账号不存在或快照已过期")
	}
	if !strings.EqualFold(strings.TrimSpace(account.Type), "apikey") {
		return errors.New("只有 API Key 类型账号支持上游倍率探测")
	}
	input.identities = []storage.RelayAccount{*account}
	if err := s.probeAPIKeyAccounts(ctx, input.station.BaseURL, input.apiKey, []remoteAccount{{ID: accountExternalID, Type: "apikey"}}); err != nil {
		return err
	}
	remote, err := s.fetchAccount(ctx, input.station.BaseURL, input.apiKey, accountExternalID)
	if err != nil {
		return err
	}
	if cost, _ := upstreamProbeCost(remote.Extra); cost == nil {
		return errors.New("本次未探测到有效成本，已保留上一次成功结果")
	}
	// Only rate columns are committed; concurrent inventory/runtime changes
	// cannot be overwritten by the pre-probe account response.
	return s.commitRateWork(ctx, input, []remoteAccount{*remote}, false)
}

func (s *Service) fetchGroups(ctx context.Context, baseURL, apiKey string) ([]remoteGroup, error) {
	var groups []remoteGroup
	if err := s.getRetry(ctx, baseURL+"/api/v1/admin/groups/all?include_inactive=true", apiKey, &groups); err != nil {
		return nil, fmt.Errorf("读取中转站分组失败: %w", err)
	}
	return groups, nil
}

func (s *Service) fetchChannels(ctx context.Context, baseURL, apiKey string) ([]remoteChannel, error) {
	channels := make([]remoteChannel, 0)
	for page := 1; ; page++ {
		var data remotePage
		endpoint := fmt.Sprintf("%s/api/v1/admin/channels?page=%d&page_size=100", baseURL, page)
		if err := s.getRetry(ctx, endpoint, apiKey, &data); err != nil {
			return nil, fmt.Errorf("读取中转站渠道失败: %w", err)
		}
		channels = append(channels, data.Items...)
		if data.Pages <= page || len(data.Items) == 0 {
			break
		}
		if page >= 1000 {
			return nil, errors.New("中转站渠道分页异常")
		}
	}
	return channels, nil
}

func (s *Service) fetchAccounts(ctx context.Context, baseURL, apiKey string) ([]remoteAccount, error) {
	accounts := make([]remoteAccount, 0)
	for page := 1; ; page++ {
		var data remoteAccountPage
		endpoint := fmt.Sprintf("%s/api/v1/admin/accounts?page=%d&page_size=100", baseURL, page)
		if err := s.getRetry(ctx, endpoint, apiKey, &data); err != nil {
			return nil, fmt.Errorf("读取中转站账号失败: %w", err)
		}
		accounts = append(accounts, data.Items...)
		if data.Pages <= page || len(data.Items) == 0 {
			break
		}
		if page >= 1000 {
			return nil, errors.New("中转站账号分页异常")
		}
	}
	return accounts, nil
}

func (s *Service) fetchAccount(ctx context.Context, baseURL, apiKey string, accountID int64) (*remoteAccount, error) {
	if accountID <= 0 {
		return nil, errors.New("远端账号不存在或已被删除")
	}
	var account remoteAccount
	endpoint := fmt.Sprintf("%s/api/v1/admin/accounts/%d", strings.TrimRight(baseURL, "/"), accountID)
	if err := s.getRetry(ctx, endpoint, apiKey, &account); err != nil {
		return nil, fmt.Errorf("读取中转站账号失败: %w", err)
	}
	if account.ID != accountID {
		return nil, errors.New("中转站账号响应与请求不匹配")
	}
	return &account, nil
}

func (s *Service) probeAPIKeyAccounts(ctx context.Context, baseURL, apiKey string, accounts []remoteAccount) error {
	ids := make([]int64, 0, len(accounts))
	for _, account := range accounts {
		if strings.EqualFold(strings.TrimSpace(account.Type), "apikey") && account.ID > 0 {
			ids = append(ids, account.ID)
		}
	}
	for start := 0; start < len(ids); start += 20 {
		end := start + 20
		if end > len(ids) {
			end = len(ids)
		}
		var result struct {
			Results []json.RawMessage `json:"results"`
		}
		endpoint := baseURL + "/api/v1/admin/accounts/upstream-billing-probe/batch"
		if err := s.post(ctx, endpoint, apiKey, map[string]any{"account_ids": ids[start:end]}, &result); err != nil {
			return fmt.Errorf("实时探测中转站账号倍率失败: %w", err)
		}
	}
	return nil
}

// fetchAccountLatencies reads a bounded usage window for each API Key account.
// Usage is optional telemetry: one account failing or an older Sub2API build
// lacking the endpoint must not make an otherwise valid station sync fail.
func (s *Service) fetchAccountLatencies(ctx context.Context, baseURL, apiKey string, accounts []remoteAccount, groups []remoteGroup, identityScope ...string) map[int64]string {
	if ctx.Err() != nil {
		return nil
	}
	eligible := false
	for _, account := range accounts {
		if strings.EqualFold(strings.TrimSpace(account.Type), "apikey") && strings.EqualFold(strings.TrimSpace(account.Status), "active") && account.Schedulable && account.ID > 0 {
			eligible = true
			break
		}
	}
	if !eligible {
		return nil
	}
	// Neither another credential nor a deleted/recreated account may reuse an
	// old optional sample. The worker supplies stable local account identities.
	type accountScope struct {
		ID                              int64
		BaseURL, Type, Platform, Status string
		Schedulable                     bool
	}
	targets := make([]accountScope, 0, len(accounts))
	for _, account := range accounts {
		targets = append(targets, accountScope{account.ID, account.Credentials.BaseURL, account.Type, account.Platform, account.Status, account.Schedulable})
	}
	scope, _ := json.Marshal(struct {
		Source     string
		Identities []string
		Accounts   []accountScope
		Groups     []remoteGroup
	}{monitorSourceKey(baseURL, apiKey), identityScope, targets, groups})
	sum := sha256.Sum256(scope)
	cacheKey := hex.EncodeToString(sum[:])
	now := time.Now()
	s.latencyMu.Lock()
	if cached, ok := s.latencyCache[cacheKey]; ok && cached.ExpiresAt.After(now) {
		s.latencyMu.Unlock()
		return nil // A skipped attempt must not manufacture a new sample time.
	}
	if s.latencyCache == nil {
		s.latencyCache = make(map[string]latencyCacheEntry)
	}
	for key, cached := range s.latencyCache {
		if !cached.ExpiresAt.After(now) {
			delete(s.latencyCache, key)
		}
	}
	if len(s.latencyCache) >= monitorWindowCacheEntries {
		oldestKey := ""
		var oldest time.Time
		for key, cached := range s.latencyCache {
			if oldestKey == "" || cached.ExpiresAt.Before(oldest) {
				oldestKey, oldest = key, cached.ExpiresAt
			}
		}
		delete(s.latencyCache, oldestKey)
	}
	// Register before I/O, including failures, to coalesce concurrent attempts.
	s.latencyCache[cacheKey] = latencyCacheEntry{ExpiresAt: now.Add(latencyCacheTTL)}
	s.latencyMu.Unlock()

	userEmails := make(map[int64]string)
	if users, err := s.fetchUsers(ctx, baseURL, apiKey, ""); err == nil {
		for _, user := range users {
			userEmails[user.ID] = strings.TrimSpace(user.Email)
		}
	}
	groupByID := make(map[int64]remoteGroup, len(groups))
	for _, group := range groups {
		groupByID[group.ID] = group
	}
	type job struct {
		id       int64
		platform string
	}
	jobs := make(chan job)
	results := make(chan struct {
		id   int64
		json string
	})
	workers := 8
	if len(accounts) < workers {
		workers = len(accounts)
	}
	if workers == 0 {
		return map[int64]string{}
	}
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				var page remoteUsagePage
				endpoint := fmt.Sprintf("%s/api/v1/admin/usage?page=1&page_size=%d&account_id=%d", baseURL, latencySampleLimit, item.id)
				if err := s.get(ctx, endpoint, apiKey, &page); err != nil {
					continue
				}
				samples := make([]storage.RelayLatencySample, 0, len(page.Items))
				for _, usage := range page.Items {
					created, err := time.Parse(time.RFC3339Nano, usage.CreatedAt)
					if err != nil {
						continue
					}
					userEmail := strings.TrimSpace(usage.UserEmail)
					if userEmail == "" {
						userEmail = userEmails[usage.UserID]
					}
					groupName := strings.TrimSpace(usage.GroupName)
					var groupMultiplier *float64
					if group, ok := groupByID[usage.GroupID]; ok {
						if groupName == "" {
							groupName = strings.TrimSpace(group.Name)
						}
						value := group.RateMultiplier
						groupMultiplier = &value
					}
					samples = append(samples, storage.RelayLatencySample{
						FirstTokenMS: usage.FirstTokenMS, DurationMS: usage.DurationMS,
						CreatedAt: created.UTC(), Model: usage.Model, Platform: item.platform, RequestType: string(usage.RequestType),
						UserEmail:   userEmail,
						InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens,
						CacheReadTokens: usage.CacheReadTokens, CacheCreationTokens: usage.CacheCreationTokens,
						CacheCreation5mTokens: usage.CacheCreation5mTokens, CacheCreation1hTokens: usage.CacheCreation1hTokens,
						GroupID: usage.GroupID, GroupName: groupName, GroupMultiplier: groupMultiplier,
					})
				}
				if len(samples) == 0 {
					continue
				}
				encoded, err := json.Marshal(samples)
				if err == nil {
					results <- struct {
						id   int64
						json string
					}{id: item.id, json: string(encoded)}
				}
			}
		}()
	}
	go func() {
		for _, account := range accounts {
			if strings.EqualFold(strings.TrimSpace(account.Type), "apikey") &&
				strings.EqualFold(strings.TrimSpace(account.Status), "active") && account.Schedulable && account.ID > 0 {
				select {
				case jobs <- job{id: account.ID, platform: account.Platform}:
				case <-ctx.Done():
					close(jobs)
					wg.Wait()
					close(results)
					return
				}
			}
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()
	snapshots := make(map[int64]string)
	for result := range results {
		snapshots[result.id] = result.json
	}
	return snapshots
}

// accountTrafficWindow 是缓存命中率与成功率的统计窗口（近 1 小时）。
const accountTrafficWindow = time.Hour

// accountTrafficRates 由近 1 小时的用量统计与失败数计算两个指标。
// 对应项没有可用数据时返回 nil，前端据此显示占位而不是 0%。
//   - 缓存命中率 = 缓存读 /（输入 + 缓存读 + 缓存写）
//   - 成功率     = 成功 /（成功 + 失败）
func accountTrafficRates(stats remoteUsageStats, failures int64) (cacheHitRate, successRate *float64) {
	promptTokens := stats.TotalInputTokens + stats.TotalCacheReadTokens + stats.TotalCacheCreationTokens
	if promptTokens > 0 {
		value := float64(stats.TotalCacheReadTokens) / float64(promptTokens)
		cacheHitRate = &value
	}
	if total := stats.TotalRequests + failures; total > 0 {
		value := float64(stats.TotalRequests) / float64(total)
		successRate = &value
	}
	return cacheHitRate, successRate
}

// requestErrorCountEndpoint 构造按账号与时间窗口统计失败数的地址。
func requestErrorCountEndpoint(baseURL string, accountID int64, since, until time.Time) string {
	query := url.Values{}
	query.Set("page", "1")
	// 只需要 total，取最小页避免搬运明细。
	query.Set("page_size", "1")
	query.Set("account_id", strconv.FormatInt(accountID, 10))
	query.Set("start_time", since.Format(time.RFC3339))
	query.Set("end_time", until.Format(time.RFC3339))
	return strings.TrimRight(baseURL, "/") + "/api/v1/admin/ops/request-errors?" + query.Encode()
}

// fetchAccountTrafficMetrics 为每个 API Key 账号读取近 1 小时的缓存命中率与成功率。
// 每账号两次调用：usage/stats 取成功数与缓存 token，request-errors 取失败数。
// 指标属于可选遥测：单个账号失败只跳过该账号，不影响整体同步。
func (s *Service) fetchAccountTrafficMetrics(ctx context.Context, baseURL, apiKey string, accounts []remoteAccount) []storage.AccountTrafficMetrics {
	targets := make([]remoteAccount, 0, len(accounts))
	for _, account := range accounts {
		if strings.EqualFold(strings.TrimSpace(account.Type), "apikey") &&
			strings.EqualFold(strings.TrimSpace(account.Status), "active") && account.Schedulable && account.ID > 0 {
			targets = append(targets, account)
		}
	}
	if len(targets) == 0 || !s.beginAccountTrafficRead(ctx, baseURL, apiKey) {
		return nil
	}
	until := time.Now().UTC()
	since := until.Add(-accountTrafficWindow)

	workers := 6
	if len(targets) < workers {
		workers = len(targets)
	}
	jobs := make(chan remoteAccount)
	results := make(chan storage.AccountTrafficMetrics)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for account := range jobs {
				var stats remoteUsageStats
				accountID := account.ID
				if err := s.get(ctx, usageStatsURL(baseURL, &accountID, since, until), apiKey, &stats); err != nil {
					// 取不到用量就无法判定该账号本窗口的表现，保留上一次的值。
					continue
				}
				// 失败数取不到时不臆测为 0，否则成功率会被高估。
				var page remoteRequestErrorPage
				errorsOK := s.get(ctx, requestErrorCountEndpoint(baseURL, account.ID, since, until), apiKey, &page) == nil
				cacheHitRate, successRate := accountTrafficRates(stats, page.Total)
				if !errorsOK {
					successRate = nil
				}
				// 即使两项都为空也要写入：让“近 1 小时无数据”如实清空，而不是留着过期值。
				select {
				case results <- storage.AccountTrafficMetrics{AccountExternalID: account.ID, ObservedAt: until, CacheHitRate: cacheHitRate, SuccessRate: successRate}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, account := range targets {
			select {
			case jobs <- account:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(results)
	}()
	metrics := make([]storage.AccountTrafficMetrics, 0, len(targets))
	for item := range results {
		metrics = append(metrics, item)
	}
	return metrics
}

type remoteHTTPStatusError int

func (e remoteHTTPStatusError) Error() string {
	return fmt.Sprintf("HTTP %d", int(e))
}

func (s *Service) get(ctx context.Context, endpoint, apiKey string, out any) error {
	release, err := s.acquireAdminRead(ctx, endpoint, apiKey)
	if err != nil {
		return err
	}
	defer release()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-api-key", apiKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		s.recordAdminReadRateLimit(endpoint, apiKey, resp.Header.Get("Retry-After"), "metadata")
		return &UpstreamRateLimitError{RetryAfter: max(time.Second, s.monitorSourceCooldownRemaining(endpoint, apiKey))}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return remoteHTTPStatusError(resp.StatusCode)
	}
	var envelope remoteEnvelope
	if err := decodeRemoteEnvelope(resp.Body, &envelope); err != nil {
		return err
	}
	if envelope.Code != 0 {
		return errors.New(envelope.Message)
	}
	return json.Unmarshal(envelope.Data, out)
}

// Only transport/server failures may retry once. Quota retries first observe
// the shared Retry-After cooldown and must fit the original caller deadline.
// Authentication, other client errors and malformed JSON never retry.
func (s *Service) getRetry(ctx context.Context, endpoint, apiKey string, out any) error {
	for attempt := 0; ; attempt++ {
		err := s.get(ctx, endpoint, apiKey, out)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt == 1 {
			return err
		}
		if monitorCollectionIssue(err) == "rate_limited" {
			if !s.waitMonitorSourceCooldown(ctx, endpoint, apiKey) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return err
			}
			continue
		}
		if !retryableMonitorError(err) {
			return err
		}
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func (s *Service) put(ctx context.Context, endpoint, apiKey string, body any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, strings.NewReader(string(payload)))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", apiKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var envelope remoteEnvelope
	if err := decodeRemoteEnvelope(resp.Body, &envelope); err != nil {
		return err
	}
	if envelope.Code != 0 {
		return errors.New(envelope.Message)
	}
	return nil
}

func (s *Service) deleteRemote(ctx context.Context, endpoint, apiKey string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-api-key", apiKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	var envelope remoteEnvelope
	if len(strings.TrimSpace(string(payload))) > 0 {
		_ = json.Unmarshal(payload, &envelope)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := strings.TrimSpace(envelope.Message)
		if message == "" {
			var body struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(payload, &body) == nil {
				message = strings.TrimSpace(body.Error)
			}
		}
		if message == "" {
			message = strings.TrimSpace(string(payload))
		}
		if message == "" {
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, message)
	}
	if envelope.Code != 0 {
		if strings.TrimSpace(envelope.Message) == "" {
			return fmt.Errorf("远端返回错误码 %d", envelope.Code)
		}
		return errors.New(strings.TrimSpace(envelope.Message))
	}
	return nil
}

func (s *Service) post(ctx context.Context, endpoint, apiKey string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(payload)))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", apiKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var envelope remoteEnvelope
	if err := decodeRemoteEnvelope(resp.Body, &envelope); err != nil {
		return err
	}
	if envelope.Code != 0 {
		return errors.New(envelope.Message)
	}
	if out == nil || len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return nil
	}
	return json.Unmarshal(envelope.Data, out)
}

func (s *Service) duplicateRemote(ctx context.Context, baseURL, apiKey string, accountID int64, idempotencyKey string) (*remoteAccount, error) {
	endpoint := fmt.Sprintf("%s/api/v1/admin/accounts/%d/duplicate", strings.TrimRight(baseURL, "/"), accountID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("Idempotency-Key", idempotencyKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var envelope remoteEnvelope
	if err := decodeRemoteEnvelope(resp.Body, &envelope); err != nil {
		return nil, err
	}
	if envelope.Code != 0 {
		return nil, errors.New(envelope.Message)
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return nil, errors.New("远端克隆账号响应缺少账号数据")
	}
	var account remoteAccount
	if err := json.Unmarshal(envelope.Data, &account); err != nil {
		return nil, err
	}
	if account.ID <= 0 {
		return nil, errors.New("远端克隆账号响应缺少有效账号 ID")
	}
	return &account, nil
}

func normalizeBaseURL(raw string) (string, error) {
	value := strings.TrimRight(strings.TrimSpace(raw), "/")
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", errors.New("中转站地址必须是完整的 http(s) URL")
	}
	if parsed.User != nil {
		return "", errors.New("中转站地址不能包含用户名或密码")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("中转站地址仅支持 http 或 https")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("中转站地址不能包含查询参数或片段")
	}
	return value, nil
}
