package scheduler

import (
	"context"
	"time"
)

// runChannelProfitAlerts operates without a page visit and deliberately uses the
// same today range and service as the explicit authenticated check endpoint.
func (s *Scheduler) runChannelProfitAlerts() {
	if s.channelProfit == nil || !s.channelProfitRunning.CompareAndSwap(false, true) {
		return
	}
	defer s.channelProfitRunning.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	result, err := s.channelProfit.CheckProfitAlerts(ctx, "today")
	if err != nil {
		if s.log != nil {
			s.log.Warn("channel profit check failed", "err", err)
		}
		return
	}
	if s.log != nil {
		s.log.Info("channel profit check completed", "checked_count", result.CheckedCount,
			"negative_count", result.NegativeCount, "skipped_count", result.SkippedCount,
			"dispatch_error_count", result.DispatchErrorCount)
	}
}
