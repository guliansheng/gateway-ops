package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

const (
	userRiskMaxWeight               = 100
	userRiskMaxLookbackMinutes      = 60
	userRiskMaxConcurrencyWindow    = 300
	userRiskMaxThreshold            = 100
	userRiskMaxConcurrentMinimum    = 20
	userRiskMaxAutoDisableWhitelist = 1000
	userRiskMaxWhitelistUserID      = int64(9007199254740991) // JavaScript Number.MAX_SAFE_INTEGER
	userRiskDefaultLookbackMinutes  = 15
	userRiskCacheTTL                = 30 * time.Second
)

type userRiskCacheEntry struct {
	ExpiresAt time.Time
	Signals   userRiskSignals
	Complete  bool
}

// UserRiskConfig is the explainable scoring policy for one relay station.
type UserRiskConfig struct {
	Enabled                  bool `json:"enabled"`
	LookbackMinutes          int  `json:"lookback_minutes"`
	ConcurrencyWindowSeconds int  `json:"concurrency_window_seconds"`

	RegistrationIPWeight            int `json:"registration_ip_weight"`
	RegistrationIPIncrementWeight   int `json:"registration_ip_increment_weight"`
	SameIPConcurrentWeight          int `json:"same_ip_concurrent_weight"`
	SameIPConcurrentIncrementWeight int `json:"same_ip_concurrent_increment_weight"`
	SameUserMultiIPWeight           int `json:"same_user_multi_ip_weight"`
	SameUserMultiIPIncrementWeight  int `json:"same_user_multi_ip_increment_weight"`
	SuspiciousEmailWeight           int `json:"suspicious_email_weight"`
	NewAccountNoUsageWeight         int `json:"new_account_no_usage_weight"`

	RegistrationIPMinAccounts int `json:"registration_ip_min_accounts"`
	SameIPConcurrentMinUsers  int `json:"same_ip_concurrent_min_users"`
	SameUserMultiIPMinIPs     int `json:"same_user_multi_ip_min_ips"`

	AutoDisableEnabled          bool    `json:"auto_disable_enabled"`
	AutoDisableThreshold        int     `json:"auto_disable_threshold"`
	AutoDisableWhitelistUserIDs []int64 `json:"auto_disable_whitelist_user_ids"`
}

// Defaults keep automatic disabling off. Quantity-based signals gain points
// once the count exceeds their configured hit threshold.
func DefaultUserRiskConfig() UserRiskConfig {
	return UserRiskConfig{
		Enabled:                         true,
		LookbackMinutes:                 userRiskDefaultLookbackMinutes,
		ConcurrencyWindowSeconds:        60,
		RegistrationIPWeight:            25,
		RegistrationIPIncrementWeight:   2,
		SameIPConcurrentWeight:          35,
		SameIPConcurrentIncrementWeight: 5,
		SameUserMultiIPWeight:           30,
		SameUserMultiIPIncrementWeight:  10,
		SuspiciousEmailWeight:           10,
		NewAccountNoUsageWeight:         0,
		RegistrationIPMinAccounts:       2,
		SameIPConcurrentMinUsers:        2,
		SameUserMultiIPMinIPs:           2,
		AutoDisableEnabled:              false,
		AutoDisableThreshold:            80,
		AutoDisableWhitelistUserIDs:     []int64{},
	}
}

// ParseUserRiskConfig starts with defaults so persisted configs from before the
// incremental-weight fields existed transparently gain those default steps.
func ParseUserRiskConfig(raw string) UserRiskConfig {
	config := DefaultUserRiskConfig()
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &config); err != nil {
			// A malformed persisted policy must not partially enable automatic
			// disabling with an empty or incomplete whitelist.
			return DefaultUserRiskConfig()
		}
	}
	config = config.Normalize()
	if err := config.Validate(); err != nil {
		// Never truncate protected IDs to make a damaged policy executable.
		config.AutoDisableEnabled = false
	}
	return config
}

func (c UserRiskConfig) Normalize() UserRiskConfig {
	defaults := DefaultUserRiskConfig()
	if c.LookbackMinutes <= 0 {
		c.LookbackMinutes = defaults.LookbackMinutes
	}
	if c.ConcurrencyWindowSeconds <= 0 {
		c.ConcurrencyWindowSeconds = defaults.ConcurrencyWindowSeconds
	}
	if c.RegistrationIPMinAccounts <= 0 {
		c.RegistrationIPMinAccounts = defaults.RegistrationIPMinAccounts
	}
	if c.SameIPConcurrentMinUsers <= 0 {
		c.SameIPConcurrentMinUsers = defaults.SameIPConcurrentMinUsers
	}
	if c.SameUserMultiIPMinIPs <= 0 {
		c.SameUserMultiIPMinIPs = defaults.SameUserMultiIPMinIPs
	}
	if c.AutoDisableThreshold <= 0 {
		c.AutoDisableThreshold = defaults.AutoDisableThreshold
	}
	c.AutoDisableWhitelistUserIDs = normalizeAutoDisableWhitelistUserIDs(c.AutoDisableWhitelistUserIDs)
	return c
}

