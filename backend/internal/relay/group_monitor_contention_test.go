package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These fixtures exercise the production fair admission queue, using scaled
// pacing and an in-process transport. They cannot reach an upstream or database.
func contentionMonitorContext(parent context.Context, active, admission time.Duration) context.Context {
	ctx := context.WithValue(parent, monitorBackgroundCollectionKey{}, true)
	return context.WithValue(ctx, monitorScanLimitsKey{}, monitorScanLimits{active: active, admission: admission})
}

func contentionMonitorDelay(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func contentionMonitorFinancialBacklog(t *testing.T, service *Service, parent context.Context, endpoint, key string) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	failures := make(chan error, 3)
	for worker := 0; worker < 3; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for ctx.Err() == nil {
				var page monitorRemotePage[monitorRemoteUsage]
				if err := service.getChannelStatisticsPageDataOnce(ctx, endpoint, key, &page); err != nil {
					if ctx.Err() == nil {
						failures <- err
					}
					return
				}
			}
		}()
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			workers.Wait()
			close(failures)
			for err := range failures {
				t.Errorf("offline financial contender failed: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func contentionMonitorWantNoCoverage(t *testing.T, service *Service, baseURL, key string, groupID int64, kind monitorFetchKind, config monitorWindowConfig, cutoff time.Time) {
	t.Helper()
	cached, reusable := service.cachedMonitorWindow(monitorWindowCacheKey(baseURL, key, groupID, kind, config.key), monitorWindowStart(cutoff, config), cutoff)
	if reusable || !cached.End.IsZero() {
		t.Fatal("an unfinished scan advanced its complete private watermark")
	}
}

func TestMonitorContentionKeepsFixedCutoffAndOffsetProgress(t *testing.T) {
	const (
		groups       = 8
		oldRows      = 187
		pageSize     = 8
		inserted     = 2
		usagePages   = 24
		errorPages   = 3
		activeBudget = 300 * time.Millisecond
	)
	service, inputs, config := backgroundMonitorFixture(t, groups)
	service.adminReadInterval = 5 * time.Millisecond
	wall, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ctx := contentionMonitorContext(wall, activeBudget, 250*time.Millisecond)
	started := time.Now()
	latest := started.UTC().Add(-time.Minute)
	original := make([]remoteUsage, oldRows)
	for index := range original {
		original[index] = remoteUsage{ID: int64(index + 1), GroupID: int64(index%groups + 1),
			RequestID: fmt.Sprintf("contention-old-%d", index), CreatedAt: latest.Add(-time.Duration(index) * time.Second).Format(time.RFC3339Nano),
			Stream: true, InputTokens: 2000, CacheReadTokens: 18000, FirstTokenMS: 123}
	}
	shifted := make([]remoteUsage, 0, oldRows+inserted)
	for index := 0; index < inserted; index++ {
		shifted = append(shifted, remoteUsage{ID: int64(10000 + index), GroupID: 1,
			RequestID: fmt.Sprintf("contention-post-cutoff-%d", index), CreatedAt: started.Add(time.Minute - time.Duration(index)*time.Second).UTC().Format(time.RFC3339Nano)})
	}
	shifted = append(shifted, original...)

	var mu sync.Mutex
	var usageOrder, errorOrder []int
	var errorCutoff string
	var usageBudget, errorsBudget *monitorScanBudget
	var financialReads, ordinaryActive, usageActive, usagePeak atomic.Int32
	var grants []time.Time
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		mu.Lock()
		grants = append(grants, time.Now())
		mu.Unlock()
		if request.URL.Path == "/financial-fixture" {
			financialReads.Add(1)
			return backgroundMonitorResponse(remoteUsagePage{Items: []remoteUsage{}, Page: 1, Pages: 1})
		}
		ordinaryActive.Add(1)
		defer ordinaryActive.Add(-1)
		query := request.URL.Query()
		if query.Has("group_id") {
			return nil, errors.New("shared scan unexpectedly restarted group-scoped reads")
		}
		pageNumber, _ := strconv.Atoi(query.Get("page"))
		budget := monitorBudgetFor(request.Context())
		if budget == nil {
			return nil, errors.New("monitor request lost its per-scan budget")
		}
		switch request.URL.Path {
		case "/api/v1/admin/usage":
			if pageNumber < 1 || pageNumber > usagePages || query.Get("page_size") != "1000" || query.Get("timezone") != "UTC" {
				return nil, fmt.Errorf("unexpected usage page/filter: page=%d", pageNumber)
			}
			active := usageActive.Add(1)
			defer usageActive.Add(-1)
			for old := usagePeak.Load(); active > old && !usagePeak.CompareAndSwap(old, active); old = usagePeak.Load() {
			}
			mu.Lock()
			usageOrder = append(usageOrder, pageNumber)
			if usageBudget != nil && usageBudget != budget {
				mu.Unlock()
				return nil, errors.New("usage scan restarted its active budget")
			}
			usageBudget = budget
			mu.Unlock()
			// The HTTP phase slightly exceeds one pacing interval. Financial
			// work keeps borrowing grants while the serial usage queue is empty.
			if err := contentionMonitorDelay(request.Context(), 5200*time.Microsecond); err != nil {
				return nil, err
			}
			rows := original
			if pageNumber >= 5 {
				// New post-cutoff rows move OFFSET positions while this same
				// scanner waits for fair admission. No snapshot cursor is assumed.
				rows = shifted
			}
			first, last := (pageNumber-1)*pageSize, min(pageNumber*pageSize, len(rows))
			reportedTotal := min(len(rows), pageNumber*pageSize+1)
			return backgroundMonitorResponse(remoteUsagePage{Items: rows[first:last], Total: reportedTotal,
				Page: pageNumber, Pages: (reportedTotal + pageSize - 1) / pageSize, PageSize: pageSize})
		case "/api/v1/admin/ops/request-errors":
			if pageNumber < 1 || pageNumber > errorPages || query.Get("page_size") != "500" {
				return nil, fmt.Errorf("unexpected error page/filter: page=%d", pageNumber)
			}
			mu.Lock()
			errorOrder = append(errorOrder, pageNumber)
			if errorCutoff != "" && errorCutoff != query.Get("end_time") {
				mu.Unlock()
				return nil, errors.New("request-error cutoff moved during the shared scan")
			}
			errorCutoff = query.Get("end_time")
			if errorsBudget != nil && errorsBudget != budget {
				mu.Unlock()
				return nil, errors.New("request-error scan restarted its active budget")
			}
			errorsBudget = budget
			mu.Unlock()
			if err := contentionMonitorDelay(request.Context(), 2*time.Millisecond); err != nil {
				return nil, err
			}
			page := remoteRequestErrorPage{Page: pageNumber, Pages: errorPages, PageSize: 2, Total: 2 * errorPages}
			for index := 2 * (pageNumber - 1); index < 2*pageNumber; index++ {
				page.Items = append(page.Items, remoteRequestError{ID: int64(20000 + index), GroupID: int64(index + 1),
					RequestID: fmt.Sprintf("contention-error-%d", index), CreatedAt: latest.Add(-time.Duration(index) * time.Second).Format(time.RFC3339Nano),
					ErrorPhase: "upstream", StatusCode: 503, Message: "offline upstream unavailable"})
			}
			return backgroundMonitorResponse(page)
		default:
			return nil, fmt.Errorf("unexpected offline request path: %s", request.URL.Path)
		}
	})}
	// Prime three financial waiters before allowing either class to start.
	source := monitorSourceKey(inputs.station.BaseURL, "fake-admin-key")
	service.channelStatisticsNextRead = map[string]time.Time{source: time.Now().Add(50 * time.Millisecond)}
	stopFinancial := contentionMonitorFinancialBacklog(t, service, wall, inputs.station.BaseURL+"/financial-fixture", "fake-admin-key")
	fairAdminReadWaitState(t, service, func(state *adminReadFairnessState) bool { return state.financialQueued >= 3 })
	type outcome struct {
		view PublicGroupMonitor
		err  error
	}
	result := make(chan outcome, 1)
	go func() {
		view, err := service.buildPublicGroupMonitorRevision(ctx, inputs.station.ID, config, 0, &inputs, true)
		result <- outcome{view, err}
	}()
	// A wall-clock budget equal to the scaled active budget would have already
	// failed here. Queued work must neither publish nor discard page progress.
	timer := time.NewTimer(activeBudget + 20*time.Millisecond)
	select {
	case early := <-result:
		timer.Stop()
		t.Fatalf("scan finished before demonstrating admission beyond the active budget: err=%v complete=%t", early.err, publicMonitorComplete(early.view))
	case <-timer.C:
	case <-wall.Done():
		t.Fatal("fixture wall deadline expired before the contention checkpoint")
	}
	contentionMonitorWantNoCoverage(t, service, inputs.station.BaseURL, "fake-admin-key", 1, monitorFetchUsage, config, time.Now().UTC())
	service.publicMonitorMu.Lock()
	_, prematureProjection := service.publicMonitorCache[fmt.Sprintf("%d:%s", inputs.station.ID, config.key)]
	service.publicMonitorMu.Unlock()
	if prematureProjection {
		t.Fatal("shared scan published before its final usage page")
	}
	var completed outcome
	select {
	case completed = <-result:
	case <-wall.Done():
		t.Fatal("contended fixed-cutoff scan did not finish inside its bounded wall deadline")
	}
	stopFinancial()
	if completed.err != nil || !publicMonitorComplete(completed.view) || !completed.view.SummaryComplete {
		t.Fatalf("contended frame remained incomplete: err=%v summary_complete=%t", completed.err, completed.view.SummaryComplete)
	}
	mu.Lock()
	defer mu.Unlock()
	wantUsage := make([]int, usagePages)
	for index := range wantUsage {
		wantUsage[index] = index + 1
	}
	if !reflect.DeepEqual(usageOrder, wantUsage) || !reflect.DeepEqual(errorOrder, []int{1, 2, 3}) {
		t.Fatalf("progress restarted or a completed log type was reread: usage=%v errors=%v", usageOrder, errorOrder)
	}
	if errorCutoff != completed.view.UpdatedAt.Format(time.RFC3339Nano) || usageBudget == nil || errorsBudget == nil || usageBudget == errorsBudget {
		t.Fatal("log types did not retain one fixed cutoff and independent active budgets")
	}
	if time.Duration(usageBudget.gateNS.Load()) <= activeBudget || time.Duration(usageBudget.activeNS.Load()) >= activeBudget || usageBudget.activeNS.Load() < usageBudget.httpNS.Load() {
		t.Fatalf("admission was charged as active work: gate=%s active=%s http=%s limit=%s", time.Duration(usageBudget.gateNS.Load()), time.Duration(usageBudget.activeNS.Load()), time.Duration(usageBudget.httpNS.Load()), activeBudget)
	}
	if time.Duration(errorsBudget.activeNS.Load()) >= activeBudget || financialReads.Load() < 3*usagePages || ordinaryActive.Load() != 0 || usagePeak.Load() != 1 || len(service.monitorPageSlots) != 0 {
		t.Fatalf("fairness or serial usage changed: financial=%d ordinary_active=%d usage_peak=%d slots=%d", financialReads.Load(), ordinaryActive.Load(), usagePeak.Load(), len(service.monitorPageSlots))
	}
	// The transport records handler start times, not admission grants. Under
	// contention the scheduler may delay one granted handler and start the next
	// close behind it, so assert aggregate per-source throughput here. The real
	// 500 ms HTTP pacing tests verify individual starts without this scaled load.
	if len(grants) > 1 {
		minimum := time.Duration(len(grants)-1)*service.adminReadInterval - 2*service.adminReadInterval
		if elapsed := grants[len(grants)-1].Sub(grants[0]); elapsed < minimum {
			t.Fatalf("contended requests bypassed aggregate shared pacing: elapsed=%s, want at least %s for %d reads", elapsed, minimum, len(grants))
		}
	}
	seen := make(map[int64]bool, oldRows)
	bucketTotal := 0
	for _, group := range completed.view.Groups {
		if !group.DataComplete || !group.UpdatedAt.Equal(completed.view.UpdatedAt) {
			t.Fatal("group coverage was relabeled with a newer completion cutoff")
		}
		cached, reusable := service.cachedMonitorWindow(monitorWindowCacheKey(inputs.station.BaseURL, "fake-admin-key", group.ExternalID, monitorFetchUsage, config.key), monitorWindowStart(completed.view.UpdatedAt, config), completed.view.UpdatedAt)
		if !reusable || !cached.End.Equal(completed.view.UpdatedAt) {
			t.Fatal("complete scan did not publish its original incremental watermark")
		}
		for _, event := range cached.Events {
			if event.rowID < 1 || event.rowID > oldRows || seen[event.rowID] || event.createdAt.After(completed.view.UpdatedAt) {
				t.Fatalf("OFFSET insertion duplicated or leaked a post-cutoff event: id=%d", event.rowID)
			}
			seen[event.rowID] = true
		}
		for _, bucket := range group.Buckets {
			bucketTotal += bucket.Total
		}
	}
	if len(seen) != oldRows || bucketTotal != oldRows+2*errorPages {
		t.Fatalf("OFFSET shifts lost original rows or business counts: unique=%d total=%d", len(seen), bucketTotal)
	}
}

