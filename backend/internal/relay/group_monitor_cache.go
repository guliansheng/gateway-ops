package relay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	monitorWindowOverlap      = 5 * time.Minute
	monitorWindowFullRefresh  = 15 * time.Minute
	monitorWindowIdleTTL      = 30 * time.Minute
	monitorWindowCacheEntries = 256
	monitorWindowCacheEvents  = 200_000
	monitorWindowCacheBytes   = 64 << 20
	monitorPageConcurrency    = 6
	monitorPageTimeout        = 8 * time.Second
	monitorPageRetryDelay     = 150 * time.Millisecond
)

var (
	errMonitorPaginationLimit    = errors.New("monitor window exceeds pagination limit")
	errMonitorInvalidPagination  = errors.New("monitor window pagination ended before all declared rows were collected")
	errMonitorInvalidResponse    = errors.New("invalid monitor window response")
	errMonitorAmbiguousDuplicate = errors.New("monitor window contains duplicate events without stable identities")
)

// Only successfully collected intervals enter this cache. Events are private,
// minimal projections, never full upstream usage/error records. FullReadAt caps
// reuse so delayed logs older than the overlap are periodically re-read too.
// Nothing is persisted, and a cold process never claims cached coverage.
type monitorWindowSnapshot struct {
	Start               time.Time
	End                 time.Time
	FullReadAt          time.Time
	FullReadCompletedAt time.Time // Scheduling only; never extends covered End.
	Events              []monitorEvent
	bytes               int
}

func monitorWindowCacheKey(baseURL, key string, groupID int64, kind monitorFetchKind, rangeKey string) string {
	source := sha256.Sum256([]byte(strings.TrimRight(baseURL, "/") + "\x00" + key))
	return fmt.Sprintf("%x:%d:%d:%s", source, groupID, kind, rangeKey)
}

func (s *Service) cachedMonitorWindow(key string, since, now time.Time) (monitorWindowSnapshot, bool) {
	s.monitorWindowMu.Lock()
	defer s.monitorWindowMu.Unlock()
	cached, ok := s.monitorWindows[key]
	if !ok {
		return monitorWindowSnapshot{}, false
	}
	if cached.End.After(now) {
		// An older concurrent caller must neither use nor evict newer coverage.
		return monitorWindowSnapshot{}, false
	}
	if cached.End.Before(since) || now.Sub(cached.End) >= monitorWindowIdleTTL {
		delete(s.monitorWindows, key)
		return monitorWindowSnapshot{}, false
	}
	fullReadClock := cached.FullReadAt
	if cached.FullReadCompletedAt.After(fullReadClock) {
		fullReadClock = cached.FullReadCompletedAt
	}
	if cached.Start.After(since) || fullReadClock.IsZero() || now.Sub(fullReadClock) >= monitorWindowFullRefresh {
		// A mandatory full read cannot reuse this coverage, but a failed refresh
		// may still display its known rows as incomplete. Do not discard them
		// or move either watermark before a complete replacement succeeds.
		return cached, false
	}
	// Cache-owned events are immutable. Merging always allocates a new slice.
	return cached, true
}

func monitorEventBytes(event monitorEvent) int {
	// Account for struct/pointer storage as well as variable-length strings.
	return 256 + len(event.model) + len(event.requestID) + len(event.clientRequestID) + len(event.failureReason)
}

func (s *Service) storeMonitorWindow(key string, snapshot monitorWindowSnapshot) {
	bytes := 0
	for _, event := range snapshot.Events {
		bytes += monitorEventBytes(event)
	}
	if bytes > monitorWindowCacheBytes || len(snapshot.Events) > monitorWindowCacheEvents {
		return // Correctness does not depend on retaining a very large interval.
	}
	if snapshot.FullReadAt.IsZero() {
		snapshot.FullReadAt = snapshot.End
	}
	snapshot.bytes = bytes
	s.monitorWindowMu.Lock()
	defer s.monitorWindowMu.Unlock()
	if s.monitorWindows == nil {
		s.monitorWindows = make(map[string]monitorWindowSnapshot)
	}
	if newer, ok := s.monitorWindows[key]; ok && newer.End.After(snapshot.End) {
		return
	}
	delete(s.monitorWindows, key)
	totalEvents, totalBytes := 0, 0
	for cacheKey, entry := range s.monitorWindows {
		if snapshot.End.Sub(entry.End) >= monitorWindowIdleTTL {
			delete(s.monitorWindows, cacheKey)
			continue
		}
		totalEvents += len(entry.Events)
		totalBytes += entry.bytes
	}
	for len(s.monitorWindows) >= monitorWindowCacheEntries || totalEvents+len(snapshot.Events) > monitorWindowCacheEvents || totalBytes+bytes > monitorWindowCacheBytes {
		oldestKey := ""
		var oldest time.Time
		for cacheKey, entry := range s.monitorWindows {
			if oldestKey == "" || entry.End.Before(oldest) {
				oldestKey, oldest = cacheKey, entry.End
			}
		}
		if oldestKey == "" {
			break
		}
		totalEvents -= len(s.monitorWindows[oldestKey].Events)
		totalBytes -= s.monitorWindows[oldestKey].bytes
		delete(s.monitorWindows, oldestKey)
	}
	owned := append([]monitorEvent(nil), snapshot.Events...)
	for index := range owned {
		owned[index].firstTokenMS = cloneInt64Pointer(owned[index].firstTokenMS)
		owned[index].durationMS = cloneInt64Pointer(owned[index].durationMS)
	}
	snapshot.Events = owned
	s.monitorWindows[key] = snapshot
}

