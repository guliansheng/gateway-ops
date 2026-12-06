package operationstats

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/channelstats"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

// Only the shared, already-validated financial display and in-process local/store
// fixtures are used. These regressions never access a database or an upstream.
func bootstrapHistorySource(now time.Time, rangeName string) channelstats.Snapshot {
	source := statisticsTestSource(now.Add(-2*time.Hour), rangeName)
	source.Complete, source.DisplayComplete, source.Stale = false, true, true
	return source
}

func bootstrapHistoryService(t *testing.T, clock *statisticsTestClock, source channelstats.Snapshot, store *statisticsTestStore) (*Service, *statisticsTestLocal, *statisticsTestFinancial) {
	t.Helper()
	local, financial := statisticsTestSources(clock)
	financial.read = func(context.Context, string, int64) (channelstats.Snapshot, error) { return source, nil }
	return statisticsTestService(t, clock, local, financial, store), local, financial
}

func bootstrapRequireHistory(t *testing.T, got Snapshot, source channelstats.Snapshot, localAt time.Time) {
	t.Helper()
	if got.Complete || !got.DisplayComplete || !got.Stale || got.Refreshing || got.UpdatedAt == nil || !got.UpdatedAt.Equal(localAt) || got.SourceUpdatedAt == nil || !got.SourceUpdatedAt.Equal(*source.UpdatedAt) || !sameTime(got.RangeStart, source.RangeStart) || !sameTime(got.RangeEnd, source.RangeEnd) || got.IntervalKind != source.IntervalKind {
		t.Fatalf("history must retain its original source/window and actual local completion: got=%+v source=%+v localAt=%s", got, source, localAt)
	}
}

func TestOperationStatisticsHistoryBootstrapSixRangesAndNativeTimes(t *testing.T) {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	for _, rangeName := range ranges {
		t.Run(rangeName, func(t *testing.T) {
			clock := newStatisticsTestClock()
			source := bootstrapHistorySource(clock.now().In(location), rangeName)
			if validSource(source, rangeName, clock.now()) {
				t.Fatal("historical source must remain ineligible for strict current completion")
			}
			store := &statisticsTestStore{}
			service, local, financial := bootstrapHistoryService(t, clock, source, store)
			var windows [][2]time.Time
			local.read = func(_ context.Context, since, until time.Time, _ int64) (storage.OperationStatisticsLocal, error) {
				windows = append(windows, [2]time.Time{since, until})
				return statisticsTestFacts(), nil
			}
			statisticsTestRun(t, service, rangeName)
			view := statisticsTestRead(t, service, rangeName)
			bootstrapRequireHistory(t, view, source, clock.now())
			if view.Ledger.IncomeAmount != 50 || view.Ledger.ExpenseAmount != 85 || view.Ledger.NetAmount != -35 || view.Ledger.RelayRevenueAmount != 30 || len(view.Breakdown) != 4 || view.LocalPool != statisticsTestFacts().LocalPool {
				t.Fatalf("history did not preserve the full combined projection: %+v", view)
			}
			if len(windows) != 2 || financial.calls.Load() != 2 || len(store.rows()) != 1 {
				t.Fatalf("history needs double source/local validation and one durable write: windows=%d sourceReads=%d saves=%d", len(windows), financial.calls.Load(), len(store.rows()))
			}
			since := time.Time{}
			if source.RangeStart != nil {
				since = *source.RangeStart
			}
			for _, window := range windows {
				if !window[0].Equal(since) || !window[1].Equal(*source.RangeEnd) {
					t.Fatalf("local facts used a current rather than captured interval: %v", window)
				}
			}
			row := store.rows()[0]
			capture, ok := decode(&row, rangeName, clock.now())
			if !ok || !capture.SourceHistorical {
				t.Fatal("saved historical projection lost its validated provenance")
			}
			bootstrapRequireHistory(t, capture.View, source, clock.now())
		})
	}
}