func TestMonitorContentionActiveBudgetFailureNeverCommitsCoverage(t *testing.T) {
	service, inputs, config := backgroundMonitorFixture(t, 1)
	wall, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ctx := contentionMonitorContext(wall, 80*time.Millisecond, 200*time.Millisecond)
	cutoff := time.Now().UTC()
	var requests atomic.Int32
	var firstBudget *monitorScanBudget
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		requests.Add(1)
		if firstBudget == nil {
			firstBudget = monitorBudgetFor(request.Context())
		}
		if err := contentionMonitorDelay(request.Context(), 50*time.Millisecond); err != nil {
			return nil, err
		}
		pageNumber, _ := strconv.Atoi(request.URL.Query().Get("page"))
		return backgroundMonitorResponse(remoteUsagePage{Page: pageNumber, Pages: 2, PageSize: 1, Total: 2,
			Items: []remoteUsage{{ID: int64(pageNumber), GroupID: 1, CreatedAt: cutoff.Add(-time.Duration(pageNumber) * time.Second).Format(time.RFC3339Nano)}}})
	})}
	events, err := service.fetchMonitorWindowForConfig(ctx, inputs.station.BaseURL, "fake-admin-key", 1, monitorFetchUsage, cutoff, config)
	if !errors.Is(err, errMonitorActiveBudget) || monitorCollectionIssue(err) != "timeout" || requests.Load() != 2 || len(events) != 1 {
		t.Fatalf("active exhaustion retried or completed the scan: requests=%d events=%d err=%v", requests.Load(), len(events), err)
	}
	if firstBudget == nil || time.Duration(firstBudget.activeNS.Load()) < 80*time.Millisecond || len(service.monitorPageSlots) != 0 {
		t.Fatal("active exhaustion lost accounting or retained an HTTP slot")
	}
	contentionMonitorWantNoCoverage(t, service, inputs.station.BaseURL, "fake-admin-key", 1, monitorFetchUsage, config, cutoff)
}

