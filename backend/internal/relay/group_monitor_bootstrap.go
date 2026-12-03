package relay

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	monitorBootstrapTimeout     = 2 * time.Minute
	monitorBootstrapConcurrency = 2
	monitorBootstrapEntries     = 16
	monitorBootstrapResultTTL   = 15 * time.Second
)

var errMonitorCollecting = errors.New("monitor history collection in progress")

type monitorBootstrap struct {
	done     chan struct{}
	end      time.Time
	finished time.Time // Protected by monitorBootstrapMu until done is closed.
	err      error
}

func monitorBootstrapKey(baseURL, key string, groupIDs []int64, kind monitorFetchKind, rangeKey string) string {
	ids := append([]int64(nil), groupIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var signature strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&signature, "%d,", id)
	}
	return monitorWindowCacheKey(baseURL, key, monitorAllGroups, kind, rangeKey) + fmt.Sprintf(":%x", sha256.Sum256([]byte(signature.String())))
}

// Large histories outlive a single public HTTP request. Keep one bounded task
// for a source/range/kind/group set, rather than restarting page one each tick.
// Only a completely validated history can publish window coverage. The task
// stores minimal per-group snapshots, never raw responses or public credentials.
func (s *Service) monitorBootstrapFor(baseURL, key string, groupIDs []int64, kind monitorFetchKind, now time.Time, config monitorWindowConfig) *monitorBootstrap {
	cacheKey := monitorBootstrapKey(baseURL, key, groupIDs, kind, config.key)
	s.monitorBootstrapMu.Lock()
	defer s.monitorBootstrapMu.Unlock()
	if s.monitorBootstraps == nil {
		s.monitorBootstraps = make(map[string]*monitorBootstrap)
	}
	active := 0
	for existingKey, job := range s.monitorBootstraps {
		if !job.finished.IsZero() && time.Since(job.finished) >= monitorBootstrapResultTTL {
			delete(s.monitorBootstraps, existingKey)
			continue
		}
		if job.finished.IsZero() {
			active++
		}
	}
	if job := s.monitorBootstraps[cacheKey]; job != nil {
		return job
	}
	if active >= monitorBootstrapConcurrency {
		return nil
	}
	if len(s.monitorBootstraps) >= monitorBootstrapEntries {
		oldestKey := ""
		var oldest time.Time
		for existingKey, job := range s.monitorBootstraps {
			if !job.finished.IsZero() && (oldestKey == "" || job.finished.Before(oldest)) {
				oldestKey, oldest = existingKey, job.finished
			}
		}
		if oldestKey != "" {
			delete(s.monitorBootstraps, oldestKey)
		}
	}
	background, done, ok := s.beginMonitorBackgroundWork()
	if !ok {
		return nil
	}
	job := &monitorBootstrap{done: make(chan struct{}), end: now}
	s.monitorBootstraps[cacheKey] = job
	ids := append([]int64(nil), groupIDs...)
	go func() {
		defer done()
		ctx, cancel := context.WithTimeout(background, monitorBootstrapTimeout)
		defer cancel()
		since := monitorWindowStart(now, config)
		events, err := s.fetchMonitorInterval(ctx, baseURL, key, monitorAllGroups, kind, since, now)
		if err == nil {
			byGroup := make(map[int64][]monitorEvent, len(ids))
			for _, id := range ids {
				byGroup[id] = nil
			}
			for _, event := range events {
				if _, ok := byGroup[event.groupID]; ok {
					byGroup[event.groupID] = append(byGroup[event.groupID], event)
				}
			}
			for _, id := range ids {
				s.storeMonitorWindow(monitorWindowCacheKey(baseURL, key, id, kind, config.key), monitorWindowSnapshot{Start: since, End: now, FullReadAt: now, Events: byGroup[id]})
			}
		}
		s.monitorBootstrapMu.Lock()
		job.err, job.finished = err, time.Now()
		close(job.done)
		s.monitorBootstrapMu.Unlock()
	}()
	return job
}

// Capture the same snapshots that will be published. Another request may have
// replaced or evicted coverage after awaitMonitorBootstrap validated it. A kind
// is complete only when every captured snapshot covers this exact cutoff.
func (s *Service) monitorBootstrapResults(baseURL, key string, groupIDs []int64, kind monitorFetchKind, now time.Time, config monitorWindowConfig, err error) []monitorFetchResult {
	since := monitorWindowStart(now, config)
	snapshots := make([]monitorWindowSnapshot, len(groupIDs))
	for index, id := range groupIDs {
		cached, reusable := s.cachedMonitorWindow(monitorWindowCacheKey(baseURL, key, id, kind, config.key), since, now)
		snapshots[index] = cached
		if err == nil && (!reusable || !cached.End.Equal(now)) {
			err = errMonitorCollecting
		}
	}
	results := make([]monitorFetchResult, 0, len(groupIDs))
	for index, cached := range snapshots {
		rows := mergeMonitorWindowEvents(cached.Events, nil, since, now, now, false)
		result := monitorFetchResult{index: index, kind: kind, err: err}
		if kind == monitorFetchUsage {
			result.usage = rows
		} else {
			result.errors = rows
		}
		results = append(results, result)
	}
	return results
}

func (s *Service) awaitMonitorBootstrap(ctx context.Context, baseURL, key string, groupIDs []int64, kind monitorFetchKind, now time.Time, config monitorWindowConfig) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	job := s.monitorBootstrapFor(baseURL, key, groupIDs, kind, now, config)
	if job == nil {
		return errMonitorCollecting
	}
	select {
	case <-job.done:
		if job.err != nil {
			return job.err
		}
		// A task begun by an earlier request only covers its own cutoff.
		// Display its known rows, then let the next tick perform a fresh delta.
		if !job.end.Equal(now) {
			return errMonitorCollecting
		}
		for _, id := range groupIDs {
			cached, reusable := s.cachedMonitorWindow(monitorWindowCacheKey(baseURL, key, id, kind, config.key), monitorWindowStart(now, config), now)
			if !reusable || !cached.End.Equal(now) {
				return errMonitorCollecting
			}
		}
		return nil
	case <-ctx.Done():
		return errMonitorCollecting
	}
}
