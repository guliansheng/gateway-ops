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
	// Queue markers are scheduler control flow, not fetched measurements. They
	// must never publish a zero-valued group as a successful refresh.
	if result.scheduled {
		return
	}
	if progress, ok := ctx.Value(monitorProgressKey{}).(monitorProgressFunc); ok {
		progress(result)
	}
}

type monitorGroupFetchState struct {
	usage, errors                       []monitorEvent
	usageOK, errorsOK                   bool
	usageDone, errorsDone               bool
	usageIssue, errorsIssue             string
	usageIssueScoped, errorsIssueScoped bool
}

func (state *monitorGroupFetchState) accept(result monitorFetchResult) {
	issue := ""
	if result.scheduled {
		return
	}
	if result.deferred {
		// Deferred means no attempt was made for this pair. Never let it overwrite
		// an actual shared partial/error or a successful scoped result.
		if result.kind == monitorFetchUsage && state.usageDone || result.kind == monitorFetchErrors && state.errorsDone {
			return
		}
		issue = "collecting"
		if result.err != nil && result.err != errMonitorCollecting {
			issue = monitorCollectionIssue(result.err)
		}
	} else if result.err != nil {
		issue = monitorCollectionIssue(result.err)
	}
	complete := result.err == nil && !result.deferred
	merge := func(previous []monitorEvent, previousDone, previousOK bool, previousIssue string, incoming []monitorEvent) ([]monitorEvent, bool, bool, string) {
		if result.deferred && previousDone && !previousOK {
			// A real incomplete shared attempt can still contribute useful rows,
			// while the scoped retry marker says this pair is being rotated in the
			// background. Keep the rows, but report pending recovery rather than
			// making the old shared error look like a new scoped failure.
			combined := append(append([]monitorEvent(nil), previous...), incoming...)
			return mergeMonitorWindowEvents(nil, combined, time.Time{}, time.Now(), time.Time{}, true), true, false, "collecting"
		}
		if !result.deferred && previousDone && previousOK && !complete {
			return previous, previousDone, previousOK, previousIssue
		}
		if result.deferred && previousDone {
			return previous, previousDone, previousOK, previousIssue
		}
		if !result.deferred && previousDone && !previousOK && !complete && previousIssue == "collecting" && !result.scoped {
			// A later shared partial cannot undo a pending marker for a pair that
			// was not selected for scoped recovery in this round.
			combined := append([]monitorEvent(nil), previous...)
			combined = append(combined, incoming...)
			return mergeMonitorWindowEvents(nil, combined, time.Time{}, time.Now(), time.Time{}, true), true, false, "collecting"
		}
		if !result.deferred && previousDone && !previousOK && !complete && previousIssue != "collecting" {
			// Keep useful rows from the shared partial scan if a selected scoped
			// retry also fails; the original issue best describes the truncation.
			combined := append([]monitorEvent(nil), previous...)
			combined = append(combined, incoming...)
			return mergeMonitorWindowEvents(nil, combined, time.Time{}, time.Now(), time.Time{}, true), true, false, previousIssue
		}
		return incoming, true, complete, issue
	}
	if result.kind == monitorFetchUsage {
		state.usage, state.usageDone, state.usageOK, state.usageIssue = merge(state.usage, state.usageDone, state.usageOK, state.usageIssue, result.usage)
		return
	}
	state.errors, state.errorsDone, state.errorsOK, state.errorsIssue = merge(state.errors, state.errorsDone, state.errorsOK, state.errorsIssue, result.errors)
}

func monitorGroupFromFetch(group storage.RelayGroup, state monitorGroupFetchState, now time.Time, config monitorWindowConfig) PublicGroupMonitorGroup {
	complete := state.usageOK && state.errorsOK
	failures := filterRecoveredMonitorFailures(state.usage, state.errors)
	events := append(append(make([]monitorEvent, 0, len(state.usage)+len(failures)), state.usage...), failures...)
	item := buildPublicGroupMonitorGroupFromEvents(group, events, complete, monitorWindowEnd(now, config))
	item.collectedAt = now
	item.CollectionIssue = mergeMonitorCollectionIssue(state.usageIssue, state.errorsIssue)
	var summary cacheRateSummary
	item.Buckets, item.CacheRate, item.FirstTokenMS, summary = buildMonitorBucketsFromEvents(events, complete, state.usageOK, now, config)
	item.CacheSampleCount, item.CachePromptTokens, item.CacheReadTokens = summary.SampleCount, summary.PromptTokens, summary.ReadTokens
	item.CacheRatePromptTokens, item.CacheRateReadTokens = summary.PromptTokens, summary.ReadTokens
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
