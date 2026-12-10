package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

type pricingAvailabilitySnapshot struct {
	Models []string                 `json:"models"`
	Group  PublicPricingGroup       `json:"group"`
	Items  []PublicModelPricingItem `json:"items"`
}

type publicPricingConfig struct {
	station  storage.RelayStation
	groups   []storage.RelayGroup
	channels []storage.RelayChannel
	links    []storage.RelayChannelGroup
	scopes   map[uint]string
}

func (s *Service) loadPublicPricingConfig(ctx context.Context, stationID uint) (publicPricingConfig, error) {
	station, err := s.stations.FindByIDContext(ctx, stationID)
	if err != nil {
		return publicPricingConfig{}, err
	}
	groups, err := s.stations.ListGroupsContext(ctx, stationID)
	if err != nil {
		return publicPricingConfig{}, err
	}
	channels, err := s.stations.ListChannelsContext(ctx, stationID)
	if err != nil {
		return publicPricingConfig{}, err
	}
	links, err := s.stations.ListLinksContext(ctx, stationID)
	if err != nil {
		return publicPricingConfig{}, err
	}
	config := publicPricingConfig{station: *station, groups: publicPricingGroups(groups), channels: channels, links: links, scopes: make(map[uint]string)}
	for _, group := range config.groups {
		config.scopes[group.ID] = publicPricingGroupScope(config.station, group, config.channels, config.links)
	}
	return config, nil
}

func (s *Service) publicPricingConfigCurrent(ctx context.Context, expected publicPricingConfig) bool {
	current, err := s.loadPublicPricingConfig(ctx, expected.station.ID)
	if err != nil || len(current.scopes) != len(expected.scopes) {
		return false
	}
	for id, scope := range expected.scopes {
		if current.scopes[id] != scope {
			return false
		}
	}
	return true
}

func publicPricingGroupScope(station storage.RelayStation, group storage.RelayGroup, channels []storage.RelayChannel, links []storage.RelayChannelGroup) string {
	// Local classification does not affect gateway model discovery or pricing.
	// Keep the old hash shape with an empty classification for compatibility
	// with snapshots collected before a group received a local model type.
	group.ModelTypesJSON = ""
	return publicPricingGroupScopeWithModelTypes(station, group, channels, links)
}

func publicPricingGroupScopeWithModelTypes(station storage.RelayStation, group storage.RelayGroup, channels []storage.RelayChannel, links []storage.RelayChannelGroup) string {
	linked := make(map[uint]bool)
	for _, link := range links {
		if link.RelayGroupID == group.ID {
			linked[link.RelayChannelID] = true
		}
	}
	channelConfigs := make([]any, 0)
	for _, channel := range channels {
		if !activeStatus(channel.Status) {
			continue
		}
		if linked[channel.ID] {
			channelConfigs = append(channelConfigs, struct {
				ID                                   uint
				ExternalID                           int64
				Name, Status, BillingSource, Pricing string
				ApplyStats                           bool
			}{channel.ID, channel.ExternalID, channel.Name, channel.Status, channel.BillingModelSource, channel.PricingJSON, channel.ApplyPricingToAccountStats})
		}
	}
	type groupConfig struct {
		ID                            uint
		ExternalID                    int64
		Name, Platform, Status        string
		Exclusive, OAuthOnly, Enabled bool
		Rate                          float64
		AllowImage, IndependentImage  bool
		ImageMultiplier               float64
		Image1K, Image2K, Image4K     *float64
		ModelTypes                    string
	}
	return pricingScopeHash(struct {
		StationID           uint
		BaseURL, Credential string
		Group               groupConfig
		Channels            []any
	}{station.ID, strings.TrimRight(station.BaseURL, "/"), station.APIKeyCipher, groupConfig{group.ID, group.ExternalID, group.Name, group.Platform, group.Status, group.IsExclusive, group.RequireOAuthOnly, group.ModelPricingEnabled, group.RateMultiplier, group.AllowImageGeneration, group.ImageRateIndependent, group.ImageRateMultiplier, group.ImagePrice1K, group.ImagePrice2K, group.ImagePrice4K, group.ModelTypesJSON}, channelConfigs})
}

