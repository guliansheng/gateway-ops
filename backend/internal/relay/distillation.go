package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// DistillationConfig controls a bounded, group-scoped observation. It is not a
// request admission policy: the relay service has no request proxy in this
// package, and scans never change users, accounts, limits, or upstream state.
type DistillationConfig struct {
	Groups []DistillationGroupConfig `json:"groups"`
}

type DistillationGroupConfig struct {
	GroupID         int64   `json:"group_id"`
	Enabled         bool    `json:"enabled"`
	MinRequests     int     `json:"min_requests"`
	MinOutputTokens int64   `json:"min_output_tokens"`
	WhitelistUserIDs []int64 `json:"whitelist_user_ids"`
}

type DistillationGroupOption struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type DistillationConfigView struct {
	Config              DistillationConfig       `json:"config"`
	Groups              []DistillationGroupOption `json:"groups"`
	EnforcementAvailable bool                     `json:"enforcement_available"`
}

type DistillationEvidenceView struct {
	Version         int                     `json:"version"`
	Windows         [2]storage.DistillationWindow `json:"windows"`
	MinRequests     int                     `json:"min_requests"`
	MinOutputTokens int64                   `json:"min_output_tokens"`
}

type DistillationObservationView struct {
	ID          uint                    `json:"id"`
	GroupID     int64                   `json:"group_id"`
	UserID      int64                   `json:"user_id"`
	WindowStart time.Time               `json:"window_start"`
	WindowEnd   time.Time               `json:"window_end"`
	Evidence    DistillationEvidenceView `json:"evidence"`
	ReviewStatus string                  `json:"review_status"`
	ReviewedAt  *time.Time               `json:"reviewed_at,omitempty"`
	CreatedAt   time.Time                `json:"created_at"`
}

type DistillationObservationsView struct {
	Items                []DistillationObservationView `json:"items"`
	HasMore              bool                          `json:"has_more"`
	EnforcementAvailable bool                          `json:"enforcement_available"`
}

type DistillationScanResult struct {
	Complete   bool      `json:"complete"`
	Issue      string    `json:"issue"`
	Recorded   int       `json:"recorded"`
	WindowStart time.Time `json:"window_start"`
	WindowEnd   time.Time `json:"window_end"`
	Reused     bool      `json:"reused,omitempty"`
}

const (
	maxDistillationGroups          = 16
	minDistillationRequests        = 120
	maxDistillationRequests        = 100_000
	minDistillationOutputTokens    = int64(240_000)
	maxDistillationOutputTokens    = int64(1_000_000_000)
	maxDistillationWhitelist       = 1000
	maxDistillationWhitelistUserID = int64(9007199254740991)
	distillationPageSize           = 500
	maxDistillationUsagePages      = 200
	maxDistillationUserPages       = 200
	maxDistillationCandidates      = 200
	distillationWindow              = 15 * time.Minute
	distillationSettleDelay         = 5 * time.Minute
)

func DefaultDistillationConfig() DistillationConfig {
	return DistillationConfig{Groups: []DistillationGroupConfig{}}
}

func (c DistillationConfig) Normalize() DistillationConfig {
	out := DistillationConfig{Groups: make([]DistillationGroupConfig, 0, len(c.Groups))}
	for _, group := range c.Groups {
		if group.MinRequests == 0 {
			group.MinRequests = minDistillationRequests
		}
		if group.MinOutputTokens == 0 {
			group.MinOutputTokens = minDistillationOutputTokens
		}
		ids := append([]int64(nil), group.WhitelistUserIDs...)
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		unique := ids[:0]
		for _, id := range ids {
			if len(unique) == 0 || unique[len(unique)-1] != id {
				unique = append(unique, id)
			}
		}
		if unique == nil {
			unique = []int64{}
		}
		group.WhitelistUserIDs = unique
		out.Groups = append(out.Groups, group)
	}
	if out.Groups == nil {
		out.Groups = []DistillationGroupConfig{}
	}
	return out
}

