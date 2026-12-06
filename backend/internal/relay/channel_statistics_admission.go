package relay

import (
	"context"
	"errors"
	"sync"
)

const channelStatisticsMaxPendingCollections = 128

var errChannelStatisticsAdmissionFull = errors.New("financial collection queue is full")

type channelStatisticsCollectionContextKey struct{}

type channelStatisticsCollectionLease struct {
	service *Service
	ctx     context.Context
	cancel  context.CancelFunc
	owner   *channelStatisticsCollectionWaiter
}

type channelStatisticsCollectionWaiter struct {
	ctx      context.Context
	today    bool
	notified chan struct{}
}

// AcquireChannelStatisticsCollection serializes complete financial collections,
// including fresh notification checks, before their 90-second collection budget
// begins. Today receives at most two admissions ahead of an already-waiting
// other range. FIFO order within each class and borrowing an empty class keep
// long ranges from starving; no queued work holds an HTTP slot or send grant.
// This minimal global lease is intentionally stricter than a source-set lease:
// prepared configurations can overlap, change, or use one credential at several
// stations, and two full batches can exceed the source budget even without 429.
func (s *Service) AcquireChannelStatisticsCollection(ctx context.Context, rangeName string) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	s.channelStatisticsCollectionMu.Lock()
	defer s.channelStatisticsCollectionMu.Unlock()
	// The snapshot service obtains admission before creating its timeout. Its
	// nested Collect call must reuse that exact live lease, never take it twice.
	if lease, ok := ctx.Value(channelStatisticsCollectionContextKey{}).(*channelStatisticsCollectionLease); ok &&
		lease.service == s && s.channelStatisticsCollection == lease && lease.ctx.Err() == nil {
		return ctx, func() {}, nil
	}
	if len(s.channelStatisticsWaiting[0])+len(s.channelStatisticsWaiting[1]) >= channelStatisticsMaxPendingCollections {
		return nil, nil, errChannelStatisticsAdmissionFull
	}
	waiter := &channelStatisticsCollectionWaiter{ctx: ctx, today: rangeName == "today", notified: make(chan struct{})}
	index := 1
	if waiter.today {
		index = 0
	}
	s.channelStatisticsWaiting[index] = append(s.channelStatisticsWaiting[index], waiter)
	s.admitChannelStatisticsCollectionLocked()
	// Waiting does not start a child deadline. Caller cancellation still bounds
	// explicit checks, and service-owned background contexts bound shutdown.
	s.channelStatisticsCollectionMu.Unlock()
	select {
	case <-waiter.notified:
	case <-ctx.Done():
	}
	s.channelStatisticsCollectionMu.Lock()
	lease := s.channelStatisticsCollection
	if err := ctx.Err(); err != nil {
		s.removeChannelStatisticsWaiterLocked(waiter)
		if lease != nil && lease.owner == waiter {
			lease.cancel()
			s.channelStatisticsCollection = nil
		}
		s.admitChannelStatisticsCollectionLocked()
		return nil, nil, err
	}
	if lease == nil || lease.owner != waiter {
		// Only cancellation can remove a notified owner. Never issue an
		// unowned token if a future lifecycle changes that invariant.
		return nil, nil, context.Canceled
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			s.channelStatisticsCollectionMu.Lock()
			defer s.channelStatisticsCollectionMu.Unlock()
			if s.channelStatisticsCollection == lease {
				lease.cancel()
				s.channelStatisticsCollection = nil
				s.admitChannelStatisticsCollectionLocked()
			}
		})
	}
	return context.WithValue(lease.ctx, channelStatisticsCollectionContextKey{}, lease), release, nil
}

func (s *Service) removeChannelStatisticsWaiterLocked(waiter *channelStatisticsCollectionWaiter) {
	for index, queue := range s.channelStatisticsWaiting {
		for i, candidate := range queue {
			if candidate == waiter {
				copy(queue[i:], queue[i+1:])
				queue[len(queue)-1] = nil
				s.channelStatisticsWaiting[index] = queue[:len(queue)-1]
				return
			}
		}
	}
}

func (s *Service) admitChannelStatisticsCollectionLocked() {
	if s.channelStatisticsCollection != nil {
		return
	}
	for index, queue := range s.channelStatisticsWaiting {
		kept := queue[:0]
		for _, waiter := range queue {
			if waiter.ctx.Err() == nil {
				kept = append(kept, waiter)
			}
		}
		clear(queue[len(kept):])
		s.channelStatisticsWaiting[index] = kept
	}
	hasToday := len(s.channelStatisticsWaiting[0]) > 0
	hasOther := len(s.channelStatisticsWaiting[1]) > 0
	if !hasToday && !hasOther {
		s.channelStatisticsTodayRuns = 0
		return
	}
	index := 1
	if hasToday && (!hasOther || s.channelStatisticsTodayRuns < 2) {
		index = 0
	}
	waiter := s.channelStatisticsWaiting[index][0]
	s.channelStatisticsWaiting[index][0] = nil
	s.channelStatisticsWaiting[index] = s.channelStatisticsWaiting[index][1:]
	if index == 0 {
		s.channelStatisticsTodayRuns = min(s.channelStatisticsTodayRuns+1, 2)
	} else {
		s.channelStatisticsTodayRuns = 0
	}
	leaseCtx, cancel := context.WithCancel(waiter.ctx)
	s.channelStatisticsCollection = &channelStatisticsCollectionLease{service: s, ctx: leaseCtx, cancel: cancel, owner: waiter}
	close(waiter.notified)
}