func pricingScopeHash(value any) string {
	body, _ := json.Marshal(value)
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// Only the local model classification may differ in this legacy fallback. All
// station, credential, group visibility, rate and channel pricing fields remain
// exact; a missing current scope must never restore arbitrary group history.
func (s *Service) loadCompatiblePublicPricingSnapshot(ctx context.Context, config publicPricingConfig, group storage.RelayGroup, now time.Time) (*storage.RelayPublicPricingSnapshot, error) {
	scope := config.scopes[group.ID]
	row, err := s.publicPricingSnapshotStore.LoadPublicPricingSnapshot(ctx, config.station.ID, group.ID, scope, now)
	if err != nil {
		return nil, err
	}
	legacyScope := publicPricingGroupScopeWithModelTypes(config.station, group, config.channels, config.links)
	if legacyScope == scope {
		return row, nil
	}
	legacy, err := s.publicPricingSnapshotStore.LoadPublicPricingSnapshot(ctx, config.station.ID, group.ID, legacyScope, now)
	if err != nil {
		return nil, err
	}
	if legacy != nil && (row == nil || legacy.SnapshotAt.After(row.SnapshotAt)) {
		return legacy, nil
	}
	return row, nil
}

func (s *Service) publicPricingAvailability(ctx context.Context, config publicPricingConfig) (map[uint]map[string]struct{}, []string, map[uint]time.Time, map[uint]time.Time, map[uint]bool, map[uint]string, map[uint][]PublicModelPricingItem, error) {
	station, groups := config.station, config.groups
	available := make(map[uint]map[string]struct{}, len(groups))
	updated := make(map[uint]time.Time, len(groups))
	previousUpdated := make(map[uint]time.Time, len(groups))
	stale := make(map[uint]bool, len(groups))
	scopes := make(map[uint]string, len(groups))
	previousItems := make(map[uint][]PublicModelPricingItem, len(groups))
	for _, group := range groups {
		scope := config.scopes[group.ID]
		scopes[group.ID] = scope
		if s.publicPricingSnapshotStore == nil {
			continue
		}
		row, loadErr := s.loadCompatiblePublicPricingSnapshot(ctx, config, group, time.Now().UTC())
		if loadErr != nil {
			// A failed local read is not an authoritative missing history. Abort
			// this refresh before any save/publication so the whole cache survives.
			return nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("load public pricing history: %w", loadErr)
		}
		if row == nil {
			continue
		}
		var payload pricingAvailabilitySnapshot
		if json.Unmarshal([]byte(row.Payload), &payload) != nil || len(payload.Models) > 20000 || payload.Group.ID != group.ID || payload.Group.Name == "" {
			continue
		}
		models := make(map[string]struct{}, len(payload.Models))
		valid := true
		for _, model := range payload.Models {
			model = strings.TrimSpace(model)
			if model == "" || strings.Contains(model, "*") {
				valid = false
				break
			}
			models[model] = struct{}{}
		}
		if !valid {
			continue
		}
		available[group.ID] = models
		updated[group.ID] = row.SnapshotAt
		previousUpdated[group.ID] = row.SnapshotAt
		if len(payload.Items) > 20000 {
			continue
		}
		for _, item := range payload.Items {
			if item.Model == "" || item.StationID != station.ID || item.ChannelID < 0 {
				continue
			}
			item.Groups = []string{group.Name}
			item.GroupIDs = []uint{group.ID}
			previousItems[group.ID] = append(previousItems[group.ID], item)
		}
	}

	fresh, failed, err := s.fetchAvailableGroupModelsDetailed(ctx, groups)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, nil, err
	}
	warnings := make([]string, 0, len(failed))
	now := time.Now().UTC()
	for _, group := range groups {
		if _, failedGroup := failed[group.ID]; failedGroup {
			stale[group.ID] = true
			warnings = append(warnings, fmt.Sprintf("分组「%s」价格暂未读取完整。", group.Name))
			if _, hasHistory := available[group.ID]; !hasHistory {
				available[group.ID] = map[string]struct{}{}
			}
			updated[group.ID] = previousUpdated[group.ID]
			continue
		}
		available[group.ID] = fresh[group.ID]
		updated[group.ID] = now
	}
	sort.Strings(warnings)
	return available, warnings, updated, previousUpdated, stale, scopes, previousItems, nil
}

