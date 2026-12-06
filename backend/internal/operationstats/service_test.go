package operationstats

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/channelstats"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

// All sources below are in-process fixtures. These tests do not open a database,
// call an upstream API, or use application credentials.
type statisticsTestClock struct{ nanos atomic.Int64 }

func newStatisticsTestClock() *statisticsTestClock {
	clock := &statisticsTestClock{}
	clock.nanos.Store(time.Date(2026, 12, 6, 12, 34, 56, 0, time.UTC).UnixNano())
	return clock
}
func (clock *statisticsTestClock) now() time.Time          { return time.Unix(0, clock.nanos.Load()).UTC() }
func (clock *statisticsTestClock) add(delta time.Duration) { clock.nanos.Add(int64(delta)) }

type statisticsTestFinancial struct {
	calls atomic.Int64
	read  func(context.Context, string, int64) (channelstats.Snapshot, error)
}

func (source *statisticsTestFinancial) ReadSnapshot(ctx context.Context, rangeName string) (channelstats.Snapshot, error) {
	return source.read(ctx, rangeName, source.calls.Add(1))
}

type statisticsTestLocal struct {
	calls atomic.Int64
	read  func(context.Context, time.Time, time.Time, int64) (storage.OperationStatisticsLocal, error)
}

func (source *statisticsTestLocal) ReadStatisticsLocal(ctx context.Context, since, until time.Time) (storage.OperationStatisticsLocal, error) {
	return source.read(ctx, since, until, source.calls.Add(1))
}

type statisticsTestStore struct {
	loads atomic.Int64
	mu    sync.Mutex
	saved []storage.OperationStatisticsSnapshot
	load  func(context.Context, string, time.Time) (*storage.OperationStatisticsSnapshot, error)
	save  func(context.Context, storage.OperationStatisticsSnapshot) error
}

func (store *statisticsTestStore) Load(ctx context.Context, rangeName string, now time.Time) (*storage.OperationStatisticsSnapshot, error) {
	store.loads.Add(1)
	if store.load != nil {
		return store.load(ctx, rangeName, now)
	}
	return nil, nil
}
func (store *statisticsTestStore) Save(ctx context.Context, row storage.OperationStatisticsSnapshot) error {
	store.mu.Lock()
	store.saved = append(store.saved, row)
	store.mu.Unlock()
	if store.save != nil {
		return store.save(ctx, row)
	}
	return nil
}
func (store *statisticsTestStore) rows() []storage.OperationStatisticsSnapshot {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]storage.OperationStatisticsSnapshot(nil), store.saved...)
}

func statisticsTestSource(now time.Time, rangeName string) channelstats.Snapshot {
	at, end := now.Add(-10*time.Second), now.Add(-20*time.Second)
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	start, kind := day, "calendar"
	switch rangeName {
	case "yesterday":
		start, end = day.AddDate(0, 0, -1), day
	case "24h":
		end, kind = now.UTC().Truncate(time.Hour), "closed_24h"
		start = end.Add(-24 * time.Hour)
	case "7d":
		start = day.AddDate(0, 0, -6)
	case "30d":
		start = day.AddDate(0, 0, -29)
	}
	view := channelstats.Snapshot{Range: rangeName, ConfigurationKey: strings.Repeat("b", 64), RangeStart: &start, RangeEnd: &end, UpdatedAt: &at, IntervalKind: kind, Complete: true, DisplayComplete: true,
		Summary: channelstats.StatisticsSummary{UserChargeAmount: 30, UserChargeComplete: true, RelayStationCount: 2}}
	if rangeName == "all" {
		view.RangeStart = nil
	}
	return view
}
func statisticsTestFacts() storage.OperationStatisticsLocal {
	return storage.OperationStatisticsLocal{Revision: strings.Repeat("a", 64),
		Ledger:    storage.LedgerSummary{IncomeAmount: 20, ExpenseAmount: 85, NetAmount: -65, AccountPurchaseAmount: 60, UpstreamRechargeAmount: 25, EntryCount: 3},
		Breakdown: []storage.LedgerCategorySummary{{Direction: "income", Category: "user_revenue", Amount: 20, Count: 1}, {Direction: "expense", Category: "account_purchase", Amount: 60, Count: 1}, {Direction: "expense", Category: "upstream_recharge", Amount: 25, Count: 1}},
		LocalPool: storage.LocalAccountSummary{TotalCount: 4, ReadyCount: 1, DeployedCount: 1, DisabledCount: 1, UnlinkedCount: 2, PurchaseCost: 100, ActivePurchaseCost: 80, ExpectedQuota: 400}}
}
func statisticsTestSources(clock *statisticsTestClock) (*statisticsTestLocal, *statisticsTestFinancial) {
	local := &statisticsTestLocal{read: func(context.Context, time.Time, time.Time, int64) (storage.OperationStatisticsLocal, error) {
		return statisticsTestFacts(), nil
	}}
	financial := &statisticsTestFinancial{read: func(_ context.Context, rangeName string, _ int64) (channelstats.Snapshot, error) {
		return statisticsTestSource(clock.now(), rangeName), nil
	}}
	return local, financial
}
func statisticsTestService(t *testing.T, clock *statisticsTestClock, local LocalSource, financial FinancialSource, store SnapshotStore) *Service {
	t.Helper()
	service := New(local, financial, store, nil)
	service.now = clock.now
	t.Cleanup(service.StopOperationStatisticsBackgroundWork)
	return service
}
func statisticsTestWait(t *testing.T, description string, ready func() bool) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if ready() {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", description)
		case <-ticker.C:
		}
	}
}
func statisticsTestIdle(t *testing.T, service *Service) {
	t.Helper()
	statisticsTestWait(t, "local background worker completion", func() bool { service.mu.Lock(); defer service.mu.Unlock(); return len(service.running) == 0 })
}
func statisticsTestRead(t *testing.T, service *Service, rangeName string) Snapshot {
	t.Helper()
	view, err := service.Snapshot(context.Background(), rangeName)
	if err != nil {
		t.Fatal(err)
	}
	return view
}
func statisticsTestRun(t *testing.T, service *Service, rangeName string) {
	t.Helper()
	if !service.queue(rangeName) {
		t.Fatalf("could not queue %s", rangeName)
	}
	statisticsTestIdle(t, service)
}
func statisticsTestRow(t *testing.T, now time.Time, rangeName string) storage.OperationStatisticsSnapshot {
	t.Helper()
	capture := build(statisticsTestSource(now, rangeName), statisticsTestFacts(), now)
	body, err := json.Marshal(capture)
	if err != nil {
		t.Fatal(err)
	}
	return storage.OperationStatisticsSnapshot{RangeKey: rangeName, SnapshotVersion: 1, SnapshotJSON: string(body), SnapshotAt: now}
}
func statisticsTestEqualCapture(t *testing.T, got, want Snapshot) {
	t.Helper()
	got.Complete, got.DisplayComplete, got.Stale, got.Refreshing = false, false, false, false
	want.Complete, want.DisplayComplete, want.Stale, want.Refreshing = false, false, false, false
	left, _ := json.Marshal(got)
	right, _ := json.Marshal(want)
	if string(left) != string(right) {
		t.Fatalf("retained projection changed:\n got %s\nwant %s", left, right)
	}
}