func TestMonitorContentionAdmissionDeadlineNeverSendsOrRetries(t *testing.T) {
	service, inputs, config := backgroundMonitorFixture(t, 1)
	wall, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ctx := contentionMonitorContext(wall, 100*time.Millisecond, 20*time.Millisecond)
	cutoff := time.Now().UTC()
	service.channelStatisticsNextRead = map[string]time.Time{monitorSourceKey(inputs.station.BaseURL, "fake-admin-key"): time.Now().Add(time.Hour)}
	var requests atomic.Int32
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		requests.Add(1)
		return backgroundMonitorResponse(remoteUsagePage{Items: []remoteUsage{}, Page: 1, Pages: 1})
	})}
	started := time.Now()
	_, err := service.fetchMonitorWindowForConfig(ctx, inputs.station.BaseURL, "fake-admin-key", 1, monitorFetchUsage, cutoff, config)
	if !errors.Is(err, errMonitorAdmissionTimeout) || monitorCollectionIssue(err) != "timeout" || requests.Load() != 0 || len(service.monitorPageSlots) != 0 || service.adminReadFairness.queued != 0 {
		t.Fatalf("no-progress admission sent or leaked work: requests=%d slots=%d queued=%d err=%v", requests.Load(), len(service.monitorPageSlots), service.adminReadFairness.queued, err)
	}
	if elapsed := time.Since(started); elapsed >= monitorPageRetryDelay {
		t.Fatalf("admission timeout was incorrectly treated as a retryable HTTP failure: %s", elapsed)
	}
	contentionMonitorWantNoCoverage(t, service, inputs.station.BaseURL, "fake-admin-key", 1, monitorFetchUsage, config, cutoff)
}

