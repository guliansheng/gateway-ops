package storage

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A profile selects an account platform separately for each paid feature. The
// nested Enabled field is compatibility data, never independent authorization.
type NewAccountTestProfile struct {
	DegradationEnabled bool                     `json:"degradation_enabled"`
	CacheEnabled       bool                     `json:"cache_enabled"`
	Degradation        AccountDegradationConfig `json:"degradation"`
	Cache              NewAccountCacheTemplate  `json:"cache"`
}

func defaultNewAccountTestProfile() NewAccountTestProfile {
	return NewAccountTestProfile{Degradation: DefaultAccountDegradationConfig(), Cache: NewAccountCacheTemplate{Protocol: "auto", Rounds: 3}}
}

func DefaultNewAccountTestsConfig() NewAccountTestsConfig {
	p := defaultNewAccountTestProfile()
	return NewAccountTestsConfig{Degradation: p.Degradation, Cache: p.Cache, Profiles: map[string]NewAccountTestProfile{"openai": p, "anthropic": p}}
}

func validNewAccountModel(model string) bool {
	return utf8.ValidString(model) && len(model) <= 256 && !strings.ContainsFunc(model, unicode.IsControl)
}

func normalizeNewAccountTemplate(p NewAccountTestProfile, qualityEnabled, cacheEnabled bool, platform string) (NewAccountTestProfile, error) {
	// Check before trimming: whitespace controls must not disappear into a valid model.
	for _, model := range []string{p.Degradation.Model, p.Degradation.JudgeModel, p.Cache.Model} {
		if !validNewAccountModel(model) {
			return p, fmt.Errorf("模型名称无效")
		}
	}
	p.Degradation.Enabled = qualityEnabled
	var err error
	p.Degradation, err = NormalizeAccountDegradationConfig(p.Degradation)
	if err != nil {
		return p, err
	}
	p.Cache.Model = strings.TrimSpace(p.Cache.Model)
	p.Cache.Protocol = strings.TrimSpace(p.Cache.Protocol)
	if p.Cache.Protocol == "" {
		p.Cache.Protocol = "auto"
	}
	if p.Degradation.Protocol == "" {
		p.Degradation.Protocol = "auto"
	}
	if p.Cache.Rounds == 0 {
		p.Cache.Rounds = 3
	}
	if p.Cache.Rounds < 3 || p.Cache.Rounds > 5 {
		return p, fmt.Errorf("缓存测试对话轮数必须为 3 至 5 轮")
	}
	for _, protocol := range []string{p.Degradation.Protocol, p.Cache.Protocol} {
		if protocol != "auto" && protocol != "chat" && protocol != "responses" && protocol != "anthropic" {
			return p, fmt.Errorf("测试协议无效")
		}
		if platform == "openai" && protocol == "anthropic" || platform == "anthropic" && protocol != "auto" && protocol != "anthropic" {
			return p, fmt.Errorf("测试协议与账号类型不匹配")
		}
	}
	if cacheEnabled && p.Cache.Model == "" {
		return p, fmt.Errorf("开启自动缓存测试必须明确选择模型")
	}
	return p, nil
}

// Legacy templates only authorize platforms in their old API-key scope. An
// unambiguous protocol/model narrows that scope; ambiguous aliases retain the
// old two-platform scope, still guarded by an exact model whitelist at execution.
func legacyNewAccountPlatforms(protocol, model string) []string {
	switch protocol {
	case "anthropic":
		return []string{"anthropic"}
	case "chat", "responses":
		return []string{"openai"}
	}
	m := strings.ToLower(model)
	if strings.Contains(m, "claude") {
		return []string{"anthropic"}
	}
	if strings.HasPrefix(m, "gpt") || strings.HasPrefix(m, "chatgpt") || strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") || strings.HasPrefix(m, "o4") {
		return []string{"openai"}
	}
	return []string{"openai", "anthropic"}
}

func NormalizeNewAccountTestsConfig(c NewAccountTestsConfig) (NewAccountTestsConfig, error) {
	invalid := func(err error) (NewAccountTestsConfig, error) {
		return c, fmt.Errorf("%w：%s", ErrInvalidNewAccountTests, err)
	}
	// Top-level templates stay safe compatibility data, but cannot grant authority
	// or require a model when explicit profiles are supplied.
	legacy := c.Profiles == nil
	p, err := normalizeNewAccountTemplate(NewAccountTestProfile{Degradation: c.Degradation, Cache: c.Cache}, legacy && c.DegradationEnabled, legacy && c.CacheEnabled, "")
	if err != nil {
		return invalid(err)
	}
	c.Degradation, c.Cache = p.Degradation, p.Cache
	if legacy {
		c.Profiles = DefaultNewAccountTestsConfig().Profiles
		for _, platform := range legacyNewAccountPlatforms(p.Degradation.Protocol, p.Degradation.Model) {
			profile := c.Profiles[platform]
			profile.DegradationEnabled = c.DegradationEnabled
			profile.Degradation = p.Degradation
			c.Profiles[platform] = profile
		}
		for _, platform := range legacyNewAccountPlatforms(p.Cache.Protocol, p.Cache.Model) {
			profile := c.Profiles[platform]
			profile.CacheEnabled = c.CacheEnabled
			profile.Cache = p.Cache
			c.Profiles[platform] = profile
		}
	}
	profiles := DefaultNewAccountTestsConfig().Profiles
	for platform, profile := range c.Profiles {
		if platform != "openai" && platform != "anthropic" {
			return invalid(fmt.Errorf("账号类型无效"))
		}
		profile, err = normalizeNewAccountTemplate(profile, c.DegradationEnabled && profile.DegradationEnabled, c.CacheEnabled && profile.CacheEnabled, platform)
		if err != nil {
			return invalid(err)
		}
		profiles[platform] = profile
	}
	c.Profiles = profiles
	qualityTypes, cacheTypes := 0, 0
	for _, profile := range profiles {
		if profile.DegradationEnabled {
			qualityTypes++
		}
		if profile.CacheEnabled {
			cacheTypes++
		}
	}
	if c.DegradationEnabled && qualityTypes == 0 || c.CacheEnabled && cacheTypes == 0 {
		return invalid(fmt.Errorf("启用的自动测试至少选择一种账号类型"))
	}
	return c, nil
}