func TestOperationStatisticsCompleteProjectionAndOriginalTimes(t *testing.T) {
	clock := newStatisticsTestClock()
	local, financial := statisticsTestSources(clock)
	var sinceRead, untilRead time.Time
	local.read = func(ctx context.Context, since, until time.Time, _ int64) (storage.OperationStatisticsLocal, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > workerTimeout || time.Until(deadline) < workerTimeout-time.Second {
			t.Error("local work must have its bounded worker deadline")
		}
		sinceRead, untilRead = since, until
		return statisticsTestFacts(), nil
	}
	store := &statisticsTestStore{}
	service := statisticsTestService(t, clock, local, financial, store)
	statisticsTestRun(t, service, "today")
	view := statisticsTestRead(t, service, "today")
	source := statisticsTestSource(clock.now(), "today")
	if !view.Complete || !view.DisplayComplete || view.Stale || view.Refreshing || view.Ledger.IncomeAmount != 50 || view.Ledger.ExpenseAmount != 85 || view.Ledger.NetAmount != -35 || view.Ledger.RelayRevenueAmount != 30 || view.Ledger.EntryCount != 3 || len(view.Breakdown) != 4 || view.LocalPool != statisticsTestFacts().LocalPool {
		t.Fatalf("incomplete combined projection: %+v", view)
	}
	if !view.UpdatedAt.Equal(clock.now()) || !view.SourceUpdatedAt.Equal(*source.UpdatedAt) || !view.RangeStart.Equal(*source.RangeStart) || !view.RangeEnd.Equal(*source.RangeEnd) || !sinceRead.Equal(*source.RangeStart) || !untilRead.Equal(*source.RangeEnd) {
		t.Fatalf("capture/source/window time changed: %+v", view)
	}
	if local.calls.Load() != 2 || financial.calls.Load() != 2 || len(store.rows()) != 1 {
		t.Fatal("publication must read local/source before and after and save once")
	}
	rows := store.rows()
	if capture, ok := decode(&rows[0], "today", clock.now()); !ok || capture.View.Ledger != view.Ledger {
		t.Fatal("saved projection is not the complete display envelope")
	}
	// The financial capture and financial facts are unchanged even though a new
	// local refresh is attempted. Neither displayed time may be renewed.
	original := view
	stableSource := source
	financial.read = func(context.Context, string, int64) (channelstats.Snapshot, error) { return stableSource, nil }
	clock.add(16 * time.Second)
	statisticsTestRun(t, service, "today")
	view = statisticsTestRead(t, service, "today")
	statisticsTestEqualCapture(t, view, original)
	if len(store.rows()) != 1 {
		t.Fatal("identical projection rewrote persistence or renewed capture time")
	}
	// Caller-owned slices and time pointers cannot mutate future reads.
	view.Breakdown[0].Amount = 999
	*view.UpdatedAt = time.Time{}
	*view.SourceUpdatedAt = time.Time{}
	*view.RangeStart = time.Time{}
	*view.RangeEnd = time.Time{}
	statisticsTestEqualCapture(t, statisticsTestRead(t, service, "today"), original)
}

func TestOperationStatisticsColdReadQueuesWithoutWaitingForCollection(t *testing.T) {
	clock := newStatisticsTestClock()
	entered := make(chan struct{}, 1)
	local, financial := statisticsTestSources(clock)
	financial.read = func(ctx context.Context, _ string, _ int64) (channelstats.Snapshot, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return channelstats.Snapshot{}, ctx.Err()
	}
	service := statisticsTestService(t, clock, local, financial, nil)
	started := time.Now()
	view := statisticsTestRead(t, service, "today")
	if time.Since(started) > 500*time.Millisecond || view.DisplayComplete || view.Complete || view.UpdatedAt != nil || view.SourceUpdatedAt != nil || !view.Refreshing {
		t.Fatalf("cold read waited or fabricated values: %+v", view)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("cold read did not queue local work")
	}
	if local.calls.Load() != 0 {
		t.Fatal("local facts queried before a complete financial source existed")
	}
}

func TestOperationStatisticsRefreshPublishesWholeProjectionAtomically(t *testing.T) {
	clock := newStatisticsTestClock()
	local, financial := statisticsTestSources(clock)
	store := &statisticsTestStore{}
	service := statisticsTestService(t, clock, local, financial, store)
	statisticsTestRun(t, service, "today")
	original := statisticsTestRead(t, service, "today")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	local.read = func(ctx context.Context, _, _ time.Time, n int64) (storage.OperationStatisticsLocal, error) {
		if n == 4 {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return storage.OperationStatisticsLocal{}, ctx.Err()
			}
		}
		facts := statisticsTestFacts()
		facts.Revision = strings.Repeat("c", 64)
		facts.Ledger.IncomeAmount += 100
		facts.Ledger.NetAmount += 100
		facts.Breakdown[0].Amount += 100
		facts.LocalPool.PurchaseCost += 10
		return facts, nil
	}
	clock.add(time.Second)
	service.Invalidate()
	if !service.queue("today") {
		t.Fatal("refresh was not queued")
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("refresh did not reach final local check")
	}
	whileRefreshing := statisticsTestRead(t, service, "today")
	statisticsTestEqualCapture(t, whileRefreshing, original)
	if !whileRefreshing.Refreshing || !whileRefreshing.Stale || !whileRefreshing.DisplayComplete {
		t.Fatalf("old display was not kept during refresh: %+v", whileRefreshing)
	}
	close(release)
	statisticsTestIdle(t, service)
	view := statisticsTestRead(t, service, "today")
	if !view.Complete || view.Stale || view.Refreshing || view.Ledger.IncomeAmount != original.Ledger.IncomeAmount+100 || view.Ledger.NetAmount != original.Ledger.NetAmount+100 || view.LocalPool.PurchaseCost != original.LocalPool.PurchaseCost+10 || view.Breakdown[0].Amount != original.Breakdown[0].Amount+100 || !view.UpdatedAt.After(*original.UpdatedAt) || !view.SourceUpdatedAt.After(*original.SourceUpdatedAt) || len(store.rows()) != 2 {
		t.Fatalf("complete new projection did not publish as one unit: %+v", view)
	}
}

