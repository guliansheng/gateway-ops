package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const MaxChannelSiteAliases = 32
const channelSiteAliasLock int64 = 731214806

var ErrInvalidSiteAliases = errors.New("副域名格式无效")
var ErrSiteAliasConflict = errors.New("副域名已被其他渠道使用")
var ErrChannelConfigurationChanged = errors.New("渠道配置已更新，请刷新后重试")

// Paused channels also own their configured domains. Aliases cannot take an
// existing primary domain or alias from another channel.
func (r *Channels) ValidateSiteAliases(id uint, site string, aliases []string) error {
	var channels []Channel
	if err := r.db.Select("id,name,site_url,site_aliases").Order("id ASC").Find(&channels).Error; err != nil {
		return err
	}
	return validateSiteAliasOwnership(channels, id, site, aliases)
}

func validateSiteAliasOwnership(channels []Channel, id uint, site string, aliases []string) error {
	primary, _ := ChannelSiteHost(site)
	requested := make(map[string]bool, len(aliases))
	for _, alias := range aliases {
		requested[alias] = true
	}
	for _, c := range channels {
		if c.ID == id {
			continue
		}
		other, _ := ChannelSiteHost(c.SiteURL)
		if requested[other] {
			return fmt.Errorf("%w：%s（%s）", ErrSiteAliasConflict, other, c.Name)
		}
		for _, raw := range c.SiteAliases {
			host, err := ChannelSiteHost(raw)
			if err == nil && (requested[host] || primary != "" && primary == host) {
				return fmt.Errorf("%w：%s（%s）", ErrSiteAliasConflict, host, c.Name)
			}
		}
	}
	return nil
}

// SaveWithSiteAliases serializes domain ownership checks and configuration
// writes. A stale read must not overwrite a concurrent configuration. Runtime
// balance/watermark fields are touched only when the caller resets the balance.
func (r *Channels) SaveWithSiteAliases(c *Channel, create, resetBalance bool) error {
	aliases, err := NormalizeChannelSiteAliases(c.SiteURL, c.SiteAliases)
	if err != nil {
		return err
	}
	c.SiteAliases = aliases
	encoded, err := json.Marshal(aliases)
	if err != nil {
		return err
	}
	return r.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", channelSiteAliasLock).Error; err != nil {
			return err
		}
		if err := NewChannels(tx).ValidateSiteAliases(c.ID, c.SiteURL, aliases); err != nil {
			return err
		}
		if create {
			return tx.Create(c).Error
		}
		now := time.Now().UTC()
		updates := map[string]any{
			// GORM map updates do not invoke the field's JSON serializer. Keep
			// the independent nullable pin out of this stale configuration write.
			"site_aliases": gorm.Expr("?::jsonb", string(encoded)),
			"site_url":     c.SiteURL, "name": c.Name, "type": c.Type,
			"username": c.Username, "password_cipher": c.PasswordCipher,
			"credential_mode": c.CredentialMode, "login_headers_json": c.LoginHeadersJSON,
			"login_params_json": c.LoginParamsJSON, "balance_mode": c.BalanceMode,
			"manual_balance": c.ManualBalance, "recharge_multiplier": c.RechargeMultiplier,
			"remark": c.Remark, "turnstile_enabled": c.TurnstileEnabled,
			"captcha_config_id": c.CaptchaConfigID, "balance_threshold": c.BalanceThreshold,
			"monitor_enabled": c.MonitorEnabled, "updated_at": now,
		}
		if resetBalance {
			updates["last_balance"], updates["last_balance_at"] = c.LastBalance, c.LastBalanceAt
			updates["manual_usage_baseline"], updates["manual_usage_basis"] = c.ManualUsageBaseline, c.ManualUsageBasis
			updates["last_error"] = c.LastError
		}
		result := tx.Model(&Channel{}).Where("id = ? AND updated_at = ?", c.ID, c.UpdatedAt).Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrChannelConfigurationChanged
		}
		c.UpdatedAt = now
		return nil
	})
}

// ChannelSiteAliasAccount is a credential-free local snapshot. Explicit
// operator mappings are evidence; obsolete derived auto_link entries are not.
type ChannelSiteAliasAccount struct {
	StationID        uint
	ExternalID       int64
	Name             string
	BaseURL          string
	LinkedChannelIDs []uint
}

