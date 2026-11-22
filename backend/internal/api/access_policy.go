package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
)

const accessPolicySettingKey = "security.access_policy"

// IP rules identify the client resolved by Gin's trusted-proxy configuration.
// Domain rules identify the requested Host, never an asserted visitor identity.
type AccessSettings struct {
	LoggingEnabled  bool     `json:"logging_enabled"`
	RecordPublic    bool     `json:"record_public"`
	RetentionDays   int      `json:"retention_days"`
	MaxRecords      int      `json:"max_records"`
	BlockingEnabled bool     `json:"blocking_enabled"`
	WhitelistScope  string   `json:"whitelist_scope"`
	IPAllowlist     []string `json:"ip_allowlist"`
	IPBlocklist     []string `json:"ip_blocklist"`
	DomainAllowlist []string `json:"domain_allowlist"`
	DomainBlocklist []string `json:"domain_blocklist"`
}

func defaultAccessSettings() AccessSettings {
	return AccessSettings{
		LoggingEnabled: true, RetentionDays: 30, MaxRecords: 100000,
		BlockingEnabled: true, WhitelistScope: "admin",
		IPAllowlist: []string{}, IPBlocklist: []string{},
		DomainAllowlist: []string{}, DomainBlocklist: []string{},
	}
}

func cloneAccessSettings(in AccessSettings) AccessSettings {
	in.IPAllowlist = append([]string{}, in.IPAllowlist...)
	in.IPBlocklist = append([]string{}, in.IPBlocklist...)
	in.DomainAllowlist = append([]string{}, in.DomainAllowlist...)
	in.DomainBlocklist = append([]string{}, in.DomainBlocklist...)
	return in
}

type accessPolicyConfig struct {
	settings AccessSettings
	allowIPs []netip.Prefix
	blockIPs []netip.Prefix
}

type accessPolicy struct {
	mu      sync.RWMutex
	saveMu  sync.Mutex
	store   frameSettingsStore
	config  *accessPolicyConfig // immutable once published
	loadErr bool
}

type accessDecision struct {
	Reason string
	Rule   string
}

func newAccessPolicy(store frameSettingsStore, log *slog.Logger) *accessPolicy {
	cfg, _ := compileAccessSettings(defaultAccessSettings())
	p := &accessPolicy{store: store, config: cfg}
	if store == nil {
		return p
	}
	raw, found, err := store.Get(accessPolicySettingKey)
	if err == nil && found {
		var input accessSettingsInput
		err = json.Unmarshal([]byte(raw), &input)
		if err == nil {
			var settings AccessSettings
			settings, err = input.settings()
			if err == nil {
				p.config, err = compileAccessSettings(settings)
			}
		}
	}
	if err != nil {
		p.config = cfg
		p.loadErr = true
		if log != nil {
			log.Error("access policy unreadable; denying incoming requests until recovered", "err", err)
		}
	}
	return p
}

func normalizeIPRules(rules []string) ([]string, []netip.Prefix, error) {
	if len(rules) > 200 {
		return nil, nil, errors.New("每个 IP 名单最多 200 条规则")
	}
	out, prefixes := []string{}, []netip.Prefix{}
	seen := map[string]bool{}
	for _, rule := range rules {
		rule = strings.TrimSpace(rule)
		var prefix netip.Prefix
		var canonical string
		if strings.Contains(rule, "/") {
			parsed, err := netip.ParsePrefix(rule)
			if err != nil || parsed.Addr().Zone() != "" {
				return nil, nil, errors.New("IP 规则必须是有效 IPv4、IPv6 或 CIDR，不可带端口")
			}
			if parsed.Addr().Is4In6() {
				if parsed.Bits() < 96 {
					return nil, nil, errors.New("IPv4 映射 IPv6 网段前缀不可小于 96；建议使用 IPv4 CIDR")
				}
				parsed = netip.PrefixFrom(parsed.Addr().Unmap(), parsed.Bits()-96)
			}
			prefix = parsed.Masked()
			canonical = prefix.String()
		} else {
			addr, err := netip.ParseAddr(rule)
			if err != nil || addr.Zone() != "" {
				return nil, nil, errors.New("IP 规则必须是有效 IPv4、IPv6 或 CIDR，不可带端口")
			}
			addr = addr.Unmap()
			prefix = netip.PrefixFrom(addr, addr.BitLen())
			canonical = addr.String()
		}
		if !seen[canonical] {
			seen[canonical] = true
			out, prefixes = append(out, canonical), append(prefixes, prefix)
		}
	}
	return out, prefixes, nil
}

func normalizeDomainName(raw string) (string, bool) {
	host := strings.TrimSuffix(strings.ToLower(raw), ".")
	if addr, err := netip.ParseAddr(host); err == nil && addr.Zone() == "" {
		return addr.Unmap().String(), true
	}
	if host == "" || len(host) > 253 {
		return "", false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", false
		}
		for _, ch := range label {
			if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
				return "", false
			}
		}
	}
	return host, true
}

