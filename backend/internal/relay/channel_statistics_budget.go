package relay

import (
	"context"
	"time"
)

// Financial snapshots need a date-filtered request per account. Limit starts,
// not just concurrent requests, so two ranges cannot produce the same burst.
// Waiting happens before acquireAdminRead and never occupies its shared slots.
const channelStatisticsReadInterval = 500 * time.Millisecond

func (s *Service) waitChannelStatisticsBudget(ctx context.Context, endpoint, key string) error {
	source := monitorSourceKey(endpoint, key)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.monitorSourceCoolingDown(endpoint, key); err != nil {
			return err
		}
		now := time.Now()
		s.channelStatisticsBudgetMu.Lock()
		until := s.channelStatisticsNextRead[source]
		if !now.Before(until) {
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
			// Reserve only the current grant. Canceled waiters never enqueue
			// future time that could delay the next completed collection.
			s.channelStatisticsNextRead[source] = now.Add(channelStatisticsReadInterval)
			s.channelStatisticsBudgetMu.Unlock()
			if err := ctx.Err(); err != nil {
				return err
			}
			return s.monitorSourceCoolingDown(endpoint, key)
		}
		s.channelStatisticsBudgetMu.Unlock()
		timer := time.NewTimer(until.Sub(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
