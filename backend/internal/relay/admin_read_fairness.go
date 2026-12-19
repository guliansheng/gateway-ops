package relay

import (
	"context"
	"sync"
	"time"
)

// The class is an internal context value, never a URL, query parameter, reader
// name, or arbitrary priority supplied by a caller. Untagged reads are ordinary.
type adminReadClass uint8

const (
	adminReadOther adminReadClass = iota
	adminReadFinancial
	adminReadMonitor
	adminReadClassCount
)

type adminReadClassContextKey struct{}

func withFinancialAdminRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, adminReadClassContextKey{}, adminReadFinancial)
}

func withMonitorAdminRead(ctx context.Context) context.Context {
	if adminReadClassForContext(ctx) == adminReadFinancial {
		return ctx
	}
	return context.WithValue(ctx, adminReadClassContextKey{}, adminReadMonitor)
}

func adminReadClassForContext(ctx context.Context) adminReadClass {
	if class, ok := ctx.Value(adminReadClassContextKey{}).(adminReadClass); ok && (class == adminReadFinancial || class == adminReadMonitor) {
		return class
	}
	return adminReadOther
}

const (
	adminReadFinancialWeight        = 3
	adminReadFinancialReservedSlots = 2
	adminReadFairnessMaxSources     = monitorWindowCacheEntries
	adminReadFairnessMaxQueued      = 1024
	adminReadFairnessMaxSourceQueue = 128
)

// All fields use Service.channelStatisticsBudgetMu. No dispatcher goroutine or
// future send reservation is needed. Both source keys and the queues are bounded;
// callers beyond capacity wait with their own context, without a global slot.
type adminReadFairnessState struct {
	sources           map[string]*adminReadFairSource
	changed           chan struct{}
	sequence          uint64
	queued            int
	financialQueued   int
	financialInFlight int
}

type adminReadFairSource struct {
	queues       [adminReadClassCount][]*adminReadFairWaiter
	financialRun int
	lastOrdinary adminReadClass
}

type adminReadFairWaiter struct {
	ctx    context.Context
	source string
	class  adminReadClass
	ticket uint64
	queued bool
}

// Financial sends keep their 3:1 weight against combined ordinary work. Monitor
// pages and other ordinary reads alternate within that ordinary share, with FIFO
// order in each lane. An idle lane lends its turn. Across sources the oldest
// eligible lane head wins. Waiting never reserves a future grant or HTTP slot.
func (s *Service) acquireFairAdminRead(ctx context.Context, endpoint, key string) (func(), error) {
	source := monitorSourceKey(endpoint, key)
	s.monitorPageOnce.Do(func() { s.monitorPageSlots = make(chan struct{}, monitorPageConcurrency) })
	waiter, err := s.enqueueFairAdminRead(ctx, endpoint, key, source)
	if err != nil {
		return nil, err
	}
	defer s.removeFairAdminRead(waiter)

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.monitorSourceCoolingDown(endpoint, key); err != nil {
			return nil, err
		}
		release, changed, delay, err := s.tryFairAdminRead(waiter, endpoint, key)
		if err != nil || release != nil {
			return release, err
		}
		if err := waitFairAdminRead(ctx, changed, delay); err != nil {
			return nil, err
		}
	}
}

func (s *Service) enqueueFairAdminRead(ctx context.Context, endpoint, key, source string) (*adminReadFairWaiter, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.monitorSourceCoolingDown(endpoint, key); err != nil {
			return nil, err
		}
		s.channelStatisticsBudgetMu.Lock()
		now := time.Now()
		s.pruneFairAdminReadsLocked(now)
		state := &s.adminReadFairness
		group := state.sources[source]
		canAddSource := group != nil || len(state.sources) < adminReadFairnessMaxSources
		if canAddSource && state.queued < adminReadFairnessMaxQueued && (group == nil || fairAdminReadSourceQueued(group) < adminReadFairnessMaxSourceQueue) {
			if state.sources == nil {
				state.sources = make(map[string]*adminReadFairSource)
			}
			if group == nil {
				group = &adminReadFairSource{}
				state.sources[source] = group
			}
			state.sequence++
			waiter := &adminReadFairWaiter{ctx: ctx, source: source, class: adminReadClassForContext(ctx), ticket: state.sequence, queued: true}
			group.queues[waiter.class] = append(group.queues[waiter.class], waiter)
			state.queued++
			if waiter.class == adminReadFinancial {
				state.financialQueued++
			}
			s.signalFairAdminReadsLocked()
			s.channelStatisticsBudgetMu.Unlock()
			return waiter, nil
		}
		changed := s.fairAdminReadChangedLocked()
		delay := s.fairAdminReadCapacityDelayLocked(now)
		s.channelStatisticsBudgetMu.Unlock()
		if err := waitFairAdminRead(ctx, changed, delay); err != nil {
			return nil, err
		}
	}
}

