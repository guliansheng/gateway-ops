package channelstats

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/relay"
)

type statisticsAdmissionRequest struct {
	ctx       context.Context
	rangeName string
}

type statisticsAdmissionToken struct{}

type statisticsAdmissionUsage struct {
	*statisticsFixture
	acquire            func(context.Context, string) (context.Context, func(), error)
	collectionContexts chan context.Context
	localContexts      chan context.Context
}

func (u *statisticsAdmissionUsage) AcquireChannelStatisticsCollection(ctx context.Context, rangeName string) (context.Context, func(), error) {
	return u.acquire(ctx, rangeName)
}

func (u *statisticsAdmissionUsage) CollectChannelStatistics(ctx context.Context, inputs relay.ChannelStatisticsInputs, since, until time.Time) (relay.ChannelStatisticsUsage, error) {
	if u.collectionContexts != nil {
		u.collectionContexts <- ctx
	}
	return u.statisticsFixture.CollectChannelStatistics(ctx, inputs, since, until)
}

func (u *statisticsAdmissionUsage) ChannelConsumptionTotalsAt(ctx context.Context, since, until time.Time) (map[uint]float64, error) {
	if u.localContexts != nil {
		u.localContexts <- ctx
	}
	return u.statisticsFixture.ChannelConsumptionTotalsAt(ctx, since, until)
}

func (u *statisticsAdmissionUsage) service(store SnapshotStore) *Service {
	svc := New(u, u, u, u, nil, nil)
	svc.now = u.clock
	svc.EnableSnapshots(store)
	return svc
}

func receiveStatisticsAdmission(t *testing.T, requests <-chan statisticsAdmissionRequest) statisticsAdmissionRequest {
	t.Helper()
	select {
	case request := <-requests:
		return request
	case <-time.After(time.Second):
		t.Fatal("collection did not enter whole-round admission")
		return statisticsAdmissionRequest{}
	}
}

func receiveStatisticsCollectionContext(t *testing.T, contexts <-chan context.Context) context.Context {
	t.Helper()
	select {
	case ctx := <-contexts:
		return ctx
	case <-time.After(time.Second):
		t.Fatal("admitted collection did not start")
		return nil
	}
}

func assertStatisticsCollectionBudget(t *testing.T, ctx context.Context) {
	t.Helper()
	deadline, bounded := ctx.Deadline()
	if remaining := time.Until(deadline); !bounded || remaining < 88*time.Second || remaining > 90*time.Second {
		t.Fatalf("collection did not get its own 90-second deadline after admission: bounded=%v remaining=%v", bounded, remaining)
	}
}