func persistFreshGroupPricingSnapshots(ctx context.Context, store publicPricingSnapshotStore, station storage.RelayStation, groups []storage.RelayGroup, availability map[uint]map[string]struct{}, items []PublicModelPricingItem, scopes map[uint]string, updated map[uint]time.Time, stale map[uint]bool) error {
	if store == nil {
		return nil
	}
	byGroup := make(map[uint][]PublicModelPricingItem, len(groups))
	for _, item := range items {
		for _, id := range item.GroupIDs {
			copy := item
			copy.Groups = append([]string(nil), item.Groups...)
			copy.GroupIDs = nil
			byGroup[id] = append(byGroup[id], copy)
		}
	}
	for _, group := range groups {
		if stale[group.ID] || updated[group.ID].IsZero() {
			continue
		}
		groupItems := byGroup[group.ID]
		for index := range groupItems {
			groupItems[index].Groups = []string{group.Name}
		}
		payload, err := json.Marshal(pricingAvailabilitySnapshot{Models: sortedKeysFromSet(availability[group.ID]), Group: PublicPricingGroup{ID: group.ID, Name: group.Name, RateMultiplier: group.RateMultiplier, UpdatedAt: updated[group.ID]}, Items: groupItems})
		if err != nil {
			return err
		}
		if err := store.SavePublicPricingSnapshot(ctx, storage.RelayPublicPricingSnapshot{RelayStationID: station.ID, GroupID: group.ID, ScopeHash: scopes[group.ID], Version: 1, Payload: string(payload), SnapshotAt: updated[group.ID]}); err != nil {
			return err
		}
	}
	return nil
}

func sortedKeysFromSet(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func mergeFailedGroupPricingItems(fresh []PublicModelPricingItem, groups []storage.RelayGroup, stale map[uint]bool, previous map[uint][]PublicModelPricingItem) []PublicModelPricingItem {
	groupNames := make(map[uint]string, len(groups))
	for _, group := range groups {
		groupNames[group.ID] = group.Name
	}
	result := make([]PublicModelPricingItem, 0, len(fresh))
	for _, item := range fresh {
		ids := make([]uint, 0, len(item.GroupIDs))
		for _, id := range item.GroupIDs {
			if !stale[id] {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			continue
		}
		item.GroupIDs = ids
		item.Groups = groupNamesForIDs(ids, groupNames)
		result = append(result, item)
	}
	for id, isStale := range stale {
		if !isStale {
			continue
		}
		for _, item := range previous[id] {
			item.GroupIDs = []uint{id}
			item.Groups = groupNamesForIDs(item.GroupIDs, groupNames)
			result = append(result, item)
		}
	}
	return coalescePricingItems(result, groupNames)
}

func groupNamesForIDs(ids []uint, names map[uint]string) []string {
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		if name := names[id]; name != "" {
			result = append(result, name)
		}
	}
	return uniquePricingGroupNames(result)
}

func coalescePricingItems(items []PublicModelPricingItem, groupNames map[uint]string) []PublicModelPricingItem {
	byKey := make(map[string]int, len(items))
	result := make([]PublicModelPricingItem, 0, len(items))
	for _, item := range items {
		groupIDs := append([]uint(nil), item.GroupIDs...)
		item.GroupIDs, item.Groups = nil, nil
		encoded, _ := json.Marshal(item)
		key := string(encoded)
		index, ok := byKey[key]
		if !ok {
			byKey[key] = len(result)
			item.GroupIDs = groupIDs
			result = append(result, item)
			continue
		}
		result[index].GroupIDs = append(result[index].GroupIDs, groupIDs...)
	}
	for index := range result {
		ids := uniqueUintIDs(result[index].GroupIDs)
		result[index].GroupIDs = ids
		result[index].Groups = groupNamesForIDs(ids, groupNames)
	}
	// Completion order differs between independent group workers. Keep the
	// public row order stable across refreshes, failures and restart restores.
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].Company != result[j].Company {
			return result[i].Company < result[j].Company
		}
		if result[i].Model != result[j].Model {
			return result[i].Model < result[j].Model
		}
		return result[i].ChannelName < result[j].ChannelName
	})
	return result
}

func uniqueUintIDs(ids []uint) []uint {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[uint]bool, len(ids))
	result := make([]uint, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			result = append(result, id)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result
}

func (s *Service) loadPublicPricingSnapshotView(ctx context.Context, stationID uint) (PublicModelPricing, error) {
	s.publicPricingConfigMu.Lock()
	config, err := s.loadPublicPricingConfig(ctx, stationID)
	s.publicPricingConfigMu.Unlock()
	if err != nil {
		return PublicModelPricing{}, err
	}
	return s.loadPublicPricingViewFromConfig(ctx, config)
}