func (s *Service) tryFairAdminRead(waiter *adminReadFairWaiter, endpoint, key string) (func(), <-chan struct{}, time.Duration, error) {
	s.channelStatisticsBudgetMu.Lock()
	defer s.channelStatisticsBudgetMu.Unlock()
	now := time.Now()
	s.pruneFairAdminReadsLocked(now)
	if err := waiter.ctx.Err(); err != nil {
		return nil, nil, 0, err
	}
	changed := s.fairAdminReadChangedLocked()
	delay := s.fairAdminReadDelayLocked(waiter.source, now)
	if s.nextFairAdminReadLocked(now) != waiter {
		// Production releases notify changed immediately. A bounded timer also
		// observes legacy/test users of the raw shared slot channel, whose
		// release cannot send that notification. It is not a send reservation.
		if delay <= 0 && len(s.monitorPageSlots) >= cap(s.monitorPageSlots) {
			delay = channelStatisticsReadInterval
		}
		return nil, changed, delay, nil
	}

	// A pacing or fairness waiter never holds an in-flight slot. This send is
	// nonblocking and the grant is checked again while the actual slot is held.
	select {
	case s.monitorPageSlots <- struct{}{}:
	default:
		return nil, changed, delay, nil
	}
	if err := waiter.ctx.Err(); err != nil {
		<-s.monitorPageSlots
		return nil, nil, 0, err
	}
	if err := s.monitorSourceCoolingDown(endpoint, key); err != nil {
		<-s.monitorPageSlots
		return nil, nil, 0, err
	}
	now = time.Now()
	if delay := s.fairAdminReadDelayLocked(waiter.source, now); delay > 0 {
		<-s.monitorPageSlots
		return nil, changed, delay, nil
	}
	if err := waiter.ctx.Err(); err != nil {
		<-s.monitorPageSlots
		return nil, nil, 0, err
	}

	if s.channelStatisticsNextRead == nil {
		s.channelStatisticsNextRead = make(map[string]time.Time)
	}
	interval := s.adminReadInterval
	if interval <= 0 {
		interval = channelStatisticsReadInterval
	}
	s.channelStatisticsNextRead[waiter.source] = now.Add(interval)
	group := s.adminReadFairness.sources[waiter.source]
	if waiter.class == adminReadFinancial {
		if fairAdminReadOrdinaryHead(group) != nil {
			group.financialRun = min(adminReadFinancialWeight, group.financialRun+1)
		} else {
			group.financialRun = 0
		}
		s.adminReadFairness.financialInFlight++
	} else {
		group.financialRun = 0
		group.lastOrdinary = waiter.class
	}
	s.removeFairAdminReadLocked(waiter)
	s.signalFairAdminReadsLocked()

	var once sync.Once
	release := func() {
		once.Do(func() {
			s.channelStatisticsBudgetMu.Lock()
			<-s.monitorPageSlots
			if waiter.class == adminReadFinancial {
				s.adminReadFairness.financialInFlight--
			}
			s.pruneFairAdminReadsLocked(time.Now())
			s.signalFairAdminReadsLocked()
			s.channelStatisticsBudgetMu.Unlock()
		})
	}
	return release, nil, 0, nil
}

func (s *Service) nextFairAdminReadLocked(now time.Time) *adminReadFairWaiter {
	if len(s.monitorPageSlots) >= cap(s.monitorPageSlots) {
		return nil
	}
	state := &s.adminReadFairness
	ordinarySlots := len(s.monitorPageSlots) - state.financialInFlight
	financialPending := state.financialQueued > 0 || state.financialInFlight > 0
	ordinaryBlocked := financialPending && ordinarySlots >= monitorPageConcurrency-adminReadFinancialReservedSlots
	var selected *adminReadFairWaiter
	for source, group := range state.sources {
		if s.fairAdminReadDelayLocked(source, now) > 0 || s.fairAdminReadSourceCoolingDown(source, now) {
			continue
		}
		financial := group.queues[adminReadFinancial]
		head := fairAdminReadOrdinaryHead(group)
		if len(financial) > 0 && (head == nil || group.financialRun < adminReadFinancialWeight || ordinaryBlocked) {
			head = financial[0]
		} else if ordinaryBlocked {
			continue
		}
		if head != nil && (selected == nil || head.ticket < selected.ticket) {
			selected = head
		}
	}
	return selected
}

