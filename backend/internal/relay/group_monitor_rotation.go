package relay

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

const (
	monitorRecoveryBatchSize    = 2
	monitorRecoveryFailureDelay = 15 * time.Second
)

type monitorRecoveryPlanKey struct{}

type monitorRecoveryPair struct {
	index int
	kind  monitorFetchKind
}

type monitorRecoveryIdentity struct {
	externalID int64
	kind       monitorFetchKind
}

type monitorRecoveryLane uint8

const (
	monitorRecoverySharedFailure monitorRecoveryLane = iota
	monitorRecoveryCold
	monitorRecoveryLaneCount
)

type monitorRecoveryState struct {
	cursor     [2][monitorRecoveryLaneCount]int
	retryAfter map[monitorRecoveryIdentity]time.Time
	updatedAt  time.Time
}

type monitorRecoveryPlan struct {
	scope      string
	start      [2][monitorRecoveryLaneCount]int
	next       [2][monitorRecoveryLaneCount]int
	order      []int // monitored offsets in canonical ExternalID order
	externalID map[int]int64
	retryAfter map[monitorRecoveryIdentity]time.Time
	selected   map[monitorRecoveryPair]monitorRecoveryLane
	expected   map[monitorRecoveryPair]monitorRecoveryLane
	mu         sync.Mutex
	once       sync.Once
}

