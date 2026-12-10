package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// These caches contain private inputs, never an effective price from another
// configuration. All directory/dependency state uses publicPricingConfigMu.
const (
	publicPricingDirectoryEntries = 256
	publicPricingDirectoryBytes   = 32 << 20
)

type publicPricingDirectory struct {
	Input       string
	Models      map[string]struct{}
	CollectedAt time.Time
}

type publicPricingDependency struct {
	Price, Directory            string
	Revision, DirectoryRevision uint64
}

func publicPricingDirectoryScope(config publicPricingConfig, group storage.RelayGroup) string {
	type channelInput struct {
		ID                    uint
		ExternalID            int64
		Status, BillingSource string
		Restrict              bool
		Mapping               map[string]map[string]string
	}
	linked := map[uint]bool{}
	for _, link := range config.links {
		if link.RelayGroupID == group.ID {
			linked[link.RelayChannelID] = true
		}
	}
	channels := make([]channelInput, 0)
	for _, channel := range config.channels {
		if !linked[channel.ID] || !activeStatus(channel.Status) {
			continue
		}
		var snapshot channelPricingSnapshot
		if err := jsonUnmarshalPricing(channel.PricingJSON, &snapshot); err != nil {
			// Invalid configurations cannot share a discovery result.
			return pricingScopeHash([]any{config.station.ID, config.station.BaseURL, config.station.APIKeyCipher, group.ID, channel.PricingJSON})
		}
		channels = append(channels, channelInput{channel.ID, channel.ExternalID, channel.Status, channel.BillingModelSource, snapshot.RestrictModels, snapshot.ModelMapping})
	}
	return pricingScopeHash([]any{config.station.ID, strings.TrimRight(config.station.BaseURL, "/"), config.station.APIKeyCipher,
		group.ID, group.ExternalID, group.Platform, group.Status, group.IsExclusive, group.RequireOAuthOnly, group.ModelPricingEnabled, channels})
}

func jsonUnmarshalPricing(body string, target *channelPricingSnapshot) error {
	if strings.TrimSpace(body) == "" {
		return nil
	}
	return json.Unmarshal([]byte(body), target)
}