func TestOperationStatisticsHistoryBootstrapRejectsUntrustedSource(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*channelstats.Snapshot)
		err    error
	}{
		{name: "read_error", err: errors.New("fixture financial history failed")},
		{name: "not_displayable", mutate: func(s *channelstats.Snapshot) { s.DisplayComplete = false }},
		{name: "partial_charge", mutate: func(s *channelstats.Snapshot) { s.Summary.UserChargeComplete = false }},
		{name: "wrong_range", mutate: func(s *channelstats.Snapshot) { s.Range = "all" }},
		{name: "source_time_missing", mutate: func(s *channelstats.Snapshot) { s.UpdatedAt = nil }},
		{name: "source_hash", mutate: func(s *channelstats.Snapshot) { s.ConfigurationKey = "bad" }},
		{name: "missing_bound", mutate: func(s *channelstats.Snapshot) { s.RangeStart = nil }},
		{name: "negative_amount", mutate: func(s *channelstats.Snapshot) { s.Summary.UserChargeAmount = -1 }},
		{name: "nan_amount", mutate: func(s *channelstats.Snapshot) { s.Summary.UserChargeAmount = math.NaN() }},
		{name: "infinite_amount", mutate: func(s *channelstats.Snapshot) { s.Summary.UserChargeAmount = math.Inf(1) }},
		{name: "negative_count", mutate: func(s *channelstats.Snapshot) { s.Summary.RelayStationCount = -1 }},
		{name: "future_source_time", mutate: func(s *channelstats.Snapshot) { at := s.UpdatedAt.Add(24 * time.Hour); s.UpdatedAt = &at }},
		{name: "bound_after_source_time", mutate: func(s *channelstats.Snapshot) { at := s.UpdatedAt.Add(time.Second); s.RangeEnd = &at }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newStatisticsTestClock()
			source := bootstrapHistorySource(clock.now(), "today")
			if tc.mutate != nil {
				tc.mutate(&source)
			}
			store := &statisticsTestStore{}
			service, local, financial := bootstrapHistoryService(t, clock, source, store)
			financial.read = func(context.Context, string, int64) (channelstats.Snapshot, error) { return source, tc.err }
			statisticsTestRun(t, service, "today")
			service.StopOperationStatisticsBackgroundWork()
			view := statisticsTestRead(t, service, "today")
			if view.DisplayComplete || view.UpdatedAt != nil || local.calls.Load() != 0 || len(store.rows()) != 0 {
				t.Fatalf("untrusted source seeded historical cost: view=%+v localReads=%d saves=%d", view, local.calls.Load(), len(store.rows()))
			}
		})
	}
}

func TestOperationStatisticsHistoryBootstrapExplicitZeroAndRecentHistory(t *testing.T) {
	for _, age := range []time.Duration{2 * time.Hour, 5 * time.Second} {
		t.Run(age.String(), func(t *testing.T) {
			clock := newStatisticsTestClock()
			source := statisticsTestSource(clock.now().Add(-age), "today")
			source.Complete, source.DisplayComplete, source.Stale = false, true, true
			source.Summary.UserChargeAmount, source.Summary.RelayStationCount = 0, 0
			store := &statisticsTestStore{}
			service, local, _ := bootstrapHistoryService(t, clock, source, store)
			local.read = func(context.Context, time.Time, time.Time, int64) (storage.OperationStatisticsLocal, error) {
				return storage.OperationStatisticsLocal{Revision: strings.Repeat("a", 64), Breakdown: []storage.LedgerCategorySummary{}}, nil
			}
			statisticsTestRun(t, service, "today")
			view := statisticsTestRead(t, service, "today")
			bootstrapRequireHistory(t, view, source, clock.now())
			if view.Ledger != (storage.LedgerSummary{}) || view.LocalPool != (storage.LocalAccountSummary{}) || len(view.Breakdown) != 0 || len(store.rows()) != 1 {
				t.Fatalf("explicit captured zeros were lost: %+v", view)
			}
		})
	}
}

func TestOperationStatisticsHistoryBootstrapNeverOverwritesExistingCost(t *testing.T) {
	clock := newStatisticsTestClock()
	local, financial := statisticsTestSources(clock)
	store := &statisticsTestStore{}
	service := statisticsTestService(t, clock, local, financial, store)
	statisticsTestRun(t, service, "today")
	original := statisticsTestRead(t, service, "today")
	clock.add(2 * time.Hour)
	source := bootstrapHistorySource(clock.now(), "today")
	source.Summary.UserChargeAmount = 999
	financial.read = func(context.Context, string, int64) (channelstats.Snapshot, error) { return source, nil }
	service.Invalidate()
	statisticsTestRun(t, service, "today")
	view := statisticsTestRead(t, service, "today")
	statisticsTestEqualCapture(t, view, original)
	if view.Complete || !view.Stale || !view.DisplayComplete || len(store.rows()) != 1 || local.calls.Load() != 2 {
		t.Fatalf("history replaced accepted cost or recollected its local facts: view=%+v saves=%d localReads=%d", view, len(store.rows()), local.calls.Load())
	}
}

