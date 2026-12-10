package relay

import (
	"context"
	"crypto/sha256"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	publicPricingBaseCacheTTL     = 2 * time.Minute
	publicPricingBaseCacheEntries = 1024
	publicPricingBaseCacheMaxSize = 4 << 20
)

type publicPricingBaseCacheKey struct {
	baseURL       string
	credential    [sha256.Size]byte
	model         string
	includeImages bool
}

type publicPricingBaseCacheEntry struct {
	pricing   remoteDefaultModelPricing
	completed time.Time
	bytes     int
}

// publicPricingBaseReuseKey toggles reuse of successful raw pricing responses.
// Its zero/default value enables reuse; an explicit false skips reads only.
type publicPricingBaseReuseKey struct{}

func cachedPricingBaseReuseEnabled(ctx context.Context) bool {
	reuse, ok := ctx.Value(publicPricingBaseReuseKey{}).(bool)
	return !ok || reuse
}

func pricingBaseCacheKey(baseURL, apiKey, model string, includeImages bool) publicPricingBaseCacheKey {
	return publicPricingBaseCacheKey{
		baseURL:       strings.TrimRight(baseURL, "/"),
		credential:    sha256.Sum256([]byte(apiKey)),
		model:         model,
		includeImages: includeImages,
	}
}

func cloneRemoteDefaultModelPricing(price remoteDefaultModelPricing) remoteDefaultModelPricing {
	clonePointer := func(value *float64) *float64 {
		if value == nil {
			return nil
		}
		copy := *value
		return &copy
	}
	price.InputPrice = clonePointer(price.InputPrice)
	price.OutputPrice = clonePointer(price.OutputPrice)
	price.CacheWritePrice = clonePointer(price.CacheWritePrice)
	price.CacheReadPrice = clonePointer(price.CacheReadPrice)
	price.ImageInputPrice = clonePointer(price.ImageInputPrice)
	price.ImageOutputPrice = clonePointer(price.ImageOutputPrice)
	price.PerRequestPrice = clonePointer(price.PerRequestPrice)
	return price
}

func remoteDefaultModelPricingSize(price remoteDefaultModelPricing) int {
	// Includes struct/map-entry/allocator overhead and all seven pointer targets,
	// even when nil. Strings retained by the raw response are counted separately.
	return 512 + len(price.Source) + len(price.Provider) + len(price.LiteLLMProvider) + len(price.BillingMode) + len(price.Mode)
}

func clonePricingBaseCacheEntry(entry publicPricingBaseCacheEntry) publicPricingBaseCacheEntry {
	entry.pricing = cloneRemoteDefaultModelPricing(entry.pricing)
	return entry
}

// cachedDefaultModelPricingDetailed reads raw Sub2API prices through the shared
// admin GET budget and caches only successful remote responses. Official catalog
// fallback is always performed on an independent copy after the cache lookup.
func (s *Service) cachedDefaultModelPricingDetailed(ctx context.Context, baseURL, apiKey string, models []string, includeImageModes ...bool) (map[string]remoteDefaultModelPricing, map[string]error) {
	out := make(map[string]remoteDefaultModelPricing, len(models))
	failed := make(map[string]error)
	if len(models) == 0 {
		return out, failed
	}

	includeImages := len(includeImageModes) > 0 && includeImageModes[0]
	type result struct {
		model     string
		pricing   remoteDefaultModelPricing
		completed time.Time
		err       error
	}

	// Resolve cache hits before creating workers. Duplicate model names share the
	// first raw result in this invocation; the caller's round cache also merges
	// concurrent same-round requests.
	pending := make([]string, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for _, model := range models {
		if _, exists := seen[model]; exists {
			continue
		}
		seen[model] = struct{}{}
		if ctx.Err() != nil {
			failed[model] = ctx.Err()
			continue
		}
		if cachedPricingBaseReuseEnabled(ctx) {
			if entry, ok := s.lookupPublicPricingBase(pricingBaseCacheKey(baseURL, apiKey, model, includeImages), time.Now()); ok {
				out[model] = entry.pricing
				continue
			}
		}
		pending = append(pending, model)
	}

	if len(pending) > 0 && ctx.Err() == nil {
		workers := min(6, len(pending))
		jobs := make(chan string)
		results := make(chan result, len(pending))
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for model := range jobs {
					pricing, completed, err := s.readDefaultModelPricingRaw(ctx, baseURL, apiKey, model)
					results <- result{model: model, pricing: pricing, completed: completed, err: err}
				}
			}()
		}
		go func() {
			defer close(jobs)
			for _, model := range pending {
				select {
				case jobs <- model:
				case <-ctx.Done():
					return
				}
			}
		}()
		go func() {
			wg.Wait()
			close(results)
		}()
		for item := range results {
			if item.err != nil {
				failed[item.model] = item.err
				if !cachedPricingBaseReuseEnabled(ctx) {
					// A forced refresh is authoritative for this exact scope: do not
					// let an older raw value appear recovered after a failed read.
					s.deletePublicPricingBase(pricingBaseCacheKey(baseURL, apiKey, item.model, includeImages))
				}
				continue
			}
			if ctx.Err() != nil {
				failed[item.model] = ctx.Err()
				continue
			}
			// Forced fresh reads still replace the cached raw value. Completion is
			// recorded by the GET helper, not by this result consumer or a cache hit.
			s.storePublicPricingBase(pricingBaseCacheKey(baseURL, apiKey, item.model, includeImages), item.pricing, item.completed)
			out[item.model] = cloneRemoteDefaultModelPricing(item.pricing)
		}
	}

	if err := ctx.Err(); err != nil {
		for _, model := range models {
			if _, ok := out[model]; !ok {
				if _, exists := failed[model]; !exists {
					failed[model] = err
				}
				if !cachedPricingBaseReuseEnabled(ctx) {
					// Cancellation before a pending job receives a result still
					// invalidates the exact key under a forced refresh.
					s.deletePublicPricingBase(pricingBaseCacheKey(baseURL, apiKey, model, includeImages))
				}
			}
		}
	}

	succeeded := make([]string, 0, len(out))
	for model := range out {
		succeeded = append(succeeded, model)
	}
	if len(succeeded) > 0 {
		s.fillOfficialPricingFallback(ctx, out, succeeded, includeImageModes...)
		// Fallback can assign a catalog object, whose pointers also must not be
		// exposed to a caller that could mutate the shared official catalog.
		for model, pricing := range out {
			out[model] = cloneRemoteDefaultModelPricing(pricing)
		}
	}
	return out, failed
}