// normalizeAutoDisableWhitelistUserIDs makes saved configurations deterministic
// without silently turning invalid input into a successful save.
func normalizeAutoDisableWhitelistUserIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return []int64{}
	}
	result := append([]int64(nil), ids...)
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	unique := result[:0]
	for _, id := range result {
		if len(unique) == 0 || unique[len(unique)-1] != id {
			unique = append(unique, id)
		}
	}
	return unique
}

func (c UserRiskConfig) Validate() error {
	if c.LookbackMinutes < 1 || c.LookbackMinutes > userRiskMaxLookbackMinutes {
		return fmt.Errorf("风险观察窗口必须是 1 到 %d 分钟", userRiskMaxLookbackMinutes)
	}
	if c.ConcurrencyWindowSeconds < 5 || c.ConcurrencyWindowSeconds > userRiskMaxConcurrencyWindow {
		return fmt.Errorf("并发重叠窗口必须是 5 到 %d 秒", userRiskMaxConcurrencyWindow)
	}
	for name, value := range map[string]int{
		"同 IP 注册基础权重":     c.RegistrationIPWeight,
		"同 IP 注册递增步长":     c.RegistrationIPIncrementWeight,
		"同 IP 不同账号并发基础权重": c.SameIPConcurrentWeight,
		"同 IP 不同账号并发递增步长": c.SameIPConcurrentIncrementWeight,
		"同账号多 IP 基础权重":    c.SameUserMultiIPWeight,
		"同账号多 IP 递增步长":    c.SameUserMultiIPIncrementWeight,
		"机器邮箱权重":          c.SuspiciousEmailWeight,
		"新账号无请求权重":        c.NewAccountNoUsageWeight,
	} {
		if value < 0 || value > userRiskMaxWeight {
			return fmt.Errorf("%s必须是 0 到 %d", name, userRiskMaxWeight)
		}
	}
	if c.RegistrationIPMinAccounts < 2 || c.RegistrationIPMinAccounts > userRiskMaxConcurrentMinimum {
		return fmt.Errorf("同 IP 注册账号数阈值必须是 2 到 %d", userRiskMaxConcurrentMinimum)
	}
	if c.SameIPConcurrentMinUsers < 2 || c.SameIPConcurrentMinUsers > userRiskMaxConcurrentMinimum {
		return fmt.Errorf("同 IP 不同账号并发数阈值必须是 2 到 %d", userRiskMaxConcurrentMinimum)
	}
	if c.SameUserMultiIPMinIPs < 2 || c.SameUserMultiIPMinIPs > userRiskMaxConcurrentMinimum {
		return fmt.Errorf("同账号并发 IP 数阈值必须是 2 到 %d", userRiskMaxConcurrentMinimum)
	}
	if c.AutoDisableThreshold < 1 || c.AutoDisableThreshold > userRiskMaxThreshold {
		return fmt.Errorf("自动禁用风险阈值必须是 1 到 %d", userRiskMaxThreshold)
	}
	if len(c.AutoDisableWhitelistUserIDs) > userRiskMaxAutoDisableWhitelist {
		return fmt.Errorf("自动禁用用户白名单不能超过 %d 个用户", userRiskMaxAutoDisableWhitelist)
	}
	for _, id := range c.AutoDisableWhitelistUserIDs {
		if id < 1 || id > userRiskMaxWhitelistUserID {
			return fmt.Errorf("自动禁用用户白名单 ID 必须是 1 到 %d 的整数", userRiskMaxWhitelistUserID)
		}
	}
	return nil
}