func TestOperationStatisticsHistoryBootstrapRepeatKeepsTimeAndFreshCaptureReplaces(t *testing.T) {
	clock := newStatisticsTestClock()
	source := bootstrapHistorySource(clock.now(), "today")
	store := &statisticsTestStore{}
	service, local, financial := bootstrapHistoryService(t, clock, source, store)
	statisticsTestRun(t, service, "today")
	original := statisticsTestRead(t, service, "today")
	bootstrapRequireHistory(t, original, source, clock.now())
	clock.add(retryAfter + time.Second)
	service.Invalidate()
	statisticsTestRun(t, service, "today")
	statisticsTestEqualCapture(t, statisticsTestRead(t, service, "today"), original)
	if len(store.rows()) != 1 || local.calls.Load() != 2 {
		t.Fatal("reading/invalidation renewed the historical cost time, amount or persistence")
	}
	clock.add(time.Second)
	fresh := statisticsTestSource(clock.now(), "today")
	fresh.Summary.UserChargeAmount = 40
	financial.read = func(context.Context, string, int64) (channelstats.Snapshot, error) { return fresh, nil }
	service.Invalidate()
	statisticsTestRun(t, service, "today")
	view := statisticsTestRead(t, service, "today")
	if !view.Complete || !view.DisplayComplete || view.Stale || !view.UpdatedAt.After(*original.UpdatedAt) || !view.SourceUpdatedAt.Equal(*fresh.UpdatedAt) || view.Ledger.IncomeAmount != 60 || view.Ledger.NetAmount != -25 || view.Ledger.RelayRevenueAmount != 40 || len(store.rows()) != 2 {
		t.Fatalf("fresh capture failed to replace historical display atomically: %+v saves=%d", view, len(store.rows()))
	}
	row := store.rows()[1]
	capture, ok := decode(&row, "today", clock.now())
	if !ok || capture.SourceHistorical {
		t.Fatal("fresh capture retained historical provenance")
	}
}

func TestOperationStatisticsHistoryBootstrapSameKeyConfirmationKeepsProvenance(t *testing.T) {
	clock := newStatisticsTestClock()
	source := statisticsTestSource(clock.now().Add(-5*time.Second), "today")
	source.Complete, source.DisplayComplete, source.Stale = false, true, true
	store := &statisticsTestStore{}
	service, _, financial := bootstrapHistoryService(t, clock, source, store)
	statisticsTestRun(t, service, "today")
	original := statisticsTestRead(t, service, "today")
	bootstrapRequireHistory(t, original, source, clock.now())

	clock.add(time.Second)
	confirmed := source
	confirmed.Complete, confirmed.Stale = true, false
	if !validSource(confirmed, "today", clock.now()) {
		t.Fatal("same-key confirmation must be strictly current for this regression")
	}
	financial.read = func(context.Context, string, int64) (channelstats.Snapshot, error) { return confirmed, nil }
	service.Invalidate()
	statisticsTestRun(t, service, "today")
	view := statisticsTestRead(t, service, "today")
	bootstrapRequireHistory(t, view, source, *original.UpdatedAt)
	statisticsTestEqualCapture(t, view, original)
	service.mu.Lock()
	ramHistorical := service.entries["today"].capture.SourceHistorical
	service.mu.Unlock()
	if !ramHistorical || len(store.rows()) != 1 {
		t.Fatal("same-key confirmation changed provenance or renewed the durable capture")
	}
	row := store.rows()[0]
	persisted, ok := decode(&row, "today", clock.now())
	if !ok || !persisted.SourceHistorical {
		t.Fatal("RAM and durable historical provenance disagree")
	}
	bootstrapRequireHistory(t, persisted.View, source, *original.UpdatedAt)

	clock.add(time.Second)
	fresh := statisticsTestSource(clock.now(), "today")
	financial.read = func(context.Context, string, int64) (channelstats.Snapshot, error) { return fresh, nil }
	service.Invalidate()
	statisticsTestRun(t, service, "today")
	view = statisticsTestRead(t, service, "today")
	if !view.Complete || !view.DisplayComplete || view.Stale || !view.UpdatedAt.After(*original.UpdatedAt) || !view.SourceUpdatedAt.After(*source.UpdatedAt) || view.ConfigurationKey == original.ConfigurationKey || len(store.rows()) != 2 {
		t.Fatalf("new source capture did not replace the historical receipt: %+v saves=%d", view, len(store.rows()))
	}
	row = store.rows()[1]
	if capture, ok := decode(&row, "today", clock.now()); !ok || capture.SourceHistorical {
		t.Fatal("new-source completion was not persisted with current provenance")
	}
}