func monitorWindowEventKey(event monitorEvent) string {
	if key := monitorEventRequestGroupKey(monitorEventRequestKeys(event)); key != "" {
		return key
	}
	if event.rowID != 0 {
		return "row:" + strconv.FormatInt(event.rowID, 10)
	}
	return ""
}

func mergeMonitorWindowEvents(previous, fresh []monitorEvent, since, now, replaceSince time.Time, complete bool) []monitorEvent {
	merged := make([]monitorEvent, 0, len(previous)+len(fresh))
	seen := make(map[string]int, len(previous)+len(fresh))
	add := func(event monitorEvent) {
		if event.createdAt.Before(since) || event.createdAt.After(now) {
			return
		}
		if key := monitorWindowEventKey(event); key != "" {
			if index, ok := seen[key]; ok {
				if !event.createdAt.Before(merged[index].createdAt) {
					merged[index] = event
				}
				return
			}
			seen[key] = len(merged)
		}
		merged = append(merged, event)
	}
	for _, event := range previous {
		// A successful overlap replaces (rather than blindly appends to) older
		// rows, including anonymous legacy records and recovered/deleted errors.
		if !complete || event.createdAt.Before(replaceSince) {
			add(event)
		}
	}
	for _, event := range fresh {
		add(event)
	}
	return merged
}

// Fetch at most twice for transient transport/server failures. A rate-limit
// retry must first wait for the shared source cooldown and fit inside the same
// collection deadline, leaving enough time for another page request. It never
// holds an HTTP slot while sleeping or restarts the already validated pages.
func (s *Service) getMonitorPage(ctx context.Context, endpoint, key string, out any) error {
	quotaRetried := false
	for attempt := 0; ; attempt++ {
		err := s.getMonitorPageData(ctx, endpoint, key, out)
		if err == nil {
			return nil
		}
		if monitorCollectionIssue(err) == "rate_limited" {
			if !quotaRetried && s.waitMonitorSourceCooldown(ctx, endpoint, key) {
				quotaRetried = true
				if page, ok := out.(interface{ monitorPageSetResumed() }); ok {
					page.monitorPageSetResumed()
				}
				attempt-- // Quota waiting does not consume the transient retry budget.
				continue
			}
			// Keep quota exhaustion explicit when a wait cannot fit or is canceled.
			// The station must not restart page one as a timeout fallback.
			return err
		}
		if attempt == 1 || ctx.Err() != nil || !retryableMonitorError(err) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		timer := time.NewTimer(monitorPageRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Admission uses the whole collection deadline. The per-page HTTP timeout
// starts only after the shared fair queue grants a slot; financial traffic must
// not turn normal queueing into repeated 8s transport failures.
func (s *Service) getMonitorPageData(ctx context.Context, endpoint, key string, out any) error {
	release, err := s.acquireMonitorPage(ctx, endpoint, key)
	if err != nil {
		return err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return err
	}
	budget := monitorBudgetFor(ctx)
	if err := budget.check(); err != nil {
		return err
	}
	pageCtx, cancel := context.WithTimeout(ctx, min(monitorPageTimeout, budget.remaining()))
	defer cancel()
	started := time.Now()
	err = s.readMonitorPage(pageCtx, endpoint, key, out)
	if budget != nil {
		elapsed := time.Since(started)
		budget.activeNS.Add(int64(elapsed))
		budget.httpNS.Add(int64(elapsed))
	}
	if budgetErr := budget.check(); budgetErr != nil {
		return budgetErr
	}
	return err
}

func retryableMonitorError(err error) bool {
	var status remoteHTTPStatusError
	if errors.As(err, &status) {
		return status >= 500 && status <= 599
	}
	var networkError net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &networkError)
}

// Concurrent log types can fail in either order. Keep the public cause stable,
// especially when quota exhaustion is followed by a canceled sibling request.
func mergeMonitorCollectionIssue(current, next string) string {
	priority := func(issue string) int {
		switch issue {
		case "invalid_response":
			return 6
		case "rate_limited":
			return 5
		case "pagination_limit":
			return 4
		case "timeout":
			return 3
		case "upstream_error":
			return 2
		case "collecting":
			return 1
		}
		return 0
	}
	if priority(next) > priority(current) {
		return next
	}
	return current
}

func monitorCollectionIssue(err error) string {
	switch {
	case errors.Is(err, errMonitorCollecting):
		return "collecting"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), errors.Is(err, errMonitorActiveBudget), errors.Is(err, errMonitorAdmissionTimeout):
		return "timeout"
	case errors.Is(err, errMonitorPaginationLimit):
		return "pagination_limit"
	case errors.Is(err, errMonitorInvalidPagination), errors.Is(err, errMonitorInvalidResponse), errors.Is(err, errMonitorAmbiguousDuplicate), errors.Is(err, errRemoteJSONResponseTooLarge):
		return "invalid_response"
	}
	var status remoteHTTPStatusError
	if errors.As(err, &status) && status == 429 {
		return "rate_limited"
	}
	var syntax *json.SyntaxError
	var invalidType *json.UnmarshalTypeError
	if errors.As(err, &syntax) || errors.As(err, &invalidType) {
		return "invalid_response"
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return "timeout"
	}
	return "upstream_error"
}
