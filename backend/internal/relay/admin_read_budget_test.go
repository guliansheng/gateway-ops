package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
	"time"
)

type adminReadBudgetStart struct {
	at   time.Time
	path string
	key  string
}

func adminReadBudgetFixture(t *testing.T) (*httptest.Server, <-chan adminReadBudgetStart) {
	t.Helper()
	starts := make(chan adminReadBudgetStart, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		starts <- adminReadBudgetStart{at: time.Now(), path: r.URL.Path, key: r.Header.Get("x-api-key")}
		w.Header().Set("Content-Type", "application/json")
		// One fixture accepts all three production decoders without retries.
		_, _ = io.WriteString(w, `{"code":0,"data":{"items":[],"page":1,"page_size":1,"total":0,"total_actual_cost":1,"total_cost":1,"total_account_cost":1}}`)
	}))
	t.Cleanup(server.Close)
	return server, starts
}

func adminReadBudgetCall(ctx context.Context, svc *Service, endpoint, key, kind string) error {
	switch kind {
	case "monitor":
		var page monitorRemotePage[monitorRemoteUsage]
		return svc.getMonitorPageData(ctx, endpoint, key, &page)
	case "financial":
		page := channelStatisticsRemote{requireCosts: true}
		return svc.getChannelStatisticsPageData(ctx, endpoint, key, &page)
	default:
		var value map[string]any
		return svc.get(ctx, endpoint, key, &value)
	}
}

func adminReadBudgetReceive(t *testing.T, starts <-chan adminReadBudgetStart) adminReadBudgetStart {
	t.Helper()
	select {
	case start := <-starts:
		return start
	case <-time.After(2 * time.Second):
		t.Fatal("fixture HTTP request did not start")
		return adminReadBudgetStart{}
	}
}

func adminReadBudgetAssertSpacing(t *testing.T, starts []adminReadBudgetStart) {
	t.Helper()
	sort.Slice(starts, func(i, j int) bool { return starts[i].at.Before(starts[j].at) })
	for i := 1; i < len(starts); i++ {
		// Handler scheduling/loopback delivery may lag a grant slightly. A burst
		// after slot release is still far below this 450ms lower bound.
		if gap := starts[i].at.Sub(starts[i-1].at); gap < channelStatisticsReadInterval-50*time.Millisecond {
			t.Fatalf("actual same-source HTTP starts were only %v apart", gap)
		}
	}
}