func (s *Service) SaveUserRiskConfig(stationID uint, config UserRiskConfig) (UserRiskConfig, error) {
	preserveWhitelist := config.AutoDisableWhitelistUserIDs == nil
	var expectedRaw string
	config = config.Normalize()
	if err := config.Validate(); err != nil {
		return UserRiskConfig{}, err
	}
	if preserveWhitelist {
		// Older clients omit this field. Only an explicit [] clears the list.
		raw, err := s.stations.UserRiskConfigRaw(stationID)
		if err != nil {
			return UserRiskConfig{}, err
		}
		expectedRaw = raw
		current := DefaultUserRiskConfig()
		if strings.TrimSpace(raw) != "" {
			if err := json.Unmarshal([]byte(raw), &current); err != nil {
				return UserRiskConfig{}, fmt.Errorf("读取已有用户白名单失败，请显式提供白名单: %w", err)
			}
		}
		config.AutoDisableWhitelistUserIDs = normalizeAutoDisableWhitelistUserIDs(current.AutoDisableWhitelistUserIDs)
		if err := config.Validate(); err != nil {
			return UserRiskConfig{}, err
		}
	}
	body, err := json.Marshal(config)
	if err != nil {
		return UserRiskConfig{}, fmt.Errorf("编码用户风险配置失败: %w", err)
	}
	if preserveWhitelist {
		saved, err := s.stations.SetUserRiskConfigIfUnchanged(stationID, expectedRaw, string(body))
		if err != nil {
			return UserRiskConfig{}, err
		}
		if !saved {
			return UserRiskConfig{}, errors.New("用户风险配置已被修改，请刷新后重试")
		}
	} else if err := s.stations.SetUserRiskConfig(stationID, string(body)); err != nil {
		return UserRiskConfig{}, err
	}
	return config, nil
}

func (s *Service) UserRiskConfig(stationID uint) (UserRiskConfig, error) {
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return UserRiskConfig{}, err
	}
	return ParseUserRiskConfig(station.UserRiskConfigJSON), nil
}

type UserRiskExample struct {
	Name           string `json:"name"`
	Scenario       string `json:"scenario"`
	Score          int    `json:"score"`
	Recommendation string `json:"recommendation"`
}

func UserRiskExamples(config UserRiskConfig) []UserRiskExample {
	config = config.Normalize()
	makeExample := func(name, scenario string, score int) UserRiskExample {
		if score > userRiskMaxWeight {
			score = userRiskMaxWeight
		}
		return UserRiskExample{Name: name, Scenario: scenario, Score: score, Recommendation: recommendationForObservationScore(score)}
	}
	thresholdExample := func(name, scenarioPrefix, scenarioSuffix string, baseWeight, incrementWeight, hitThreshold int) UserRiskExample {
		count, score, reached := minimumObservedForRiskThreshold(baseWeight, incrementWeight, hitThreshold, config.AutoDisableThreshold)
		if reached {
			return makeExample(name, fmt.Sprintf("%s %d %s（观察分 ≥ %d 分）", scenarioPrefix, count, scenarioSuffix, config.AutoDisableThreshold), score)
		}
		maxScore := progressiveRiskScore(baseWeight, incrementWeight, hitThreshold, hitThreshold+userRiskMaxWeight)
		return makeExample(name, fmt.Sprintf("%s的单项最高观察分为 %d 分", scenarioPrefix, maxScore), maxScore)
	}
	registration := func(count int) int {
		return progressiveRiskScore(config.RegistrationIPWeight, config.RegistrationIPIncrementWeight, config.RegistrationIPMinAccounts, count)
	}
	concurrentUsers := func(count int) int {
		return progressiveRiskScore(config.SameIPConcurrentWeight, config.SameIPConcurrentIncrementWeight, config.SameIPConcurrentMinUsers, count)
	}
	concurrentIPs := func(count int) int {
		return progressiveRiskScore(config.SameUserMultiIPWeight, config.SameUserMultiIPIncrementWeight, config.SameUserMultiIPMinIPs, count)
	}
	combined := concurrentUsers(config.SameIPConcurrentMinUsers) + concurrentIPs(config.SameUserMultiIPMinIPs)
	return []UserRiskExample{
		makeExample("同 IP 注册", fmt.Sprintf("同一 IP 注册 %d 个账号（命中阈值）", config.RegistrationIPMinAccounts), registration(config.RegistrationIPMinAccounts)),
		makeExample("同 IP 注册", "同一 IP 注册 5 个账号", registration(5)),
		thresholdExample("同 IP 注册", "同一 IP 注册", "个账号", config.RegistrationIPWeight, config.RegistrationIPIncrementWeight, config.RegistrationIPMinAccounts),
		makeExample("同 IP 不同账号并发", fmt.Sprintf("%d 个不同账号在同一 IP 的 %d 秒窗口内同时调用", config.SameIPConcurrentMinUsers, config.ConcurrencyWindowSeconds), concurrentUsers(config.SameIPConcurrentMinUsers)),
		thresholdExample("同 IP 不同账号并发", "同 IP 下不同账号", "个账号同时调用", config.SameIPConcurrentWeight, config.SameIPConcurrentIncrementWeight, config.SameIPConcurrentMinUsers),
		makeExample("同账号多 IP 并发", fmt.Sprintf("同账号在 %d 个 IP 上同时调用", config.SameUserMultiIPMinIPs), concurrentIPs(config.SameUserMultiIPMinIPs)),
		makeExample("并发风险合计", "同 IP 不同账号并发 + 同账号多 IP 并发（仅两个信号都命中）", combined),
	}
}