func TestOperationStatisticsFailureRetainsWholeHistoricalProjection(t *testing.T) {
	cases := []struct {
		name   string
		change func(*statisticsTestLocal, *statisticsTestFinancial)
	}{
		{"financial_error", func(_ *statisticsTestLocal, f *statisticsTestFinancial) {
			f.read = func(context.Context, string, int64) (channelstats.Snapshot, error) {
				return channelstats.Snapshot{}, errors.New("fixture source failed")
			}
		}},
		{"partial", func(_ *statisticsTestLocal, f *statisticsTestFinancial) {
			original := f.read
			f.read = func(ctx context.Context, r string, n int64) (channelstats.Snapshot, error) {
				v, e := original(ctx, r, n)
				v.Complete = false
				v.Summary.UserChargeAmount = 999
				return v, e
			}
		}},
		{"stale", func(_ *statisticsTestLocal, f *statisticsTestFinancial) {
			original := f.read
			f.read = func(ctx context.Context, r string, n int64) (channelstats.Snapshot, error) {
				v, e := original(ctx, r, n)
				v.Stale = true
				return v, e
			}
		}},
		{"charge_incomplete", func(_ *statisticsTestLocal, f *statisticsTestFinancial) {
			original := f.read
			f.read = func(ctx context.Context, r string, n int64) (channelstats.Snapshot, error) {
				v, e := original(ctx, r, n)
				v.Summary.UserChargeComplete = false
				return v, e
			}
		}},
		{"expired", func(_ *statisticsTestLocal, f *statisticsTestFinancial) {
			original := f.read
			f.read = func(ctx context.Context, r string, n int64) (channelstats.Snapshot, error) {
				v, e := original(ctx, r, n)
				at := v.UpdatedAt.Add(-freshFor)
				v.UpdatedAt = &at
				return v, e
			}
		}},
		{"local_error", func(l *statisticsTestLocal, _ *statisticsTestFinancial) {
			l.read = func(context.Context, time.Time, time.Time, int64) (storage.OperationStatisticsLocal, error) {
				return storage.OperationStatisticsLocal{}, errors.New("fixture local failed")
			}
		}},
		{"invalid_local_totals", func(l *statisticsTestLocal, _ *statisticsTestFinancial) {
			l.read = func(context.Context, time.Time, time.Time, int64) (storage.OperationStatisticsLocal, error) {
				v := statisticsTestFacts()
				v.Ledger.IncomeAmount++
				return v, nil
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newStatisticsTestClock()
			local, financial := statisticsTestSources(clock)
			store := &statisticsTestStore{}
			service := statisticsTestService(t, clock, local, financial, store)
			statisticsTestRun(t, service, "today")
			original := statisticsTestRead(t, service, "today")
			tc.change(local, financial)
			clock.add(time.Second)
			service.Invalidate()
			statisticsTestRun(t, service, "today")
			view := statisticsTestRead(t, service, "today")
			statisticsTestEqualCapture(t, view, original)
			if view.Complete || !view.DisplayComplete || !view.Stale || len(store.rows()) != 1 {
				t.Fatalf("failure replaced or revalidated old display: %+v", view)
			}
		})
	}
}

func TestOperationStatisticsRejectsCollectionRaces(t *testing.T) {
	for _, race := range []string{"source_key", "source_amount", "source_time", "local_revision", "invalidation"} {
		t.Run(race, func(t *testing.T) {
			clock := newStatisticsTestClock()
			local, financial := statisticsTestSources(clock)
			store := &statisticsTestStore{}
			service := statisticsTestService(t, clock, local, financial, store)
			financial.read = func(_ context.Context, r string, n int64) (channelstats.Snapshot, error) {
				v := statisticsTestSource(clock.now(), r)
				if n == 2 {
					switch race {
					case "source_key":
						v.ConfigurationKey = strings.Repeat("c", 64)
					case "source_amount":
						v.Summary.UserChargeAmount++
					case "source_time":
						at := v.UpdatedAt.Add(time.Second)
						v.UpdatedAt = &at
					}
				}
				return v, nil
			}
			local.read = func(_ context.Context, _, _ time.Time, n int64) (storage.OperationStatisticsLocal, error) {
				v := statisticsTestFacts()
				if race == "local_revision" && n == 2 {
					v.Revision = strings.Repeat("c", 64)
				}
				if race == "invalidation" && n == 1 {
					service.Invalidate()
				}
				return v, nil
			}
			statisticsTestRun(t, service, "today")
			view := statisticsTestRead(t, service, "today")
			if view.DisplayComplete || view.UpdatedAt != nil || len(store.rows()) != 0 {
				t.Fatalf("racing collection published: %+v", view)
			}
		})
	}
}

func TestOperationStatisticsRejectsIncompleteAndOversizeLocalProjection(t *testing.T) {
	for _, invalid := range []string{"revision", "nan", "oversize"} {
		t.Run(invalid, func(t *testing.T) {
			clock := newStatisticsTestClock()
			local, financial := statisticsTestSources(clock)
			store := &statisticsTestStore{}
			service := statisticsTestService(t, clock, local, financial, store)
			statisticsTestRun(t, service, "today")
			original := statisticsTestRead(t, service, "today")
			local.read = func(context.Context, time.Time, time.Time, int64) (storage.OperationStatisticsLocal, error) {
				facts := statisticsTestFacts()
				switch invalid {
				case "revision":
					facts.Revision = "not-a-complete-local-watermark"
				case "nan":
					facts.Ledger.NetAmount = math.NaN()
				case "oversize":
					// The public schema only permits a small fixed category set. A
					// huge bogus list must not replace a prior complete display.
					facts.Breakdown = make([]storage.LedgerCategorySummary, 40000)
				}
				return facts, nil
			}
			service.Invalidate()
			clock.add(time.Second)
			statisticsTestRun(t, service, "today")
			view := statisticsTestRead(t, service, "today")
			statisticsTestEqualCapture(t, view, original)
			if !view.Stale || !view.DisplayComplete || len(store.rows()) != 1 {
				t.Fatal("invalid local projection replaced history")
			}
		})
	}
}

func TestOperationStatisticsRangeIsolationAndIntervals(t *testing.T) {
	clock := newStatisticsTestClock()
	local, financial := statisticsTestSources(clock)
	store := &statisticsTestStore{}
	var mu sync.Mutex
	intervals := map[string]bool{}
	local.read = func(_ context.Context, since, until time.Time, _ int64) (storage.OperationStatisticsLocal, error) {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range ranges {
			source := statisticsTestSource(clock.now(), r)
			expected := time.Time{}
			if source.RangeStart != nil {
				expected = *source.RangeStart
			}
			if since.Equal(expected) && until.Equal(*source.RangeEnd) {
				intervals[r] = true
			}
		}
		return statisticsTestFacts(), nil
	}
	service := statisticsTestService(t, clock, local, financial, store)
	keys := map[string]bool{}
	for _, r := range ranges {
		statisticsTestRun(t, service, r)
		view := statisticsTestRead(t, service, r)
		if !view.Complete || view.Range != r || keys[view.ConfigurationKey] {
			t.Fatalf("range projection leaked: %+v", view)
		}
		keys[view.ConfigurationKey] = true
	}
	if len(store.rows()) != 6 || len(intervals) != 6 {
		t.Fatalf("not all six native windows reached local facts: saved=%d intervals=%v", len(store.rows()), intervals)
	}
	for _, r := range []string{"", "TODAY", " today", "today ", "90m", "1d", "all;DROP"} {
		if _, err := service.Snapshot(context.Background(), r); !errors.Is(err, channelstats.ErrInvalidRange) {
			t.Errorf("invalid range %q accepted: %v", r, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := service.Snapshot(ctx, "today"); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled request=%v", err)
	}
}

func TestOperationStatisticsDecodeStrictEnvelopeAndMoney(t *testing.T) {
	clock := newStatisticsTestClock()
	now := clock.now()
	valid := statisticsTestRow(t, now, "today")
	if capture, ok := decode(&valid, "today", now); !ok || capture.View.Ledger.NetAmount != -35 {
		t.Fatal("valid negative net was rejected")
	}
	for _, raw := range []string{"", "null", "[]", "true", "{}", "{", valid.SnapshotJSON + "{}"} {
		row := valid
		row.SnapshotJSON = raw
		if _, ok := decode(&row, "today", now); ok {
			t.Errorf("invalid JSON/envelope accepted: %q", raw)
		}
	}
	if _, ok := decode(nil, "today", now); ok {
		t.Fatal("nil record accepted")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*storage.OperationStatisticsSnapshot)
	}{
		{"range", func(r *storage.OperationStatisticsSnapshot) { r.RangeKey = "7d" }}, {"version", func(r *storage.OperationStatisticsSnapshot) { r.SnapshotVersion = 2 }}, {"time_mismatch", func(r *storage.OperationStatisticsSnapshot) { r.SnapshotAt = r.SnapshotAt.Add(-time.Second) }},
		{"oversize", func(r *storage.OperationStatisticsSnapshot) {
			r.SnapshotJSON += strings.Repeat(" ", storage.MaxOperationStatisticsSnapshotBytes-len(r.SnapshotJSON)+1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := valid
			tc.mutate(&row)
			if _, ok := decode(&row, "today", now); ok {
				t.Fatal("invalid stored record accepted")
			}
		})
	}
	atLimit := valid
	atLimit.SnapshotJSON += strings.Repeat(" ", storage.MaxOperationStatisticsSnapshotBytes-len(atLimit.SnapshotJSON))
	if _, ok := decode(&atLimit, "today", now); !ok {
		t.Fatal("exact one MiB valid object rejected")
	}
	cases := []struct {
		name   string
		mutate func(*persisted)
	}{
		{"range", func(c *persisted) { c.View.Range = "7d" }}, {"complete", func(c *persisted) { c.View.Complete = false }}, {"display", func(c *persisted) { c.View.DisplayComplete = false }}, {"stale", func(c *persisted) { c.View.Stale = true }}, {"refreshing", func(c *persisted) { c.View.Refreshing = true }},
		{"missing_time", func(c *persisted) { c.View.UpdatedAt = nil }}, {"zero_time", func(c *persisted) { v := time.Time{}; c.View.UpdatedAt = &v }}, {"future", func(c *persisted) { v := now.Add(time.Second); c.View.UpdatedAt = &v }}, {"source_missing", func(c *persisted) { c.View.SourceUpdatedAt = nil }}, {"source_future", func(c *persisted) { v := now.Add(time.Second); c.View.SourceUpdatedAt = &v }},
		{"interval", func(c *persisted) { c.View.IntervalKind = "relative" }}, {"start_missing", func(c *persisted) { c.View.RangeStart = nil }}, {"end_future", func(c *persisted) { v := now.Add(time.Second); c.View.RangeEnd = &v }}, {"local_hash", func(c *persisted) { c.LocalRevision = "a" }}, {"source_hash", func(c *persisted) { c.SourceConfigurationKey = "b" }}, {"display_key", func(c *persisted) { c.View.DisplayConfigurationKey = "wrong" }}, {"configuration_key", func(c *persisted) { c.View.ConfigurationKey = "wrong" }},
		{"income_negative", func(c *persisted) { c.View.Ledger.IncomeAmount = -1 }}, {"expense_negative", func(c *persisted) { c.View.Ledger.ExpenseAmount = -1 }}, {"income_nan", func(c *persisted) { c.View.Ledger.IncomeAmount = math.NaN() }}, {"net_inf", func(c *persisted) { c.View.Ledger.NetAmount = math.Inf(-1) }}, {"net_total", func(c *persisted) { c.View.Ledger.NetAmount++ }}, {"income_total", func(c *persisted) { c.View.Ledger.IncomeAmount++ }}, {"expense_total", func(c *persisted) { c.View.Ledger.ExpenseAmount++ }}, {"purchase_total", func(c *persisted) { c.View.Ledger.AccountPurchaseAmount++ }}, {"recharge_total", func(c *persisted) { c.View.Ledger.UpstreamRechargeAmount++ }}, {"revenue_total", func(c *persisted) { c.View.Ledger.RelayRevenueAmount++ }}, {"entry_count", func(c *persisted) { c.View.Ledger.EntryCount++ }},
		{"unknown_category", func(c *persisted) { c.View.Breakdown[0].Category = "unknown" }}, {"category_direction", func(c *persisted) { c.View.Breakdown[0].Direction = "expense" }}, {"category_negative", func(c *persisted) { c.View.Breakdown[0].Amount = -1 }}, {"category_count", func(c *persisted) { c.View.Breakdown[0].Count = -1 }}, {"category_duplicate", func(c *persisted) { c.View.Breakdown = append(c.View.Breakdown, c.View.Breakdown[0]) }},
		{"pool_negative", func(c *persisted) { c.View.LocalPool.TotalCount = -1 }}, {"pool_counts", func(c *persisted) { c.View.LocalPool.ReadyCount = 5 }}, {"pool_unlinked", func(c *persisted) { c.View.LocalPool.UnlinkedCount = 5 }}, {"pool_cost", func(c *persisted) { c.View.LocalPool.PurchaseCost = -1 }}, {"pool_active", func(c *persisted) { c.View.LocalPool.ActivePurchaseCost = 101 }}, {"pool_quota", func(c *persisted) { c.View.LocalPool.ExpectedQuota = math.Inf(1) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capture := build(statisticsTestSource(now, "today"), statisticsTestFacts(), now)
			tc.mutate(&capture)
			if validCapture(capture, "today", now) {
				t.Fatal("invalid complete projection accepted")
			}
			if body, err := json.Marshal(capture); err == nil {
				row := valid
				row.SnapshotJSON = string(body)
				if _, ok := decode(&row, "today", now); ok {
					t.Fatal("invalid persisted projection accepted")
				}
			}
		})
	}
}

func TestOperationStatisticsDecodeRequiresExplicitZeroFields(t *testing.T) {
	now := newStatisticsTestClock().now()
	valid := statisticsTestRow(t, now, "today")
	fields := map[string][]string{
		"view":       {"ledger", "local_pool", "breakdown", "stale", "refreshing"},
		"ledger":     {"income_amount", "expense_amount", "net_amount", "account_purchase_amount", "upstream_recharge_amount", "entry_count", "relay_revenue_amount"},
		"local_pool": {"total_count", "ready_count", "deployed_count", "disabled_count", "unlinked_count", "purchase_cost", "active_purchase_cost", "expected_quota"},
		"breakdown":  {"direction", "category", "amount", "count"},
	}
	for section, names := range fields {
		for _, name := range names {
			for _, mode := range []string{"missing", "null"} {
				t.Run(section+"/"+name+"/"+mode, func(t *testing.T) {
					var envelope map[string]any
					if err := json.Unmarshal([]byte(valid.SnapshotJSON), &envelope); err != nil {
						t.Fatal(err)
					}
					view := envelope["view"].(map[string]any)
					object := view
					if section == "breakdown" {
						object = view["breakdown"].([]any)[0].(map[string]any)
					} else if section != "view" {
						object = view[section].(map[string]any)
					}
					if mode == "missing" {
						delete(object, name)
					} else {
						object[name] = nil
					}
					body, err := json.Marshal(envelope)
					if err != nil {
						t.Fatal(err)
					}
					row := valid
					row.SnapshotJSON = string(body)
					if _, ok := decode(&row, "today", now); ok {
						t.Fatal("absent or null amount/count was manufactured as zero")
					}
				})
			}
		}
	}
	// Explicitly captured zero amounts and an empty array are real completed data.
	source := statisticsTestSource(now, "today")
	source.Summary.UserChargeAmount = 0
	facts := statisticsTestFacts()
	facts.Ledger = storage.LedgerSummary{}
	facts.Breakdown = []storage.LedgerCategorySummary{}
	facts.LocalPool = storage.LocalAccountSummary{}
	capture := build(source, facts, now)
	body, err := json.Marshal(capture)
	if err != nil {
		t.Fatal(err)
	}
	valid.SnapshotJSON = string(body)
	if _, ok := decode(&valid, "today", now); !ok {
		t.Fatal("explicitly captured zero projection rejected")
	}
}

func TestOperationStatisticsDecodePreservesNanosecondsAcrossPostgresPrecision(t *testing.T) {
	now := newStatisticsTestClock().now()
	captureAt := now.Add(-time.Second).Add(987654321 * time.Nanosecond)
	row := statisticsTestRow(t, captureAt, "today")
	for _, databaseAt := range []time.Time{captureAt.Truncate(time.Microsecond), captureAt.Round(time.Microsecond), captureAt.Add(-time.Microsecond), captureAt.Add(time.Microsecond)} {
		row.SnapshotAt = databaseAt
		capture, ok := decode(&row, "today", now)
		if !ok || !capture.View.UpdatedAt.Equal(captureAt) {
			t.Fatalf("database microsecond precision changed original JSON time: database=%s original=%s capture=%+v valid=%v", databaseAt, captureAt, capture, ok)
		}
	}
	for _, offset := range []time.Duration{-time.Microsecond - time.Nanosecond, time.Microsecond + time.Nanosecond} {
		row.SnapshotAt = captureAt.Add(offset)
		if _, ok := decode(&row, "today", now); ok {
			t.Fatalf("timestamp mismatch beyond precision accepted: %s", offset)
		}
	}
}

func TestOperationStatisticsRetryFailedSaveUsesOriginalCapture(t *testing.T) {
	clock := newStatisticsTestClock()
	local, financial := statisticsTestSources(clock)
	originalSource := statisticsTestSource(clock.now(), "today")
	financial.read = func(context.Context, string, int64) (channelstats.Snapshot, error) { return originalSource, nil }
	store := &statisticsTestStore{}
	store.save = func(context.Context, storage.OperationStatisticsSnapshot) error {
		if len(store.rows()) == 1 {
			return errors.New("fixture transient save failure")
		}
		return nil
	}
	service := statisticsTestService(t, clock, local, financial, store)
	statisticsTestRun(t, service, "today")
	original := statisticsTestRead(t, service, "today")
	clock.add(retryAfter + time.Second)
	statisticsTestRun(t, service, "today")
	rows := store.rows()
	if len(rows) != 2 {
		t.Fatalf("failed complete save was not retried: attempts=%d", len(rows))
	}
	if !rows[0].SnapshotAt.Equal(rows[1].SnapshotAt) || rows[0].SnapshotJSON != rows[1].SnapshotJSON {
		t.Fatal("retry fabricated a new capture instead of saving its original envelope")
	}
	statisticsTestEqualCapture(t, statisticsTestRead(t, service, "today"), original)
	clock.add(retryAfter + time.Second)
	statisticsTestRun(t, service, "today")
	if len(store.rows()) != 2 {
		t.Fatal("successfully retried capture kept rewriting persistence")
	}
}

func TestOperationStatisticsRetryFailedSaveAfterFinancialSourceExpires(t *testing.T) {
	clock := newStatisticsTestClock()
	local, financial := statisticsTestSources(clock)
	originalSource := statisticsTestSource(clock.now(), "today")
	financial.read = func(context.Context, string, int64) (channelstats.Snapshot, error) { return originalSource, nil }
	store := &statisticsTestStore{}
	store.save = func(context.Context, storage.OperationStatisticsSnapshot) error {
		if len(store.rows()) == 1 {
			return errors.New("fixture save is temporarily unavailable")
		}
		return nil
	}
	service := statisticsTestService(t, clock, local, financial, store)
	statisticsTestRun(t, service, "today")
	original := statisticsTestRead(t, service, "today")
	clock.add(2 * time.Hour)
	statisticsTestRun(t, service, "today")
	rows := store.rows()
	if len(rows) != 2 || rows[0].SnapshotJSON != rows[1].SnapshotJSON || !rows[0].SnapshotAt.Equal(rows[1].SnapshotAt) {
		t.Fatal("expired source prevented retry of an already accepted complete capture")
	}
	view := statisticsTestRead(t, service, "today")
	statisticsTestEqualCapture(t, view, original)
	if view.Complete || !view.DisplayComplete || !view.Stale {
		t.Fatalf("old accepted capture lost display or appeared fresh: %+v", view)
	}
	if local.calls.Load() != 2 {
		t.Fatal("expired financial source caused fresh local collection")
	}
}

func TestOperationStatisticsSourceAndNativeIntervalValidation(t *testing.T) {
	now := newStatisticsTestClock().now()
	for _, r := range ranges {
		v := statisticsTestSource(now, r)
		if !validSource(v, r, now) {
			t.Errorf("valid native interval %s rejected", r)
		}
	}
	for _, tc := range []struct {
		name   string
		mutate func(*channelstats.Snapshot)
	}{
		{"wrong_range", func(v *channelstats.Snapshot) { v.Range = "all" }}, {"partial", func(v *channelstats.Snapshot) { v.Complete = false }}, {"stale", func(v *channelstats.Snapshot) { v.Stale = true }}, {"incomplete_charge", func(v *channelstats.Snapshot) { v.Summary.UserChargeComplete = false }}, {"future", func(v *channelstats.Snapshot) { at := now.Add(time.Second); v.UpdatedAt = &at }}, {"expired_boundary", func(v *channelstats.Snapshot) { at := now.Add(-freshFor); v.UpdatedAt = &at }}, {"invalid_hash", func(v *channelstats.Snapshot) { v.ConfigurationKey = "bad" }}, {"negative_charge", func(v *channelstats.Snapshot) { v.Summary.UserChargeAmount = -1 }}, {"nan_charge", func(v *channelstats.Snapshot) { v.Summary.UserChargeAmount = math.NaN() }}, {"negative_station_count", func(v *channelstats.Snapshot) { v.Summary.RelayStationCount = -1 }}, {"end_after_capture", func(v *channelstats.Snapshot) { at := now; v.RangeEnd = &at }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := statisticsTestSource(now, "today")
			tc.mutate(&v)
			if validSource(v, "today", now) {
				t.Fatal("invalid financial source accepted")
			}
		})
	}
	v := statisticsTestSource(now, "24h")
	bad := v.RangeEnd.Add(time.Second)
	if validInterval("24h", "closed_24h", v.RangeStart, &bad) {
		t.Fatal("nonclosed 24h accepted")
	}
	bad = v.RangeStart.Add(time.Hour)
	if validInterval("24h", "closed_24h", &bad, v.RangeEnd) {
		t.Fatal("23h rolling interval accepted")
	}
	if validInterval("all", "calendar", v.RangeStart, v.RangeEnd) {
		t.Fatal("all must not have a start")
	}
	// Native yesterday is a calendar day rather than an assumed 24 hours.
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, date := range []time.Time{time.Date(2026, 3, 9, 12, 0, 0, 0, location), time.Date(2026, 11, 2, 12, 0, 0, 0, location)} {
		v := statisticsTestSource(date, "yesterday")
		if !validSource(v, "yesterday", date) {
			t.Fatalf("DST native day rejected: %s -> %s", v.RangeStart, v.RangeEnd)
		}
	}
}

func TestOperationStatisticsRestoreMergesAndCallerCancellationIsIsolated(t *testing.T) {
	clock := newStatisticsTestClock()
	row := statisticsTestRow(t, clock.now().Add(-48*time.Hour), "today")
	entered, release := make(chan context.Context, 1), make(chan struct{})
	store := &statisticsTestStore{load: func(ctx context.Context, _ string, _ time.Time) (*storage.OperationStatisticsSnapshot, error) {
		entered <- ctx
		select {
		case <-release:
			return &row, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	service := statisticsTestService(t, clock, nil, nil, store)
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := service.Snapshot(ctx, "today"); first <- err }()
	var readCtx context.Context
	select {
	case readCtx = <-entered:
	case <-time.After(time.Second):
		t.Fatal("restore did not start")
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller=%v", err)
	}
	if readCtx.Err() != nil {
		t.Fatal("request cancellation canceled shared restore")
	}
	results := make(chan Snapshot, 8)
	failures := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() { view, err := service.Snapshot(context.Background(), "today"); results <- view; failures <- err }()
	}
	close(release)
	for i := 0; i < 8; i++ {
		select {
		case view := <-results:
			if err := <-failures; err != nil {
				t.Fatal(err)
			}
			if !view.DisplayComplete || view.Complete || !view.Stale || view.UpdatedAt == nil || !view.UpdatedAt.Equal(row.SnapshotAt) {
				t.Fatalf("old DB restore lost original display: %+v", view)
			}
		case <-time.After(time.Second):
			t.Fatal("joined restore did not finish")
		}
	}
	if store.loads.Load() != 1 {
		t.Fatalf("concurrent restore was not merged: loads=%d", store.loads.Load())
	}
	if len(store.rows()) != 0 {
		t.Fatal("read-only restore rewrote historical timestamp")
	}
}

func TestOperationStatisticsOlderDatabaseCannotReplaceNewRAM(t *testing.T) {
	clock := newStatisticsTestClock()
	old := statisticsTestRow(t, clock.now().Add(-time.Hour), "today")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	store := &statisticsTestStore{load: func(ctx context.Context, _ string, _ time.Time) (*storage.OperationStatisticsSnapshot, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return &old, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	local, financial := statisticsTestSources(clock)
	service := statisticsTestService(t, clock, local, financial, store)
	result := make(chan Snapshot, 1)
	go func() { view, _ := service.Snapshot(context.Background(), "today"); result <- view }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("restore did not start")
	}
	statisticsTestRun(t, service, "today")
	newer := statisticsTestRead(t, service, "today")
	close(release)
	select {
	case view := <-result:
		statisticsTestEqualCapture(t, view, newer)
	case <-time.After(time.Second):
		t.Fatal("old restore did not finish")
	}
	statisticsTestEqualCapture(t, statisticsTestRead(t, service, "today"), newer)
}

func TestOperationStatisticsRestoreFailureRetriesWithoutFabricatingHistory(t *testing.T) {
	clock := newStatisticsTestClock()
	row := statisticsTestRow(t, clock.now().Add(-time.Hour), "today")
	store := &statisticsTestStore{}
	store.load = func(context.Context, string, time.Time) (*storage.OperationStatisticsSnapshot, error) {
		if store.loads.Load() == 1 {
			return nil, errors.New("fixture load failure")
		}
		return &row, nil
	}
	service := statisticsTestService(t, clock, nil, nil, store)
	if view := statisticsTestRead(t, service, "today"); view.DisplayComplete || view.UpdatedAt != nil {
		t.Fatalf("failed load fabricated history: %+v", view)
	}
	statisticsTestRead(t, service, "today")
	if store.loads.Load() != 1 {
		t.Fatal("failed restore immediately retried")
	}
	clock.add(retryAfter)
	if view := statisticsTestRead(t, service, "today"); !view.DisplayComplete || !view.UpdatedAt.Equal(row.SnapshotAt) {
		t.Fatalf("transient load could not retry: %+v", view)
	}
}

func TestOperationStatisticsStopCancelsAndWaitsEveryIOPhase(t *testing.T) {
	for _, phase := range []string{"load", "financial", "local", "save"} {
		t.Run(phase, func(t *testing.T) {
			clock := newStatisticsTestClock()
			local, financial := statisticsTestSources(clock)
			store := &statisticsTestStore{}
			entered, canceled, release := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
			block := func(ctx context.Context) { entered <- struct{}{}; <-ctx.Done(); canceled <- struct{}{}; <-release }
			switch phase {
			case "load":
				store.load = func(ctx context.Context, _ string, _ time.Time) (*storage.OperationStatisticsSnapshot, error) {
					block(ctx)
					return nil, ctx.Err()
				}
			case "financial":
				financial.read = func(ctx context.Context, _ string, _ int64) (channelstats.Snapshot, error) {
					block(ctx)
					return channelstats.Snapshot{}, ctx.Err()
				}
			case "local":
				local.read = func(ctx context.Context, _ time.Time, _ time.Time, _ int64) (storage.OperationStatisticsLocal, error) {
					block(ctx)
					return storage.OperationStatisticsLocal{}, ctx.Err()
				}
			case "save":
				store.save = func(ctx context.Context, _ storage.OperationStatisticsSnapshot) error {
					deadline, ok := ctx.Deadline()
					if !ok || time.Until(deadline) > 2*time.Second {
						t.Error("save deadline must be bounded")
					}
					block(ctx)
					return ctx.Err()
				}
			}
			service := statisticsTestService(t, clock, local, financial, store)
			requestDone := make(chan struct{})
			if phase == "load" {
				go func() { defer close(requestDone); _, _ = service.Snapshot(context.Background(), "today") }()
			} else {
				if !service.queue("today") {
					t.Fatal("worker not queued")
				}
				close(requestDone)
			}
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("IO did not start")
			}
			stopped := make(chan struct{})
			go func() { service.StopOperationStatisticsBackgroundWork(); close(stopped) }()
			select {
			case <-canceled:
			case <-time.After(time.Second):
				t.Fatal("Stop did not cancel IO")
			}
			select {
			case <-stopped:
				t.Fatal("Stop returned without waiting for source cleanup")
			default:
			}
			close(release)
			select {
			case <-stopped:
			case <-time.After(time.Second):
				t.Fatal("Stop did not join IO")
			}
			select {
			case <-requestDone:
			case <-time.After(time.Second):
				t.Fatal("request did not finish after Stop")
			}
			if service.queue("7d") {
				t.Fatal("stopped service accepted new work")
			}
			if n, err := service.WarmOperationStatistics(context.Background()); err != nil || n != 0 {
				t.Fatalf("stopped warm=%d,%v", n, err)
			}
		})
	}
}

func TestOperationStatisticsWarmRestoresHistoryWithoutVisitors(t *testing.T) {
	clock := newStatisticsTestClock()
	rows := make(map[string]storage.OperationStatisticsSnapshot)
	for _, rangeName := range ranges {
		rows[rangeName] = statisticsTestRow(t, clock.now().AddDate(0, -2, 0), rangeName)
	}
	var mu sync.Mutex
	loaded := make(map[string]int)
	store := &statisticsTestStore{load: func(_ context.Context, rangeName string, _ time.Time) (*storage.OperationStatisticsSnapshot, error) {
		mu.Lock()
		loaded[rangeName]++
		mu.Unlock()
		row := rows[rangeName]
		return &row, nil
	}}
	service := statisticsTestService(t, clock, nil, nil, store)
	// Prewarm must restore old display history by itself; a GET here would hide
	// missing scheduler restoration by performing the restore on the read path.
	for i := 0; i < len(ranges); i++ {
		if queued, err := service.WarmOperationStatistics(context.Background()); err != nil || queued != 0 {
			t.Fatalf("restore-only warm = %d, %v", queued, err)
		}
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	for _, rangeName := range ranges {
		entry := service.entries[rangeName]
		if entry == nil || entry.capture.View.UpdatedAt == nil || !entry.capture.View.UpdatedAt.Equal(rows[rangeName].SnapshotAt) || !entry.invalidated {
			t.Errorf("unvisited %s did not restore its original history: %+v", rangeName, entry)
		}
		if loaded[rangeName] != 1 {
			t.Errorf("warm history load %s = %d, want one", rangeName, loaded[rangeName])
		}
	}
	if len(store.rows()) != 0 {
		t.Fatal("history prewarming rewrote its stored timestamps")
	}
}

func TestOperationStatisticsRestoredSameProjectionDoesNotRenewTime(t *testing.T) {
	clock := newStatisticsTestClock()
	local, financial := statisticsTestSources(clock)
	originalSource := statisticsTestSource(clock.now(), "today")
	financial.read = func(context.Context, string, int64) (channelstats.Snapshot, error) { return originalSource, nil }
	row := statisticsTestRow(t, clock.now().Add(-5*time.Second), "today")
	// Match the envelope's original complete source, not its local projection
	// completion. Confirming the restored facts may clear staleness, not save it.
	capture := build(originalSource, statisticsTestFacts(), row.SnapshotAt)
	body, err := json.Marshal(capture)
	if err != nil {
		t.Fatal(err)
	}
	row.SnapshotJSON = string(body)
	store := &statisticsTestStore{load: func(context.Context, string, time.Time) (*storage.OperationStatisticsSnapshot, error) {
		return &row, nil
	}}
	service := statisticsTestService(t, clock, local, financial, store)
	statisticsTestRead(t, service, "today")
	statisticsTestIdle(t, service)
	view := statisticsTestRead(t, service, "today")
	if !view.Complete || view.Stale || !view.DisplayComplete || !view.UpdatedAt.Equal(row.SnapshotAt) || !view.SourceUpdatedAt.Equal(*originalSource.UpdatedAt) || len(store.rows()) != 0 {
		t.Fatalf("confirming stored facts renewed time or failed freshness: %+v saves=%d", view, len(store.rows()))
	}
}

func TestOperationStatisticsPersistenceFailureKeepsNewCompleteRAM(t *testing.T) {
	clock := newStatisticsTestClock()
	local, financial := statisticsTestSources(clock)
	store := &statisticsTestStore{save: func(context.Context, storage.OperationStatisticsSnapshot) error {
		return errors.New("fixture persistence failure")
	}}
	service := statisticsTestService(t, clock, local, financial, store)
	statisticsTestRun(t, service, "today")
	view := statisticsTestRead(t, service, "today")
	if !view.Complete || !view.DisplayComplete || view.Ledger.NetAmount != -35 || !view.UpdatedAt.Equal(clock.now()) {
		t.Fatalf("save failure cleared complete in-memory display: %+v", view)
	}
	if len(store.rows()) != 1 {
		t.Fatal("complete persistence was not attempted exactly once")
	}
}

func TestOperationStatisticsCallerCancellationDoesNotCancelQueuedWork(t *testing.T) {
	clock := newStatisticsTestClock()
	local, financial := statisticsTestSources(clock)
	entered, release := make(chan context.Context, 1), make(chan struct{})
	financial.read = func(ctx context.Context, rangeName string, n int64) (channelstats.Snapshot, error) {
		if n == 1 {
			entered <- ctx
			select {
			case <-release:
			case <-ctx.Done():
				return channelstats.Snapshot{}, ctx.Err()
			}
		}
		return statisticsTestSource(clock.now(), rangeName), nil
	}
	service := statisticsTestService(t, clock, local, financial, nil)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := service.Snapshot(ctx, "today"); err != nil {
		t.Fatal(err)
	}
	var workerCtx context.Context
	select {
	case workerCtx = <-entered:
	case <-time.After(time.Second):
		t.Fatal("background read did not start")
	}
	cancel()
	if workerCtx.Err() != nil {
		t.Fatal("request cancellation reached service-owned work")
	}
	close(release)
	statisticsTestIdle(t, service)
	if view := statisticsTestRead(t, service, "today"); !view.Complete || !view.DisplayComplete {
		t.Fatalf("shared work did not finish after request cancellation: %+v", view)
	}
}

func TestOperationStatisticsWarmFairnessAndTwoWorkerLimit(t *testing.T) {
	clock := newStatisticsTestClock()
	local, financial := statisticsTestSources(clock)
	var active, peak atomic.Int64
	started := make(chan string, 32)
	release := make(chan struct{})
	var blocking atomic.Bool
	blocking.Store(true)
	financial.read = func(ctx context.Context, r string, _ int64) (channelstats.Snapshot, error) {
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old; old = peak.Load() {
			if peak.CompareAndSwap(old, n) {
				break
			}
		}
		started <- r
		if blocking.Load() {
			select {
			case <-release:
			case <-ctx.Done():
				return channelstats.Snapshot{}, ctx.Err()
			}
		}
		return statisticsTestSource(clock.now(), r), nil
	}
	service := statisticsTestService(t, clock, local, financial, nil)
	if n, err := service.WarmOperationStatistics(context.Background()); err != nil || n != 2 {
		t.Fatalf("first prewarm=%d,%v", n, err)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("warm did not start pair")
		}
	}
	for i := 0; i < 8; i++ {
		if n, err := service.WarmOperationStatistics(context.Background()); err != nil || n != 0 {
			t.Fatalf("busy warm exceeded cap: %d,%v", n, err)
		}
	}
	if peak.Load() != 2 {
		t.Fatalf("concurrent source reads=%d", peak.Load())
	}
	blocking.Store(false)
	close(release)
	statisticsTestIdle(t, service)
	seen := map[string]bool{}
	for i := 0; i < 6; i++ {
		service.Invalidate()
		if _, err := service.WarmOperationStatistics(context.Background()); err != nil {
			t.Fatal(err)
		}
		statisticsTestIdle(t, service)
	}
	for len(started) > 0 {
		seen[<-started] = true
	}
	if len(seen) != 6 || peak.Load() > 2 {
		t.Fatalf("unfair/unbounded prewarm: ranges=%v peak=%d", seen, peak.Load())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n, err := service.WarmOperationStatistics(ctx); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled warm=%d,%v", n, err)
	}
}