func TestAdminReadBudgetHTTPStartsShareMonitorGetAndFinancial(t *testing.T) {
	t.Parallel()
	server, starts := adminReadBudgetFixture(t)
	svc := NewService(nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	var observed []adminReadBudgetStart
	for _, kind := range []string{"monitor", "get", "financial"} {
		if err := adminReadBudgetCall(ctx, svc, server.URL+"/"+kind, "shared-key", kind); err != nil {
			t.Fatalf("%s fixture read failed: %v", kind, err)
		}
		observed = append(observed, adminReadBudgetReceive(t, starts))
	}
	adminReadBudgetAssertSpacing(t, observed)
	for i, kind := range []string{"monitor", "get", "financial"} {
		if observed[i].path != "/"+kind || observed[i].key != "shared-key" {
			t.Fatal("HTTP fixture did not exercise the three intended readers")
		}
	}
	if gap := observed[2].at.Sub(observed[1].at); gap > channelStatisticsReadInterval+250*time.Millisecond {
		t.Fatalf("financial reader paid the source pacing interval twice: %v", gap)
	}
	if len(svc.monitorPageSlots) != 0 {
		t.Fatal("successful readers leaked shared slots")
	}
}

func TestAdminReadBudgetHTTPStartsIsolateSourceAndCredential(t *testing.T) {
	t.Parallel()
	first, firstStarts := adminReadBudgetFixture(t)
	second, secondStarts := adminReadBudgetFixture(t)
	svc := NewService(nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := adminReadBudgetCall(ctx, svc, first.URL+"/monitor", "first-key", "monitor"); err != nil {
		t.Fatal(err)
	}
	origin := adminReadBudgetReceive(t, firstStarts)
	if err := adminReadBudgetCall(ctx, svc, first.URL+"/get", "second-key", "get"); err != nil {
		t.Fatal(err)
	}
	credential := adminReadBudgetReceive(t, firstStarts)
	if err := adminReadBudgetCall(ctx, svc, second.URL+"/financial", "first-key", "financial"); err != nil {
		t.Fatal(err)
	}
	source := adminReadBudgetReceive(t, secondStarts)
	if credential.at.Sub(origin.at) >= channelStatisticsReadInterval || source.at.Sub(origin.at) >= channelStatisticsReadInterval {
		t.Fatal("different source or credential incorrectly shared the pacing delay")
	}
	if len(svc.monitorPageSlots) != 0 {
		t.Fatal("isolated readers leaked shared slots")
	}
}

func TestAdminReadBudgetHTTPStartsDoNotBurstAfterFullSlotsRelease(t *testing.T) {
	t.Parallel()
	server, starts := adminReadBudgetFixture(t)
	svc := NewService(nil, nil)
	svc.monitorPageOnce.Do(func() { svc.monitorPageSlots = make(chan struct{}, monitorPageConcurrency) })
	for i := 0; i < monitorPageConcurrency; i++ {
		svc.monitorPageSlots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	launched := make(chan struct{}, 3)
	results := make(chan error, 3)
	var workers sync.WaitGroup
	for _, kind := range []string{"monitor", "get", "financial"} {
		workers.Add(1)
		go func(kind string) {
			defer workers.Done()
			launched <- struct{}{}
			results <- adminReadBudgetCall(ctx, svc, server.URL+"/"+kind, "shared-key", kind)
		}(kind)
	}
	defer func() {
		cancel()
		workers.Wait()
	}()
	for i := 0; i < 3; i++ {
		<-launched
	}
	// Hold slots longer than a complete pacing interval. Reserving a grant
	// before waiting on slots would now allow delayed grants to bunch together.
	select {
	case <-starts:
		t.Fatal("HTTP request bypassed a full global slot gate")
	case <-time.After(channelStatisticsReadInterval + 100*time.Millisecond):
	}
	if len(svc.monitorPageSlots) != monitorPageConcurrency {
		t.Fatal("queued readers changed the full global slot gate")
	}
	for i := 0; i < monitorPageConcurrency; i++ {
		<-svc.monitorPageSlots
	}
	observed := make([]adminReadBudgetStart, 0, 3)
	for i := 0; i < 3; i++ {
		observed = append(observed, adminReadBudgetReceive(t, starts))
	}
	for i := 0; i < 3; i++ {
		if err := <-results; err != nil {
			t.Fatalf("reader failed after full slots released: %v", err)
		}
	}
	adminReadBudgetAssertSpacing(t, observed)
	if len(svc.monitorPageSlots) != 0 {
		t.Fatal("released readers leaked shared slots")
	}
}

func TestAdminReadBudgetHTTPWaitCancellationKeepsSlotAndFutureGrantFree(t *testing.T) {
	t.Parallel()
	server, starts := adminReadBudgetFixture(t)
	svc := NewService(nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := adminReadBudgetCall(ctx, svc, server.URL+"/initial", "shared-key", "get"); err != nil {
		t.Fatal(err)
	}
	initial := adminReadBudgetReceive(t, starts)
	source := monitorSourceKey(server.URL, "shared-key")
	svc.channelStatisticsBudgetMu.Lock()
	reservedUntil := svc.channelStatisticsNextRead[source]
	svc.channelStatisticsBudgetMu.Unlock()
	for i := 0; i < monitorPageConcurrency-1; i++ {
		svc.monitorPageSlots <- struct{}{}
	}
	defer func() {
		for i := 0; i < monitorPageConcurrency-1; i++ {
			<-svc.monitorPageSlots
		}
	}()
	waitingCtx, cancelWaiting := context.WithCancel(ctx)
	waiting := make(chan error, 1)
	go func() {
		waiting <- adminReadBudgetCall(waitingCtx, svc, server.URL+"/canceled", "shared-key", "monitor")
	}()
	// An isolated credential must use the sixth slot immediately while the
	// same-source waiter is in pacing; this would time out if pacing held it.
	isolatedCtx, cancelIsolated := context.WithTimeout(ctx, 150*time.Millisecond)
	err := adminReadBudgetCall(isolatedCtx, svc, server.URL+"/isolated", "other-key", "get")
	cancelIsolated()
	if err != nil {
		cancelWaiting()
		<-waiting
		t.Fatalf("pacing waiter occupied the last available HTTP slot: %v", err)
	}
	isolated := adminReadBudgetReceive(t, starts)
	if isolated.path != "/isolated" {
		cancelWaiting()
		<-waiting
		t.Fatal("same-source pacing waiter reached HTTP before its budget")
	}
	// Allow the waiter to enter the pacing path before cancellation.
	select {
	case start := <-starts:
		cancelWaiting()
		<-waiting
		t.Fatalf("budget waiter unexpectedly started %s", start.path)
	case <-time.After(30 * time.Millisecond):
	}
	cancelWaiting()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Fatalf("pacing waiter cancellation=%v", err)
	}
	if len(svc.monitorPageSlots) != monitorPageConcurrency-1 {
		t.Fatal("canceled pacing waiter consumed or leaked a slot")
	}
	svc.channelStatisticsBudgetMu.Lock()
	gotUntil := svc.channelStatisticsNextRead[source]
	svc.channelStatisticsBudgetMu.Unlock()
	if !gotUntil.Equal(reservedUntil) {
		t.Fatalf("canceled waiter reserved a future read: before=%v after=%v", reservedUntil, gotUntil)
	}
	select {
	case start := <-starts:
		t.Fatalf("canceled request reached HTTP: %s", start.path)
	default:
	}
	if err := adminReadBudgetCall(ctx, svc, server.URL+"/resumed", "shared-key", "financial"); err != nil {
		t.Fatal(err)
	}
	resumed := adminReadBudgetReceive(t, starts)
	adminReadBudgetAssertSpacing(t, []adminReadBudgetStart{initial, resumed})
	if resumed.path != "/resumed" || resumed.at.After(reservedUntil.Add(250*time.Millisecond)) {
		t.Fatal("canceled wait left future reservations or financial pacing doubled")
	}
}