func minimumObservedForRiskThreshold(baseWeight, incrementWeight, hitThreshold, riskThreshold int) (int, int, bool) {
	if hitThreshold < 1 || riskThreshold < 1 || baseWeight <= 0 {
		return 0, 0, false
	}
	if baseWeight >= riskThreshold {
		score := progressiveRiskScore(baseWeight, incrementWeight, hitThreshold, hitThreshold)
		return hitThreshold, score, score >= riskThreshold
	}
	if incrementWeight <= 0 {
		return 0, progressiveRiskScore(baseWeight, incrementWeight, hitThreshold, hitThreshold), false
	}
	extra := (riskThreshold - baseWeight + incrementWeight - 1) / incrementWeight
	observed := hitThreshold + extra
	score := progressiveRiskScore(baseWeight, incrementWeight, hitThreshold, observed)
	return observed, score, score >= riskThreshold
}

func progressiveRiskScore(baseWeight, incrementWeight, threshold, observed int) int {
	if observed < threshold || baseWeight <= 0 {
		return 0
	}
	if incrementWeight < 0 {
		incrementWeight = 0
	}
	score := baseWeight + (observed-threshold)*incrementWeight
	if score > userRiskMaxWeight {
		return userRiskMaxWeight
	}
	return score
}

func recommendationForObservationScore(score int) string {
	if score >= 80 {
		return "高风险，建议人工复核"
	}
	if score >= 50 {
		return "中风险，建议限速观察"
	}
	if score >= 25 {
		return "低风险，继续观察"
	}
	return "正常"
}

type userRiskSignals struct {
	SameIPConcurrentUsers map[int64]int
	SameIPRelatedUserIDs  map[int64][]int64
	SameUserConcurrentIPs map[int64]int
	Complete              bool
}

type riskUsageEvent struct {
	UserID    int64
	IPAddress string
	StartedAt time.Time
	EndedAt   time.Time
}

func (e riskUsageEvent) coincides(other riskUsageEvent, window time.Duration) bool {
	if e.StartedAt.Before(other.EndedAt) && other.StartedAt.Before(e.EndedAt) {
		return true
	}
	delta := e.StartedAt.Sub(other.StartedAt)
	if delta < 0 {
		delta = -delta
	}
	return delta <= window
}

type riskSweepPoint struct {
	at    time.Time
	start bool
	user  int64
	ip    string
}

func maxConcurrentCounts(events []riskUsageEvent, groupKey func(riskUsageEvent) string, entityKey func(riskUsageEvent) string) map[int64]int {
	pointsByGroup := make(map[string][]riskSweepPoint)
	for _, event := range events {
		if event.UserID <= 0 || event.IPAddress == "" {
			continue
		}
		group := groupKey(event)
		pointsByGroup[group] = append(pointsByGroup[group],
			riskSweepPoint{at: event.StartedAt, start: true, user: event.UserID, ip: entityKey(event)},
			riskSweepPoint{at: event.EndedAt, start: false, user: event.UserID, ip: entityKey(event)},
		)
	}
	maxima := make(map[int64]int)
	for _, points := range pointsByGroup {
		sort.Slice(points, func(i, j int) bool {
			if points[i].at.Equal(points[j].at) {
				return !points[i].start && points[j].start
			}
			return points[i].at.Before(points[j].at)
		})
		activeUsers := make(map[int64]int)
		activeEntities := make(map[string]int)
		for _, point := range points {
			if point.start {
				activeUsers[point.user]++
				activeEntities[point.ip]++
			} else {
				activeUsers[point.user]--
				activeEntities[point.ip]--
			}
			activeCount := 0
			for _, count := range activeEntities {
				if count > 0 {
					activeCount++
				}
			}
			for userID, count := range activeUsers {
				if count > 0 && activeCount > maxima[userID] {
					maxima[userID] = activeCount
				}
			}
		}
	}
	return maxima
}