func (s *Service) fairAdminReadSourceCoolingDown(source string, now time.Time) bool {
	// Lock order is budget -> cooldown; cooldown writers release their lock
	// before logging, and never acquire the budget lock while holding it.
	s.monitorSourceMu.Lock()
	defer s.monitorSourceMu.Unlock()
	return now.Before(s.monitorSourceCooldowns[source])
}

func (s *Service) fairAdminReadDelayLocked(source string, now time.Time) time.Duration {
	if next := s.channelStatisticsNextRead[source]; now.Before(next) {
		return next.Sub(now)
	}
	if _, exists := s.channelStatisticsNextRead[source]; !exists && len(s.channelStatisticsNextRead) >= adminReadFairnessMaxSources {
		return s.fairAdminReadCapacityDelayLocked(now)
	}
	return 0
}

func (s *Service) fairAdminReadCapacityDelayLocked(now time.Time) time.Duration {
	var first time.Time
	for _, next := range s.channelStatisticsNextRead {
		if now.Before(next) && (first.IsZero() || next.Before(first)) {
			first = next
		}
	}
	if first.IsZero() {
		return 0
	}
	return first.Sub(now)
}

func (s *Service) removeFairAdminRead(waiter *adminReadFairWaiter) {
	s.channelStatisticsBudgetMu.Lock()
	defer s.channelStatisticsBudgetMu.Unlock()
	if s.removeFairAdminReadLocked(waiter) {
		s.pruneFairAdminReadsLocked(time.Now())
		s.signalFairAdminReadsLocked()
	}
}

func (s *Service) removeFairAdminReadLocked(waiter *adminReadFairWaiter) bool {
	if !waiter.queued {
		return false
	}
	group := s.adminReadFairness.sources[waiter.source]
	queue := group.queues[waiter.class]
	for i, item := range queue {
		if item != waiter {
			continue
		}
		copy(queue[i:], queue[i+1:])
		queue[len(queue)-1] = nil
		group.queues[waiter.class] = queue[:len(queue)-1]
		waiter.queued = false
		s.adminReadFairness.queued--
		if waiter.class == adminReadFinancial {
			s.adminReadFairness.financialQueued--
		}
		if fairAdminReadOrdinaryHead(group) == nil {
			group.financialRun = 0
		}
		return true
	}
	return false
}

func (s *Service) pruneFairAdminReadsLocked(now time.Time) {
	changed := false
	for source, group := range s.adminReadFairness.sources {
		for class := adminReadOther; class < adminReadClassCount; class++ {
			for i := len(group.queues[class]) - 1; i >= 0; i-- {
				waiter := group.queues[class][i]
				if waiter.ctx.Err() != nil {
					changed = s.removeFairAdminReadLocked(waiter) || changed
				}
			}
		}
		if fairAdminReadSourceQueued(group) == 0 && !now.Before(s.channelStatisticsNextRead[source]) {
			delete(s.adminReadFairness.sources, source)
			changed = true
		}
	}
	for source, next := range s.channelStatisticsNextRead {
		if !now.Before(next) {
			delete(s.channelStatisticsNextRead, source)
			changed = true
		}
	}
	if changed {
		s.signalFairAdminReadsLocked()
	}
}

func fairAdminReadOrdinaryHead(group *adminReadFairSource) *adminReadFairWaiter {
	other := group.queues[adminReadOther]
	monitor := group.queues[adminReadMonitor]
	if len(other) > 0 && (len(monitor) == 0 || group.lastOrdinary == adminReadMonitor) {
		return other[0]
	}
	if len(monitor) > 0 {
		return monitor[0]
	}
	return nil
}

func fairAdminReadSourceQueued(group *adminReadFairSource) int {
	return len(group.queues[adminReadOther]) + len(group.queues[adminReadFinancial]) + len(group.queues[adminReadMonitor])
}

func (s *Service) fairAdminReadChangedLocked() <-chan struct{} {
	if s.adminReadFairness.changed == nil {
		s.adminReadFairness.changed = make(chan struct{})
	}
	return s.adminReadFairness.changed
}

func (s *Service) signalFairAdminReadsLocked() {
	if s.adminReadFairness.changed != nil {
		close(s.adminReadFairness.changed)
	}
	s.adminReadFairness.changed = make(chan struct{})
}

func waitFairAdminRead(ctx context.Context, changed <-chan struct{}, delay time.Duration) error {
	if delay <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
			return nil
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-changed:
		return nil
	case <-timer.C:
		return nil
	}
}
