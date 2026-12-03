package relay

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	monitorBootstrapTimeout     = 2 * time.Minute
	monitorBootstrapConcurrency = 2
	monitorBootstrapEntries     = 16
	monitorBootstrapResultTTL   = 15 * time.Second
)

var errMonitorCollecting = errors.New("monitor history collection in progress")

// A scoped pass can complete some groups while others fail. Keep those
// independent outcomes instead of discarding every successful group's coverage.
type monitorBootstrapGroupErrors map[int64]error

func (e monitorBootstrapGroupErrors) Error() string {
	return "monitor group history collection incomplete"
}
func (e monitorBootstrapGroupErrors) Unwrap() error { return errMonitorCollecting }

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
		// A station may exceed the page budget even when each monitored group
		// fits. Leave most of this detached task's deadline for scoped reads;
		// the foreground caller's few remaining seconds are not a usable
		// fallback budget for a busy group.
		sharedCtx, sharedCancel := context.WithTimeout(ctx, monitorStationFullTimeout)
		events, err := s.fetchMonitorInterval(sharedCtx, baseURL, key, monitorAllGroups, kind, since, now)
		sharedTimedOut := sharedCtx.Err() == context.DeadlineExceeded
		sharedCancel()
		if ctx.Err() == nil && (errors.Is(err, errMonitorPaginationLimit) || sharedTimedOut) {
			events = nil
			err = s.fetchMonitorBootstrapGroups(ctx, baseURL, key, ids, kind, now, config)
		} else if err == nil {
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

// Complete oversized station histories inside the detached task. Each group
// keeps the existing page, cache and HTTP limits; only independently successful
// reads advance coverage. Prioritize missing coverage and the largest known
// histories so small warm groups cannot consume the busy group's deadline.
func (s *Service) fetchMonitorBootstrapGroups(ctx context.Context, baseURL, key string, groupIDs []int64, kind monitorFetchKind, now time.Time, config monitorWindowConfig) error {
	type groupRead struct {
		id       int64
		reusable bool
		rows     int
	}
	reads := make([]groupRead, 0, len(groupIDs))
	seen := make(map[int64]bool, len(groupIDs))
	for _, id := range groupIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		previous, reusable := s.cachedMonitorWindow(monitorWindowCacheKey(baseURL, key, id, kind, config.key), monitorWindowStart(now, config), now)
		reads = append(reads, groupRead{id: id, reusable: reusable, rows: len(previous.Events)})
	}
	sort.SliceStable(reads, func(i, j int) bool {
		if reads[i].reusable != reads[j].reusable {
			return !reads[i].reusable
		}
		return reads[i].rows > reads[j].rows
	})
	jobs := make(chan int64, len(reads))
	for _, read := range reads {
		jobs <- read.id
	}
	close(jobs)
	var workers sync.WaitGroup
	var resultMu sync.Mutex
	failures := make(monitorBootstrapGroupErrors)
	for worker := 0; worker < min(2, len(reads)); worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for id := range jobs {
				if ctx.Err() != nil {
					return
				}
				if _, err := s.fetchMonitorWindowForConfig(ctx, baseURL, key, id, kind, now, config); err != nil {
					resultMu.Lock()
					failures[id] = err
					resultMu.Unlock()
				}
			}
		}()
	}
	workers.Wait()
	if err := ctx.Err(); err != nil {
		for _, read := range reads {
			cached, reusable := s.cachedMonitorWindow(monitorWindowCacheKey(baseURL, key, read.id, kind, config.key), monitorWindowStart(now, config), now)
			if !reusable || !cached.End.Equal(now) {
				failures[read.id] = err
			}
		}
	}
	if len(failures) != 0 {
		return failures
	}
	return nil
}

// Capture the same snapshots that will be published. Another request may have
// replaced or evicted coverage after awaitMonitorBootstrap validated it. A kind
// is complete only when every captured snapshot covers this exact cutoff.
func (s *Service) monitorBootstrapResults(baseURL, key string, groupIDs []int64, kind monitorFetchKind, now time.Time, config monitorWindowConfig, err error) []monitorFetchResult {
	since := monitorWindowStart(now, config)
	var groupErrors monitorBootstrapGroupErrors
	independent := errors.As(err, &groupErrors)
	snapshots := make([]monitorWindowSnapshot, len(groupIDs))
	valid := make([]bool, len(groupIDs))
	for index, id := range groupIDs {
		cached, reusable := s.cachedMonitorWindow(monitorWindowCacheKey(baseURL, key, id, kind, config.key), since, now)
		snapshots[index] = cached
		valid[index] = reusable && cached.End.Equal(now)
		if err == nil && !valid[index] {
			err = errMonitorCollecting
		}
	}
	results := make([]monitorFetchResult, 0, len(groupIDs))
	for index, cached := range snapshots {
		rows := mergeMonitorWindowEvents(cached.Events, nil, since, now, now, false)
		groupErr := err
		if independent {
			groupErr = groupErrors[groupIDs[index]]
			if groupErr == nil && !valid[index] {
				groupErr = errMonitorCollecting
			}
		}
		result := monitorFetchResult{index: index, kind: kind, err: groupErr}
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