// userRiskSignalsFromUsage counts peak simultaneous distinct users and IPs.
func userRiskSignalsFromUsage(events []riskUsageEvent, window time.Duration) userRiskSignals {
	usersByIP := maxConcurrentCounts(events,
		func(event riskUsageEvent) string { return event.IPAddress },
		func(event riskUsageEvent) string { return fmt.Sprintf("%d", event.UserID) },
	)
	ipsByUser := maxConcurrentCounts(events,
		func(event riskUsageEvent) string { return fmt.Sprintf("%d", event.UserID) },
		func(event riskUsageEvent) string { return event.IPAddress },
	)
	relatedUsers := make(map[int64]map[int64]struct{})
	// Account for brief calls with no reliable duration using the configured start window.
	for i, left := range events {
		associationIP := userRiskAssociationIP(left.IPAddress)
		for _, right := range events[i+1:] {
			if !left.coincides(right, window) {
				continue
			}
			if left.IPAddress == right.IPAddress && left.UserID != right.UserID {
				// Keep evidence separate from the existing maxima/scoring. Only
				// an actual same-valid-IP coincident pair establishes a relation.
				if left.UserID > 0 && right.UserID > 0 && associationIP != "" {
					if relatedUsers[left.UserID] == nil {
						relatedUsers[left.UserID] = make(map[int64]struct{})
					}
					if relatedUsers[right.UserID] == nil {
						relatedUsers[right.UserID] = make(map[int64]struct{})
					}
					relatedUsers[left.UserID][right.UserID] = struct{}{}
					relatedUsers[right.UserID][left.UserID] = struct{}{}
				}
				if usersByIP[left.UserID] < 2 {
					usersByIP[left.UserID] = 2
				}
				if usersByIP[right.UserID] < 2 {
					usersByIP[right.UserID] = 2
				}
			}
			if left.UserID == right.UserID && left.IPAddress != right.IPAddress && ipsByUser[left.UserID] < 2 {
				ipsByUser[left.UserID] = 2
			}
		}
	}
	relatedUserIDs := make(map[int64][]int64, len(relatedUsers))
	for userID, ids := range relatedUsers {
		for id := range ids {
			relatedUserIDs[userID] = append(relatedUserIDs[userID], id)
		}
		sort.Slice(relatedUserIDs[userID], func(i, j int) bool { return relatedUserIDs[userID][i] < relatedUserIDs[userID][j] })
	}
	return userRiskSignals{SameIPConcurrentUsers: usersByIP, SameIPRelatedUserIDs: relatedUserIDs, SameUserConcurrentIPs: ipsByUser, Complete: true}
}
func riskUsageEvents(raw []remoteUsage, now time.Time, lookback time.Duration) []riskUsageEvent {
	cutoff := now.Add(-lookback)
	events := make([]riskUsageEvent, 0, len(raw))
	for _, usage := range raw {
		created, err := time.Parse(time.RFC3339Nano, usage.CreatedAt)
		if err != nil || usage.UserID <= 0 {
			continue
		}
		ip, localLocation := normalizeUsageIPAddress(usage.IPAddress)
		if ip == "" || localLocation != "" {
			continue
		}
		duration := time.Duration(usage.DurationMS) * time.Millisecond
		if duration <= 0 {
			duration = time.Second
		}
		if duration > 10*time.Minute {
			duration = 10 * time.Minute
		}
		end := created.Add(duration)
		if end.Before(cutoff) || created.After(now.Add(time.Second)) {
			continue
		}
		events = append(events, riskUsageEvent{UserID: usage.UserID, IPAddress: ip, StartedAt: created, EndedAt: end})
	}
	return events
}

func (s *Service) fetchRiskUsageEvents(ctx context.Context, baseURL, apiKey string, config UserRiskConfig) ([]riskUsageEvent, bool) {
	now := time.Now()
	cutoff := now.Add(-time.Duration(config.LookbackMinutes) * time.Minute)
	raw := make([]remoteUsage, 0, 500)
	complete := false
	for pageNumber := 1; pageNumber <= 100; pageNumber++ {
		var page remoteUsagePage
		endpoint := fmt.Sprintf("%s/api/v1/admin/usage?page=%d&page_size=500", strings.TrimRight(baseURL, "/"), pageNumber)
		if err := s.get(ctx, endpoint, apiKey, &page); err != nil {
			return nil, false
		}
		raw = append(raw, page.Items...)
		allOld := len(page.Items) > 0
		for _, item := range page.Items {
			created, err := time.Parse(time.RFC3339Nano, item.CreatedAt)
			if err != nil || !created.Before(cutoff.Add(-10*time.Minute)) {
				allOld = false
				break
			}
		}
		if len(page.Items) == 0 || (page.Pages > 0 && pageNumber >= page.Pages) || allOld {
			complete = true
			break
		}
	}
	return riskUsageEvents(raw, now, time.Duration(config.LookbackMinutes)*time.Minute), complete
}