func (s *Service) readDefaultModelPricingRaw(ctx context.Context, baseURL, apiKey, model string) (remoteDefaultModelPricing, time.Time, error) {
	var pricing remoteDefaultModelPricing
	endpoint := strings.TrimRight(baseURL, "/") + "/api/v1/admin/channels/model-pricing?model=" + url.QueryEscape(model)
	if err := s.get(ctx, endpoint, apiKey, &pricing); err != nil {
		return remoteDefaultModelPricing{}, time.Time{}, err
	}
	completed := time.Now()
	if err := ctx.Err(); err != nil {
		return remoteDefaultModelPricing{}, time.Time{}, err
	}
	return pricing, completed, nil
}

func (s *Service) lookupPublicPricingBase(key publicPricingBaseCacheKey, now time.Time) (publicPricingBaseCacheEntry, bool) {
	s.publicPricingBaseMu.Lock()
	defer s.publicPricingBaseMu.Unlock()
	entry, ok := s.publicPricingBaseCache[key]
	if !ok {
		return publicPricingBaseCacheEntry{}, false
	}
	if !now.Before(entry.completed.Add(publicPricingBaseCacheTTL)) {
		s.deletePublicPricingBaseLocked(key)
		return publicPricingBaseCacheEntry{}, false
	}
	return clonePricingBaseCacheEntry(entry), true
}

func (s *Service) storePublicPricingBase(key publicPricingBaseCacheKey, pricing remoteDefaultModelPricing, completed time.Time) {
	entry := publicPricingBaseCacheEntry{pricing: cloneRemoteDefaultModelPricing(pricing), completed: completed}
	entry.bytes = remoteDefaultModelPricingSize(entry.pricing) + len(key.baseURL) + len(key.model) + len(key.credential) + 64
	if entry.bytes > publicPricingBaseCacheMaxSize {
		return
	}

	s.publicPricingBaseMu.Lock()
	defer s.publicPricingBaseMu.Unlock()
	if s.publicPricingBaseCache == nil {
		s.publicPricingBaseCache = make(map[publicPricingBaseCacheKey]publicPricingBaseCacheEntry)
	}
	s.pruneExpiredPublicPricingBaseLocked(completed)
	if previous, ok := s.publicPricingBaseCache[key]; ok {
		s.publicPricingBaseBytes -= previous.bytes
		delete(s.publicPricingBaseCache, key)
	}
	for len(s.publicPricingBaseCache) >= publicPricingBaseCacheEntries || s.publicPricingBaseBytes+entry.bytes > publicPricingBaseCacheMaxSize {
		if !s.evictOldestPublicPricingBaseLocked() {
			return
		}
	}
	s.publicPricingBaseCache[key] = entry
	s.publicPricingBaseBytes += entry.bytes
}

func (s *Service) pruneExpiredPublicPricingBaseLocked(now time.Time) {
	for key, entry := range s.publicPricingBaseCache {
		if !now.Before(entry.completed.Add(publicPricingBaseCacheTTL)) {
			s.deletePublicPricingBaseLocked(key)
		}
	}
}

func (s *Service) deletePublicPricingBase(key publicPricingBaseCacheKey) {
	s.publicPricingBaseMu.Lock()
	defer s.publicPricingBaseMu.Unlock()
	s.deletePublicPricingBaseLocked(key)
}

func (s *Service) deletePublicPricingBaseLocked(key publicPricingBaseCacheKey) {
	if entry, ok := s.publicPricingBaseCache[key]; ok {
		s.publicPricingBaseBytes -= entry.bytes
		delete(s.publicPricingBaseCache, key)
	}
}

func (s *Service) evictOldestPublicPricingBaseLocked() bool {
	var oldestKey publicPricingBaseCacheKey
	var oldest time.Time
	found := false
	for key, entry := range s.publicPricingBaseCache {
		if !found || entry.completed.Before(oldest) {
			oldestKey, oldest, found = key, entry.completed, true
		}
	}
	if found {
		s.deletePublicPricingBaseLocked(oldestKey)
	}
	return found
}