func (c DistillationConfig) Validate() error {
	if len(c.Groups) > maxDistillationGroups {
		return fmt.Errorf("蒸馏观察最多配置 %d 个分组", maxDistillationGroups)
	}
	seen := make(map[int64]struct{}, len(c.Groups))
	for _, group := range c.Groups {
		if group.GroupID <= 0 {
			return errors.New("蒸馏观察分组 ID 必须是正整数")
		}
		if _, ok := seen[group.GroupID]; ok {
			return fmt.Errorf("蒸馏观察分组 %d 重复配置", group.GroupID)
		}
		seen[group.GroupID] = struct{}{}
		if group.MinRequests < minDistillationRequests || group.MinRequests > maxDistillationRequests {
			return fmt.Errorf("蒸馏观察请求数阈值必须是 %d 到 %d", minDistillationRequests, maxDistillationRequests)
		}
		if group.MinOutputTokens < minDistillationOutputTokens || group.MinOutputTokens > maxDistillationOutputTokens {
			return fmt.Errorf("蒸馏观察输出 Token 阈值必须是 %d 到 %d", minDistillationOutputTokens, maxDistillationOutputTokens)
		}
		if len(group.WhitelistUserIDs) > maxDistillationWhitelist {
			return fmt.Errorf("每个蒸馏观察分组最多白名单 %d 个用户", maxDistillationWhitelist)
		}
		for _, id := range group.WhitelistUserIDs {
			if id <= 0 || id > maxDistillationWhitelistUserID {
				return fmt.Errorf("蒸馏观察白名单用户 ID 必须是 1 到 %d", maxDistillationWhitelistUserID)
			}
		}
	}
	return nil
}

func ParseDistillationConfig(raw string) DistillationConfig {
	config := DefaultDistillationConfig()
	if strings.TrimSpace(raw) == "" {
		return config
	}
	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		return DefaultDistillationConfig()
	}
	config = config.Normalize()
	if err := config.Validate(); err != nil {
		return DefaultDistillationConfig()
	}
	return config
}

func (s *Service) DistillationConfig(ctx context.Context, stationID uint) (DistillationConfigView, error) {
	station, err := s.stations.FindByIDContext(ctx, stationID)
	if err != nil {
		return DistillationConfigView{}, err
	}
	groups, err := s.stations.ListGroupsContext(ctx, stationID)
	if err != nil {
		return DistillationConfigView{}, err
	}
	options := make([]DistillationGroupOption, 0, len(groups))
	for _, group := range groups {
		options = append(options, DistillationGroupOption{ID: group.ExternalID, Name: group.Name})
	}
	return DistillationConfigView{
		Config:               ParseDistillationConfig(station.DistillationConfigJSON),
		Groups:               options,
		EnforcementAvailable: false,
	}, nil
}

func (s *Service) SaveDistillationConfig(ctx context.Context, stationID uint, config DistillationConfig) (DistillationConfigView, error) {
	config = config.Normalize()
	if err := config.Validate(); err != nil {
		return DistillationConfigView{}, err
	}
	station, err := s.stations.FindByIDContext(ctx, stationID)
	if err != nil {
		return DistillationConfigView{}, err
	}
	groups, err := s.stations.ListGroupsContext(ctx, stationID)
	if err != nil {
		return DistillationConfigView{}, err
	}
	known := make(map[int64]struct{}, len(groups))
	for _, group := range groups {
		known[group.ExternalID] = struct{}{}
	}
	for _, configured := range config.Groups {
		if _, ok := known[configured.GroupID]; !ok {
			return DistillationConfigView{}, fmt.Errorf("蒸馏观察分组 %d 不属于当前中转站，请先同步分组", configured.GroupID)
		}
	}
	body, err := json.Marshal(config)
	if err != nil {
		return DistillationConfigView{}, fmt.Errorf("编码蒸馏观察配置失败: %w", err)
	}
	if err := s.stations.SaveDistillationConfig(ctx, *station, string(body)); err != nil {
		return DistillationConfigView{}, err
	}
	return s.DistillationConfig(ctx, stationID)
}

