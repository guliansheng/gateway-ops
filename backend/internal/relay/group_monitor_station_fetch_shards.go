package relay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

type monitorStationIdentityKey struct{}
type monitorStationScopeKey struct{}

// Reuse only immutable, successfully completed UTC-calendar days. Partial first
// and last days remain a normal bounded scan and can never masquerade as a full
// day shard. All segments in this logical range share one page/row/active budget.
func (s *Service) fetchMonitorStationIntervalWithShards(ctx context.Context, stationID uint, baseURL, key string, groups []storage.RelayGroup, monitored []int, kind monitorFetchKind, start, end time.Time, rangeKey, scope string) ([]monitorEvent, error) {
	if !end.After(start) {
		return []monitorEvent{}, nil
	}
	ctx, budget := withMonitorScanBudget(ctx)
	if end.Sub(start) < 20*time.Hour {
		// A short interval can straddle midnight. The usage API accepts a
		// start_date/end_date range, so read that bounded interval once and clip
		// locally; splitting into two date requests multiplies work and lets live
		// OFFSET changes produce inconsistent frames. Such a short edge cannot
		// yield a reusable complete-day shard anyway.
		return s.fetchMonitorInterval(ctx, baseURL, key, monitorAllGroups, kind, start, end.Add(-time.Nanosecond))
	}
	segments := monitorUTCDateShards(start, end)
	if len(segments) == 0 {
		return []monitorEvent{}, nil
	}
	monitoredGroups := make([]storage.RelayGroup, 0, len(monitored))
	for _, index := range monitored {
		if index >= 0 && index < len(groups) {
			monitoredGroups = append(monitoredGroups, groups[index])
		}
	}
	// A busy current/most-recent day can otherwise prevent older closed days
	// from ever receiving a first complete shard. Prefer already closed days,
	// newest first, then read any partial edge at the end.
	sort.SliceStable(segments, func(i, j int) bool {
		fullI := isFullUTCDateSegment(segments[i][0], segments[i][1])
		fullJ := isFullUTCDateSegment(segments[j][0], segments[j][1])
		if fullI != fullJ {
			return fullI
		}
		return segments[i][0].After(segments[j][0])
	})
	cursorKey := monitorStationShardCursorKey(stationID, baseURL, key, scope, rangeKey, monitoredGroups, kind)
	if len(segments) > 1 {
		// Rotate partial edges as well as full days. For a rolling 24h window,
		// one closed UTC date may itself exhaust the page budget; moving to the
		// other edge on the next round still gives that coverage a chance.
		segments = rotateMonitorUTCDateShards(segments, s.monitorStationShardNextDate(cursorKey))
	}
	var all []monitorEvent
	var allBytes int
	seen := make(map[string]int)
	var firstErr error
	appendRequested := func(events []monitorEvent) error {
		var err error
		all, allBytes, err = appendMonitorStationEvents(all, allBytes, seen, events, start, end)
		return err
	}
	for segmentIndex, segment := range segments {
		segmentStart, segmentEnd := segment[0], segment[1]
		fullDay := isFullUTCDateSegment(segmentStart, segmentEnd)
		cacheKey := ""
		if fullDay {
			cacheKey = monitorStationShardKey(stationID, baseURL, key, scope, monitoredGroups, kind, segmentStart, segmentEnd)
			if shard, ok := s.getMonitorStationShard(cacheKey, segmentStart, segmentEnd, time.Now().UTC()); ok {
				if err := appendRequested(shard.Events); err != nil {
					return all, err
				}
				if len(segments) > 1 {
					nextIndex := (segmentIndex + 1) % len(segments)
					next := segments[nextIndex][0].UTC().Format(time.DateOnly)
					s.advanceMonitorStationShardCursor(cursorKey, next, time.Now().UTC())
				}
				continue
			}
		}
		if err := budget.check(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if firstErr != nil {
			// Do not skip ahead and later publish a misleading partial union; still
			// continue only when a prior failure left useful budget for other days.
			if budget.remaining() <= 0 || errors.Is(firstErr, errMonitorPaginationLimit) {
				break
			}
		}
		inclusiveEnd := segmentEnd.Add(-time.Nanosecond)
		if !inclusiveEnd.After(segmentStart) {
			continue
		}
		events, err := s.fetchMonitorInterval(ctx, baseURL, key, monitorAllGroups, kind, segmentStart, inclusiveEnd)
		// fetchMonitorInterval enforces the shared aggregate budget through ctx.
		// Only a complete full-day response is reusable on the next round.
		clipped := make([]monitorEvent, 0, len(events))
		for _, event := range events {
			if !event.createdAt.Before(segmentStart) && event.createdAt.Before(segmentEnd) {
				clipped = append(clipped, event)
			}
		}
		if err == nil && fullDay {
			s.putMonitorStationShard(cacheKey, monitorStationDayShard{Start: segmentStart, End: segmentEnd, CompletedAt: time.Now().UTC(), Events: clipped})
		}
		if len(segments) > 1 && (err == nil || (ctx.Err() == nil && monitorCollectionIssue(err) != "rate_limited")) {
			// The cursor is a fairness hint, not evidence of coverage. Rotate after
			// any real segment attempt that leaves the caller active, including an
			// active-budget timeout, so one hot date cannot monopolize every round.
			nextIndex := (segmentIndex + 1) % len(segments)
			next := segments[nextIndex][0].UTC().Format(time.DateOnly)
			s.advanceMonitorStationShardCursor(cursorKey, next, time.Now().UTC())
		}
		if err := appendRequested(clipped); err != nil {
			return all, err
		}
		if monitorCollectionIssue(err) == "rate_limited" {
			// A 429 is source-wide and takes precedence over any earlier date error;
			// callers must enter the no-fanout path and preserve the real issue.
			firstErr = err
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if monitorCollectionIssue(err) == "rate_limited" {
			// A shared source-wide 429 cooldown applies to all remaining segments.
			// Stop this logical scan rather than multiplying one upstream failure
			// into a request for every remaining UTC day.
			break
		}
	}
	if firstErr != nil {
		return all, firstErr
	}
	return all, nil
}

func monitorStationAnonymousEventFingerprint(event monitorEvent) [32]byte {
	value := struct {
		GroupID             int64     `json:"group_id"`
		CreatedAt           time.Time `json:"created_at"`
		Success             bool      `json:"success"`
		Model               string    `json:"model"`
		Stream              bool      `json:"stream"`
		FirstTokenMS        *int64    `json:"first_token_ms"`
		DurationMS          *int64    `json:"duration_ms"`
		FailureReason       string    `json:"failure_reason"`
		CacheReadTokens     int64     `json:"cache_read_tokens"`
		InputTokens         int64     `json:"input_tokens"`
		CacheCreationTokens int64     `json:"cache_creation_tokens"`
	}{event.groupID, event.createdAt.UTC(), event.success, event.model, event.stream, event.firstTokenMS, event.durationMS, event.failureReason, event.cacheReadTokens, event.inputTokens, event.cacheCreationTokens}
	encoded, _ := json.Marshal(value)
	return sha256.Sum256(encoded)
}

func appendMonitorStationEvents(all []monitorEvent, allBytes int, seen map[string]int, incoming []monitorEvent, start, end time.Time) ([]monitorEvent, int, error) {
	anonymousSeen := make(map[[32]byte]struct{})
	for _, event := range all {
		if monitorWindowEventKey(event) == "" && !event.createdAt.Before(start) && event.createdAt.Before(end) {
			anonymousSeen[monitorStationAnonymousEventFingerprint(event)] = struct{}{}
		}
	}
	for _, event := range incoming {
		if event.createdAt.Before(start) || !event.createdAt.Before(end) {
			continue
		}
		id := monitorWindowEventKey(event)
		if id == "" {
			fingerprint := monitorStationAnonymousEventFingerprint(event)
			if _, duplicate := anonymousSeen[fingerprint]; duplicate {
				// Without an upstream row or request ID we cannot tell a genuine
				// repeated request from the same log row returned by overlapping
				// date-granular pages. Fail closed instead of publishing a
				// potentially double-counted complete range.
				return all, allBytes, errMonitorAmbiguousDuplicate
			}
			anonymousSeen[fingerprint] = struct{}{}
			id = fmt.Sprintf("%d:anonymous:%x", event.groupID, fingerprint)
		} else {
			id = fmt.Sprintf("%d:%s", event.groupID, id)
		}
		if index, ok := seen[id]; ok {
			// A row can move between date-granular scans while upstream logs
			// are inserted. Retain its latest representation once per group.
			if event.createdAt.After(all[index].createdAt) {
				replacementBytes := allBytes - monitorEventBytes(all[index]) + monitorEventBytes(event)
				if replacementBytes > monitorStationShardBytes {
					return all, allBytes, errMonitorPaginationLimit
				}
				allBytes = replacementBytes
				all[index] = event
			}
			continue
		}
		seen[id] = len(all)
		allBytes += monitorEventBytes(event)
		if len(all) >= monitorStationShardEvents || allBytes > monitorStationShardBytes {
			return all, allBytes, errMonitorPaginationLimit
		}
		all = append(all, event)
	}
	return all, allBytes, nil
}

func isFullUTCDateSegment(start, end time.Time) bool {
	start = start.UTC()
	end = end.UTC()
	return start.Hour() == 0 && start.Minute() == 0 && start.Second() == 0 && start.Nanosecond() == 0 &&
		end.Equal(start.AddDate(0, 0, 1))
}
