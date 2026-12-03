package relay

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// UpstreamRateLimitError preserves the upstream quota cause without exposing
// URLs, credentials, or response bodies. API readers can forward Retry-After.
type UpstreamRateLimitError struct {
	RetryAfter time.Duration
}

func (e *UpstreamRateLimitError) Error() string {
	return fmt.Sprintf("上游请求频率受限（HTTP 429），请在 %d 秒后重试", e.RetryAfterSeconds())
}

func (e *UpstreamRateLimitError) RetryAfterSeconds() int {
	return max(1, int((e.RetryAfter+time.Second-1)/time.Second))
}

func (e *UpstreamRateLimitError) Unwrap() error {
	return remoteHTTPStatusError(http.StatusTooManyRequests)
}

// Admin metadata, optional telemetry, financial reads and monitoring share one
// bounded in-flight budget and source/credential cooldown. Waiting never holds
// a slot; queued work must recheck the quota before contacting the upstream.
func (s *Service) acquireAdminRead(ctx context.Context, endpoint, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.monitorSourceCoolingDown(endpoint, key); err != nil {
		return nil, err
	}
	s.monitorPageOnce.Do(func() { s.monitorPageSlots = make(chan struct{}, monitorPageConcurrency) })
	select {
	case s.monitorPageSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release := func() { <-s.monitorPageSlots }
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	if err := s.monitorSourceCoolingDown(endpoint, key); err != nil {
		release()
		return nil, err
	}
	return release, nil
}