func TestMonitorContentionCanceledAdmissionNeverCommitsCoverage(t *testing.T) {
	service, inputs, config := backgroundMonitorFixture(t, 1)
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := contentionMonitorContext(parent, 100*time.Millisecond, time.Second)
	cutoff := time.Now().UTC()
	service.channelStatisticsNextRead = map[string]time.Time{monitorSourceKey(inputs.station.BaseURL, "fake-admin-key"): time.Now().Add(time.Hour)}
	var requests atomic.Int32
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		requests.Add(1)
		return backgroundMonitorResponse(remoteUsagePage{Items: []remoteUsage{}, Page: 1, Pages: 1})
	})}
	result := make(chan error, 1)
	go func() {
		_, err := service.fetchMonitorWindowForConfig(ctx, inputs.station.BaseURL, "fake-admin-key", 1, monitorFetchUsage, cutoff, config)
		result <- err
	}()
	fairAdminReadWaitState(t, service, func(state *adminReadFairnessState) bool { return state.queued == 1 })
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled scan returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled scan did not leave admission")
	}
	if requests.Load() != 0 || len(service.monitorPageSlots) != 0 || service.adminReadFairness.queued != 0 {
		t.Fatal("canceled scan sent HTTP or retained queue/slot state")
	}
	contentionMonitorWantNoCoverage(t, service, inputs.station.BaseURL, "fake-admin-key", 1, monitorFetchUsage, config, cutoff)
}

