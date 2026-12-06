package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type statisticsAdmissionGrant struct {
	name    string
	ctx     context.Context
	release func()
	err     error
}

func awaitStatisticsAdmissionQueue(t *testing.T, svc *Service, count int) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		svc.channelStatisticsCollectionMu.Lock()
		waiting := len(svc.channelStatisticsWaiting[0]) + len(svc.channelStatisticsWaiting[1])
		svc.channelStatisticsCollectionMu.Unlock()
		if waiting == count {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("waiting collection count=%d, want %d", waiting, count)
		case <-tick.C:
		}
	}
}

func TestChannelStatisticsAdmissionTodayPriorityAndBoundedOtherFIFO(t *testing.T) {
	svc := NewService(nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, releaseFirst, err := svc.AcquireChannelStatisticsCollection(ctx, "all")
	if err != nil {
		t.Fatal(err)
	}
	defer releaseFirst()
	grants := make(chan statisticsAdmissionGrant, 5)
	for i, candidate := range []struct{ name, rangeName string }{
		{"other-1", "7d"}, {"today-1", "today"}, {"today-2", "today"}, {"today-3", "today"}, {"other-2", "all"},
	} {
		go func(name, rangeName string) {
			admitted, release, acquireErr := svc.AcquireChannelStatisticsCollection(ctx, rangeName)
			grants <- statisticsAdmissionGrant{name: name, ctx: admitted, release: release, err: acquireErr}
		}(candidate.name, candidate.rangeName)
		awaitStatisticsAdmissionQueue(t, svc, i+1)
	}
	select {
	case grant := <-grants:
		t.Fatalf("queued collection admitted while the first batch was active: %s", grant.name)
	default:
	}
	releaseFirst()
	for _, want := range []string{"today-1", "today-2", "other-1", "today-3", "other-2"} {
		select {
		case grant := <-grants:
			if grant.err != nil || grant.name != want || grant.ctx.Err() != nil {
				t.Fatalf("admission=%s error=%v, want %s", grant.name, grant.err, want)
			}
			grant.release()
			grant.release() // An old release cannot free the following lease.
		case <-ctx.Done():
			t.Fatal("bounded fair collection admission stalled")
		}
	}
	awaitStatisticsAdmissionQueue(t, svc, 0)
}

func TestChannelStatisticsAdmissionCancelRemovesWaitingOnly(t *testing.T) {
	svc := NewService(nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	active, release, err := svc.AcquireChannelStatisticsCollection(ctx, "today")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	waitingCtx, cancelWaiting := context.WithCancel(ctx)
	waited := make(chan error, 1)
	go func() {
		_, releaseWaiting, acquireErr := svc.AcquireChannelStatisticsCollection(waitingCtx, "today")
		if releaseWaiting != nil {
			releaseWaiting()
		}
		waited <- acquireErr
	}()
	awaitStatisticsAdmissionQueue(t, svc, 1)
	cancelWaiting()
	if err := <-waited; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled admission returned %v", err)
	}
	awaitStatisticsAdmissionQueue(t, svc, 0)
	if active.Err() != nil {
		t.Fatal("canceling a queued candidate canceled the active collection")
	}
	release()
	if active.Err() != context.Canceled {
		t.Fatal("released lease kept its collection context alive")
	}
	next, releaseNext, err := svc.AcquireChannelStatisticsCollection(ctx, "all")
	if err != nil || next.Err() != nil {
		t.Fatalf("canceled candidate blocked the next admission: %v", err)
	}
	releaseNext()
}

func TestChannelStatisticsAdmissionNestedTokenIsServiceScoped(t *testing.T) {
	svc, other := NewService(nil, nil), NewService(nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	admitted, release, err := svc.AcquireChannelStatisticsCollection(ctx, "today")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	nested, releaseNested, err := svc.AcquireChannelStatisticsCollection(admitted, "other")
	if err != nil {
		t.Fatal(err)
	}
	releaseNested()
	if admitted.Err() != nil || nested != admitted {
		t.Fatal("nested collection re-queued or released the owner's lease")
	}
	foreign, releaseForeign, err := other.AcquireChannelStatisticsCollection(admitted, "today")
	if err != nil {
		t.Fatal(err)
	}
	if foreign == admitted || other.channelStatisticsCollection == nil {
		t.Fatal("another service reused a foreign collection token")
	}
	releaseForeign()
	if admitted.Err() != nil {
		t.Fatal("foreign service release canceled the original owner")
	}
}

func TestChannelStatisticsAdmissionDirectCollectorsCannotOverlap(t *testing.T) {
	var mu sync.Mutex
	var dates []string
	entered := make(chan struct{})
	finishFirst := make(chan struct{})
	var first sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("start_date")
		mu.Lock()
		dates = append(dates, date)
		mu.Unlock()
		if date == "2026-12-01" && r.URL.Query().Get("account_id") != "" {
			first.Do(func() { close(entered) })
			select {
			case <-finishFirst:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"total_actual_cost":1,"total_cost":1,"total_account_cost":1}}`)
	}))
	defer server.Close()
	svc := NewService(nil, nil)
	svc.adminReadInterval = time.Nanosecond
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	results := make(chan error, 2)
	inputs := statisticsTestInputs(server.URL, statisticsTestAccount(11))
	for i := 1; i <= 2; i++ {
		since := time.Date(2026, 12, i, 0, 0, 0, 0, time.UTC)
		go func() {
			_, collectErr := svc.CollectChannelStatistics(ctx, inputs, since, since.Add(time.Hour))
			results <- collectErr
		}()
		if i == 1 {
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("first collector did not enter HTTP")
			}
		}
	}
	awaitStatisticsAdmissionQueue(t, svc, 1)
	mu.Lock()
	requestsWhileWaiting := len(dates)
	mu.Unlock()
	close(finishFirst)
	if requestsWhileWaiting != 1 {
		t.Fatalf("second full collection bypassed admission: requests=%d", requestsWhileWaiting)
	}
	for i := 0; i < 2; i++ {
		if collectErr := <-results; collectErr != nil {
			t.Fatal(collectErr)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dates) != 4 || dates[0] != "2026-12-01" || dates[1] != "2026-12-01" || dates[2] != "2026-12-02" || dates[3] != "2026-12-02" {
		t.Fatalf("account/aggregate batches overlapped: %v", dates)
	}
}

// Exercise the real collector, its whole-batch lease, and the HTTP arbiter
// together. The interval is scaled only for this fixture; the separate budget
// tests exercise the production 500 ms interval at real handler entry times.
func TestChannelStatisticsAdmissionMixed105AccountsAndContinuousMonitor(t *testing.T) {
	for _, perSource := range [][]int{{105}, {60, 45}} {
		t.Run(fmt.Sprint(perSource), func(t *testing.T) {
			type start struct {
				at        time.Time
				key, date string
				account   string
				monitor   bool
			}
			var mu sync.Mutex
			var starts []start
			var active, peak atomic.Int32
			entered := make(chan struct{})
			unblock := make(chan struct{})
			var enterOnce, unblockOnce sync.Once
			unblockFirst := func() { unblockOnce.Do(func() { close(unblock) }) }
			defer unblockFirst()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := active.Add(1)
				defer active.Add(-1)
				for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
				}
				financial := r.URL.Path == "/api/v1/admin/usage/stats"
				entry := start{at: time.Now(), key: r.Header.Get("x-api-key"), date: r.URL.Query().Get("start_date"), account: r.URL.Query().Get("account_id"), monitor: !financial}
				mu.Lock()
				starts = append(starts, entry)
				mu.Unlock()
				if financial {
					first := false
					enterOnce.Do(func() { first = true; close(entered) })
					if first {
						select {
						case <-unblock:
						case <-r.Context().Done():
							return
						}
					}
				}
				// Simulate actual in-flight work, not only acquire/release calls.
				done := time.NewTimer(time.Millisecond)
				defer done.Stop()
				select {
				case <-done.C:
				case <-r.Context().Done():
					return
				}
				if financial && entry.account == "" {
					_, _ = io.WriteString(w, `{"code":0,"data":{"total_actual_cost":1000}}`)
				} else {
					_, _ = io.WriteString(w, `{"code":0,"data":{"items":[],"total_actual_cost":1,"total_cost":1,"total_account_cost":1}}`)
				}
			}))
			defer server.Close()
			svc := NewService(nil, nil)
			svc.adminReadInterval = 4 * time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			inputs := statisticsTestInputs(server.URL)
			inputs.stations = nil
			for index, count := range perSource {
				station := channelStatisticsStation{id: uint(index + 1), baseURL: server.URL, apiKey: fmt.Sprintf("mixed-source-%d", index)}
				for id := 1; id <= count; id++ {
					account := statisticsTestAccount(int64(id))
					account.RelayStationID = station.id
					station.accounts = append(station.accounts, account)
				}
				inputs.stations = append(inputs.stations, station)
			}
			type collection struct {
				date  string
				usage ChannelStatisticsUsage
				err   error
			}
			results := make(chan collection, 2)
			launch := func(day int) {
				since := time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC)
				go func() {
					usage, err := svc.CollectChannelStatistics(ctx, inputs, since, since.Add(time.Hour))
					results <- collection{date: since.Format(time.DateOnly), usage: usage, err: err}
				}()
			}
			launch(1)
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("first collection never reached HTTP")
			}
			launch(2)
			awaitStatisticsAdmissionQueue(t, svc, 1)
			monitorCtx, stopMonitor := context.WithCancel(ctx)
			defer stopMonitor()
			var monitors sync.WaitGroup
			monitorErrors := make(chan error, 8)
			for i := 0; i < 8; i++ {
				key := inputs.stations[i%len(inputs.stations)].apiKey
				monitors.Add(1)
				go func() {
					defer monitors.Done()
					for monitorCtx.Err() == nil {
						var page monitorRemotePage[monitorRemoteUsage]
						if err := svc.getMonitorPageData(monitorCtx, server.URL+"/api/v1/admin/usage", key, &page); err != nil {
							if monitorCtx.Err() == nil {
								monitorErrors <- err
							}
							return
						}
					}
				}()
			}
			defer func() { cancel(); monitors.Wait() }()
			unblockFirst()
			for i := 0; i < 2; i++ {
				select {
				case result := <-results:
					if result.err != nil || !result.usage.Channels[1].Complete || result.usage.Channels[1].MatchedAccountCount != 105 || result.usage.Channels[1].UserCharge != 105 || result.usage.TotalUserCharge != float64(1000*len(perSource)) {
						t.Fatalf("mixed collection %s incomplete: usage=%+v err=%v", result.date, result.usage, result.err)
					}
				case <-ctx.Done():
					t.Fatal("continuous monitor starved a whole financial collection")
				}
			}
			stopMonitor()
			monitors.Wait()
			select {
			case err := <-monitorErrors:
				t.Fatal(err)
			default:
			}
			if peak.Load() > monitorPageConcurrency || len(svc.monitorPageSlots) != 0 {
				t.Fatalf("HTTP concurrency peak=%d remaining slots=%d", peak.Load(), len(svc.monitorPageSlots))
			}
			mu.Lock()
			observed := append([]start(nil), starts...)
			mu.Unlock()
			counts := make(map[string]map[string]int)
			type sourceStarts struct {
				first, last time.Time
				count       int
			}
			timing := make(map[string]sourceStarts)
			firstFinancial, lastFinancial := -1, -1
			secondBegan, monitorDuringFinance := false, 0
			for i, entry := range observed {
				span := timing[entry.key]
				if span.first.IsZero() || entry.at.Before(span.first) {
					span.first = entry.at
				}
				if entry.at.After(span.last) {
					span.last = entry.at
				}
				span.count++
				timing[entry.key] = span
				if entry.monitor {
					continue
				}
				if firstFinancial < 0 {
					firstFinancial = i
				}
				lastFinancial = i
				if entry.date == "2026-12-02" {
					secondBegan = true
				} else if secondBegan {
					t.Fatal("the second batch overlapped unfinished first-batch HTTP")
				}
				if counts[entry.date] == nil {
					counts[entry.date] = make(map[string]int)
				}
				if entry.account == "" {
					accountCount := 0
					for _, count := range counts[entry.date] {
						accountCount += count
					}
					if accountCount != 105 {
						t.Fatalf("aggregate started before all 105 account responses completed: %d", accountCount)
					}
				} else {
					counts[entry.date][entry.key+":"+entry.account]++
				}
			}
			// With hundreds of 4 ms scaled grants, scheduler/loopback latency can
			// compress adjacent handler starts even though the grants stay spaced.
			// Check the complete per-source throughput here; the separate real
			// 500 ms HTTP tests require every individual gap to remain >=450 ms,
			// including after six blocked slots are released simultaneously.
			for source, span := range timing {
				minimum := time.Duration(span.count-1)*svc.adminReadInterval - 2*svc.adminReadInterval
				if elapsed := span.last.Sub(span.first); elapsed < minimum {
					t.Fatalf("source %s issued %d HTTP reads in %v, paced minimum %v", source, span.count, elapsed, minimum)
				}
			}
			for _, entry := range observed[firstFinancial:lastFinancial] {
				if entry.monitor {
					monitorDuringFinance++
				}
			}
			if monitorDuringFinance < 20 {
				t.Fatalf("financial priority starved monitoring: %d monitor HTTP starts", monitorDuringFinance)
			}
			for date, accounts := range counts {
				if len(accounts) != 105 {
					t.Fatalf("%s account count=%d, want 105", date, len(accounts))
				}
				for account, count := range accounts {
					if count != 1 {
						t.Fatalf("%s account %s repeated %d times", date, account, count)
					}
				}
			}
		})
	}
}

func TestChannelStatisticsAdmissionQueueIsBounded(t *testing.T) {
	svc := NewService(nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, release, err := svc.AcquireChannelStatisticsCollection(ctx, "today")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// Fill the private queue deterministically; ordinary callers create these
	// same finite pending records and are tested concurrently above.
	svc.channelStatisticsCollectionMu.Lock()
	for i := 0; i < channelStatisticsMaxPendingCollections; i++ {
		svc.channelStatisticsWaiting[1] = append(svc.channelStatisticsWaiting[1], &channelStatisticsCollectionWaiter{ctx: ctx, notified: make(chan struct{})})
	}
	svc.channelStatisticsCollectionMu.Unlock()
	if _, ignoredRelease, acquireErr := svc.AcquireChannelStatisticsCollection(ctx, "today"); !errors.Is(acquireErr, errChannelStatisticsAdmissionFull) || ignoredRelease != nil {
		t.Fatalf("unbounded admission result=%v", acquireErr)
	}
	cancel()
	release()
	awaitStatisticsAdmissionQueue(t, svc, 0)
}