func (s *Service) readPricingModelDirectory(req *http.Request, gatewayKey string) ([]string, error) {
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("读取分组模型失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		s.recordAdminReadRateLimit(req.URL.String(), gatewayKey, resp.Header.Get("Retry-After"), "pricing")
		return nil, &UpstreamRateLimitError{RetryAfter: s.monitorSourceCooldownRemaining(req.URL.String(), gatewayKey)}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 2*1024*1024 {
		return nil, errors.New("model directory exceeds size limit")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("读取分组模型失败（HTTP %d）", resp.StatusCode)
	}
	return extractPricingModelIDs(data)
}

func (s *Service) publicPricingDirectoryInput(config publicPricingConfig, group storage.RelayGroup) string {
	return pricingScopeHash([]string{publicPricingDirectoryScope(config, group), s.publicPricingDiscoveryInputs[config.station.ID][group.ID]})
}

// Observe every committed configuration, including intermediate A -> B -> A
// changes. Hash equality alone cannot protect an older request across that cycle.
func (s *Service) observePublicPricingDependencies(config publicPricingConfig) map[uint]publicPricingDependency {
	stationID := config.station.ID
	if s.publicPricingDependencies == nil {
		s.publicPricingDependencies = make(map[uint]map[uint]publicPricingDependency)
	}
	if s.publicPricingDependencies[stationID] == nil {
		s.publicPricingDependencies[stationID] = make(map[uint]publicPricingDependency)
	}
	state := s.publicPricingDependencies[stationID]
	present := map[uint]bool{}
	result := make(map[uint]publicPricingDependency, len(config.groups))
	for _, group := range config.groups {
		present[group.ID] = true
		price, directory := config.scopes[group.ID], s.publicPricingDirectoryInput(config, group)
		previous := state[group.ID]
		if previous.Price != price || previous.Directory != directory {
			previous.Revision++
		}
		if previous.Directory != directory {
			previous.DirectoryRevision++
		}
		previous.Price, previous.Directory = price, directory
		state[group.ID], result[group.ID] = previous, previous
	}
	for id, previous := range state {
		if !present[id] && (previous.Price != "" || previous.Directory != "") {
			previous.Price, previous.Directory = "", ""
			previous.Revision++
			previous.DirectoryRevision++
			state[id] = previous
		}
	}
	return result
}

// Unknown committed inputs must advance the epochs too; otherwise A -> unknown
// -> A could accept a request that started before the intervening commit.
func (s *Service) invalidatePublicPricingDependencies(stationID uint) {
	for groupID, previous := range s.publicPricingDependencies[stationID] {
		previous.Price, previous.Directory = "", ""
		previous.Revision++
		previous.DirectoryRevision++
		s.publicPricingDependencies[stationID][groupID] = previous
	}
}

func pricingDependencyKey(value publicPricingDependency) string { return pricingScopeHash(value) }
func pricingDirectoryKey(value publicPricingDependency) string {
	return pricingScopeHash([]any{value.Directory, value.DirectoryRevision})
}

// Caller holds publicPricingConfigMu and has observed the current dependencies.
func (s *Service) publicPricingPendingGroups(config publicPricingConfig) map[uint]bool {
	pending := make(map[uint]bool, len(config.groups))
	for _, group := range config.groups {
		dep := s.publicPricingDependencies[config.station.ID][group.ID]
		pending[group.ID] = s.publicPricingCompletedInputs[config.station.ID][group.ID] != pricingDependencyKey(dep)
	}
	return pending
}

func (s *Service) rememberPublicPricingDirectory(stationID, groupID uint, input string, models map[string]struct{}, collectedAt time.Time) {
	if len(models) > 20000 {
		return
	}
	if s.publicPricingDirectories == nil {
		s.publicPricingDirectories = make(map[uint]map[uint]publicPricingDirectory)
	}
	if s.publicPricingDirectories[stationID] == nil {
		s.publicPricingDirectories[stationID] = make(map[uint]publicPricingDirectory)
	}
	s.publicPricingDirectories[stationID][groupID] = publicPricingDirectory{input, models, collectedAt}
	for {
		entries, bytes := 0, 0
		var oldestStation, oldestGroup uint
		var oldest time.Time
		for sid, groups := range s.publicPricingDirectories {
			for gid, entry := range groups {
				entries++
				bytes += 128
				for model := range entry.Models {
					bytes += len(model) + 64
				}
				if oldest.IsZero() || entry.CollectedAt.Before(oldest) {
					oldest, oldestStation, oldestGroup = entry.CollectedAt, sid, gid
				}
			}
		}
		if entries <= publicPricingDirectoryEntries && bytes <= publicPricingDirectoryBytes {
			break
		}
		delete(s.publicPricingDirectories[oldestStation], oldestGroup)
		if len(s.publicPricingDirectories[oldestStation]) == 0 {
			delete(s.publicPricingDirectories, oldestStation)
		}
	}
}

// Use the captured source and credential throughout a collection. Interactive
// GroupModels intentionally retains its existing credential selection contract.
func (s *Service) pricingModelsFromConfig(ctx context.Context, config publicPricingConfig, group storage.RelayGroup) (map[string]struct{}, error) {
	key, err := s.cipher.Decrypt(config.station.APIKeyCipher)
	if err != nil {
		return nil, fmt.Errorf("decrypt admin API key: %w", err)
	}
	baseURL := strings.TrimRight(config.station.BaseURL, "/")
	gatewayKey := ""
	for page := 1; page <= 1000; page++ {
		var keys remoteGroupAPIKeyPage
		endpoint := fmt.Sprintf("%s/api/v1/admin/groups/%d/api-keys?page=%d&page_size=100", baseURL, group.ExternalID, page)
		if err := s.get(ctx, endpoint, key, &keys); err != nil {
			return nil, err
		}
		gatewayKey = selectAdminGroupAPIKey(keys.Items, group.ExternalID)
		if gatewayKey != "" || len(keys.Items) == 0 || keys.Pages <= page {
			break
		}
	}
	var models []string
	if gatewayKey == "" {
		models, err = s.fetchPricingGroupModelsFromAdmin(ctx, baseURL, key, group)
	} else {
		endpoint := baseURL + "/v1/models"
		req, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if requestErr != nil {
			return nil, requestErr
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+gatewayKey)
		release, acquireErr := s.acquireAdminRead(ctx, endpoint, gatewayKey)
		if acquireErr != nil {
			return nil, acquireErr
		}
		models, err = s.readPricingModelDirectory(req, gatewayKey)
		release()
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model = strings.TrimSpace(model); model != "" && !strings.Contains(model, "*") {
			out[model] = struct{}{}
		}
	}
	return out, nil
}

// All group tasks in a round share one exact-model price read and the same
// parent context. No detached goroutine survives worker cancellation or shutdown.
type pricingRoundRead struct {
	done  chan struct{}
	price remoteDefaultModelPricing
	err   error
}
type pricingRoundPrices struct {
	mu    sync.Mutex
	reads map[string]*pricingRoundRead
	reuse bool
}
type pricingRoundPricesKey struct{}

func (s *Service) pricingRoundDefaults(ctx context.Context, baseURL, key string, models []string, includeImages bool) (map[string]remoteDefaultModelPricing, map[string]error) {
	round, _ := ctx.Value(pricingRoundPricesKey{}).(*pricingRoundPrices)
	if round == nil {
		return s.fetchDefaultModelPricingDetailed(ctx, baseURL, key, models, includeImages)
	}
	out, failed := make(map[string]remoteDefaultModelPricing), make(map[string]error)
	for _, model := range models {
		identity := pricingScopeHash([]any{baseURL, key, model, includeImages})
		round.mu.Lock()
		read := round.reads[identity]
		owner := read == nil
		if owner {
			read = &pricingRoundRead{done: make(chan struct{})}
			round.reads[identity] = read
		}
		round.mu.Unlock()
		if owner {
			prices, failures := s.cachedDefaultModelPricingDetailed(context.WithValue(ctx, publicPricingBaseReuseKey{}, round.reuse), baseURL, key, []string{model}, includeImages)
			read.price, read.err = prices[model], failures[model]
			close(read.done)
		}
		select {
		case <-read.done:
			if read.err != nil {
				failed[model] = read.err
			} else {
				out[model] = cloneRemoteDefaultModelPricing(read.price)
			}
		case <-ctx.Done():
			failed[model] = ctx.Err()
		}
	}
	return out, failed
}

func pricingSingleGroup(config publicPricingConfig, group storage.RelayGroup) publicPricingConfig {
	single := config
	single.groups = []storage.RelayGroup{group}
	single.scopes = map[uint]string{group.ID: config.scopes[group.ID]}
	// An invalid private channel must not block an unrelated public group.
	linked := make(map[uint]bool)
	single.links = nil
	for _, link := range config.links {
		if link.RelayGroupID == group.ID {
			single.links = append(single.links, link)
			linked[link.RelayChannelID] = true
		}
	}
	single.channels = nil
	for _, channel := range config.channels {
		if linked[channel.ID] {
			single.channels = append(single.channels, channel)
		}
	}
	return single
}

func pricingViewReplaceGroup(view PublicModelPricing, group storage.RelayGroup, models map[string]struct{}, items []PublicModelPricingItem, at time.Time, stale bool) PublicModelPricing {
	groups := append([]PublicPricingGroup(nil), view.PublicGroups...)
	names := make(map[uint]string, len(groups))
	for i := range groups {
		names[groups[i].ID] = groups[i].Name
		if groups[i].ID == group.ID {
			groups[i].UpdatedAt, groups[i].Stale = at, stale
		}
	}
	merged := make([]PublicModelPricingItem, 0, len(view.Items)+len(items))
	for _, item := range view.Items {
		ids := make([]uint, 0, len(item.GroupIDs))
		for _, id := range item.GroupIDs {
			if id != group.ID {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			continue
		}
		item.GroupIDs, item.Groups = ids, groupNamesForIDs(ids, names)
		merged = append(merged, item)
	}
	merged = append(merged, items...)
	allModels := make(map[uint]map[string]struct{}, len(view.GroupModels)+1)
	for id, previous := range view.GroupModels {
		allModels[id] = previous
	}
	allModels[group.ID] = models
	updated, incomplete := time.Time{}, false
	for _, current := range groups {
		if current.UpdatedAt.After(updated) {
			updated = current.UpdatedAt
		}
		incomplete = incomplete || current.Stale || current.UpdatedAt.IsZero()
	}
	station := storage.RelayStation{ID: view.StationID, Name: view.StationName}
	result := buildPublicPricingSnapshotView(station, groups, coalescePricingItems(merged, names), updated, incomplete)
	result.GroupModels, result.GroupScopes = allModels, view.GroupScopes
	result.Warnings = append([]string{}, view.Warnings...)
	return result
}

func (s *Service) buildIncrementalPublicModelPricing(ctx context.Context, stationID uint, incremental bool) (PublicModelPricing, error) {
	// Local configuration reads/commits are serialized, never upstream I/O.
	s.publicPricingConfigMu.Lock()
	config, err := s.loadPublicPricingConfig(ctx, stationID)
	var dependencies map[uint]publicPricingDependency
	if err == nil {
		dependencies = s.observePublicPricingDependencies(config)
		if !incremental {
			// A full refresh invalidates previous success receipts even if the
			// local history read below fails before any upstream request starts.
			delete(s.publicPricingCompletedInputs, stationID)
		}
	}
	s.publicPricingMu.Lock()
	revision := s.publicPricingRevisions[stationID]
	s.publicPricingMu.Unlock()
	s.publicPricingConfigMu.Unlock()
	if err != nil {
		return PublicModelPricing{}, err
	}
	// Abort before any upstream read or write if local history is unavailable.
	view, err := s.loadPublicPricingViewFromConfig(ctx, config)
	if err != nil {
		return PublicModelPricing{}, err
	}
	reuse := incremental
	if explicit, ok := ctx.Value(publicPricingBaseReuseKey{}).(bool); ok {
		reuse = explicit
	}
	ctx = context.WithValue(ctx, pricingRoundPricesKey{}, &pricingRoundPrices{reads: make(map[string]*pricingRoundRead), reuse: reuse})
	jobs := make(chan storage.RelayGroup, len(config.groups))
	pending := make(map[uint]bool, len(config.groups))
	s.publicPricingConfigMu.Lock()
	for _, group := range config.groups {
		complete := s.publicPricingCompletedInputs[stationID][group.ID] == pricingDependencyKey(dependencies[group.ID])
		fresh := false
		for _, meta := range view.PublicGroups {
			if meta.ID == group.ID {
				fresh = !meta.Stale && !meta.UpdatedAt.IsZero()
			}
		}
		if incremental && complete && fresh {
			continue
		}
		jobs <- group
		pending[group.ID] = true
		// A scheduled refresh has not succeeded merely because an older row
		// has the same inputs. Clear this receipt before any fallible work.
		delete(s.publicPricingCompletedInputs[stationID], group.ID)
	}
	s.publicPricingConfigMu.Unlock()
	close(jobs)
	view = pricingViewMarkPending(view, pending)
	if len(config.groups) == 0 {
		view.UpdatedAt = time.Now().UTC()
	}
	var resultMu sync.Mutex
	var firstError error
	recordFailure := func(group storage.RelayGroup, err error, fatal bool) {
		resultMu.Lock()
		defer resultMu.Unlock()
		view.Warnings = append(append([]string(nil), view.Warnings...), fmt.Sprintf("分组「%s」价格暂未读取完整。", group.Name))
		if fatal && firstError == nil {
			firstError = err
		}
	}
	var wg sync.WaitGroup
	for worker := 0; worker < min(6, len(pending)); worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for group := range jobs {
				if ctx.Err() != nil {
					return
				}
				expected := dependencies[group.ID]
				directoryInput := pricingDirectoryKey(expected)
				s.publicPricingConfigMu.Lock()
				cached := s.publicPricingDirectories[stationID][group.ID]
				s.publicPricingConfigMu.Unlock()
				models, directoryAt := cached.Models, cached.CollectedAt
				var groupErr error
				if !incremental || cached.Input != directoryInput || cached.CollectedAt.IsZero() || time.Since(cached.CollectedAt) >= publicModelPricingTTL {
					models, groupErr = s.pricingModelsFromConfig(ctx, config, group)
					directoryAt = time.Now().UTC()
					s.publicPricingConfigMu.Lock()
					if groupErr == nil && ctx.Err() == nil {
						// Private directory evidence can survive a later price failure;
						// its exact dependency/epoch and original time still gate reuse.
						s.rememberPublicPricingDirectory(stationID, group.ID, directoryInput, models, directoryAt)
					} else if previous := s.publicPricingDirectories[stationID][group.ID]; previous.Input == directoryInput {
						delete(s.publicPricingDirectories[stationID], group.ID)
					}
					s.publicPricingConfigMu.Unlock()
				}
				var items []PublicModelPricingItem
				if groupErr == nil {
					var failed map[uint]bool
					items, failed, groupErr = s.buildStationModelPricingFromConfig(ctx, pricingSingleGroup(config, group), map[uint]map[string]struct{}{group.ID: models})
					if failed[group.ID] {
						groupErr = errors.New("public pricing group price read incomplete")
					}
				}
				if groupErr == nil {
					groupErr = ctx.Err()
				}
				if groupErr != nil {
					recordFailure(group, groupErr, ctx.Err() != nil)
					continue
				}
				completedAt := time.Now().UTC()
				s.publicPricingConfigMu.Lock()
				current, commitErr := s.loadPublicPricingConfig(ctx, stationID)
				var currentDependencies map[uint]publicPricingDependency
				if commitErr == nil {
					currentDependencies = s.observePublicPricingDependencies(current)
					if currentDependencies[group.ID] != expected {
						commitErr = errors.New("public pricing configuration changed during collection")
					}
				}
				// Detect changes even when a local repository writer did not bump
				// the station revision. Unaffected groups can still publish, but
				// their projection must never bring back another group's old scope.
				s.publicPricingMu.Lock()
				currentRevision := s.publicPricingRevisions[stationID]
				s.publicPricingMu.Unlock()
				reproject := currentRevision != revision || !maps.Equal(current.scopes, config.scopes) ||
					!maps.Equal(currentDependencies, dependencies) || current.station.Name != config.station.Name
				var changedView PublicModelPricing
				if commitErr == nil && reproject {
					changedView, commitErr = s.loadPublicPricingViewFromConfig(ctx, current)
				}
				if commitErr == nil {
					commitErr = persistFreshGroupPricingSnapshots(ctx, s.publicPricingSnapshotStore, config.station, []storage.RelayGroup{group}, map[uint]map[string]struct{}{group.ID: models}, items, config.scopes, map[uint]time.Time{group.ID: completedAt}, nil)
				}
				if commitErr == nil {
					if s.publicPricingCompletedInputs == nil {
						s.publicPricingCompletedInputs = make(map[uint]map[uint]string)
					}
					if s.publicPricingCompletedInputs[stationID] == nil {
						s.publicPricingCompletedInputs[stationID] = make(map[uint]string)
					}
					s.publicPricingCompletedInputs[stationID][group.ID] = pricingDependencyKey(expected)
					resultMu.Lock()
					view = pricingViewReplaceGroup(view, group, models, items, completedAt, false)
					published := view
					if reproject {
						published = pricingViewReplaceGroup(changedView, group, models, items, completedAt, false)
						published = pricingViewMarkPending(published, s.publicPricingPendingGroups(current))
					}
					s.publicPricingMu.Lock()
					if s.publicPricingCache == nil {
						s.publicPricingCache = make(map[uint]publicModelPricingCacheEntry)
					}
					s.publicPricingCache[stationID] = publicModelPricingCacheEntry{View: published, SnapshotLoaded: true}
					s.publicPricingMu.Unlock()
					resultMu.Unlock()
				}
				s.publicPricingConfigMu.Unlock()
				if commitErr != nil {
					recordFailure(group, commitErr, true)
				}
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return view, ctx.Err()
	}
	// Per-group publications may already contain valid progress. A final
	// whole-round cache write is safe only while every captured input is still
	// current, including changes made by repository writers without a revision.
	s.publicPricingConfigMu.Lock()
	current, finalErr := s.loadPublicPricingConfig(ctx, stationID)
	if finalErr == nil && (!maps.Equal(s.observePublicPricingDependencies(current), dependencies) ||
		!maps.Equal(current.scopes, config.scopes) || current.station.Name != config.station.Name) {
		// A different group may have published just before the configuration
		// changed. Reproject current strict history even when no later group
		// succeeds, so completion cannot leave an obsolete sibling in memory.
		if currentView, loadErr := s.loadPublicPricingViewFromConfig(ctx, current); loadErr == nil {
			currentView = pricingViewMarkPending(currentView, s.publicPricingPendingGroups(current))
			s.publicPricingMu.Lock()
			s.publicPricingCache[stationID] = publicModelPricingCacheEntry{View: currentView, SnapshotLoaded: true}
			s.publicPricingMu.Unlock()
		}
		finalErr = errors.New("public pricing configuration changed during collection")
	}
	s.publicPricingConfigMu.Unlock()
	if firstError == nil {
		firstError = finalErr
	}
	sort.Strings(view.Warnings)
	return view, firstError
}

// Copy before changing metadata: a published view remains immutable for readers.
func pricingViewMarkPending(view PublicModelPricing, pending map[uint]bool) PublicModelPricing {
	view.PublicGroups = append([]PublicPricingGroup(nil), view.PublicGroups...)
	for i := range view.PublicGroups {
		if pending[view.PublicGroups[i].ID] {
			view.PublicGroups[i].Stale = true
		}
	}
	view.DataComplete = allPublicPricingGroupsFresh(view.PublicGroups)
	view.Stale = !view.DataComplete
	return view
}
