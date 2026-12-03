package api

import "github.com/guliansheng/gateway-ops/internal/storage"

// relayOverviewRateChannelIDs includes both visible channels and mapping-only
// channels. Preserve first occurrence to keep queries deterministic, without
// multiplying SQL parameters for shared mappings.
func relayOverviewRateChannelIDs(channels []storage.Channel, mappings []storage.RelayChannelMapping) []uint {
	ids := make([]uint, 0, len(channels)+len(mappings))
	seen := make(map[uint]struct{}, cap(ids))
	add := func(id uint) {
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, channel := range channels {
		add(channel.ID)
	}
	for _, mapping := range mappings {
		if mapping.MonitorChannelID != nil && mapping.UpstreamGroup != "" {
			add(*mapping.MonitorChannelID)
		}
	}
	return ids
}

func relayOverviewRateViews(channels []storage.Channel, rates map[uint][]storage.RateSnapshot) ([]monitorChannelOption, map[uint]map[string]storage.RateSnapshot) {
	byGroup := make(map[uint]map[string]storage.RateSnapshot, len(rates))
	for id, list := range rates {
		byGroup[id] = make(map[string]storage.RateSnapshot, len(list))
		for _, rate := range list {
			byGroup[id][rate.ModelName] = rate
		}
	}
	options := make([]monitorChannelOption, 0, len(channels))
	for _, channel := range channels {
		groupNames := make([]string, 0, len(rates[channel.ID]))
		for _, rate := range rates[channel.ID] {
			groupNames = append(groupNames, rate.ModelName)
		}
		options = append(options, monitorChannelOption{
			ID: channel.ID, Name: channel.Name, Type: string(channel.Type), Groups: groupNames,
		})
	}
	return options, byGroup
}

// Index links once instead of scanning every station link for every group.
// Appending in source order preserves the existing group channel order.
func relayOverviewLinksByGroup(links []storage.RelayChannelGroup) map[uint][]storage.RelayChannelGroup {
	result := make(map[uint][]storage.RelayChannelGroup)
	for _, link := range links {
		result[link.RelayGroupID] = append(result[link.RelayGroupID], link)
	}
	return result
}