func distillationSourceHash(station storage.RelayStation) string {
	// The hash scopes observations to the exact endpoint and encrypted credential
	// without exposing either value in the API or observation evidence.
	payload := fmt.Sprintf("%d\n%s\n%s", station.ID, strings.TrimRight(strings.TrimSpace(station.BaseURL), "/"), station.APIKeyCipher)
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

func (s *Service) DistillationObservations(ctx context.Context, stationID uint, groupID int64, limit int) (DistillationObservationsView, error) {
	station, err := s.stations.FindByIDContext(ctx, stationID)
	if err != nil {
		return DistillationObservationsView{}, err
	}
	items, more, err := s.stations.ListDistillationObservations(ctx, stationID, distillationSourceHash(*station), groupID, limit)
	if err != nil {
		return DistillationObservationsView{}, err
	}
	views := make([]DistillationObservationView, 0, len(items))
	for _, item := range items {
		var evidence DistillationEvidenceView
		if err := json.Unmarshal([]byte(item.EvidenceJSON), &evidence); err != nil || evidence.Version != 1 || len(evidence.Windows) != 2 {
			// Corrupt evidence is never guessed into a user-facing decision.
			continue
		}
		views = append(views, DistillationObservationView{
			ID: item.ID, GroupID: item.GroupID, UserID: item.UserID,
			WindowStart: item.WindowStart, WindowEnd: item.WindowEnd, Evidence: evidence,
			ReviewStatus: item.ReviewStatus, ReviewedAt: item.ReviewedAt, CreatedAt: item.CreatedAt,
		})
	}
	if views == nil {
		views = []DistillationObservationView{}
	}
	return DistillationObservationsView{Items: views, HasMore: more, EnforcementAvailable: false}, nil
}

func (s *Service) ReviewDistillationObservation(ctx context.Context, stationID uint, id uint, status string) (DistillationObservationView, error) {
	station, err := s.stations.FindByIDContext(ctx, stationID)
	if err != nil {
		return DistillationObservationView{}, err
	}
	item, err := s.stations.ReviewDistillationObservation(ctx, stationID, distillationSourceHash(*station), id, status)
	if err != nil {
		return DistillationObservationView{}, err
	}
	var evidence DistillationEvidenceView
	if err := json.Unmarshal([]byte(item.EvidenceJSON), &evidence); err != nil || evidence.Version != 1 || len(evidence.Windows) != 2 {
		return DistillationObservationView{}, errors.New("蒸馏观察证据已损坏，未返回复核结果")
	}
	return DistillationObservationView{
		ID: item.ID, GroupID: item.GroupID, UserID: item.UserID,
		WindowStart: item.WindowStart, WindowEnd: item.WindowEnd, Evidence: evidence,
		ReviewStatus: item.ReviewStatus, ReviewedAt: item.ReviewedAt, CreatedAt: item.CreatedAt,
	}, nil
}

type distillationUsageItem struct {
	UserID              *int64  `json:"user_id"`
	GroupID             *int64  `json:"group_id"`
	CreatedAt           *string `json:"created_at"`
	InputTokens         *int64  `json:"input_tokens"`
	OutputTokens        *int64  `json:"output_tokens"`
	CacheReadTokens     *int64  `json:"cache_read_tokens"`
	CacheCreationTokens *int64  `json:"cache_creation_tokens"`
}

type distillationUsagePage struct {
	Items    *[]distillationUsageItem `json:"items"`
	Total    *int                    `json:"total"`
	Page     *int                    `json:"page"`
	Pages    *int                    `json:"pages"`
	PageSize *int                    `json:"page_size"`
}

type distillationAggregateKey struct {
	GroupID int64
	UserID  int64
}

type distillationWindowAggregate struct {
	Start           time.Time
	End             time.Time
	Requests        int
	ActiveMinutes   map[int]struct{}
	InputTokens     int64
	OutputTokens    int64
	CacheReadTokens int64
}

type distillationAggregate struct {
	Windows [2]distillationWindowAggregate
}

func newDistillationAggregate(start time.Time) distillationAggregate {
	return distillationAggregate{Windows: [2]distillationWindowAggregate{
		{Start: start, End: start.Add(distillationWindow), ActiveMinutes: map[int]struct{}{}},
		{Start: start.Add(distillationWindow), End: start.Add(2 * distillationWindow), ActiveMinutes: map[int]struct{}{}},
	}}
}

func (a *distillationWindowAggregate) add(item distillationUsageItem, created time.Time) bool {
	if item.InputTokens == nil || item.OutputTokens == nil || item.CacheReadTokens == nil || item.CacheCreationTokens == nil ||
		*item.InputTokens < 0 || *item.OutputTokens < 0 || *item.CacheReadTokens < 0 || *item.CacheCreationTokens < 0 {
		return false
	}
	if a.Requests == math.MaxInt {
		return false
	}
	// Sub2API input_tokens excludes cache tokens; include both cache reads and
	// writes in total input. Cache writes are not evidence, but omitting them
	// would inflate the output/input ratio.
	if !addDistillationTokens(&a.InputTokens, *item.InputTokens) || !addDistillationTokens(&a.InputTokens, *item.CacheCreationTokens) ||
		!addDistillationTokens(&a.OutputTokens, *item.OutputTokens) || !addDistillationTokens(&a.CacheReadTokens, *item.CacheReadTokens) {
		return false
	}
	a.Requests++
	minute := int(created.Sub(a.Start) / time.Minute)
	a.ActiveMinutes[minute] = struct{}{}
	return true
}

func addDistillationTokens(dst *int64, value int64) bool {
	if value < 0 || *dst > math.MaxInt64-value {
		return false
	}
	*dst += value
	return true
}

func distillationWindowIndex(created, start, end time.Time) (int, bool) {
	if created.Before(start) || !created.Before(end) {
		return 0, false
	}
	if created.Before(start.Add(distillationWindow)) {
		return 0, true
	}
	return 1, true
}

type distillationUserPage struct {
	Items    *[]remoteUser `json:"items"`
	Total    *int          `json:"total"`
	Page     *int          `json:"page"`
	Pages    *int          `json:"pages"`
	PageSize *int          `json:"page_size"`
}

func (s *Service) fetchDistillationUserRoles(ctx context.Context, baseURL, apiKey string) (map[int64]string, bool, error) {
	roles := make(map[int64]string)
	seen := make(map[int64]struct{})
	for pageNumber := 1; pageNumber <= maxDistillationUserPages; pageNumber++ {
		query := url.Values{}
		query.Set("page", strconv.Itoa(pageNumber))
		query.Set("page_size", strconv.Itoa(distillationPageSize))
		query.Set("sort_by", "id")
		query.Set("sort_order", "asc")
		var page distillationUserPage
		endpoint := strings.TrimRight(baseURL, "/") + "/api/v1/admin/users?" + query.Encode()
		if err := s.get(ctx, endpoint, apiKey, &page); err != nil {
			return nil, false, err
		}
		if page.Items == nil {
			return roles, false, errors.New("蒸馏观察上游用户响应缺少 items")
		}
		if page.Page != nil && *page.Page > 0 && *page.Page != pageNumber {
			return roles, false, nil
		}
		if page.Pages != nil && (*page.Pages < 0 || (*page.Pages > 0 && page.Page != nil && *page.Page > *page.Pages)) {
			return roles, false, nil
		}
		if page.Total != nil && *page.Total < 0 {
			return roles, false, nil
		}
		if page.PageSize != nil && (*page.PageSize <= 0 || *page.PageSize > distillationPageSize) {
			return roles, false, nil
		}
		for _, user := range *page.Items {
			if user.ID <= 0 || strings.TrimSpace(user.Role) == "" {
				return roles, false, nil
			}
			if _, ok := seen[user.ID]; ok {
				return roles, false, nil
			}
			seen[user.ID] = struct{}{}
			roles[user.ID] = strings.TrimSpace(user.Role)
		}
		if len(*page.Items) == 0 {
			if page.Pages != nil && *page.Pages > 0 && pageNumber < *page.Pages {
				return roles, false, nil
			}
			return roles, true, nil
		}
		terminalByPages := page.Pages != nil && *page.Pages > 0 && pageNumber >= *page.Pages
		terminalByTotal := page.Total != nil && *page.Total >= 0 && len(seen) >= *page.Total
		if terminalByPages || terminalByTotal {
			if page.Total != nil && len(seen) != *page.Total {
				return roles, false, nil
			}
			return roles, true, nil
		}
	}
	return roles, false, nil
}

func (s *Service) fetchDistillationUsage(ctx context.Context, baseURL, apiKey string, start, end time.Time, groups map[int64]DistillationGroupConfig, roles map[int64]string) (map[distillationAggregateKey]distillationAggregate, bool, error) {
	aggregates := make(map[distillationAggregateKey]distillationAggregate)
	var previous time.Time
	for pageNumber := 1; pageNumber <= maxDistillationUsagePages; pageNumber++ {
		var page distillationUsagePage
		endpoint := fmt.Sprintf("%s/api/v1/admin/usage?page=%d&page_size=%d", strings.TrimRight(baseURL, "/"), pageNumber, distillationPageSize)
		if err := s.get(ctx, endpoint, apiKey, &page); err != nil {
			return nil, false, err
		}
		if page.Items == nil {
			return nil, false, errors.New("蒸馏观察上游用量响应缺少 items")
		}
		if page.Page != nil && *page.Page > 0 && *page.Page != pageNumber {
			return nil, false, nil
		}
		if page.Pages != nil && *page.Pages < 0 {
			return nil, false, nil
		}
		pageAllBeforeStart := len(*page.Items) > 0
		for _, item := range *page.Items {
			if item.CreatedAt == nil || strings.TrimSpace(*item.CreatedAt) == "" {
				return nil, false, errors.New("蒸馏观察上游用量缺少 created_at")
			}
			created, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*item.CreatedAt))
			if err != nil {
				return nil, false, errors.New("蒸馏观察上游用量时间格式无效")
			}
			if !previous.IsZero() && created.After(previous) {
				return nil, false, nil
			}
			previous = created
			if created.After(end) {
				pageAllBeforeStart = false
				continue
			}
			if created.Before(start) {
				continue
			}
			pageAllBeforeStart = false
			if item.UserID == nil || item.GroupID == nil || *item.UserID <= 0 || *item.GroupID <= 0 {
				return nil, false, errors.New("蒸馏观察上游用量缺少用户或分组")
			}
			groupConfig, wanted := groups[*item.GroupID]
			if !wanted || !groupConfig.Enabled {
				continue
			}
			role, known := roles[*item.UserID]
			if !known || isDistillationAdmin(role) || containsDistillationID(groupConfig.WhitelistUserIDs, *item.UserID) {
				continue
			}
			index, ok := distillationWindowIndex(created, start, end)
			if !ok {
				continue
			}
			key := distillationAggregateKey{GroupID: *item.GroupID, UserID: *item.UserID}
			aggregate, ok := aggregates[key]
			if !ok {
				aggregate = newDistillationAggregate(start)
			}
			if !aggregate.Windows[index].add(item, created) {
				return nil, false, errors.New("蒸馏观察上游 Token 数值无效")
			}
			aggregates[key] = aggregate
		}
		if len(*page.Items) == 0 || pageAllBeforeStart || (page.Pages != nil && *page.Pages > 0 && pageNumber >= *page.Pages) {
			return aggregates, true, nil
		}
	}
	return nil, false, nil
}

