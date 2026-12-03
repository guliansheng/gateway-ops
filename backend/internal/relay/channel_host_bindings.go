package relay

import (
	"context"
	"strings"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// All local candidates participate in automatic attribution, even when a caller
// requests only one channel (for example, manual balance settlement). A filtered
// view must not turn an ambiguous endpoint into a unique match.
func (s *Service) channelBindingCandidates(ctx context.Context, requested []storage.Channel) ([]storage.Channel, error) {
	if s.channels == nil {
		return requested, nil
	}
	return s.channels.ListForStatistics(ctx)
}

func requestedChannelUsageBindings(channels []storage.Channel, bindings map[int64]channelUsageCostBinding) map[int64]channelUsageCostBinding {
	requested := make(map[uint]bool, len(channels))
	for _, channel := range channels {
		requested[channel.ID] = true
	}
	for accountID, binding := range bindings {
		if !requested[binding.ChannelID] {
			delete(bindings, accountID)
		}
	}
	return bindings
}

func automaticCostOverrideMatchesAccount(item storage.RelayAccountCostOverride, account storage.RelayAccount, channels []storage.Channel) bool {
	if item.Mode != "auto_link" || item.MonitorChannelID == nil || strings.TrimSpace(item.UpstreamGroup) == "" ||
		account.ExternalID != item.RelayAccountExternalID || account.RelayStationID != item.RelayStationID {
		return false
	}
	manual := make([]storage.Channel, 0, len(channels))
	for _, channel := range channels {
		if channel.BalanceMode == storage.BalanceModeManual {
			manual = append(manual, channel)
		}
	}
	channelID, ok := uniqueChannelForAccountBaseURL(manual, account.BaseURL)
	return ok && channelID == *item.MonitorChannelID
}

func automaticCostOverrideRateMatches(item storage.RelayAccountCostOverride, rate storage.RateSnapshot) bool {
	return item.MonitorChannelID != nil && rate.ChannelID == *item.MonitorChannelID &&
		rate.ModelName == item.UpstreamGroup && validChannelUsageAmount(rate.Ratio) &&
		rate.Source == storage.RateSnapshotSourceRelayAccount &&
		rate.RelayStationID != nil && *rate.RelayStationID == item.RelayStationID &&
		rate.RelayAccountExternalID != nil && *rate.RelayAccountExternalID == item.RelayAccountExternalID
}

// Invalid derived overrides are absent, not operator overrides with unknown
// cost. This preserves an independently observed upstream cost on the account.
func validAutomaticCostOverrides(channels []storage.Channel, accounts []storage.RelayAccount, overrides []storage.RelayAccountCostOverride, rates map[uint][]storage.RateSnapshot) []storage.RelayAccountCostOverride {
	accountByID := make(map[int64]storage.RelayAccount, len(accounts))
	for _, account := range accounts {
		accountByID[account.ExternalID] = account
	}
	result := make([]storage.RelayAccountCostOverride, 0, len(overrides))
	for _, item := range overrides {
		if item.Mode != "auto_link" {
			result = append(result, item)
			continue
		}
		account, ok := accountByID[item.RelayAccountExternalID]
		if !ok || !automaticCostOverrideMatchesAccount(item, account, channels) {
			continue
		}
		for _, rate := range rates[*item.MonitorChannelID] {
			if automaticCostOverrideRateMatches(item, rate) {
				result = append(result, item)
				break
			}
		}
	}
	return result
}

// Risk and per-account usage share the same validation. No extra query is made
// when there are no automatically generated overrides, and rates are batched.
func (s *Service) validatedAccountCostOverrides(accounts []storage.RelayAccount, overrides []storage.RelayAccountCostOverride, rateCache map[uint][]storage.RateSnapshot) ([]storage.RelayAccountCostOverride, error) {
	ids := make([]uint, 0)
	seen := make(map[uint]bool)
	hasAutomatic := false
	for _, item := range overrides {
		if item.Mode == "auto_link" {
			hasAutomatic = true
			if item.MonitorChannelID != nil && !seen[*item.MonitorChannelID] {
				seen[*item.MonitorChannelID] = true
				ids = append(ids, *item.MonitorChannelID)
			}
		}
	}
	if !hasAutomatic {
		return overrides, nil
	}
	var channels []storage.Channel
	if s.channels != nil {
		var err error
		channels, err = s.channels.ListForStatistics(context.Background())
		if err != nil {
			return nil, err
		}
	}
	if s.rates != nil && len(ids) > 0 {
		rates, err := s.rates.ListByChannels(ids)
		if err != nil {
			return nil, err
		}
		for id, list := range rates {
			rateCache[id] = list
		}
	}
	return validAutomaticCostOverrides(channels, accounts, overrides, rateCache), nil
}
