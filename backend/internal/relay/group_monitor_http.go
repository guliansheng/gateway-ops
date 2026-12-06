package relay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// All monitored groups and ranges using the same upstream credential share a
// cooldown. Retrying each page after 150 ms only consumes more of its RPM quota.
func monitorSourceKey(endpoint, key string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(parsed.Scheme+"://"+parsed.Host+"\x00"+key)))
}

func (s *Service) monitorSourceCooldownRemaining(endpoint, key string) time.Duration {
	s.monitorSourceMu.Lock()
	until := s.monitorSourceCooldowns[monitorSourceKey(endpoint, key)]
	s.monitorSourceMu.Unlock()
	return time.Until(until)
}

func (s *Service) monitorSourceCoolingDown(endpoint, key string) error {
	if remaining := s.monitorSourceCooldownRemaining(endpoint, key); remaining > 0 {
		return &UpstreamRateLimitError{RetryAfter: remaining}
	}
	return nil
}

func (s *Service) waitMonitorSourceCooldown(ctx context.Context, endpoint, key string) bool {
	deadline, bounded := ctx.Deadline()
	remaining := s.monitorSourceCooldownRemaining(endpoint, key)
	if !bounded || remaining <= 0 || time.Until(deadline) < remaining+monitorStationFullFallback {
		return false
	}
	for remaining > 0 {
		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		remaining = s.monitorSourceCooldownRemaining(endpoint, key)
		if remaining > 0 && time.Until(deadline) < remaining+monitorStationFullFallback {
			return false
		}
	}
	return ctx.Err() == nil
}

func (s *Service) coolDownMonitorSource(endpoint, key, retryAfter string) {
	now := time.Now()
	delay := time.Minute
	if seconds, err := strconv.ParseInt(strings.TrimSpace(retryAfter), 10, 64); err == nil && seconds >= 0 {
		// Clamp before multiplying so an untrusted header cannot overflow.
		delay = time.Duration(min(seconds, 300)) * time.Second
	} else if retryAt, err := http.ParseTime(retryAfter); err == nil {
		delay = retryAt.Sub(now)
	}
	delay = max(time.Second, min(delay, 5*time.Minute))
	until := now.Add(delay)
	source := monitorSourceKey(endpoint, key)
	s.monitorSourceMu.Lock()
	defer s.monitorSourceMu.Unlock()
	if s.monitorSourceCooldowns == nil {
		s.monitorSourceCooldowns = make(map[string]time.Time)
	}
	for cacheKey, expires := range s.monitorSourceCooldowns {
		if !now.Before(expires) {
			delete(s.monitorSourceCooldowns, cacheKey)
		}
	}
	if len(s.monitorSourceCooldowns) >= monitorWindowCacheEntries {
		oldestKey := ""
		var oldest time.Time
		for cacheKey, expires := range s.monitorSourceCooldowns {
			if oldestKey == "" || expires.Before(oldest) {
				oldestKey, oldest = cacheKey, expires
			}
		}
		delete(s.monitorSourceCooldowns, oldestKey)
	}
	if previous := s.monitorSourceCooldowns[source]; previous.After(until) {
		until = previous
	}
	s.monitorSourceCooldowns[source] = until
}

func (s *Service) readMonitorPage(ctx context.Context, endpoint, key string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-api-key", key)
	response, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests {
		s.recordAdminReadRateLimit(endpoint, key, response.Header.Get("Retry-After"), "monitor")
		return &UpstreamRateLimitError{RetryAfter: max(time.Second, s.monitorSourceCooldownRemaining(endpoint, key))}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return remoteHTTPStatusError(response.StatusCode)
	}
	// Keep the existing 16 MiB decompressed response limit, including trailing
	// whitespace. Decode the envelope straight into the minimal typed page;
	// do not copy its multi-megabyte data/items through several RawMessages.
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxRemoteJSONResponseBytes+1))
	if err != nil {
		return err
	}
	if len(payload) > maxRemoteJSONResponseBytes {
		return errRemoteJSONResponseTooLarge
	}
	envelope := struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    any    `json:"data"`
	}{Data: out}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return err
	}
	if envelope.Code != 0 {
		return errors.New(envelope.Message)
	}
	page, ok := out.(monitorPageResponse)
	if envelope.Data == nil || !ok || !page.monitorPageValid() {
		return errMonitorInvalidResponse
	}
	return nil
}