func requestDomain(raw string) (string, bool) {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "\r\n\t /\\@?#") {
		return "", false
	}
	host := raw
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(raw, "["), "]")
	} else if strings.Contains(raw, ":") {
		// A bare IPv6 address has no port. DNS names or bracketed IPv6 with a
		// port must pass SplitHostPort; malformed ports never defeat a rule.
		if addr, err := netip.ParseAddr(raw); err == nil && addr.Zone() == "" {
			return addr.Unmap().String(), true
		}
		var port string
		var err error
		host, port, err = net.SplitHostPort(raw)
		if err != nil {
			return "", false
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", false
		}
	}
	return normalizeDomainName(host)
}

func normalizeDomainRules(rules []string) ([]string, error) {
	if len(rules) > 200 {
		return nil, errors.New("每个域名名单最多 200 条规则")
	}
	out := []string{}
	seen := map[string]bool{}
	for _, rule := range rules {
		rule = strings.TrimSpace(rule)
		wildcard := strings.HasPrefix(rule, "*.")
		base := strings.TrimPrefix(rule, "*.")
		host, ok := normalizeDomainName(base)
		if !ok || (wildcard && (!strings.Contains(host, ".") || strings.Contains(host, ":") || net.ParseIP(host) != nil)) {
			return nil, errors.New("域名规则请使用纯域名、主机 IP 或 *.example.com；不带协议、端口、路径，国际域名请用 punycode")
		}
		if wildcard {
			host = "*." + host
		}
		if !seen[host] {
			seen[host] = true
			out = append(out, host)
		}
	}
	return out, nil
}

func compileAccessSettings(in AccessSettings) (*accessPolicyConfig, error) {
	if in.RetentionDays < 1 || in.RetentionDays > 365 {
		return nil, errors.New("记录保留天数必须为 1–365")
	}
	if in.MaxRecords < 1000 || in.MaxRecords > 1000000 {
		return nil, errors.New("记录条数上限必须为 1000–1000000")
	}
	if in.WhitelistScope != "admin" && in.WhitelistScope != "all" {
		return nil, errors.New("白名单范围必须为 admin 或 all")
	}
	var err error
	cfg := &accessPolicyConfig{}
	if in.IPAllowlist, cfg.allowIPs, err = normalizeIPRules(in.IPAllowlist); err != nil {
		return nil, err
	}
	if in.IPBlocklist, cfg.blockIPs, err = normalizeIPRules(in.IPBlocklist); err != nil {
		return nil, err
	}
	if in.DomainAllowlist, err = normalizeDomainRules(in.DomainAllowlist); err != nil {
		return nil, err
	}
	if in.DomainBlocklist, err = normalizeDomainRules(in.DomainBlocklist); err != nil {
		return nil, err
	}
	cfg.settings = in
	return cfg, nil
}

func matchIP(addr netip.Addr, prefixes []netip.Prefix, rules []string) string {
	for i, prefix := range prefixes {
		if prefix.Contains(addr.Unmap()) {
			return rules[i]
		}
	}
	return ""
}

func matchDomain(host string, rules []string) string {
	for _, rule := range rules {
		if host == rule || (strings.HasPrefix(rule, "*.") && strings.HasSuffix(host, rule[1:])) {
			return rule
		}
	}
	return ""
}

func (cfg *accessPolicyConfig) decide(ip, domain string, admin bool) accessDecision {
	s := cfg.settings
	if !s.BlockingEnabled {
		return accessDecision{}
	}
	if domain == "" {
		return accessDecision{Reason: "invalid_host"}
	}
	addr, _ := netip.ParseAddr(ip)
	if rule := matchIP(addr, cfg.blockIPs, s.IPBlocklist); rule != "" {
		return accessDecision{Reason: "ip_blocklist", Rule: rule}
	}
	if rule := matchDomain(domain, s.DomainBlocklist); rule != "" {
		return accessDecision{Reason: "domain_blocklist", Rule: rule}
	}
	if !admin && s.WhitelistScope != "all" {
		return accessDecision{}
	}
	if len(cfg.allowIPs) > 0 && matchIP(addr, cfg.allowIPs, s.IPAllowlist) == "" {
		return accessDecision{Reason: "ip_not_allowed"}
	}
	if len(s.DomainAllowlist) > 0 && matchDomain(domain, s.DomainAllowlist) == "" {
		return accessDecision{Reason: "domain_not_allowed"}
	}
	return accessDecision{}
}

func (p *accessPolicy) snapshot() (*accessPolicyConfig, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.config, p.loadErr
}

func (p *accessPolicy) save(settings AccessSettings, callerIP, callerDomain string) error {
	cfg, err := compileAccessSettings(settings)
	if err != nil {
		return err
	}
	if decision := cfg.decide(callerIP, callerDomain, true); decision.Reason != "" {
		return errors.New("此策略会封锁您当前的 IP 或访问域名，已拒绝保存；请先保留当前来源的访问权限")
	}
	p.saveMu.Lock()
	defer p.saveMu.Unlock()
	if p.store == nil {
		return errors.New("访问策略存储不可用")
	}
	raw, err := json.Marshal(cfg.settings)
	if err != nil {
		return err
	}
	if err := p.store.Set(accessPolicySettingKey, string(raw)); err != nil {
		return errors.New("无法保存访问策略，请稍后重试")
	}
	p.mu.Lock()
	p.config, p.loadErr = cfg, false
	p.mu.Unlock()
	return nil
}
