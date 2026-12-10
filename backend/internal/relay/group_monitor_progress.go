package relay

import (
	"context"
	"sync"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

type monitorProgressKey struct{}
type monitorProgressFunc func(monitorFetchResult)

type monitorGroupScheduleKey struct{}
type monitorGroupScheduleFunc func(int, monitorFetchKind)

func scheduleMonitorGroup(ctx context.Context, index int, kind monitorFetchKind) {
	if schedule, ok := ctx.Value(monitorGroupScheduleKey{}).(monitorGroupScheduleFunc); ok {
		schedule(index, kind)
	}
}

func publishMonitorProgress(ctx context.Context, result monitorFetchResult) {
	if progress, ok := ctx.Value(monitorProgressKey{}).(monitorProgressFunc); ok {
		progress(result)
	}
}

type monitorGroupFetchState struct {
	usage, errors         []monitorEvent
	usageOK, errorsOK     bool
	usageDone, errorsDone bool
	issue                 string
}

func (state *monitorGroupFetchState) accept(result monitorFetchResult) {
	if result.err != nil {
		state.issue = mergeMonitorCollectionIssue(state.issue, monitorCollectionIssue(result.err))
	}
	if result.kind == monitorFetchUsage {
		state.usage, state.usageOK, state.usageDone = result.usage, result.err == nil, true
	} else {
		state.errors, state.errorsOK, state.errorsDone = result.errors, result.err == nil, true
	}
}

func monitorGroupFromFetch(group storage.RelayGroup, state monitorGroupFetchState, now time.Time, config monitorWindowConfig) PublicGroupMonitorGroup {
	complete := state.usageOK && state.errorsOK
	failures := filterRecoveredMonitorFailures(state.usage, state.errors)
	events := append(append(make([]monitorEvent, 0, len(state.usage)+len(failures)), state.usage...), failures...)
	item := buildPublicGroupMonitorGroupFromEvents(group, events, complete, monitorWindowEnd(now, config))
	item.collectedAt, item.CollectionIssue = now, state.issue
	var summary cacheRateSummary
	item.Buckets, item.CacheRate, item.FirstTokenMS, summary = buildMonitorBucketsFromEvents(events, complete, state.usageOK, now, config)
	item.CacheSampleCount, item.CachePromptTokens, item.CacheReadTokens = summary.SampleCount, summary.PromptTokens, summary.ReadTokens
	item.CacheRatePromptTokens, item.CacheRateReadTokens = summary.RatePromptTokens, summary.RateReadTokens
	item.CacheSampleStatus = cacheSampleStatus(item.CacheSampleCount, item.CachePromptTokens, state.usageOK)
	return item
}

// A completed peer publishes immediately, not after a new/hot group's history
// finishes. The provisional frame is explicitly NOT a completed station summary.
// Existing generation/scope checks and durable write locking still apply.
func (s *Service) monitorProgress(ctx context.Context, inputs publicMonitorInputs, config monitorWindowConfig, revision uint64, now time.Time) monitorProgressFunc {
	var mu sync.Mutex
	states := make([]monitorGroupFetchState, len(inputs.groups))
	view := coldPublicMonitor(inputs, config)
	view.UpdatedAt = now
	return func(result monitorFetchResult) {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil || result.index < 0 || result.index >= len(states) {
			return
		}
		state := &states[result.index]
		state.accept(result)
		if !state.usageDone || !state.errorsDone || !state.usageOK || !state.errorsOK {
			return
		}
		view.Groups[result.index] = monitorGroupFromFetch(inputs.groups[result.index], *state, now, config)
		setPublicMonitorSummary(&view, false)
		if s.storePublicMonitorRevision(inputs.station.ID, config.key, view, revision, inputs.scope) {
			completed := view
			completed.Groups = []PublicGroupMonitorGroup{view.Groups[result.index]}
			s.persistPublicMonitorGroups(ctx, inputs, config, revision, completed)
		}
	}
}