// InitializeSiteAliasesOnce seeds only strongly evidenced local candidates.
// Explicitly linked endpoints may have a different root domain. Unlinked ones
// additionally require both a unique root owner and an exact normalized channel
// name (ignoring a trailing account annotation). The marker makes removal final.
func (r *Channels) InitializeSiteAliasesOnce(ctx context.Context) (int, error) {
	count := 0
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", channelSiteAliasLock).Error; err != nil {
			return err
		}
		const key = "channels.site_aliases.initialized.v1"
		var marker AppSetting
		if err := tx.First(&marker, "key = ?", key).Error; err == nil {
			return nil
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var channels []Channel
		if err := tx.Select("id,name,site_url,site_aliases").Order("id ASC").Find(&channels).Error; err != nil {
			return err
		}
		accounts, err := channelSiteAliasAccounts(tx)
		if err != nil {
			return err
		}
		suggestions := SuggestedChannelSiteAliases(channels, accounts)
		for i := range channels {
			c := &channels[i]
			if len(suggestions[c.ID]) == 0 {
				continue
			}
			aliases := append(append([]string(nil), c.SiteAliases...), suggestions[c.ID]...)
			aliases, err = NormalizeChannelSiteAliases(c.SiteURL, aliases)
			if err != nil {
				return err
			}
			if err := validateSiteAliasOwnership(channels, c.ID, c.SiteURL, aliases); err != nil {
				return err
			}
			encoded, err := json.Marshal(aliases)
			if err != nil {
				return err
			}
			if err := tx.Model(&Channel{}).Where("id = ?", c.ID).Updates(map[string]any{
				"site_aliases": gorm.Expr("?::jsonb", string(encoded)), "updated_at": time.Now().UTC(),
			}).Error; err != nil {
				return err
			}
			count += len(aliases) - len(c.SiteAliases)
			c.SiteAliases = aliases
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&AppSetting{Key: key, Value: "true", UpdatedAt: time.Now().UTC()}).Error
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func channelSiteAliasAccounts(tx *gorm.DB) ([]ChannelSiteAliasAccount, error) {
	var rows []struct {
		StationID        uint
		ExternalID       int64
		Name             string
		BaseURL          string
		Mode             string
		MonitorChannelID *uint
	}
	err := tx.Table("relay_accounts AS a").
		Select("a.relay_station_id AS station_id,a.external_id,a.name,a.base_url,o.mode,o.monitor_channel_id").
		Joins("JOIN relay_stations AS s ON s.id = a.relay_station_id AND s.deleted_at IS NULL").
		Joins("LEFT JOIN relay_account_cost_overrides AS o ON o.relay_station_id = a.relay_station_id AND o.relay_account_external_id = a.external_id").
		Where("a.base_url <> ?", "").Order("a.relay_station_id ASC,a.external_id ASC").Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	accounts := make([]ChannelSiteAliasAccount, 0, len(rows))
	byKey := make(map[[2]int64]int, len(rows))
	for _, row := range rows {
		account := ChannelSiteAliasAccount{StationID: row.StationID, ExternalID: row.ExternalID, Name: row.Name, BaseURL: row.BaseURL}
		if row.MonitorChannelID != nil && (row.Mode == "channel_group" || row.Mode == "manual") {
			account.LinkedChannelIDs = append(account.LinkedChannelIDs, *row.MonitorChannelID)
		}
		byKey[[2]int64{int64(row.StationID), row.ExternalID}] = len(accounts)
		accounts = append(accounts, account)
	}
	// A sales group can contain many unrelated accounts, so a channel mapping
	// is evidence only for an account with the same normalized channel name.
	var mappings []struct {
		StationID        uint
		ExternalID       int64
		AccountName      string
		ChannelName      string
		MonitorChannelID uint
	}
	err = tx.Table("relay_channel_mappings AS m").Distinct("a.relay_station_id AS station_id,a.external_id,a.name AS account_name,c.name AS channel_name,m.monitor_channel_id").
		Joins("JOIN relay_channels AS c ON c.relay_station_id = m.relay_station_id AND c.external_id = m.relay_channel_external_id").
		Joins("JOIN relay_channel_groups AS cg ON cg.relay_channel_id = c.id").
		Joins("JOIN relay_account_groups AS ag ON ag.relay_group_id = cg.relay_group_id").
		Joins("JOIN relay_accounts AS a ON a.id = ag.relay_account_id AND a.relay_station_id = m.relay_station_id").
		Where("m.monitor_channel_id IS NOT NULL").Scan(&mappings).Error
	if err != nil {
		return nil, err
	}
	for _, mapping := range mappings {
		index, ok := byKey[[2]int64{int64(mapping.StationID), mapping.ExternalID}]
		if ok && aliasAccountName(mapping.AccountName) != "" && aliasAccountName(mapping.AccountName) == aliasAccountName(mapping.ChannelName) {
			accounts[index].LinkedChannelIDs = append(accounts[index].LinkedChannelIDs, mapping.MonitorChannelID)
		}
	}
	return accounts, nil
}

// ChannelSiteHost normalizes an HTTP(S) URL to its exact host, retaining a
// non-default port. It ignores API paths only when identifying a domain owner.
func ChannelSiteHost(raw string) (string, error) {
	u, err := parseChannelSite(raw)
	if err != nil {
		return "", err
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	} else {
		host, err = idna.Lookup.ToASCII(host)
		if err != nil || host == "" {
			return "", ErrInvalidSiteAliases
		}
	}
	if net.ParseIP(host) == nil {
		if len(host) > 253 {
			return "", ErrInvalidSiteAliases
		}
		for _, label := range strings.Split(host, ".") {
			if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return "", ErrInvalidSiteAliases
			}
			for _, r := range label {
				if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
					return "", ErrInvalidSiteAliases
				}
			}
		}
	}
	port := u.Port()
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", ErrInvalidSiteAliases
		}
		if !strings.Contains(strings.TrimSpace(raw), "://") || !(u.Scheme == "http" && n == 80 || u.Scheme == "https" && n == 443) {
			return net.JoinHostPort(host, strconv.Itoa(n)), nil
		}
	}
	if strings.Contains(host, ":") {
		return "[" + host + "]", nil
	}
	return host, nil
}

