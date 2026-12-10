package relay

import (
	"context"
	"errors"
	"time"
)

const (
	publicPricingRefreshConcurrency = 2
	publicPricingRetryDelay         = 30 * time.Second
	// Model discovery and per-model prices share the bounded upstream queue
	// with inventory, monitoring and financial reads. Large stations need a
	// background wall-clock budget that includes that queue; individual HTTP
	// deadlines and the shared rate/concurrency limits remain unchanged.
	publicPricingRefreshTimeout = 15 * time.Minute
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
	reuseBase := s.publicPricingInvalidated[stationID]
	incremental := reuseBase || refresh.partial
	delete(s.publicPricingInvalidated, stationID)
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
		ctx, cancel := context.WithTimeout(background, publicPricingRefreshTimeout)
		defer cancel()
		started := time.Now()
		ctx = context.WithValue(ctx, publicPricingBaseReuseKey{}, reuseBase)
		view, err := s.buildIncrementalPublicModelPricing(ctx, stationID, incremental)
		s.publicPricingMu.Lock()
		defer s.publicPricingMu.Unlock()
		refresh.running = false
		s.publicPricingActiveRefreshes--
		changed := s.publicPricingRevisions[stationID] != revision
		if s.adminReadLogger != nil {
			outcome := "complete"
			switch {
			case changed:
				outcome = "configuration_changed"
			case errors.Is(err, context.DeadlineExceeded):
				outcome = "timeout"
			case errors.Is(err, context.Canceled):
				outcome = "canceled"
			case err != nil:
				outcome = "failed"
			case !view.DataComplete:
				outcome = "partial"
			}
			s.adminReadLogger.Info("public model pricing refresh finished", "station_id", stationID,
				"outcome", outcome, "elapsed_ms", time.Since(started).Milliseconds(),
				"groups", len(view.PublicGroups), "items", len(view.Items))
		}
		refresh.partial = !view.DataComplete || err != nil || changed
		if err != nil || changed {
			// Successful groups are already saved and visible. Never overwrite
			// them with an obsolete round projection at worker completion.
			refresh.nextAttempt = time.Now().Add(publicPricingRetryDelay)
			return
		}
		if view.UpdatedAt.IsZero() {
			// No successful group produced a sample. Keep the last good view as-is.
			refresh.nextAttempt = time.Now().Add(publicPricingRetryDelay)
			return
		}
		view.Refreshing = false
		view = pricingViewMarkPending(view, nil)
		refresh.partial = !view.DataComplete
		cache := s.publicPricingCache[stationID]
		if !cache.View.UpdatedAt.IsZero() && view.UpdatedAt.Before(cache.View.UpdatedAt) {
			refresh.nextAttempt = time.Now().Add(publicPricingRetryDelay)
			return
		}
		expiresAt := publicPricingViewExpiresAt(view, time.Now())
		s.publicPricingCache[stationID] = publicModelPricingCacheEntry{ExpiresAt: expiresAt, View: view, SnapshotLoaded: true}
		refresh.nextAttempt = expiresAt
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