func isDistillationAdmin(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "admin", "administrator", "superadmin", "super_admin", "root":
		return true
	default:
		return false
	}
}

func containsDistillationID(ids []int64, wanted int64) bool {
	index := sort.Search(len(ids), func(index int) bool { return ids[index] >= wanted })
	return index < len(ids) && ids[index] == wanted
}

func distillationWindowView(aggregate distillationWindowAggregate) storage.DistillationWindow {
	return storage.DistillationWindow{
		Start: aggregate.Start, End: aggregate.End, Requests: aggregate.Requests,
		ActiveMinutes: len(aggregate.ActiveMinutes), InputTokens: aggregate.InputTokens,
		OutputTokens: aggregate.OutputTokens, CacheReadTokens: aggregate.CacheReadTokens,
	}
}

func qualifiesDistillation(aggregate distillationAggregate, config DistillationGroupConfig) bool {
	for _, window := range aggregate.Windows {
		if window.Requests < config.MinRequests || len(window.ActiveMinutes) < 12 || window.OutputTokens < config.MinOutputTokens {
			return false
		}
		if window.InputTokens > math.MaxInt64-window.CacheReadTokens {
			return false
		}
		denominator := window.InputTokens + window.CacheReadTokens
		if denominator <= 0 {
			return false
		}
		// output >= 4 * denominator, written this way to avoid int64 overflow.
		if denominator > window.OutputTokens/4 {
			return false
		}
		// cache_read / denominator <= 10%; integer arithmetic keeps the boundary exact.
		if window.CacheReadTokens > denominator/10 {
			return false
		}
	}
	return true
}

