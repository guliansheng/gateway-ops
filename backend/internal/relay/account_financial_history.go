package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// Financial identities are independent from the replaceable account mirror.
// Enabling this explicitly keeps fixture Services from issuing background SQL.
type accountFinancialHistoryStore interface {
	ObserveAccountFinancialBindings(context.Context, uint, string, []storage.RelayAccountFinancialBinding, []int64, time.Time) error
	ListAccountFinancialBindings(context.Context, []uint) (map[uint][]storage.RelayAccountFinancialBinding, error)
	MarkAccountFinancialDeleted(context.Context, uint, string, int64, time.Time) error
	SaveAccountUsageArchives(context.Context, []storage.RelayAccountUsageArchive) error
	ListAccountUsageArchives(context.Context, uint, string, int64, int) ([]storage.RelayAccountUsageArchive, error)
}

type accountFinancialSourceMarkerStore interface {
	SetAccountFinancialSourceKey(context.Context, uint, string) error
}

func (s *Service) EnableAccountFinancialHistory() { s.accountFinancialStore = s.stations }

func (s *Service) checkAccountFinancialSource(station storage.RelayStation) error {
	if s.accountFinancialStore != nil && station.FinancialSourceKey != "" && station.FinancialSourceKey != accountFinancialSourceKey(station.BaseURL) {
		return errors.New("中转站来源已变更，请先成功同步账号快照；原历史财务数据保持不变")
	}
	return nil
}