func TestOperationStatisticsHistoryBootstrapConcurrentRestoreWins(t *testing.T) {
	clock := newStatisticsTestClock()
	source := bootstrapHistorySource(clock.now(), "all")
	store := &statisticsTestStore{}
	service, local, financial := bootstrapHistoryService(t, clock, source, store)
	facts := statisticsTestFacts()
	facts.Revision = strings.Repeat("d", 64)
	facts.Ledger.IncomeAmount += 100
	facts.Ledger.NetAmount += 100
	facts.Breakdown[0].Amount += 100
	restored := build(statisticsTestSource(clock.now().Add(-20*time.Minute), "all"), facts, clock.now().Add(-15*time.Minute))
	if !validCapture(restored, "all", clock.now()) {
		t.Fatal("concurrent restore fixture must be a valid accepted cost capture")
	}
	local.read = func(_ context.Context, _, _ time.Time, n int64) (storage.OperationStatisticsLocal, error) {
		if n == 2 {
			// Simulate the restore finishing after bootstrap's initial cold check,
			// but before the historical projection acquires its publication lock.
			service.mu.Lock()
			service.entries["all"] = &entry{capture: restored, invalidated: true}
			service.mu.Unlock()
		}
		return statisticsTestFacts(), nil
	}
	statisticsTestRun(t, service, "all")
	view := statisticsTestRead(t, service, "all")
	statisticsTestEqualCapture(t, view, restored.View)
	if view.Complete || !view.DisplayComplete || !view.Stale || len(store.rows()) != 0 || local.calls.Load() != 2 || financial.calls.Load() != 2 {
		t.Fatalf("historical synthesis overwrote the concurrent restore: %+v saves=%d", view, len(store.rows()))
	}
}

func TestOperationStatisticsHistoryBootstrapRejectsSourceAndLocalRaces(t *testing.T) {
	for _, race := range []string{"source_key", "source_time", "source_amount", "local_revision", "invalidation", "local_error"} {
		t.Run(race, func(t *testing.T) {
			clock := newStatisticsTestClock()
			source := bootstrapHistorySource(clock.now(), "7d")
			store := &statisticsTestStore{}
			service, local, financial := bootstrapHistoryService(t, clock, source, store)
			financial.read = func(_ context.Context, _ string, n int64) (channelstats.Snapshot, error) {
				view := source
				if n == 2 {
					switch race {
					case "source_key":
						view.ConfigurationKey = strings.Repeat("c", 64)
					case "source_time":
						at := source.UpdatedAt.Add(time.Second)
						view.UpdatedAt = &at
					case "source_amount":
						view.Summary.UserChargeAmount++
					}
				}
				return view, nil
			}
			local.read = func(_ context.Context, _, _ time.Time, n int64) (storage.OperationStatisticsLocal, error) {
				facts := statisticsTestFacts()
				if n == 2 && race == "local_revision" {
					facts.Revision = strings.Repeat("d", 64)
				}
				if n == 1 && race == "invalidation" {
					service.Invalidate()
				}
				if race == "local_error" {
					return storage.OperationStatisticsLocal{}, errors.New("fixture local history failed")
				}
				return facts, nil
			}
			statisticsTestRun(t, service, "7d")
			service.StopOperationStatisticsBackgroundWork()
			view := statisticsTestRead(t, service, "7d")
			if view.DisplayComplete || view.UpdatedAt != nil || len(store.rows()) != 0 {
				t.Fatalf("racing historical inputs published: %+v saves=%d", view, len(store.rows()))
			}
		})
	}
}