func parseChannelSite(raw string) (*url.URL, error) {
	value := strings.TrimSpace(raw)
	if value == "" || len(value) > 512 {
		return nil, ErrInvalidSiteAliases
	}
	if !strings.Contains(value, "://") {
		value = "https://" + value
	}
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.Scheme != "http" && u.Scheme != "https" {
		return nil, ErrInvalidSiteAliases
	}
	return u, nil
}

// Aliases are full domains or root HTTP(S) URLs, not paths or suffix patterns.
func NormalizeChannelSiteAliases(site string, aliases []string) ([]string, error) {
	if len(aliases) > MaxChannelSiteAliases {
		return nil, fmt.Errorf("%w：最多 %d 个", ErrInvalidSiteAliases, MaxChannelSiteAliases)
	}
	primary, _ := ChannelSiteHost(site)
	seen := make(map[string]bool, len(aliases))
	out := make([]string, 0, len(aliases))
	for _, raw := range aliases {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		u, err := parseChannelSite(raw)
		if err != nil || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, fmt.Errorf("%w：请填写完整域名，不含路径、参数或通配符", ErrInvalidSiteAliases)
		}
		host, err := ChannelSiteHost(raw)
		if err != nil {
			return nil, ErrInvalidSiteAliases
		}
		if host != primary && !seen[host] {
			seen[host] = true
			out = append(out, host)
		}
	}
	sort.Strings(out)
	return out, nil
}

func aliasAccountName(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.IndexAny(raw, "(（[【"); i >= 0 {
		raw = raw[:i]
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, raw)
}

func aliasDomainRoot(raw string) string {
	u, err := parseChannelSite(raw)
	if err != nil || net.ParseIP(u.Hostname()) != nil {
		return ""
	}
	host, err := idna.Lookup.ToASCII(strings.TrimSuffix(strings.ToLower(u.Hostname()), "."))
	if err != nil {
		return ""
	}
	root, _ := publicsuffix.EffectiveTLDPlusOne(host)
	return root
}

func SuggestedChannelSiteAliases(channels []Channel, accounts []ChannelSiteAliasAccount) map[uint][]string {
	owners := make(map[string]map[uint]bool)
	byRoot := make(map[string]map[uint]bool)
	byID := make(map[uint]Channel, len(channels))
	for _, c := range channels {
		byID[c.ID] = c
		for _, raw := range append([]string{c.SiteURL}, c.SiteAliases...) {
			host, err := ChannelSiteHost(raw)
			if err != nil {
				continue
			}
			if owners[host] == nil {
				owners[host] = make(map[uint]bool)
			}
			owners[host][c.ID] = true
			root := aliasDomainRoot(raw)
			if root != "" {
				if byRoot[root] == nil {
					byRoot[root] = make(map[uint]bool)
				}
				byRoot[root][c.ID] = true
			}
		}
	}
	// Keep host-level evidence across all accounts/stations. A contradictory
	// explicit mapping vetoes inferred ownership rather than losing identity.
	candidates := make(map[string]map[uint]bool)
	blocked := make(map[string]bool)
	for _, account := range accounts {
		host, err := ChannelSiteHost(account.BaseURL)
		if err != nil || len(owners[host]) != 0 {
			continue
		}
		linked := make(map[uint]bool)
		for _, id := range account.LinkedChannelIDs {
			linked[id] = true
		}
		var selected uint
		if len(linked) != 0 {
			if len(linked) != 1 {
				blocked[host] = true
				continue
			}
			for id := range linked {
				if _, exists := byID[id]; exists {
					selected = id
				}
			}
			if selected == 0 {
				blocked[host] = true
				continue
			}
		} else {
			root := aliasDomainRoot(account.BaseURL)
			if len(byRoot[root]) != 1 {
				continue
			}
			for id := range byRoot[root] {
				if name := aliasAccountName(account.Name); name != "" && name == aliasAccountName(byID[id].Name) {
					selected = id
				}
			}
		}
		if selected != 0 {
			if candidates[host] == nil {
				candidates[host] = make(map[uint]bool)
			}
			candidates[host][selected] = true
		}
	}
	out := make(map[uint][]string)
	for host, ids := range candidates {
		if blocked[host] || len(ids) != 1 {
			continue
		}
		for id := range ids {
			out[id] = append(out[id], host)
		}
	}
	for id, list := range out {
		sort.Strings(list)
		available := MaxChannelSiteAliases - len(byID[id].SiteAliases)
		if available < 0 {
			available = 0
		}
		if len(list) > available {
			list = list[:available]
		}
		out[id] = list
	}
	return out
}
