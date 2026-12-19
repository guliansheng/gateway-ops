package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fairAdminReadWaitState(t *testing.T, svc *Service, condition func(*adminReadFairnessState) bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		svc.channelStatisticsBudgetMu.Lock()
		ready := condition(&svc.adminReadFairness)
		changed := svc.fairAdminReadChangedLocked()
		svc.channelStatisticsBudgetMu.Unlock()
		if ready {
			return
		}
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-changed:
			timer.Stop()
		case <-timer.C:
			t.Fatal("fair admin read queue did not reach the expected state")
		}
	}
	t.Fatal("fair admin read queue state timed out")
}

func TestAdminReadFairnessContextAcceptsOnlyInternalClasses(t *testing.T) {
	base := context.Background()
	cases := []struct {
		ctx  context.Context
		want adminReadClass
	}{
		{base, adminReadOther},
		{withFinancialAdminRead(base), adminReadFinancial},
		{withMonitorAdminRead(base), adminReadMonitor},
		{withMonitorAdminRead(withFinancialAdminRead(base)), adminReadFinancial},
		{withFinancialAdminRead(withMonitorAdminRead(base)), adminReadFinancial},
		{context.WithValue(base, "financial", true), adminReadOther},
		{context.WithValue(base, adminReadClassContextKey{}, "financial"), adminReadOther},
		{context.WithValue(base, adminReadClassContextKey{}, adminReadClass(255)), adminReadOther},
	}
	for _, tc := range cases {
		if got := adminReadClassForContext(tc.ctx); got != tc.want {
			t.Fatalf("class=%v, want %v", got, tc.want)
		}
	}
	ctx, cancel := context.WithCancel(base)
	tagged := withFinancialAdminRead(ctx)
	cancel()
	if !errors.Is(tagged.Err(), context.Canceled) {
		t.Fatal("class tagging lost the caller context cancellation")
	}
}

func TestAdminReadFairnessHTTPThreeToOneFIFOAndBorrowing(t *testing.T) {
	t.Parallel()
	server, starts := adminReadBudgetFixture(t)
	svc := NewService(nil, nil)
	svc.adminReadInterval = 8 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	source := monitorSourceKey(server.URL, "shared-key")
	svc.channelStatisticsBudgetMu.Lock()
	svc.channelStatisticsNextRead = map[string]time.Time{source: time.Now().Add(time.Second)}
	svc.channelStatisticsBudgetMu.Unlock()

	results := make(chan error, 12)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	// Queue ordinary requests first, then financial ones. Each class preserves
	// this enqueue order; the class weight is independent of goroutine count.
	for i, path := range []string{"o0", "o1", "o2", "f0", "f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8"} {
		callCtx, kind := ctx, "get"
		if strings.HasPrefix(path, "f") {
			callCtx, kind = withFinancialAdminRead(ctx), "financial"
		}
		workers.Add(1)
		go func(path, kind string, callCtx context.Context) {
			defer workers.Done()
			results <- adminReadBudgetCall(callCtx, svc, server.URL+"/"+path, "shared-key", kind)
		}(path, kind, callCtx)
		queued := i + 1
		fairAdminReadWaitState(t, svc, func(state *adminReadFairnessState) bool { return state.queued == queued })
	}
	svc.channelStatisticsBudgetMu.Lock()
	svc.channelStatisticsNextRead[source] = time.Now()
	svc.signalFairAdminReadsLocked()
	svc.channelStatisticsBudgetMu.Unlock()

	var order []string
	var observed []adminReadBudgetStart
	for i := 0; i < 12; i++ {
		start := adminReadBudgetReceive(t, starts)
		observed = append(observed, start)
		order = append(order, strings.TrimPrefix(start.path, "/"))
	}
	want := []string{"f0", "f1", "f2", "o0", "f3", "f4", "f5", "o1", "f6", "f7", "f8", "o2"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("same-source FIFO weighted sends=%v, want %v", order, want)
	}
	for i := 1; i < len(observed); i++ {
		if gap := observed[i].at.Sub(observed[i-1].at); gap < svc.adminReadInterval/2 {
			t.Fatalf("weighted sends bypassed the scaled total pacing: %v", gap)
		}
	}
	for i := 0; i < 12; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	// An absent class lends every grant, rather than forcing an idle turn.
	for _, kind := range []string{"get", "financial"} {
		for i := 0; i < 4; i++ {
			callCtx := ctx
			if kind == "financial" {
				callCtx = withFinancialAdminRead(callCtx)
			}
			if err := adminReadBudgetCall(callCtx, svc, server.URL+"/borrow", "shared-key", kind); err != nil {
				t.Fatal(err)
			}
			adminReadBudgetReceive(t, starts)
		}
	}
	if len(svc.monitorPageSlots) != 0 {
		t.Fatal("weighted or borrowed reads leaked global slots")
	}
}