func TestStatisticsAdmissionWaitDoesNotSpendCollectionDeadline(t *testing.T) {
	f := newStatisticsFixture()
	queuedAt := f.clock()
	requests := make(chan statisticsAdmissionRequest, 1)
	grant := make(chan struct{})
	var releases atomic.Int64
	u := &statisticsAdmissionUsage{statisticsFixture: f,
		collectionContexts: make(chan context.Context, 1), localContexts: make(chan context.Context, 1)}
	u.acquire = func(ctx context.Context, rangeName string) (context.Context, func(), error) {
		requests <- statisticsAdmissionRequest{ctx: ctx, rangeName: rangeName}
		select {
		case <-grant:
			return context.WithValue(ctx, statisticsAdmissionToken{}, true), func() { releases.Add(1) }, nil
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	svc := u.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	readStatistics(t, svc, "today")
	request := receiveStatisticsAdmission(t, requests)
	if _, bounded := request.ctx.Deadline(); bounded || request.rangeName != "today" {
		t.Fatalf("background admission inherited the collection deadline or wrong range: bounded=%v range=%q", bounded, request.rangeName)
	}
	f.mu.Lock()
	beforeCalls, beforeConsumption, beforeRecharge := f.calls, f.consumptionUntil, f.rechargeUntil
	f.mu.Unlock()
	if beforeCalls != 0 || !beforeConsumption.IsZero() || !beforeRecharge.IsZero() {
		t.Fatal("waiting for admission performed local amount or upstream reads")
	}
	// Advance the business clock beyond the entire collection timeout without a
	// 90-second test sleep. The captured contexts separately verify the timeout
	// is absent while queued and starts in real time only after the grant.
	f.advance(91 * time.Second)
	admittedAt := f.clock()
	close(grant)
	collectionCtx := receiveStatisticsCollectionContext(t, u.collectionContexts)
	assertStatisticsCollectionBudget(t, collectionCtx)
	localCtx := receiveStatisticsCollectionContext(t, u.localContexts)
	localDeadline, _ := localCtx.Deadline()
	collectionDeadline, _ := collectionCtx.Deadline()
	if !localDeadline.Equal(collectionDeadline) {
		t.Fatal("local amount reads did not share the admitted collection deadline")
	}
	if collectionCtx.Value(statisticsAdmissionToken{}) != true {
		t.Fatal("the relay admission token was lost before the upstream collector")
	}
	awaitStatisticsIdle(t, svc)
	view, err := svc.ReadSnapshot(context.Background(), "today")
	if err != nil || !view.Complete || view.UpdatedAt == nil || view.CollectionStartedAt == nil ||
		!view.CollectionStartedAt.Equal(admittedAt) || !view.UpdatedAt.Equal(admittedAt) ||
		view.RangeEnd == nil || !view.RangeEnd.Equal(queuedAt) || releases.Load() != 1 {
		t.Fatalf("admitted capture changed its queued interval, start time, or release count: view=%+v releases=%d err=%v", view, releases.Load(), err)
	}
}

func TestStatisticsAdmissionStopCancelsQueuedCollection(t *testing.T) {
	f := newStatisticsFixture()
	requests := make(chan statisticsAdmissionRequest, 1)
	canceled := make(chan struct{})
	u := &statisticsAdmissionUsage{statisticsFixture: f}
	u.acquire = func(ctx context.Context, rangeName string) (context.Context, func(), error) {
		requests <- statisticsAdmissionRequest{ctx: ctx, rangeName: rangeName}
		<-ctx.Done()
		close(canceled)
		return nil, nil, ctx.Err()
	}
	svc := u.service(nil)
	readStatistics(t, svc, "today")
	receiveStatisticsAdmission(t, requests)
	stopped := make(chan struct{})
	go func() {
		svc.StopStatisticsBackgroundWork()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel and join admission waiting")
	}
	select {
	case <-canceled:
	default:
		t.Fatal("queued admission did not observe shutdown cancellation")
	}
	f.mu.Lock()
	calls, consumption, recharge := f.calls, f.consumptionUntil, f.rechargeUntil
	f.mu.Unlock()
	svc.snapshots.mu.Lock()
	running, rangeRunning := len(svc.snapshots.running), len(svc.snapshots.rangeRunning)
	svc.snapshots.mu.Unlock()
	if calls != 0 || !consumption.IsZero() || !recharge.IsZero() || running != 0 || rangeRunning != 0 {
		t.Fatalf("canceled admission leaked reads/workers: calls=%d running=%d ranges=%d", calls, running, rangeRunning)
	}
}

func TestStatisticsAdmissionFailurePreservesTypedCauseAndHistory(t *testing.T) {
	f := newStatisticsFixture()
	store := &memoryStatisticsStore{}
	svc, old := seedStatistics(t, f, store, "today")
	defer svc.StopStatisticsBackgroundWork()
	accountID := int64(17)
	failure := relay.NewChannelStatisticsError(relay.ChannelStatisticsErrorDetails{
		Category: relay.ChannelStatisticsRateLimited, Stage: relay.ChannelStatisticsStageGate,
		StationID: 3, AccountID: &accountID, RequestKind: relay.ChannelStatisticsRequestAccount,
		RetryAfter: 40 * time.Second,
	}, &relay.UpstreamRateLimitError{RetryAfter: 40 * time.Second})
	u := &statisticsAdmissionUsage{statisticsFixture: f}
	u.acquire = func(context.Context, string) (context.Context, func(), error) { return nil, nil, failure }
	svc.usage = u
	f.advance(61 * time.Second)
	inputs, err := svc.prepareStatistics(context.Background(), "today")
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.collectStatistics(context.Background(), inputs)
	var typed *relay.ChannelStatisticsError
	if !errors.As(err, &typed) || !errors.Is(err, failure) || !reflect.DeepEqual(typed.SafeDetails(), failure.SafeDetails()) {
		t.Fatalf("admission failure lost its typed safe details or cause: %v", err)
	}
	readStatistics(t, svc, "today")
	awaitStatisticsIdle(t, svc)
	view, err := svc.ReadSnapshot(context.Background(), "today")
	if err != nil || !view.Complete || !view.Stale || view.Refreshing || view.CollectionIssue != "rate_limited" ||
		view.UpdatedAt == nil || !view.UpdatedAt.Equal(*old.UpdatedAt) ||
		!reflect.DeepEqual(view.Summary, old.Summary) || !reflect.DeepEqual(view.Metrics, old.Metrics) {
		t.Fatalf("failed admission replaced a completed capture: view=%+v err=%v", view, err)
	}
	f.mu.Lock()
	calls := f.calls
	f.mu.Unlock()
	store.mu.Lock()
	saves := store.saves
	store.mu.Unlock()
	if calls != 1 || saves != 1 {
		t.Fatalf("failed admission performed upstream reads or saved a new capture: calls=%d saves=%d", calls, saves)
	}
}

func TestStatisticsAdmissionRevalidatesQueuedGenerationBeforeReads(t *testing.T) {
	for _, tc := range []struct {
		name, rangeName string
		change          func(*statisticsFixture)
	}{
		{"configuration", "today", func(f *statisticsFixture) { f.mu.Lock(); f.scope = "source-b"; f.mu.Unlock() }},
		{"calendar_day", "today", func(f *statisticsFixture) { f.advance(12*time.Hour + time.Minute) }},
		{"closed_24h_hour", "24h", func(f *statisticsFixture) { f.advance(time.Hour) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStatisticsFixture()
			requests := make(chan statisticsAdmissionRequest, 1)
			grant := make(chan struct{})
			var releases atomic.Int64
			u := &statisticsAdmissionUsage{statisticsFixture: f}
			u.acquire = func(ctx context.Context, rangeName string) (context.Context, func(), error) {
				requests <- statisticsAdmissionRequest{ctx: ctx, rangeName: rangeName}
				select {
				case <-grant:
					return ctx, func() { releases.Add(1) }, nil
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				}
			}
			svc := u.service(nil)
			defer svc.StopStatisticsBackgroundWork()
			inputs, err := svc.prepareStatistics(context.Background(), tc.rangeName)
			if err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() { _, err := svc.collectStatistics(context.Background(), inputs); result <- err }()
			receiveStatisticsAdmission(t, requests)
			tc.change(f)
			close(grant)
			select {
			case err := <-result:
				var failure *relay.ChannelStatisticsError
				if !errors.As(err, &failure) || failure.SafeDetails().Category != relay.ChannelStatisticsConfigurationChanged ||
					failure.SafeDetails().Stage != relay.ChannelStatisticsStageRevalidate {
					t.Fatalf("queued generation was not rejected safely: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("changed queued generation did not finish")
			}
			f.mu.Lock()
			calls, consumption, recharge := f.calls, f.consumptionUntil, f.rechargeUntil
			f.mu.Unlock()
			if calls != 0 || !consumption.IsZero() || !recharge.IsZero() || releases.Load() != 1 {
				t.Fatalf("invalidated generation read amounts/upstream or leaked lease: calls=%d releases=%d", calls, releases.Load())
			}
		})
	}
}

type statisticsContextUsage struct {
	*statisticsFixture
	contexts chan context.Context
}

func (u *statisticsContextUsage) CollectChannelStatistics(ctx context.Context, inputs relay.ChannelStatisticsInputs, since, until time.Time) (relay.ChannelStatisticsUsage, error) {
	u.contexts <- ctx
	return u.statisticsFixture.CollectChannelStatistics(ctx, inputs, since, until)
}

func TestStatisticsCollectionWithoutAdmissionStillHasDeadline(t *testing.T) {
	f := newStatisticsFixture()
	u := &statisticsContextUsage{statisticsFixture: f, contexts: make(chan context.Context, 1)}
	svc := f.service(nil)
	svc.usage = u
	defer svc.StopStatisticsBackgroundWork()
	inputs, err := svc.prepareStatistics(context.Background(), "today")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.collectStatistics(context.Background(), inputs); err != nil {
		t.Fatal(err)
	}
	assertStatisticsCollectionBudget(t, receiveStatisticsCollectionContext(t, u.contexts))
}

func TestStatisticsAdmissionFreshNotificationUsesLeaseAndNeverHistory(t *testing.T) {
	f := newStatisticsFixture()
	store := &memoryStatisticsStore{}
	oldService, _ := seedStatistics(t, f, store, "today")
	oldService.StopStatisticsBackgroundWork()
	f.mu.Lock()
	f.consumption = map[uint]float64{1: 40}
	f.mu.Unlock()
	var acquired, released atomic.Int64
	u := &statisticsAdmissionUsage{statisticsFixture: f, collectionContexts: make(chan context.Context, 1)}
	u.acquire = func(ctx context.Context, rangeName string) (context.Context, func(), error) {
		if rangeName != "today" {
			t.Errorf("notification entered the wrong admission class: %q", rangeName)
		}
		acquired.Add(1)
		return context.WithValue(ctx, statisticsAdmissionToken{}, true), func() { released.Add(1) }, nil
	}
	events := []string{}
	dispatcher := &snapshotAlertDispatcher{events: &events}
	svc := u.service(store)
	svc.dispatcher = dispatcher
	defer svc.StopStatisticsBackgroundWork()
	result, err := svc.CheckProfitAlerts(context.Background(), "today")
	collectionCtx := receiveStatisticsCollectionContext(t, u.collectionContexts)
	if err != nil || result.NegativeCount != 1 || len(dispatcher.messages) != 1 ||
		acquired.Load() != 1 || released.Load() != 1 || collectionCtx.Value(statisticsAdmissionToken{}) != true {
		t.Fatalf("fresh notification bypassed or leaked admission: result=%+v acquired=%d released=%d err=%v", result, acquired.Load(), released.Load(), err)
	}
	f.mu.Lock()
	calls := f.calls
	f.mu.Unlock()
	store.mu.Lock()
	saves := store.saves
	store.mu.Unlock()
	if calls != 2 || saves != 1 {
		t.Fatalf("notification reused history or published a replacement: calls=%d saves=%d", calls, saves)
	}
}

func TestStatisticsAdmissionKeepsCallerDeadlineAndReleasesOnFailure(t *testing.T) {
	f := newStatisticsFixture()
	f.gate = make(chan struct{})
	var releases atomic.Int64
	u := &statisticsAdmissionUsage{statisticsFixture: f, collectionContexts: make(chan context.Context, 1)}
	u.acquire = func(ctx context.Context, _ string) (context.Context, func(), error) {
		return ctx, func() { releases.Add(1) }, nil
	}
	svc := u.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	inputs, err := svc.prepareStatistics(context.Background(), "today")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	result := make(chan error, 1)
	go func() { _, err := svc.collectStatistics(ctx, inputs); result <- err }()
	collectionCtx := receiveStatisticsCollectionContext(t, u.collectionContexts)
	if collectionDeadline, bounded := collectionCtx.Deadline(); !bounded || !collectionDeadline.Equal(deadline) {
		t.Fatal("admission extended the original caller deadline")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) || releases.Load() != 1 {
			t.Fatalf("canceled admitted collection lost its cause or lease: err=%v releases=%d", err, releases.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("canceled admitted collection did not finish")
	}
}

func TestStatisticsWarmupTodayTierPrecedesRotatingRecentAndIdleRanges(t *testing.T) {
	for _, recent := range []bool{false, true} {
		for _, cursor := range []int{1, 3, 5} {
			name := "idle"
			if recent {
				name = "recent"
			}
			t.Run(fmt.Sprintf("%s_cursor_%d", name, cursor), func(t *testing.T) {
				f := newStatisticsFixture()
				gate := make(chan struct{})
				f.gate = gate
				svc := f.service(nil)
				defer func() { close(gate); svc.StopStatisticsBackgroundWork() }()
				ranges := []string{"today", "yesterday", "24h", "7d", "30d", "all"}
				svc.snapshots.mu.Lock()
				svc.snapshots.warmCursor = cursor
				if recent {
					for _, rangeName := range ranges[1:] {
						svc.snapshots.active[rangeName] = f.clock()
					}
				}
				svc.snapshots.mu.Unlock()
				queued, err := svc.WarmChannelStatistics(context.Background())
				svc.snapshots.mu.Lock()
				today, other, running := svc.snapshots.rangeRunning["today"], svc.snapshots.rangeRunning[ranges[cursor]], len(svc.snapshots.running)
				svc.snapshots.mu.Unlock()
				if err != nil || queued != 2 || !today || !other || running != 2 {
					t.Fatalf("today tier or historical rotation/cap changed: queued=%d today=%v other=%v running=%d err=%v", queued, today, other, running, err)
				}
			})
		}
	}
}