func (s *Service) loadPublicPricingViewFromConfig(ctx context.Context, config publicPricingConfig) (PublicModelPricing, error) {
	station, groups := config.station, config.groups
	stationID := station.ID
	items := make([]PublicModelPricingItem, 0)
	groupNames := make(map[uint]string, len(groups))
	groupModels := make(map[uint]map[string]struct{}, len(groups))
	publicGroups := make([]PublicPricingGroup, 0, len(groups))
	updatedAt := time.Time{}
	stale := false
	now := time.Now().UTC()
	for _, group := range groups {
		groupNames[group.ID] = group.Name
		var groupTime time.Time
		var groupItems []PublicModelPricingItem
		if s.publicPricingSnapshotStore != nil {
			row, loadErr := s.loadCompatiblePublicPricingSnapshot(ctx, config, group, now)
			if loadErr != nil {
				return PublicModelPricing{}, fmt.Errorf("restore public pricing history: %w", loadErr)
			}
			if row != nil {
				var payload pricingAvailabilitySnapshot
				if json.Unmarshal([]byte(row.Payload), &payload) != nil || payload.Group.ID != group.ID || payload.Group.Name != group.Name || len(payload.Items) > 20000 || len(payload.Models) > 20000 {
					return PublicModelPricing{}, fmt.Errorf("invalid public pricing history")
				}
				groupTime = row.SnapshotAt
				groupItems = payload.Items
				groupModels[group.ID] = make(map[string]struct{}, len(payload.Models))
				for _, model := range payload.Models {
					if strings.TrimSpace(model) == "" || strings.Contains(model, "*") {
						return PublicModelPricing{}, fmt.Errorf("invalid public pricing model history")
					}
					groupModels[group.ID][model] = struct{}{}
				}
				for i := range groupItems {
					if groupItems[i].StationID != stationID || strings.TrimSpace(groupItems[i].Model) == "" || groupItems[i].ChannelID < 0 {
						return PublicModelPricing{}, fmt.Errorf("invalid public pricing item history")
					}
					groupItems[i].Groups = []string{group.Name}
					groupItems[i].GroupIDs = []uint{group.ID}
				}
			}
		}
		groupStale := groupTime.IsZero() || groupTime.Before(now.Add(-publicModelPricingTTL))
		stale = stale || groupStale
		if groupTime.After(updatedAt) {
			updatedAt = groupTime
		}
		publicGroups = append(publicGroups, PublicPricingGroup{ID: group.ID, Name: group.Name, RateMultiplier: group.RateMultiplier, UpdatedAt: groupTime, Stale: groupStale})
		items = append(items, groupItems...)
	}
	// Metadata is authoritative even on first deployment with no prices yet.
	// Do not replace known public groups with an ambiguous empty placeholder.
	items = coalescePricingItems(items, groupNames)
	view := buildPublicPricingSnapshotView(station, publicGroups, items, updatedAt, stale)
	view.GroupScopes, view.GroupModels = config.scopes, groupModels
	return view, nil
}

func buildPublicPricingSnapshotView(station storage.RelayStation, groups []PublicPricingGroup, items []PublicModelPricingItem, updatedAt time.Time, stale bool) PublicModelPricing {
	models, companies, channels := map[string]struct{}{}, map[string]struct{}{}, map[string]struct{}{}
	platforms, billingModes := map[string]struct{}{}, map[string]struct{}{}
	for _, item := range items {
		models[item.Model] = struct{}{}
		companies[item.Company] = struct{}{}
		if item.ChannelID > 0 {
			channels[fmt.Sprintf("%d", item.ChannelID)] = struct{}{}
		}
		if item.Platform != "" {
			platforms[item.Platform] = struct{}{}
		}
		if item.BillingMode != "" {
			billingModes[item.BillingMode] = struct{}{}
		}
	}
	return PublicModelPricing{StationID: station.ID, StationName: station.Name, Currency: "USD", UpdatedAt: updatedAt, Items: items, PublicGroups: groups, PublicGroupsAuthoritative: true, Warnings: []string{}, Stale: stale, DataComplete: !stale, Summary: PublicModelPricingSummary{Models: len(models), Companies: len(companies), Channels: len(channels), CompaniesList: sortedKeys(companies), Platforms: sortedKeys(platforms), BillingModes: sortedKeys(billingModes)}}
}
