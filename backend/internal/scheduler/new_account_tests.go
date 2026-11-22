package scheduler

import (
	"context"
	"time"
)

func (s *Scheduler) runNewAccountDegradationTests() {
	if s.relay == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 22*time.Minute)
	defer cancel()
	if err := s.relay.RunDueNewAccountDegradationTests(ctx); err != nil {
		s.log.Warn("automatic new-account once-only quality checks failed", "err", err)
	}
}

func (s *Scheduler) runNewAccountCacheTests() {
	if s.relay == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()
	if err := s.relay.RunDueNewAccountCacheTests(ctx); err != nil {
		s.log.Warn("automatic new-account cache checks failed", "err", err)
	}
}