func TestAdminReadFairnessHTTPMonitorAlternatesWithinOrdinaryShare(t *testing.T) {
	t.Parallel()
	server, starts := adminReadBudgetFixture(t)
	svc := NewService(nil, nil)
	svc.adminReadInterval = 8 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	source := monitorSourceKey(server.URL, "shared-key")
	svc.channelStatisticsBudgetMu.Lock()
	svc.channelStatisticsNextRead = map[string]time.Time{source: time.Now().Add(time.Hour)}
	svc.channelStatisticsBudgetMu.Unlock()

	paths := []string{"o0", "o1", "o2", "o3", "o4", "o5", "m0", "m1", "f0", "f1", "f2", "f3", "f4", "f5"}
	results := make(chan error, len(paths))
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	for i, path := range paths {
		callCtx, kind := ctx, "get"
		if strings.HasPrefix(path, "m") {
			kind = "monitor"
		} else if strings.HasPrefix(path, "f") {
			callCtx, kind = withFinancialAdminRead(ctx), "financial"
		}
		workers.Add(1)
		go func(path, kind string, callCtx context.Context) {
			defer workers.Done()
			results <- adminReadBudgetCall(callCtx, svc, server.URL+"/"+path, "shared-key", kind)
		}(path, kind, callCtx)
		queued := i + 1
		fairAdminReadWaitState(t, svc, func(state *adminReadFairnessState) bool { return state.queued == queued })
	}
	svc.channelStatisticsBudgetMu.Lock()
	svc.channelStatisticsNextRead[source] = time.Now()
	svc.signalFairAdminReadsLocked()
	svc.channelStatisticsBudgetMu.Unlock()

	var order []string
	var previous time.Time
	for range paths {
		start := adminReadBudgetReceive(t, starts)
		order = append(order, strings.TrimPrefix(start.path, "/"))
		if !previous.IsZero() && start.at.Sub(previous) < svc.adminReadInterval/2 {
			t.Fatal("monitor lane bypassed the shared source pacing")
		}
		previous = start.at
	}
	want := []string{"f0", "f1", "f2", "m0", "f3", "f4", "f5", "o0", "m1", "o1", "o2", "o3", "o4", "o5"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("monitor/metadata rotation with financial weight=%v, want %v", order, want)
	}
	for range paths {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if len(svc.monitorPageSlots) != 0 {
		t.Fatal("monitor rotation leaked a global HTTP slot")
	}
}

func TestAdminReadFairnessMonitorQueueCapacityAndCancellation(t *testing.T) {
	t.Parallel()
	svc := NewService(nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpoint, key := "https://monitor-capacity.example.test", "key"
	source := monitorSourceKey(endpoint, key)
	var waiters []*adminReadFairWaiter
	defer func() {
		for _, waiter := range waiters {
			svc.removeFairAdminRead(waiter)
		}
	}()
	for range adminReadFairnessMaxSourceQueue {
		waiter, err := svc.enqueueFairAdminRead(withMonitorAdminRead(ctx), endpoint, key, source)
		if err != nil {
			t.Fatal(err)
		}
		waiters = append(waiters, waiter)
	}
	overCtx, cancelOver := context.WithTimeout(ctx, 20*time.Millisecond)
	_, err := svc.enqueueFairAdminRead(overCtx, endpoint, key, source)
	cancelOver()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("monitor lane bypassed the combined source queue bound: %v", err)
	}
	cancel()
	svc.channelStatisticsBudgetMu.Lock()
	svc.pruneFairAdminReadsLocked(time.Now())
	queued := svc.adminReadFairness.queued
	sources := len(svc.adminReadFairness.sources)
	svc.channelStatisticsBudgetMu.Unlock()
	if queued != 0 || sources != 0 || len(svc.monitorPageSlots) != 0 {
		t.Fatal("canceled monitor waiters retained queue capacity or HTTP slots")
	}
}

func TestAdminReadFairnessHTTPFinancialWinsNextReleasedBorrowedSlot(t *testing.T) {
	t.Parallel()
	hold := make(chan struct{}, 6)
	started := make(chan string, 12)
	var active atomic.Int32
	var peak atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		started <- r.URL.Path
		if strings.HasPrefix(r.URL.Path, "/hold") {
			select {
			case <-hold:
			case <-r.Context().Done():
			}
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"items":[],"total_actual_cost":1,"total_cost":1,"total_account_cost":1}}`)
	}))
	defer server.Close()
	svc := NewService(nil, nil)
	svc.adminReadInterval = 5 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	results := make(chan error, 8)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	launch := func(path, key, kind string, callCtx context.Context) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			results <- adminReadBudgetCall(callCtx, svc, server.URL+path, key, kind)
		}()
	}
	for i := 0; i < 6; i++ {
		launch(fmt.Sprintf("/hold%d", i), fmt.Sprintf("credential-%d", i), "get", ctx)
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("ordinary reads did not borrow all six idle financial slots")
		}
	}
	launch("/older-ordinary", "ordinary-waiting", "get", ctx)
	fairAdminReadWaitState(t, svc, func(state *adminReadFairnessState) bool { return state.queued == 1 })
	launch("/financial", "financial-waiting", "financial", withFinancialAdminRead(ctx))
	fairAdminReadWaitState(t, svc, func(state *adminReadFairnessState) bool { return state.queued == 2 && state.financialQueued == 1 })
	if active.Load() != 6 || len(svc.monitorPageSlots) != 6 {
		t.Fatal("queued financial read canceled an existing ordinary request or occupied a slot")
	}
	hold <- struct{}{}
	select {
	case path := <-started:
		if path != "/financial" {
			t.Fatalf("released borrowed slot went to %s instead of queued financial read", path)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("financial read did not use the next released global slot")
	}
	// Financial completion returns its reserved capacity, so ordinary work is
	// immediately admitted even while the five original requests are in flight.
	select {
	case path := <-started:
		if path != "/older-ordinary" {
			t.Fatalf("ordinary FIFO waiter did not resume after financial completion: %s", path)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("ordinary waiter starved after financial queue drained")
	}
	for i := 0; i < 5; i++ {
		hold <- struct{}{}
	}
	for i := 0; i < 8; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if peak.Load() > monitorPageConcurrency || active.Load() != 0 || len(svc.monitorPageSlots) != 0 {
		t.Fatalf("global concurrency leaked or exceeded six: peak=%d active=%d slots=%d", peak.Load(), active.Load(), len(svc.monitorPageSlots))
	}
}

func TestAdminReadFairnessHTTPPacingReservationLendsAfterCancellation(t *testing.T) {
	t.Parallel()
	server, starts := adminReadBudgetFixture(t)
	svc := NewService(nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// Four slow ordinary sends stay in flight at independent sources. Their
	// release functions are the production gate, not a mock semaphore.
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	for i := 0; i < monitorPageConcurrency-adminReadFinancialReservedSlots; i++ {
		release, err := svc.acquireAdminRead(ctx, fmt.Sprintf("https://hold-%d.example.test", i), "hold-key")
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	source := monitorSourceKey(server.URL, "financial-key")
	reservedUntil := time.Now().Add(time.Second)
	svc.channelStatisticsBudgetMu.Lock()
	svc.channelStatisticsNextRead[source] = reservedUntil
	svc.channelStatisticsBudgetMu.Unlock()
	financialCtx, cancelFinancial := context.WithCancel(withFinancialAdminRead(ctx))
	financialDone := make(chan error, 1)
	go func() {
		financialDone <- adminReadBudgetCall(financialCtx, svc, server.URL+"/canceled-financial", "financial-key", "financial")
	}()
	fairAdminReadWaitState(t, svc, func(state *adminReadFairnessState) bool { return state.financialQueued == 1 })
	ordinaryDone := make(chan error, 1)
	go func() {
		ordinaryDone <- adminReadBudgetCall(ctx, svc, server.URL+"/borrow-after-cancel", "other-key", "get")
	}()
	fairAdminReadWaitState(t, svc, func(state *adminReadFairnessState) bool { return state.queued == 2 })
	if len(svc.monitorPageSlots) != 4 {
		t.Fatal("pacing wait occupied a reserved slot")
	}
	select {
	case <-starts:
		t.Fatal("ordinary read took reserved capacity while financial read was queued")
	default:
	}
	cancelFinancial()
	if err := <-financialDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("financial pacing cancellation=%v", err)
	}
	if err := <-ordinaryDone; err != nil {
		t.Fatal(err)
	}
	start := adminReadBudgetReceive(t, starts)
	if start.path != "/borrow-after-cancel" {
		t.Fatal("canceled financial read reached HTTP")
	}
	svc.channelStatisticsBudgetMu.Lock()
	gotUntil := svc.channelStatisticsNextRead[source]
	queued, financialQueued := svc.adminReadFairness.queued, svc.adminReadFairness.financialQueued
	svc.channelStatisticsBudgetMu.Unlock()
	if !gotUntil.Equal(reservedUntil) || queued != 0 || financialQueued != 0 {
		t.Fatal("cancellation left a FIFO ticket, financial reservation or future grant")
	}
}

func TestAdminReadFairnessInFlightFinancialKeepsTwoSlotsReserved(t *testing.T) {
	t.Parallel()
	svc := NewService(nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var ordinaryReleases []func()
	defer func() {
		for _, release := range ordinaryReleases {
			release()
		}
	}()
	for i := 0; i < monitorPageConcurrency-adminReadFinancialReservedSlots; i++ {
		release, err := svc.acquireAdminRead(ctx, fmt.Sprintf("https://ordinary-%d.example.test", i), "key")
		if err != nil {
			t.Fatal(err)
		}
		ordinaryReleases = append(ordinaryReleases, release)
	}
	financialRelease, err := svc.acquireAdminRead(withFinancialAdminRead(ctx), "https://financial-active.example.test", "key")
	if err != nil {
		t.Fatal(err)
	}
	defer financialRelease()
	ordinaryDone := make(chan error, 1)
	go func() {
		release, err := svc.acquireAdminRead(ctx, "https://ordinary-waiting.example.test", "key")
		if release != nil {
			release()
		}
		ordinaryDone <- err
	}()
	fairAdminReadWaitState(t, svc, func(state *adminReadFairnessState) bool { return state.queued == 1 && state.financialInFlight == 1 })
	if len(svc.monitorPageSlots) != 5 {
		t.Fatal("ordinary work borrowed a financial slot while its last request was in flight")
	}
	select {
	case <-ordinaryDone:
		t.Fatal("a temporarily empty financial queue lent its last reserved slot")
	default:
	}
	financialRelease()
	select {
	case err := <-ordinaryDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("ordinary work failed to borrow idle financial capacity after completion")
	}
}

func TestAdminReadFairnessFIFOAndBoundedState(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := NewService(nil, nil)
	svc.monitorPageOnce.Do(func() { svc.monitorPageSlots = make(chan struct{}, monitorPageConcurrency) })
	sourceWaiters := make([]*adminReadFairWaiter, 0, adminReadFairnessMaxSources)
	for i := 0; i < adminReadFairnessMaxSources; i++ {
		endpoint := fmt.Sprintf("https://bounded-%d.example.test", i)
		waiter, err := svc.enqueueFairAdminRead(ctx, endpoint, "key", monitorSourceKey(endpoint, "key"))
		if err != nil {
			t.Fatal(err)
		}
		sourceWaiters = append(sourceWaiters, waiter)
	}
	overCtx, cancelOver := context.WithTimeout(ctx, 20*time.Millisecond)
	_, err := svc.enqueueFairAdminRead(overCtx, "https://over-cap.example.test", "key", monitorSourceKey("https://over-cap.example.test", "key"))
	cancelOver()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("over-cap source did not apply bounded contextual backpressure: %v", err)
	}
	svc.channelStatisticsBudgetMu.Lock()
	if len(svc.adminReadFairness.sources) != adminReadFairnessMaxSources || svc.adminReadFairness.queued != adminReadFairnessMaxSources {
		svc.channelStatisticsBudgetMu.Unlock()
		t.Fatal("bounded source map evicted active queues or exceeded its cap")
	}
	first := svc.nextFairAdminReadLocked(time.Now())
	svc.channelStatisticsBudgetMu.Unlock()
	if first != sourceWaiters[0] {
		t.Fatal("cross-source eligible heads did not preserve global FIFO tickets")
	}
	for _, waiter := range sourceWaiters {
		svc.removeFairAdminRead(waiter)
	}

	endpoint := "https://one-source.example.test"
	source := monitorSourceKey(endpoint, "key")
	var perSource []*adminReadFairWaiter
	for i := 0; i < adminReadFairnessMaxSourceQueue; i++ {
		waiter, err := svc.enqueueFairAdminRead(ctx, endpoint, "key", source)
		if err != nil {
			t.Fatal(err)
		}
		perSource = append(perSource, waiter)
	}
	overCtx, cancelOver = context.WithTimeout(ctx, 20*time.Millisecond)
	_, err = svc.enqueueFairAdminRead(overCtx, endpoint, "key", source)
	cancelOver()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("per-source FIFO exceeded its bound: %v", err)
	}
	for _, waiter := range perSource {
		svc.removeFairAdminRead(waiter)
	}
	// Retaining a recent grant protects pacing even after all queue items leave;
	// only its true expiration permits reclamation, never an LRU active eviction.
	release, err := svc.acquireAdminRead(ctx, endpoint, "key")
	if err != nil {
		t.Fatal(err)
	}
	release()
	release() // A double release must not consume a different reader's slot.
	svc.channelStatisticsBudgetMu.Lock()
	if len(svc.adminReadFairness.sources) != 1 || len(svc.channelStatisticsNextRead) != 1 || svc.adminReadFairness.queued != 0 {
		svc.channelStatisticsBudgetMu.Unlock()
		t.Fatal("draining a queue discarded its live source pacing record")
	}
	svc.channelStatisticsNextRead[source] = time.Now().Add(-time.Second)
	svc.pruneFairAdminReadsLocked(time.Now())
	if len(svc.adminReadFairness.sources) != 0 || len(svc.channelStatisticsNextRead) != 0 {
		svc.channelStatisticsBudgetMu.Unlock()
		t.Fatal("expired idle source state was not reclaimed")
	}
	svc.channelStatisticsBudgetMu.Unlock()
}

func TestAdminReadFairnessGlobalQueueAndLiveBudgetsAreBounded(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := NewService(nil, nil)
	var waiters []*adminReadFairWaiter
	for i := 0; i < adminReadFairnessMaxQueued; i++ {
		endpoint := fmt.Sprintf("https://queue-%d.example.test", i/adminReadFairnessMaxSourceQueue)
		waiter, err := svc.enqueueFairAdminRead(ctx, endpoint, "key", monitorSourceKey(endpoint, "key"))
		if err != nil {
			t.Fatal(err)
		}
		waiters = append(waiters, waiter)
	}
	overCtx, cancelOver := context.WithTimeout(ctx, 20*time.Millisecond)
	endpoint := "https://new-source.example.test"
	_, err := svc.enqueueFairAdminRead(overCtx, endpoint, "key", monitorSourceKey(endpoint, "key"))
	cancelOver()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("global queue exceeded its contextual cap: %v", err)
	}
	for _, waiter := range waiters {
		svc.removeFairAdminRead(waiter)
	}

	// Live grant records alone can fill the map. New sources must wait instead
	// of evicting one and allowing that source to issue a premature next send.
	until := time.Now().Add(time.Second)
	svc.channelStatisticsBudgetMu.Lock()
	svc.adminReadFairness.sources = make(map[string]*adminReadFairSource)
	svc.channelStatisticsNextRead = make(map[string]time.Time)
	for i := 0; i < adminReadFairnessMaxSources; i++ {
		source := monitorSourceKey(fmt.Sprintf("https://live-%d.example.test", i), "key")
		svc.adminReadFairness.sources[source] = &adminReadFairSource{}
		svc.channelStatisticsNextRead[source] = until
	}
	svc.channelStatisticsBudgetMu.Unlock()
	overCtx, cancelOver = context.WithTimeout(ctx, 20*time.Millisecond)
	_, err = svc.enqueueFairAdminRead(overCtx, endpoint, "key", monitorSourceKey(endpoint, "key"))
	cancelOver()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("new source evicted an unexpired grant: %v", err)
	}
	svc.channelStatisticsBudgetMu.Lock()
	defer svc.channelStatisticsBudgetMu.Unlock()
	if len(svc.adminReadFairness.sources) != adminReadFairnessMaxSources || len(svc.channelStatisticsNextRead) != adminReadFairnessMaxSources {
		t.Fatal("live pacing state was evicted or exceeded the map bound")
	}
	for _, next := range svc.channelStatisticsNextRead {
		if !next.Equal(until) {
			t.Fatal("queue cancellation moved a live source's send deadline")
		}
	}
}

func TestAdminReadFairnessCanceledHeadAndCooldownDoNotReserve(t *testing.T) {
	t.Parallel()
	svc := NewService(nil, nil)
	svc.monitorPageOnce.Do(func() { svc.monitorPageSlots = make(chan struct{}, monitorPageConcurrency) })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	endpoint, key := "https://cancel.example.test", "key"
	source := monitorSourceKey(endpoint, key)
	headCtx, cancelHead := context.WithCancel(withFinancialAdminRead(ctx))
	head, err := svc.enqueueFairAdminRead(headCtx, endpoint, key, source)
	if err != nil {
		t.Fatal(err)
	}
	tail, err := svc.enqueueFairAdminRead(withFinancialAdminRead(ctx), endpoint, key, source)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.removeFairAdminRead(head)
	defer svc.removeFairAdminRead(tail)
	cancelHead()
	svc.channelStatisticsBudgetMu.Lock()
	svc.pruneFairAdminReadsLocked(time.Now())
	selected := svc.nextFairAdminReadLocked(time.Now())
	queued := svc.adminReadFairness.queued
	next := svc.channelStatisticsNextRead[source]
	svc.channelStatisticsBudgetMu.Unlock()
	if selected != tail || queued != 1 || !next.IsZero() {
		t.Fatal("canceled FIFO head consumed weight or reserved a future send")
	}
	svc.coolDownMonitorSource(endpoint, key, "1")
	release, err := svc.acquireAdminRead(withFinancialAdminRead(ctx), endpoint, key)
	var limited *UpstreamRateLimitError
	if release != nil || !errors.As(err, &limited) || limited.RetryAfter <= 0 {
		t.Fatalf("cooldown gate failed to preserve typed 429: %v", err)
	}
	if len(svc.monitorPageSlots) != 0 || len(svc.channelStatisticsNextRead) != 0 {
		t.Fatal("cooldown rejection consumed a slot or future pacing grant")
	}
}