func (s *Service) userRiskSignals(ctx context.Context, stationID uint, baseURL, apiKey string, config UserRiskConfig) (userRiskSignals, bool) {
	if !config.Enabled {
		return userRiskSignals{SameIPConcurrentUsers: map[int64]int{}, SameUserConcurrentIPs: map[int64]int{}, Complete: true}, true
	}
	key := fmt.Sprintf("%d:%d:%d", stationID, config.LookbackMinutes, config.ConcurrencyWindowSeconds)
	now := time.Now()
	s.userRiskMu.Lock()
	if cached, ok := s.userRiskCache[key]; ok && cached.ExpiresAt.After(now) {
		s.userRiskMu.Unlock()
		return cached.Signals, cached.Complete
	}
	s.userRiskMu.Unlock()
	events, complete := s.fetchRiskUsageEvents(ctx, baseURL, apiKey, config)
	signals := userRiskSignalsFromUsage(events, time.Duration(config.ConcurrencyWindowSeconds)*time.Second)
	signals.Complete = complete
	s.userRiskMu.Lock()
	s.userRiskCache[key] = userRiskCacheEntry{ExpiresAt: now.Add(userRiskCacheTTL), Signals: signals, Complete: complete}
	s.userRiskMu.Unlock()
	return signals, complete
}

// UserRiskReason 是一次风险命中的可解释快照，记录触发条件、观察值和具体算式。
type UserRiskReason struct {
	Key            string  `json:"key"`
	Label          string  `json:"label"`
	Condition      string  `json:"condition"`
	Observed       int     `json:"observed,omitempty"`
	ObservedValue  string  `json:"observed_value,omitempty"`
	Threshold      int     `json:"threshold,omitempty"`
	BaseScore      int     `json:"base_score,omitempty"`
	IncrementScore int     `json:"increment_score,omitempty"`
	Score          int     `json:"score"`
	Calculation    string  `json:"calculation"`
	RegistrationIP string  `json:"registration_ip,omitempty"`
	RelatedUserIDs []int64 `json:"related_user_ids,omitempty"`
}

type userRiskEvaluation struct {
	Score        int
	Level        string
	Reasons      []string
	Details      []UserRiskReason
	Associations UserAssociationEvidence
}

const suspiciousEmailFormatCondition = "邮箱为 Gmail，且本地部分按 . 或 _ 分成两段、每段至少 2 个字符，第二段长度至少 5 且包含数字"

func associationEvidenceForRisk(user remoteUser, info registrationIPInfo, signals userRiskSignals, config UserRiskConfig) UserAssociationEvidence {
	evidence := UserAssociationEvidence{Version: 1, Status: "none"}
	// This builder handles fresh observations only. SourceVerified authenticates
	// audit fields, not registration ownership; Complete does not certify usage
	// IP provenance or timestamp/duration semantics. Neither creates a new edge.
	// Saved historical snapshots remain handled by the separate legacy/versioned
	// parser and are not reinterpreted using current observations.
	if related := userRiskRelatedIDs(user.ID, signals.SameIPRelatedUserIDs[user.ID]); len(related) > 0 {
		evidence.Sources = append(evidence.Sources, AssociationEvidenceSource{Kind: "same_ip_concurrent", Status: "partial", WindowSeconds: config.ConcurrencyWindowSeconds})
		evidence.Status = "partial"
	}
	if info.ExactMatch {
		evidence.Sources = append(evidence.Sources, AssociationEvidenceSource{Kind: "registration_audit", Status: "partial"})
	} else if info.MatchStatus != "" && info.MatchStatus != "confirmed" {
		evidence.Sources = append(evidence.Sources, AssociationEvidenceSource{Kind: "registration_audit", Status: info.MatchStatus})
	}
	if info.Incomplete || info.ExactMatch || !signals.Complete || info.MatchStatus == "partial" || info.MatchStatus == "ambiguous" {
		evidence.Status = "partial"
	}
	return normalizeAssociationEvidence(evidence)
}