func (s *Service) ScanDistillation(ctx context.Context, stationID uint) (DistillationScanResult, error) {
	now := time.Now().UTC().Add(-distillationSettleDelay)
	windowEnd := now.Truncate(distillationWindow)
	windowStart := windowEnd.Add(-2 * distillationWindow)
	result := DistillationScanResult{Complete: false, Issue: "none", WindowStart: windowStart, WindowEnd: windowEnd}
	station, err := s.stations.FindByIDContext(ctx, stationID)
	if err != nil {
		return result, err
	}
	config := ParseDistillationConfig(station.DistillationConfigJSON)
	enabled := make(map[int64]DistillationGroupConfig)
	for _, group := range config.Groups {
		if group.Enabled {
			enabled[group.GroupID] = group
		}
	}
	if len(enabled) == 0 {
		result.Complete = true
		result.Issue = "disabled"
		return result, nil
	}
	if strings.TrimSpace(station.APIKeyCipher) == "" || s.cipher == nil {
		result.Issue = "upstream_unavailable"
		return result, errors.New("中转站管理员 API 密钥未配置")
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil || strings.TrimSpace(apiKey) == "" {
		result.Issue = "upstream_unavailable"
		if err != nil {
			return result, fmt.Errorf("解密中转站管理员 API 密钥失败: %w", err)
		}
		return result, errors.New("中转站管理员 API 密钥为空")
	}
	roles, rolesComplete, err := s.fetchDistillationUserRoles(ctx, station.BaseURL, apiKey)
	if err != nil || !rolesComplete {
		result.Issue = "incomplete"
		if err != nil {
			return result, err
		}
		return result, nil
	}
	aggregates, complete, err := s.fetchDistillationUsage(ctx, station.BaseURL, apiKey, windowStart, windowEnd, enabled, roles)
	if err != nil {
		result.Issue = "upstream_unavailable"
		return result, err
	}
	if !complete {
		result.Issue = "incomplete"
		return result, nil
	}
	currentSourceHash := distillationSourceHash(*station)
	records := make([]storage.RelayDistillationObservation, 0)
	keys := make([]distillationAggregateKey, 0, len(aggregates))
	for key := range aggregates {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].GroupID != keys[j].GroupID {
			return keys[i].GroupID < keys[j].GroupID
		}
		return keys[i].UserID < keys[j].UserID
	})
	for _, key := range keys {
		groupConfig := enabled[key.GroupID]
		aggregate := aggregates[key]
		if !qualifiesDistillation(aggregate, groupConfig) {
			continue
		}
		evidence := storage.DistillationEvidence{Version: 1, MinRequests: groupConfig.MinRequests, MinOutputTokens: groupConfig.MinOutputTokens}
		evidence.Windows = [2]storage.DistillationWindow{distillationWindowView(aggregate.Windows[0]), distillationWindowView(aggregate.Windows[1])}
		evidenceJSON, marshalErr := json.Marshal(evidence)
		if marshalErr != nil {
			return result, marshalErr
		}
		records = append(records, storage.RelayDistillationObservation{
			RelayStationID: station.ID, SourceHash: currentSourceHash, GroupID: key.GroupID, UserID: key.UserID,
			WindowStart: windowStart, WindowEnd: windowEnd, EvidenceJSON: string(evidenceJSON), ReviewStatus: "pending",
		})
		if len(records) >= maxDistillationCandidates {
			break
		}
	}
	if len(records) > 0 {
		count, publishErr := s.stations.PublishDistillationObservations(ctx, *station, records)
		if publishErr != nil {
			if errors.Is(publishErr, storage.ErrDistillationChanged) {
				result.Issue = "configuration_changed"
			}
			return result, publishErr
		}
		result.Recorded = count
		result.Reused = count == 0
	}
	result.Complete = true
	return result, nil
}

func (s *Service) ObserveDistillationAll(ctx context.Context) (int, error) {
	stations, err := s.stations.List()
	if err != nil {
		return 0, err
	}
	processed := 0
	var firstErr error
	for _, station := range stations {
		if ctx.Err() != nil {
			return processed, ctx.Err()
		}
		config := ParseDistillationConfig(station.DistillationConfigJSON)
		enabled := false
		for _, group := range config.Groups {
			if group.Enabled {
				enabled = true
				break
			}
		}
		if !enabled {
			continue
		}
		if _, scanErr := s.ScanDistillation(ctx, station.ID); scanErr != nil && firstErr == nil {
			firstErr = scanErr
		}
		processed++
	}
	return processed, firstErr
}