func TestMonitorContentionShutdownCancelsAndJoinsPrefetchedErrors(t *testing.T) {
	service, inputs, config := backgroundMonitorFixture(t, 1)
	background, done, ok := service.beginMonitorBackgroundWork()
	if !ok {
		t.Fatal("fixture lifecycle was already stopped")
	}
	ctx := contentionMonitorContext(background, time.Second, time.Second)
	cutoff := time.Now().UTC()
	started := make(chan int, 3)
	var inFlight atomic.Int32
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		inFlight.Add(1)
		defer inFlight.Add(-1)
		pageNumber, _ := strconv.Atoi(request.URL.Query().Get("page"))
		if pageNumber >= 3 {
			started <- pageNumber
			<-request.Context().Done()
			return nil, request.Context().Err()
		}
		page := remoteRequestErrorPage{Page: pageNumber, Pages: 5, PageSize: 500, Total: 2500}
		for index := (pageNumber - 1) * 500; index < pageNumber*500; index++ {
			page.Items = append(page.Items, remoteRequestError{ID: int64(index + 1), GroupID: 1,
				CreatedAt: cutoff.Add(-time.Duration(index+1) * time.Millisecond).Format(time.RFC3339Nano), ErrorPhase: "upstream", StatusCode: 503, Message: "offline upstream unavailable"})
		}
		return backgroundMonitorResponse(page)
	})}
	result := make(chan error, 1)
	go func() {
		defer done()
		_, err := service.fetchMonitorWindowForConfig(ctx, inputs.station.BaseURL, "fake-admin-key", 1, monitorFetchErrors, cutoff, config)
		result <- err
	}()
	for index := 0; index < 3; index++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			service.StopMonitorBackgroundWork()
			t.Fatal("fixture did not start its bounded error-page lookahead")
		}
	}
	stopped := make(chan struct{})
	go func() {
		service.StopMonitorBackgroundWork()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not join the scanner and speculative pages")
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped scanner returned %v", err)
	}
	if inFlight.Load() != 0 || len(service.monitorPageSlots) != 0 || service.adminReadFairness.queued != 0 {
		t.Fatal("shutdown returned while a monitor HTTP worker or admission remained")
	}
	contentionMonitorWantNoCoverage(t, service, inputs.station.BaseURL, "fake-admin-key", 1, monitorFetchErrors, config, cutoff)
}