func evaluateUserRisk(user remoteUser, info registrationIPInfo, usage UserUsageStats, signals userRiskSignals, config UserRiskConfig) userRiskEvaluation {
	config = config.Normalize()
	if !config.Enabled {
		return userRiskEvaluation{Score: 0, Level: "normal", Associations: UserAssociationEvidence{Version: 1, Status: "none"}}
	}
	score := 0
	reasons := make([]string, 0, 5)
	details := make([]UserRiskReason, 0, 5)
	addQuantity := func(key, label string, observed, threshold, base, increment int, unit, condition string) {
		itemScore := progressiveRiskScore(base, increment, threshold, observed)
		if itemScore <= 0 {
			return
		}
		score += itemScore
		reasons = append(reasons, fmt.Sprintf("%s：%d %s，基础 %d 分，递增 %d 分/%s（+%d）", label, observed, unit, base, increment, unit, itemScore))
		detail := UserRiskReason{
			Key: key, Label: label, Condition: condition, Observed: observed, Threshold: threshold,
			BaseScore: base, IncrementScore: increment, Score: itemScore,
			Calculation: fmt.Sprintf("min(100, %d + max(%d - %d, 0) × %d) = %d 分", base, observed, threshold, increment, itemScore),
		}
		switch key {
		case "registration_ip":
			if info.ExactMatch {
				detail.RegistrationIP = userRiskAssociationIP(info.IP)
			}
		case "same_ip_concurrent":
			detail.RelatedUserIDs = userRiskRelatedIDs(user.ID, signals.SameIPRelatedUserIDs[user.ID])
		}
		details = append(details, detail)
	}
	addBinary := func(key, label, condition, observedValue string, weight int) {
		if weight <= 0 {
			return
		}
		score += weight
		reasons = append(reasons, fmt.Sprintf("%s（+%d）", label, weight))
		details = append(details, UserRiskReason{Key: key, Label: label, Condition: condition, Observed: 1, ObservedValue: observedValue, Threshold: 1, BaseScore: weight, Score: weight, Calculation: fmt.Sprintf("命中 + %d 分", weight)})
	}
	if count := info.Count; count >= config.RegistrationIPMinAccounts {
		addQuantity("registration_ip", "同注册 IP", count, config.RegistrationIPMinAccounts, config.RegistrationIPWeight, config.RegistrationIPIncrementWeight, "个账号", fmt.Sprintf("同一注册 IP 的账号数 ≥ %d", config.RegistrationIPMinAccounts))
	}
	if users := signals.SameIPConcurrentUsers[user.ID]; users >= config.SameIPConcurrentMinUsers {
		addQuantity("same_ip_concurrent", "同 IP 不同账号并发", users, config.SameIPConcurrentMinUsers, config.SameIPConcurrentWeight, config.SameIPConcurrentIncrementWeight, "个账号", fmt.Sprintf("同一 IP 在 %d 秒并发窗口内同时调用的不同账号数 ≥ %d", config.ConcurrencyWindowSeconds, config.SameIPConcurrentMinUsers))
	}
	if ips := signals.SameUserConcurrentIPs[user.ID]; ips >= config.SameUserMultiIPMinIPs {
		addQuantity("same_user_multi_ip", "同账号同时使用", ips, config.SameUserMultiIPMinIPs, config.SameUserMultiIPWeight, config.SameUserMultiIPIncrementWeight, "个 IP", fmt.Sprintf("同一账号在 %d 秒并发窗口内使用的 IP 数 ≥ %d", config.ConcurrencyWindowSeconds, config.SameUserMultiIPMinIPs))
	}
	if suspiciousEmail(user.Email) {
		addBinary("suspicious_email", "疑似机器注册邮箱", suspiciousEmailFormatCondition, "命中（1）", config.SuspiciousEmailWeight)
	}
	if time.Since(user.CreatedAt) <= 24*time.Hour && user.LastUsedAt == nil && usage.TotalTokens == 0 {
		observed := fmt.Sprintf("创建时间 %s；last_used_at 为空；观察窗口 Token = %d", user.CreatedAt.Format(time.RFC3339), usage.TotalTokens)
		addBinary("new_account_no_usage", "新账号暂无 API 请求", "账号创建不超过 24 小时、没有最后使用时间记录，且风险观察窗口内 Token 总数为 0", observed, config.NewAccountNoUsageWeight)
	}
	if score > userRiskMaxWeight {
		score = userRiskMaxWeight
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
	return userRiskEvaluation{
		Score:        score,
		Level:        level,
		Reasons:      reasons,
		Details:      details,
		Associations: associationEvidenceForRisk(user, info, signals, config),
	}
}

func scoreUserRisk(user remoteUser, info registrationIPInfo, usage UserUsageStats, signals userRiskSignals, config UserRiskConfig) (int, string, []string) {
	evaluation := evaluateUserRisk(user, info, usage, signals, config)
	return evaluation.Score, evaluation.Level, evaluation.Reasons
}

var errRiskDataIncomplete = errors.New("用户风险数据不完整，跳过自动禁用")

func isAutoDisableWhitelisted(userID int64, whitelist []int64) bool {
	if userID <= 0 || userID > userRiskMaxWhitelistUserID {
		return false
	}
	for _, allowedID := range whitelist {
		if allowedID == userID {
			return true
		}
	}
	return false
}

func (s *Service) autoDisableRiskUsers(ctx context.Context, stationID uint, station *storage.RelayStation, users []remoteUser, config UserRiskConfig, candidatesComplete bool) error {
	if !config.Enabled || !config.AutoDisableEnabled {
		return nil
	}
	config = config.Normalize()
	if err := config.Validate(); err != nil {
		return fmt.Errorf("用户风险配置无效，跳过自动禁用: %w", err)
	}
	if !candidatesComplete || station == nil || stationID == 0 || station.ID != stationID || !riskActionUserIDsValid(users) || ctx.Err() != nil {
		return errRiskDataIncomplete
	}
	var apiKey string
	for _, candidate := range users {
		if isAutoDisableWhitelisted(candidate.ID, config.AutoDisableWhitelistUserIDs) || evaluateUserRiskForAction(candidate, config).Score < config.AutoDisableThreshold {
			continue
		}
		if apiKey == "" {
			var err error
			apiKey, err = s.cipher.Decrypt(station.APIKeyCipher)
			if err != nil {
				return err
			}
		}
		user, err := s.fetchRiskActionUser(ctx, station.BaseURL, apiKey, candidate.ID)
		if err != nil {
			return err
		}
		// The listing only shortlists candidates. The current target's format
		// score alone determines the action and its saved reason.
		reason := evaluateUserRiskForAction(user, config)
		if reason.Score < config.AutoDisableThreshold {
			continue
		}
		reasonsJSON, err := json.Marshal([]UserRiskReason{reason})
		if err != nil {
			return fmt.Errorf("编码自动禁用用户 %d 的风险原因失败: %w", user.ID, err)
		}
		// The upstream update has no conditional/versioned mutation contract.
		// An immediate reread bounds staleness but does not make this atomic.
		endpoint := riskActionUserEndpoint(station.BaseURL, user.ID)
		if _, err := s.riskActionRequest(ctx, http.MethodPut, endpoint, apiKey, strings.NewReader(`{"status":"disabled"}`)); err != nil {
			return fmt.Errorf("自动禁用用户 %d 未获成功确认", user.ID)
		}
		if err := s.stations.RecordUserAutoDisableLog(&storage.RelayUserAutoDisableLog{
			RelayStationID: station.ID,
			UserID:         user.ID,
			Email:          user.Email,
			Username:       user.Username,
			RiskScore:      reason.Score,
			Threshold:      config.AutoDisableThreshold,
			ReasonsJSON:    string(reasonsJSON),
			// This action reads no association sources, so it cannot certify their absence.
			AssociationEvidenceJSON: `{"version":1,"status":"unavailable"}`,
			TriggeredAt:             time.Now().UTC(),
		}); err != nil {
			return fmt.Errorf("用户 %d 已自动禁用，但写入自动禁用记录失败: %w", user.ID, err)
		}
	}
	return nil
}

func (s *Service) EvaluateUserRisks(ctx context.Context, stationID uint) error {
	station, err := s.stations.FindByID(stationID)
	if err != nil {
		return err
	}
	config := ParseUserRiskConfig(station.UserRiskConfigJSON)
	if !config.Enabled || !config.AutoDisableEnabled {
		return nil
	}
	// Do not let JSON key aliases or repeated fields override action settings
	// such as the whitelist. Legacy absence of an optional field still uses
	// the existing configuration defaults.
	if _, valid := associationObjectFields([]byte(station.UserRiskConfigJSON), []string{
		"enabled", "auto_disable_enabled", "auto_disable_threshold", "auto_disable_whitelist_user_ids", "suspicious_email_weight",
	}); !valid || stationID == 0 || station.ID != stationID || ctx.Err() != nil {
		return errRiskDataIncomplete
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return err
	}
	// Preserve the existing candidate-list completeness gate. Each qualifying
	// target is reread by ID. Registration and usage do not participate in this
	// action path, so their missing evidence does not block the format rule.
	users, candidatesComplete, err := s.fetchUsersWithCompleteness(ctx, station.BaseURL, apiKey, "")
	if err != nil {
		return errRiskDataIncomplete
	}
	return s.autoDisableRiskUsers(ctx, stationID, station, users, config, candidatesComplete)
}

func (s *Service) EvaluateUserRisksAll(ctx context.Context) (int, error) {
	stations, err := s.stations.List()
	if err != nil {
		return 0, err
	}
	processed := 0
	var failures []string
	for _, station := range stations {
		config := ParseUserRiskConfig(station.UserRiskConfigJSON)
		if !config.Enabled || !config.AutoDisableEnabled {
			continue
		}
		if err := s.EvaluateUserRisks(ctx, station.ID); err != nil {
			failures = append(failures, fmt.Sprintf("站点 %d: %v", station.ID, err))
			continue
		}
		processed++
	}
	if len(failures) > 0 {
		return processed, errors.New(strings.Join(failures, "; "))
	}
	return processed, nil
}