// The cursor is a scheduling hint only. It never represents page/event
// coverage; after process restart the service can safely begin at pair zero.
func monitorRecoveryScope(stationID uint, revision uint64, endpoint, key string, groups []storage.RelayGroup, monitored []int, rangeKey string) string {
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%d\x00%d\x00%s\x00%s\x00", stationID, revision, monitorSourceKey(endpoint, key), rangeKey)
	for _, index := range monitorRecoveryOrder(groups, monitored) {
		var encoded [8]byte
		binary.BigEndian.PutUint64(encoded[:], uint64(groups[monitored[index]].ExternalID))
		_, _ = hash.Write(encoded[:])
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

// Keep caller/UI offsets while making both the scope and cursor position stable
// when presentation-only sort_order changes reorder the monitored groups.
func monitorRecoveryOrder(groups []storage.RelayGroup, monitored []int) []int {
	order := make([]int, 0, len(monitored))
	for index, groupIndex := range monitored {
		if groupIndex >= 0 && groupIndex < len(groups) {
			order = append(order, index)
		}
	}
	sort.SliceStable(order, func(i, j int) bool {
		return groups[monitored[order[i]]].ExternalID < groups[monitored[order[j]]].ExternalID
	})
	return order
}

func allMonitoredIndexes(length int) []int {
	indexes := make([]int, length)
	for index := range indexes {
		indexes[index] = index
	}
	return indexes
}

func monitoredGroupSlice(groups []storage.RelayGroup, monitored []int) []storage.RelayGroup {
	projected := make([]storage.RelayGroup, 0, len(monitored))
	for _, groupIndex := range monitored {
		if groupIndex >= 0 && groupIndex < len(groups) {
			projected = append(projected, groups[groupIndex])
		}
	}
	return projected
}

func (s *Service) ensureMonitorRecoveryPlan(ctx context.Context, stationID uint, revision uint64, endpoint, key string, groups []storage.RelayGroup, monitored []int, rangeKey string) context.Context {
	if !monitorIsBackgroundCollection(ctx) {
		return ctx
	}
	if _, ok := ctx.Value(monitorRecoveryPlanKey{}).(*monitorRecoveryPlan); ok {
		return ctx
	}
	return context.WithValue(ctx, monitorRecoveryPlanKey{}, s.newMonitorRecoveryPlan(stationID, revision, endpoint, key, groups, monitored, rangeKey))
}

func (s *Service) newMonitorRecoveryPlan(stationID uint, revision uint64, endpoint, key string, groups []storage.RelayGroup, candidates []int, rangeKey string) *monitorRecoveryPlan {
	scope := monitorRecoveryScope(stationID, revision, endpoint, key, groups, candidates, rangeKey)
	now := time.Now()
	s.monitorRecoveryMu.Lock()
	if s.monitorRecoveryCursors == nil {
		s.monitorRecoveryCursors = make(map[string]monitorRecoveryState)
	}
	state := s.monitorRecoveryCursors[scope]
	state.updatedAt = now
	retryAfter := make(map[monitorRecoveryIdentity]time.Time, len(state.retryAfter))
	for identity, until := range state.retryAfter {
		if now.Before(until) {
			retryAfter[identity] = until
		}
	}
	state.retryAfter = retryAfter
	s.monitorRecoveryCursors[scope] = state
	s.monitorRecoveryMu.Unlock()
	externalIDs := make(map[int]int64, len(candidates))
	for _, index := range candidates {
		if index >= 0 && index < len(groups) {
			externalIDs[index] = groups[index].ExternalID
		}
	}
	return &monitorRecoveryPlan{
		scope: scope, start: state.cursor, next: state.cursor,
		order:      monitorRecoveryOrder(groups, candidates),
		externalID: externalIDs,
		retryAfter: retryAfter,
		selected:   make(map[monitorRecoveryPair]monitorRecoveryLane),
		expected:   make(map[monitorRecoveryPair]monitorRecoveryLane),
	}
}

func (s *Service) selectMonitorRecoveryPairs(plan *monitorRecoveryPlan, candidates []int, kind monitorFetchKind, lane monitorRecoveryLane, limit int) []int {
	if plan == nil || len(plan.order) == 0 || len(candidates) == 0 || limit <= 0 {
		return nil
	}
	eligible := make(map[int]struct{}, len(candidates))
	for _, index := range candidates {
		eligible[index] = struct{}{}
	}
	plan.mu.Lock()
	defer plan.mu.Unlock()
	used := 0
	for pair := range plan.selected {
		if pair.kind == kind {
			used++
		}
	}
	limit = min(limit, monitorRecoveryBatchSize-used)
	selected := make([]int, 0, max(0, min(limit, len(candidates))))
	start := plan.next[kind][lane]
	for scanned := 0; scanned < len(plan.order) && len(selected) < limit; scanned++ {
		position := (start + scanned) % len(plan.order)
		index := plan.order[position]
		pair := monitorRecoveryPair{index: index, kind: kind}
		if _, ok := eligible[index]; !ok {
			continue
		}
		if _, already := plan.selected[pair]; already {
			continue
		}
		if _, expected := plan.expected[pair]; expected {
			continue
		}
		identity := monitorRecoveryIdentity{externalID: plan.externalID[index], kind: kind}
		if retryAfter := plan.retryAfter[identity]; time.Now().Before(retryAfter) {
			continue
		}
		plan.selected[pair] = lane
		selected = append(selected, index)
		// Keep cold and shared-failure cursors independent. Sharing one position
		// lets a persistent cold subset reset the warm recovery lane on every
		// round, starving all but the first warm group.
		plan.next[kind][lane] = (position + 1) % len(plan.order)
	}
	return selected
}

// Each kind shares one two-read budget across cold peers and shared failures.
// Reserving a slot for a shared failure lets warm peers progress as well.
func (s *Service) deferMonitorRecovery(ctx context.Context, plan *monitorRecoveryPlan, candidates []int, kind monitorFetchKind) []monitorFetchResult {
	return s.deferMonitorRecoveryLane(ctx, plan, candidates, kind, monitorRecoverySharedFailure, monitorRecoveryBatchSize)
}

func (s *Service) deferMonitorColdRecovery(ctx context.Context, plan *monitorRecoveryPlan, candidates []int, kind monitorFetchKind, limit int) []monitorFetchResult {
	return s.deferMonitorRecoveryLane(ctx, plan, candidates, kind, monitorRecoveryCold, limit)
}

func (s *Service) deferMonitorRecoveryLane(ctx context.Context, plan *monitorRecoveryPlan, candidates []int, kind monitorFetchKind, lane monitorRecoveryLane, limit int) []monitorFetchResult {
	if plan == nil {
		results := make([]monitorFetchResult, 0, len(candidates))
		for _, index := range candidates {
			if !monitorIsBackgroundCollection(ctx) {
				scheduleMonitorGroup(ctx, index, kind)
				continue
			}
			results = append(results, monitorFetchResult{index: index, kind: kind, err: errMonitorCollecting, deferred: true})
		}
		return results
	}
	selected := s.selectMonitorRecoveryPairs(plan, candidates, kind, lane, limit)
	for _, index := range selected {
		pair := monitorRecoveryPair{index: index, kind: kind}
		plan.mu.Lock()
		plan.expected[pair] = lane
		plan.mu.Unlock()
		scheduleMonitorGroup(ctx, index, kind)
	}
	results := make([]monitorFetchResult, 0, len(candidates))
	plan.mu.Lock()
	defer plan.mu.Unlock()
	for _, index := range candidates {
		_, scheduled := plan.selected[monitorRecoveryPair{index: index, kind: kind}]
		if scheduled {
			results = append(results, monitorFetchResult{index: index, kind: kind, scheduled: true})
		} else {
			results = append(results, monitorFetchResult{index: index, kind: kind, err: errMonitorCollecting, deferred: true})
		}
	}
	return results
}

// Retain fetched measurements when adding scheduling markers for the same pair.
// For an unselected pair, the marker also records that recovery is still pending;
// update the result's control state while preserving its validated partial rows.
func monitorMergeRecoveryMarkers(results, markers []monitorFetchResult) []monitorFetchResult {
	positions := make(map[monitorRecoveryPair]int, len(results))
	for index, result := range results {
		positions[monitorRecoveryPair{index: result.index, kind: result.kind}] = index
	}
	for _, marker := range markers {
		pair := monitorRecoveryPair{index: marker.index, kind: marker.kind}
		if index, exists := positions[pair]; exists {
			if marker.deferred {
				results[index].deferred = true
				if results[index].err == nil {
					results[index].err = errMonitorCollecting
				}
			}
			continue
		}
		positions[pair] = len(results)
		results = append(results, marker)
	}
	return results
}

// Advance only after scoped workers return. Shared partial rows and queue
// markers cannot move this hint or establish collection coverage.
func (s *Service) finishMonitorRecoveryPlan(plan *monitorRecoveryPlan, results []monitorFetchResult) {
	if plan == nil || plan.scope == "" || len(plan.order) == 0 {
		return
	}
	plan.once.Do(func() {
		plan.mu.Lock()
		defer plan.mu.Unlock()
		terminal := make(map[monitorRecoveryPair]monitorFetchResult, len(plan.expected))
		for _, result := range results {
			if result.scoped && !result.scheduled && !result.deferred && !errors.Is(result.err, context.Canceled) && !errors.Is(result.err, errMonitorConfigurationChanged) && !errors.Is(result.err, errMonitorCollecting) {
				terminal[monitorRecoveryPair{index: result.index, kind: result.kind}] = result
			}
		}
		s.monitorRecoveryMu.Lock()
		defer s.monitorRecoveryMu.Unlock()
		if s.monitorRecoveryCursors == nil {
			s.monitorRecoveryCursors = make(map[string]monitorRecoveryState)
		}
		if _, exists := s.monitorRecoveryCursors[plan.scope]; !exists && len(s.monitorRecoveryCursors) >= publicMonitorCacheEntries {
			oldestKey := ""
			var oldest time.Time
			for scope, candidate := range s.monitorRecoveryCursors {
				if oldestKey == "" || candidate.updatedAt.Before(oldest) ||
					(candidate.updatedAt.Equal(oldest) && scope < oldestKey) {
					oldestKey, oldest = scope, candidate.updatedAt
				}
			}
			if oldestKey != "" {
				delete(s.monitorRecoveryCursors, oldestKey)
			}
		}
		state := s.monitorRecoveryCursors[plan.scope]
		if state.retryAfter == nil {
			state.retryAfter = make(map[monitorRecoveryIdentity]time.Time)
		}
		now := time.Now()
		for pair, result := range terminal {
			identity := monitorRecoveryIdentity{externalID: plan.externalID[pair.index], kind: pair.kind}
			if result.err == nil {
				delete(state.retryAfter, identity)
				continue
			}
			// Back off repeated scoped failures across both cold/shared lanes. This
			// changes scheduling only; the pair remains incomplete and retryable.
			state.retryAfter[identity] = now.Add(monitorRecoveryFailureDelay)
		}
		for identity, until := range state.retryAfter {
			if !now.Before(until) {
				delete(state.retryAfter, identity)
			}
		}
		for kind := monitorFetchUsage; kind <= monitorFetchErrors; kind++ {
			for lane := monitorRecoverySharedFailure; lane < monitorRecoveryLaneCount; lane++ {
				hasExpected, allTerminal := false, true
				for pair, expectedLane := range plan.expected {
					if pair.kind == kind && expectedLane == lane {
						hasExpected = true
						_, completed := terminal[pair]
						allTerminal = allTerminal && completed
					}
				}
				if hasExpected && allTerminal && state.cursor[kind][lane] == plan.start[kind][lane] {
					// Lanes have independent candidate sets (cold peers versus shared
					// failures). Advancing one lane must not reset another lane's fair
					// starting position.
					state.cursor[kind][lane] = plan.next[kind][lane]
				}
			}
		}
		s.monitorRecoveryCursors[plan.scope] = state
	})
}
