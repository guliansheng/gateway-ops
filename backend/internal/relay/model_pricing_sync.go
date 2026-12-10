package relay

import (
	"context"
	"sort"
	"strings"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

type remoteGroupModelAllowlist struct {
	Enabled bool     `json:"enabled"`
	Models  []string `json:"models"`
}

// publicPricingSyncInput hashes only stable pricing/discovery dependencies, not
// inventory timestamps, live concurrency, probe costs, tokens or telemetry. The
// persisted price scope stays unchanged; this private hash only decides whether
// an ordinary inventory sync must invalidate an in-flight price collection.
func publicPricingSyncInput(config publicPricingConfig, groups []remoteGroup, accounts []remoteAccount) string {
	publicGroups := make(map[int64]bool, len(config.groups))
	for _, group := range config.groups {
		publicGroups[group.ExternalID] = true
	}
	allowlists := make(map[int64]remoteGroupModelAllowlist, len(publicGroups))
	for _, group := range groups {
		if publicGroups[group.ID] && group.ModelAllowlist.Enabled {
			models := make([]string, len(group.ModelAllowlist.Models))
			for i, model := range group.ModelAllowlist.Models {
				models[i] = strings.ToLower(model)
			}
			models = uniqueStrings(models)
			sort.Strings(models)
			allowlists[group.ID] = remoteGroupModelAllowlist{Enabled: true, Models: models}
		}
	}
	byID := make(map[int64]remoteAccount, len(accounts))
	relevant := make(map[int64]bool)
	pending := make([]int64, 0)
	for _, account := range accounts {
		byID[account.ID] = account
		for _, groupID := range account.GroupIDs {
			if publicGroups[groupID] && !relevant[account.ID] {
				relevant[account.ID] = true
				pending = append(pending, account.ID)
			}
		}
	}
	// Parent credentials/model mappings may feed a child model directory even
	// when that parent has no public group. Traverse once, including cycles.
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		account := byID[id]
		if account.ParentAccountID != nil && !relevant[*account.ParentAccountID] {
			relevant[*account.ParentAccountID] = true
			pending = append(pending, *account.ParentAccountID)
		}
	}
	type accountInput struct {
		ID, ParentID           int64
		Platform, Type, Status string
		BaseURL                string
		Schedulable, Mixed     bool
		GroupIDs               []int64
		ModelMapping           any
	}
	inputs := make([]accountInput, 0, len(relevant))
	for _, account := range accounts {
		if !relevant[account.ID] {
			continue
		}
		ids := make(map[int64]bool)
		for _, id := range account.GroupIDs {
			if publicGroups[id] {
				ids[id] = true
			}
		}
		groupIDs := make([]int64, 0, len(ids))
		for id := range ids {
			groupIDs = append(groupIDs, id)
		}
		sort.Slice(groupIDs, func(i, j int) bool { return groupIDs[i] < groupIDs[j] })
		parentID := int64(0)
		if account.ParentAccountID != nil {
			parentID = *account.ParentAccountID
		}
		mixed, _ := account.Extra["mixed_scheduling"].(bool)
		inputs = append(inputs, accountInput{
			ID: account.ID, ParentID: parentID, Platform: account.Platform, Type: account.Type,
			Status: account.Status, Schedulable: account.Schedulable, BaseURL: account.Credentials.BaseURL,
			Mixed: mixed, GroupIDs: groupIDs, ModelMapping: account.Credentials.Raw["model_mapping"],
		})
	}
	sort.Slice(inputs, func(i, j int) bool { return inputs[i].ID < inputs[j].ID })
	return pricingScopeHash(struct {
		Scopes     map[uint]string
		Allowlists map[int64]remoteGroupModelAllowlist
		Accounts   []accountInput
	}{config.scopes, allowlists, inputs})
}

// Caller holds publicPricingConfigMu across the inventory commit and this check.
// The first sync and failed local reads are conservative invalidations. Later
// identical snapshots preserve the price cache, revision and retry deadline, so
// a collection can finish even when sync runs more often than price discovery.
func (s *Service) invalidatePublicPricingAfterSync(ctx context.Context, stationID uint, groups []remoteGroup, accounts []remoteAccount) {
	config, err := s.loadPublicPricingConfig(ctx, stationID)
	if err != nil {
		s.invalidatePublicPricingDependencies(stationID)
		delete(s.publicPricingSyncInputs, stationID)
		delete(s.publicPricingDiscoveryInputs, stationID)
		delete(s.publicPricingDirectories, stationID)
		delete(s.publicPricingCompletedInputs, stationID)
		s.invalidatePublicModelPricing(stationID)
		return
	}
	// Directory dependencies deliberately exclude channel prices and group rates.
	// Those changes require recomputing prices, not another upstream model scan.
	if s.publicPricingDiscoveryInputs == nil {
		s.publicPricingDiscoveryInputs = make(map[uint]map[uint]string)
	}
	discovery := make(map[uint]string, len(config.groups))
	for _, group := range config.groups {
		single := config
		single.groups = []storage.RelayGroup{group}
		single.scopes = map[uint]string{group.ID: publicPricingDirectoryScope(config, group)}
		discovery[group.ID] = publicPricingSyncInput(single, groups, accounts)
	}
	s.publicPricingDiscoveryInputs[stationID] = discovery
	s.observePublicPricingDependencies(config)
	input := publicPricingSyncInput(config, groups, accounts)
	if s.publicPricingSyncInputs[stationID] == input {
		return
	}
	if s.publicPricingSyncInputs == nil {
		s.publicPricingSyncInputs = make(map[uint]string)
	}
	s.publicPricingSyncInputs[stationID] = input
	s.invalidatePublicModelPricing(stationID)
}
