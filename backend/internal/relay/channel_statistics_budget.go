package relay

import (
	"context"
	"time"
)

// All admin readers using one source/credential share this send budget. A
// financial-only grant can still be followed by a burst of monitor pages, or
// bunch up while waiting for the global in-flight gate. acquireAdminRead checks
// this budget again after obtaining a slot and releases the slot before waiting.
const channelStatisticsReadInterval = 500 * time.Millisecond

// waitChannelStatisticsBudget is a standalone grant used by the budget tests.
// Real HTTP callers obtain their grant together with the shared in-flight slot
// in acquireAdminRead, never once here and a second time at the gate.

func (s *Service) waitChannelStatisticsBudget(ctx context.Context, endpoint, key string) error {
	source := monitorSourceKey(endpoint, key)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.monitorSourceCoolingDown(endpoint, key); err != nil {
			return err
		}
		delay := s.adminReadBudget(source, true)
		if delay <= 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			return s.monitorSourceCoolingDown(endpoint, key)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// adminReadBudget peeks without reserving while callers wait for a global slot.
// A reservation is made only for a grant that can be used immediately. There
// are no queued future reservations for canceled work to leave behind.
func (s *Service) adminReadBudget(source string, reserve bool) time.Duration {
	now := time.Now()
	s.channelStatisticsBudgetMu.Lock()
	defer s.channelStatisticsBudgetMu.Unlock()
	if next := s.channelStatisticsNextRead[source]; now.Before(next) {
		return next.Sub(now)
	}
	if !reserve {
		return 0
	}
	if s.channelStatisticsNextRead == nil {
		s.channelStatisticsNextRead = make(map[string]time.Time)
	}
	for cacheKey, next := range s.channelStatisticsNextRead {
		if !now.Before(next) {
			delete(s.channelStatisticsNextRead, cacheKey)
		}
	}
	if len(s.channelStatisticsNextRead) >= monitorWindowCacheEntries {
		oldestKey := ""
		var oldest time.Time
		for cacheKey, next := range s.channelStatisticsNextRead {
			if oldestKey == "" || next.Before(oldest) {
				oldestKey, oldest = cacheKey, next
			}
		}
		delete(s.channelStatisticsNextRead, oldestKey)
	}
	interval := s.adminReadInterval
	if interval <= 0 {
		interval = channelStatisticsReadInterval
	}
	s.channelStatisticsNextRead[source] = now.Add(interval)
	return 0
}

func waitAdminReadDelay(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