func TestOperationStatisticsHistoryBootstrapStopAbortsPublication(t *testing.T) {
	clock := newStatisticsTestClock()
	source := bootstrapHistorySource(clock.now(), "all")
	store := &statisticsTestStore{}
	service, local, _ := bootstrapHistoryService(t, clock, source, store)
	entered := make(chan struct{})
	local.read = func(ctx context.Context, _, _ time.Time, _ int64) (storage.OperationStatisticsLocal, error) {
		close(entered)
		<-ctx.Done()
		return storage.OperationStatisticsLocal{}, ctx.Err()
	}
	if !service.queue("all") {
		t.Fatal("historical bootstrap did not start")
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("historical bootstrap did not reach local facts")
	}
	service.StopOperationStatisticsBackgroundWork()
	view := statisticsTestRead(t, service, "all")
	if view.DisplayComplete || view.UpdatedAt != nil || view.Refreshing || len(store.rows()) != 0 {
		t.Fatalf("stopped historical bootstrap published a display: %+v", view)
	}
}

func TestOperationStatisticsHistoryBootstrapRestoreAndStrictProvenance(t *testing.T) {
	clock := newStatisticsTestClock()
	source := bootstrapHistorySource(clock.now(), "30d")
	store := &statisticsTestStore{}
	service, _, _ := bootstrapHistoryService(t, clock, source, store)
	statisticsTestRun(t, service, "30d")
	original := statisticsTestRead(t, service, "30d")
	rows := store.rows()
	if len(rows) != 1 {
		t.Fatalf("history must be durable before restore, saves=%d", len(rows))
	}
	row := rows[0]
	clock.add(48 * time.Hour)
	restoredStore := &statisticsTestStore{load: func(context.Context, string, time.Time) (*storage.OperationStatisticsSnapshot, error) {
		return &row, nil
	}}
	restored := statisticsTestService(t, clock, nil, nil, restoredStore)
	view := statisticsTestRead(t, restored, "30d")
	bootstrapRequireHistory(t, view, source, *original.UpdatedAt)
	statisticsTestEqualCapture(t, view, original)
	if len(restoredStore.rows()) != 0 {
		t.Fatal("restoring historical display rewrote its original time")
	}
	mutate := func(t *testing.T, original storage.OperationStatisticsSnapshot, fn func(map[string]any)) storage.OperationStatisticsSnapshot {
		t.Helper()
		var envelope map[string]any
		if err := json.Unmarshal([]byte(original.SnapshotJSON), &envelope); err != nil {
			t.Fatal(err)
		}
		fn(envelope)
		body, err := json.Marshal(envelope)
		if err != nil {
			t.Fatal(err)
		}
		original.SnapshotJSON = string(body)
		return original
	}
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
	}{
		{"history_flag_false", func(e map[string]any) { e["source_historical"] = false }},
		{"history_flag_missing", func(e map[string]any) { delete(e, "source_historical") }},
		{"history_claims_current", func(e map[string]any) { e["view"].(map[string]any)["complete"] = true }},
		{"history_claims_fresh", func(e map[string]any) { e["view"].(map[string]any)["stale"] = false }},
		{"missing_complete_flag", func(e map[string]any) { delete(e["view"].(map[string]any), "complete") }},
		{"null_complete_flag", func(e map[string]any) { e["view"].(map[string]any)["complete"] = nil }},
		{"null_history_flag", func(e map[string]any) { e["source_historical"] = nil }},
		{"not_displayable", func(e map[string]any) { e["view"].(map[string]any)["display_complete"] = false }},
		{"missing_zero_count", func(e map[string]any) {
			delete(e["view"].(map[string]any)["local_pool"].(map[string]any), "total_count")
		}},
		{"missing_ledger_amount", func(e map[string]any) { delete(e["view"].(map[string]any)["ledger"].(map[string]any), "income_amount") }},
		{"null_ledger_amount", func(e map[string]any) { e["view"].(map[string]any)["ledger"].(map[string]any)["income_amount"] = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := mutate(t, row, tc.change)
			if _, ok := decode(&bad, "30d", clock.now()); ok {
				t.Fatal("tampered or incomplete historical provenance was restored")
			}
		})
	}
	// The strict current format must still reject historical public flags when
	// its provenance says it came from a newly completed financial source.
	current := statisticsTestRow(t, clock.now(), "today")
	for _, field := range []string{"complete", "stale", "source_historical"} {
		bad := mutate(t, current, func(e map[string]any) {
			e["source_historical"] = false
			if field == "source_historical" {
				e[field] = true
				return
			}
			e["view"].(map[string]any)[field] = field == "stale"
		})
		if _, ok := decode(&bad, "today", clock.now()); ok {
			t.Fatalf("current capture accepted historical %s flag", field)
		}
	}
}