// Bootstrap before derived links are reconciled or background collectors start.
// This reads local accounting inputs only; it never requests an upstream account.
func (s *Service) ObserveAccountFinancialHistory(ctx context.Context) error {
	if s.accountFinancialStore == nil {
		return nil
	}
	stations, err := s.stations.ListChannelStatisticsStations(ctx)
	if err != nil {
		return err
	}
	for _, station := range stations {
		// A previously switched endpoint may be awaiting its first complete sync.
		// Never relabel the old mirror, and do not erase its saved attribution.
		if station.FinancialSourceKey != "" && station.FinancialSourceKey != accountFinancialSourceKey(station.BaseURL) {
			continue
		}
		if err := s.observeStationFinancialBindings(ctx, station.ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) stationFinancialHistory(ctx context.Context, stationIDs []uint) (map[uint][]storage.RelayAccountFinancialBinding, error) {
	if s.accountFinancialStore == nil {
		return map[uint][]storage.RelayAccountFinancialBinding{}, nil
	}
	return s.accountFinancialStore.ListAccountFinancialBindings(ctx, stationIDs)
}

func accountFinancialSourceKey(baseURL string) string {
	normalized, err := normalizeBaseURL(baseURL)
	if err != nil {
		return ""
	}
	parsed, err := url.Parse(normalized)
	if err != nil {
		return ""
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	if parsed.Scheme == "https" && parsed.Port() == "443" || parsed.Scheme == "http" && parsed.Port() == "80" {
		host := parsed.Hostname()
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		parsed.Host = host
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	sum := sha256.Sum256([]byte(parsed.String()))
	return hex.EncodeToString(sum[:])
}

// observeStationFinancialBindings records only known local accounting inputs.
// Unknown bindings are saved as such; they never inherit another account's URL
// or a previous channel after an operator explicitly cleared a live binding.
func (s *Service) observeStationFinancialBindings(ctx context.Context, stationID uint) error {
	return s.observeStationFinancialBindingsConfirmed(ctx, stationID, false)
}

func (s *Service) observeStationFinancialBindingsConfirmed(ctx context.Context, stationID uint, confirmedMirror bool) error {
	if s.accountFinancialStore == nil {
		return nil
	}
	s.accountFinancialMu.Lock()
	defer s.accountFinancialMu.Unlock()
	station, err := s.stations.FindByIDContext(ctx, stationID)
	if err != nil {
		return err
	}
	if err := s.checkAccountFinancialSource(*station); err != nil {
		return err
	}
	if station.FinancialSourceKey == "" {
		if writer, ok := s.accountFinancialStore.(accountFinancialSourceMarkerStore); ok {
			if err := writer.SetAccountFinancialSourceKey(ctx, stationID, accountFinancialSourceKey(station.BaseURL)); err != nil {
				return err
			}
		}
	}
	accountsByStation, err := s.stations.ListChannelStatisticsAccounts(ctx, []uint{stationID})
	if err != nil {
		return err
	}
	overridesByStation, err := s.stations.ListChannelStatisticsOverrides(ctx, []uint{stationID})
	if err != nil {
		return err
	}
	channels, err := s.channelBindingCandidates(ctx, nil)
	if err != nil {
		return err
	}
	rates := map[uint][]storage.RateSnapshot{}
	if s.rates != nil {
		ids := make([]uint, 0, len(channels))
		for _, channel := range channels {
			ids = append(ids, channel.ID)
		}
		rates, err = s.rates.ListByChannelsContext(ctx, ids)
		if err != nil {
			return err
		}
	}
	input := channelStatisticsStation{id: stationID, baseURL: station.BaseURL, accounts: relayAccountsFromStatistics(accountsByStation[stationID]), overrides: relayOverridesFromStatistics(overridesByStation[stationID])}
	bindings := channelStatisticsStationBindings(channels, input, rates)
	previous, err := s.accountFinancialStore.ListAccountFinancialBindings(ctx, []uint{stationID})
	if err != nil {
		return err
	}
	deleted := make(map[int64]bool)
	if !confirmedMirror {
		for _, record := range previous[stationID] {
			if record.SourceKey == accountFinancialSourceKey(station.BaseURL) && record.ValidUntil == nil && record.DeletedAt != nil {
				deleted[record.AccountExternalID] = true
			}
		}
	}
	observed := make([]storage.RelayAccountFinancialBinding, 0, len(input.accounts))
	live := make([]int64, 0, len(input.accounts))
	for _, account := range input.accounts {
		if deleted[account.ExternalID] {
			continue
		}
		live = append(live, account.ExternalID)
		record := storage.RelayAccountFinancialBinding{RelayStationID: stationID, SourceKey: accountFinancialSourceKey(station.BaseURL), AccountExternalID: account.ExternalID, UserChargeExcluded: account.UserChargeExcluded, Evidence: "unbound"}
		if binding, ok := bindings[account.ExternalID]; ok {
			channelID := binding.ChannelID
			record.MonitorChannelID = &channelID
			record.UpstreamGroup = financialGroupName(binding.Mode, binding.GroupName)
			record.CostMultiplier = binding.Multiplier
			record.Evidence = binding.Mode
			if record.Evidence == "" {
				record.Evidence = "exact_host"
			}
		}
		observed = append(observed, record)
	}
	return s.accountFinancialStore.ObserveAccountFinancialBindings(ctx, stationID, accountFinancialSourceKey(station.BaseURL), observed, live, time.Now().UTC())
}

func (s *Service) markAccountFinancialDeleted(ctx context.Context, station storage.RelayStation, accountID int64) error {
	if s.accountFinancialStore == nil {
		return nil
	}
	// Generate the deletion time only after acquiring the observation lock. A
	// delayed observer must never clear a successful deletion using a newer time.
	s.accountFinancialMu.Lock()
	defer s.accountFinancialMu.Unlock()
	return s.accountFinancialStore.MarkAccountFinancialDeleted(ctx, station.ID, accountFinancialSourceKey(station.BaseURL), accountID, time.Now().UTC())
}

func financialBindingsForStation(station channelStatisticsStation) []storage.RelayAccountFinancialBinding {
	source := accountFinancialSourceKey(station.baseURL)
	records := make([]storage.RelayAccountFinancialBinding, 0, len(station.financialBindings))
	for _, binding := range station.financialBindings {
		if binding.RelayStationID == station.id && binding.SourceKey == source && binding.ValidUntil == nil {
			records = append(records, binding)
		}
	}
	sort.Slice(records, func(i, j int) bool { return records[i].AccountExternalID < records[j].AccountExternalID })
	return records
}

// An explicit successful deletion stays authoritative even if the following
// snapshot refresh failed and left its old account row in the disposable mirror.
func financialLiveAccounts(station channelStatisticsStation) []storage.RelayAccount {
	deleted := make(map[int64]bool)
	for _, record := range financialBindingsForStation(station) {
		if record.DeletedAt != nil {
			deleted[record.AccountExternalID] = true
		}
	}
	if len(deleted) == 0 {
		return station.accounts
	}
	result := make([]storage.RelayAccount, 0, len(station.accounts))
	for _, account := range station.accounts {
		if !deleted[account.ExternalID] {
			result = append(result, account)
		}
	}
	return result
}

// Only identities absent from the live mirror can supply a frozen binding.
// A live account's present operator choice always takes precedence.
func withHistoricalFinancialBindings(channels []storage.Channel, station channelStatisticsStation, bindings map[int64]channelUsageCostBinding) map[int64]channelUsageCostBinding {
	live := make(map[int64]bool, len(station.accounts))
	for _, account := range financialLiveAccounts(station) {
		live[account.ExternalID] = true
	}
	knownChannels := make(map[uint]bool, len(channels))
	for _, channel := range channels {
		knownChannels[channel.ID] = true
	}
	for _, record := range financialBindingsForStation(station) {
		if live[record.AccountExternalID] {
			continue
		}
		// Remove a surviving cost override first: the captured financial identity is
		// authoritative for a removed account and freezes its confirmed multiplier.
		delete(bindings, record.AccountExternalID)
		if record.MonitorChannelID == nil || !knownChannels[*record.MonitorChannelID] {
			continue
		}
		bindings[record.AccountExternalID] = channelUsageCostBinding{ChannelID: *record.MonitorChannelID, Mode: record.Evidence, GroupName: record.UpstreamGroup, Multiplier: record.CostMultiplier}
	}
	return bindings
}

func stationFinancialExclusions(station channelStatisticsStation) map[int64]struct{} {
	excluded := make(map[int64]struct{})
	live := make(map[int64]bool, len(station.accounts))
	for _, account := range financialLiveAccounts(station) {
		live[account.ExternalID] = true
		if account.UserChargeExcluded {
			excluded[account.ExternalID] = struct{}{}
		}
	}
	for _, record := range financialBindingsForStation(station) {
		if !live[record.AccountExternalID] && record.UserChargeExcluded {
			excluded[record.AccountExternalID] = struct{}{}
		}
	}
	return excluded
}

// Derived relay-account groups contain operational account names, not financial
// identity. The confirmed channel and numeric multiplier are sufficient. Preserve
// explicit operator groups within the storage bound; hash legacy oversize values
// rather than let one valid old configuration block startup or account deletion.
func financialGroupName(mode, name string) string {
	if mode != "channel_group" {
		return ""
	}
	if strings.HasPrefix(name, "group-sha256:") && len(name) == len("group-sha256:")+64 {
		return name
	}
	if len(name) <= storage.MaxRelayAccountFinancialGroupBytes && utf8.ValidString(name) && strings.IndexFunc(name, unicode.IsControl) < 0 {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return "group-sha256:" + hex.EncodeToString(sum[:])
}

func financialBindingRecord(station channelStatisticsStation, accountID int64, binding channelUsageCostBinding, bound, excluded bool) storage.RelayAccountUsageArchive {
	record := storage.RelayAccountUsageArchive{RelayStationID: station.id, SourceKey: accountFinancialSourceKey(station.baseURL), AccountExternalID: accountID, UserChargeExcluded: excluded, Evidence: "unbound"}
	if bound {
		id := binding.ChannelID
		record.MonitorChannelID = &id
		record.UpstreamGroup = financialGroupName(binding.Mode, binding.GroupName)
		record.CostMultiplier = binding.Multiplier
		record.Evidence = binding.Mode
		if record.Evidence == "" {
			record.Evidence = "exact_host"
		}
	}
	for _, observed := range financialBindingsForStation(station) {
		if observed.AccountExternalID == accountID && observed.ID > 0 && sameFinancialAttribution(record, observed) {
			id := observed.ID
			record.BindingID = &id
			break
		}
	}
	return record
}

func sameFinancialAttribution(archive storage.RelayAccountUsageArchive, binding storage.RelayAccountFinancialBinding) bool {
	channelEqual := (archive.MonitorChannelID == nil && binding.MonitorChannelID == nil) || (archive.MonitorChannelID != nil && binding.MonitorChannelID != nil && *archive.MonitorChannelID == *binding.MonitorChannelID)
	multiplierEqual := (archive.CostMultiplier == nil && binding.CostMultiplier == nil) || (archive.CostMultiplier != nil && binding.CostMultiplier != nil && *archive.CostMultiplier == *binding.CostMultiplier)
	return channelEqual && multiplierEqual && financialGroupName(archive.Evidence, archive.UpstreamGroup) == financialGroupName(binding.Evidence, binding.UpstreamGroup) && archive.UserChargeExcluded == binding.UserChargeExcluded && archive.Evidence == binding.Evidence
}

// SetAccountCostOverrides serializes local attribution edits with deletion and
// snapshot replacement. Prior confirmed values are retained before any change.
// A nil override clears only the current operator override, not durable history.
func (s *Service) SetAccountCostOverrides(ctx context.Context, stationID uint, accountIDs []int64, override *storage.RelayAccountCostOverride) error {
	s.dynamicMonitorMu.Lock()
	defer s.dynamicMonitorMu.Unlock()
	if len(accountIDs) == 0 || len(accountIDs) > 100 {
		return errors.New("请选择 1 到 100 个账号")
	}
	for _, id := range accountIDs {
		if id <= 0 {
			return errors.New("无效的账号 ID")
		}
	}
	station, err := s.stations.FindByIDContext(ctx, stationID)
	if err != nil {
		return errors.New("中转站不存在")
	}
	if err := s.checkAccountFinancialSource(*station); err != nil {
		return err
	}
	if override != nil {
		switch override.Mode {
		case "channel_group":
			if override.MonitorChannelID == nil || *override.MonitorChannelID == 0 || strings.TrimSpace(override.UpstreamGroup) == "" {
				return errors.New("渠道分组绑定必须选择渠道和分组")
			}
		case "manual":
			if override.ManualMultiplier == nil || !validChannelUsageAmount(*override.ManualMultiplier) {
				return errors.New("手工倍率必须是非负数")
			}
		default:
			return errors.New("成本绑定模式必须是 channel_group 或 manual")
		}
	}
	if err := s.observeStationFinancialBindings(ctx, stationID); err != nil {
		return errors.New("保存原历史财务关联失败，未修改成本绑定")
	}
	if override != nil {
		accounts, err := s.stations.ListAccounts(stationID)
		if err != nil {
			return errors.New("读取账号快照失败，未修改成本绑定")
		}
		history, err := s.stationFinancialHistory(ctx, []uint{stationID})
		if err != nil {
			return errors.New("读取历史财务关联失败，未修改成本绑定")
		}
		live := make(map[int64]bool, len(accounts))
		input := channelStatisticsStation{id: stationID, baseURL: station.BaseURL, accounts: accounts, financialBindings: history[stationID]}
		for _, account := range financialLiveAccounts(input) {
			live[account.ExternalID] = true
		}
		for _, id := range accountIDs {
			if !live[id] {
				return errors.New("账号不存在或快照已过期，请先刷新后重试")
			}
		}
	}
	s.accountFinancialMu.Lock()
	commitErr := func() error {
		for _, id := range uniqueAccountIDs(accountIDs) {
			if override == nil {
				if err := s.stations.DeleteCostOverride(stationID, id); err != nil {
					return errors.New("清除成本绑定失败，请刷新后重试")
				}
			} else {
				value := *override
				value.ID = 0
				value.RelayStationID = stationID
				value.RelayAccountExternalID = id
				if err := s.stations.UpsertCostOverride(&value); err != nil {
					return errors.New("保存成本绑定失败，请刷新后重试")
				}
			}
		}
		return nil
	}()
	s.accountFinancialMu.Unlock()
	if commitErr != nil {
		return commitErr
	}
	if err := s.ReconcileManualChannelLinks(); err != nil {
		return errors.New("成本绑定已更新，但同步历史财务关联失败，请重试同步")
	}
	return s.observeStationFinancialBindings(ctx, stationID)
}

// Financial archives are evidence at their original query and capture time.
// They never satisfy a new collection after upstream failure or get added
// together across overlapping today/7d/30d windows.
func (s *Service) AccountUsageArchives(ctx context.Context, stationID uint, accountID int64, limit int) ([]storage.RelayAccountUsageArchive, error) {
	if s.accountFinancialStore == nil || accountID <= 0 || limit < 1 || limit > 200 {
		return nil, errors.New("账号财务归档参数无效")
	}
	station, err := s.stations.FindByIDContext(ctx, stationID)
	if err != nil {
		return nil, err
	}
	return s.accountFinancialStore.ListAccountUsageArchives(ctx, stationID, accountFinancialSourceKey(station.BaseURL), accountID, limit)
}
