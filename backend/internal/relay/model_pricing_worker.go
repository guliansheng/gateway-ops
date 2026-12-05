package relay

import (
	"context"
	"time"
)

const (
	publicPricingRefreshConcurrency = 2
	publicPricingRetryDelay         = 30 * time.Second
)

func (s *Service) publicPricingRefreshRunning(stationID uint) bool {
	s.publicPricingMu.Lock()
	defer s.publicPricingMu.Unlock()
	refresh := s.publicPricingRefreshes[stationID]
	return refresh != nil && refresh.running
}

func (s *Service) queuePublicPricingRefresh(stationID uint) bool {
	s.publicPricingMu.Lock()
	if s.publicPricingCache == nil {
		s.publicPricingCache = make(map[uint]publicModelPricingCacheEntry)
	}
	if s.publicPricingRefreshes == nil {
		s.publicPricingRefreshes = make(map[uint]*publicPricingRefresh)
	}
	cached := s.publicPricingCache[stationID]
	refresh := s.publicPricingRefreshes[stationID]
	now := time.Now()
	freshUntil := cached.ExpiresAt
	if cached.View.DataComplete && !freshUntil.IsZero() {
		freshUntil = freshUntil.Add(-time.Minute)
	}
	if s.publicPricingActiveRefreshes >= publicPricingRefreshConcurrency || (refresh != nil && refresh.running) || (!freshUntil.IsZero() && now.Before(freshUntil)) || (refresh != nil && now.Before(refresh.nextAttempt)) {
		s.publicPricingMu.Unlock()
		return false
	}
	if refresh == nil {
		refresh = &publicPricingRefresh{}
		s.publicPricingRefreshes[stationID] = refresh
	}
	refresh.running = true
	s.publicPricingActiveRefreshes++
	revision := s.publicPricingRevisions[stationID]
	s.publicPricingMu.Unlock()

	background, done, ok := s.beginMonitorBackgroundWork()
	if !ok {
		s.publicPricingMu.Lock()
		refresh.running = false
		s.publicPricingActiveRefreshes--
		refresh.nextAttempt = time.Now().Add(time.Minute)
		s.publicPricingMu.Unlock()
		return false
	}
	go func() {
		defer done()
		ctx, cancel := context.WithTimeout(background, 2*time.Minute)
		defer cancel()
		view, err := s.buildPublicModelPricing(ctx, stationID)
		s.publicPricingMu.Lock()
		defer s.publicPricingMu.Unlock()
		refresh.running = false
		s.publicPricingActiveRefreshes--
		if err != nil || s.publicPricingRevisions[stationID] != revision {
			refresh.nextAttempt = time.Now().Add(publicPricingRetryDelay)
			return
		}
		if view.UpdatedAt.IsZero() {
			// No successful group produced a sample. Keep the last good view as-is.
			refresh.nextAttempt = time.Now().Add(publicPricingRetryDelay)
			return
		}
		view.Refreshing = false
		view.Stale = !view.DataComplete
		cache := s.publicPricingCache[stationID]
		if !cache.View.UpdatedAt.IsZero() && view.UpdatedAt.Before(cache.View.UpdatedAt) {
			refresh.nextAttempt = time.Now().Add(publicPricingRetryDelay)
			return
		}
		ttl := publicModelPricingTTL
		if !view.DataComplete {
			ttl = publicPricingRetryDelay
		}
		s.publicPricingCache[stationID] = publicModelPricingCacheEntry{ExpiresAt: time.Now().Add(ttl), View: view, SnapshotLoaded: true}
		refresh.nextAttempt = time.Now().Add(ttl)
		if view.DataComplete {
			refresh.nextAttempt = refresh.nextAttempt.Add(-time.Minute)
		}
	}()
	return true
}

func (s *Service) WarmPublicPricing(ctx context.Context) (int, error) {
	if s.publicPricingSnapshotStore == nil {
		return 0, nil
	}
	s.publicPricingWarmMu.Lock()
	defer s.publicPricingWarmMu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.publicPricingMu.Lock()
	prune := s.publicPricingSnapshotPrunedAt.IsZero() || time.Since(s.publicPricingSnapshotPrunedAt) >= time.Hour
	s.publicPricingMu.Unlock()
	if prune {
		pruneCtx, cancel := context.WithTimeout(ctx, time.Second)
		_ = s.publicPricingSnapshotStore.PrunePublicPricingSnapshots(pruneCtx)
		cancel()
		s.publicPricingMu.Lock()
		s.publicPricingSnapshotPrunedAt = time.Now()
		s.publicPricingMu.Unlock()
	}
	ids, err := s.publicPricingSnapshotStore.PricingWarmStationIDs(ctx, s.publicPricingWarmCursor, 64)
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 && s.publicPricingWarmCursor != 0 {
		s.publicPricingWarmCursor = 0
		ids, err = s.publicPricingSnapshotStore.PricingWarmStationIDs(ctx, 0, 64)
		if err != nil {
			return 0, err
		}
	}
	queued := 0
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return queued, err
		}
		if s.queuePublicPricingRefresh(id) {
			queued++
		}
		s.publicPricingWarmCursor = id
		s.publicPricingMu.Lock()
		saturated := s.publicPricingActiveRefreshes >= publicPricingRefreshConcurrency
		s.publicPricingMu.Unlock()
		if saturated {
			break
		}
	}
	return queued, nil
}
