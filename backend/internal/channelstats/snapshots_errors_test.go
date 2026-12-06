package channelstats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

type statisticsErrorLogCapture struct {
	state   *statisticsState
	mu      sync.Mutex
	records []slog.Record
	locked  bool
}

func (h *statisticsErrorLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (h *statisticsErrorLogCapture) Handle(_ context.Context, record slog.Record) error {
	locked := false
	if h.state != nil {
		if h.state.mu.TryLock() {
			h.state.mu.Unlock()
		} else {
			locked = true
		}
	}
	h.mu.Lock()
	h.locked = h.locked || locked
	h.records = append(h.records, record.Clone())
	h.mu.Unlock()
	return nil
}
func (h *statisticsErrorLogCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *statisticsErrorLogCapture) WithGroup(string) slog.Handler      { return h }

func statisticsSafeLogFields(t *testing.T, capture *statisticsErrorLogCapture) (slog.Record, map[string]any) {
	t.Helper()
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if capture.locked {
		t.Fatal("refresh failure logger executed while snapshots mutex was locked")
	}
	if len(capture.records) != 1 {
		t.Fatalf("expected one bounded failure log, got %d", len(capture.records))
	}
	record := capture.records[0]
	allowed := map[string]bool{"range": true, "category": true, "stage": true, "station_id": true, "account_id": true,
		"request_kind": true, "http_status": true, "task_count": true, "started_task_count": true, "completed_task_count": true,
		"successful_task_count": true, "elapsed_ms": true, "task_elapsed_ms": true, "retry_after_ms": true, "field": true}
	fields := map[string]any{}
	record.Attrs(func(attr slog.Attr) bool {
		if !allowed[attr.Key] {
			t.Errorf("unbounded log attribute %q", attr.Key)
		}
		fields[attr.Key] = attr.Value.Any()
		return true
	})
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"fixture-secret", "fixture-private-key", "https://", "INSERT INTO", "SQL", "body-secret"} {
		if strings.Contains(string(body), secret) || strings.Contains(record.Message, secret) {
			t.Fatalf("failure log includes forbidden fixture text %q", secret)
		}
	}
	return record, fields
}

func TestStatisticsErrorIssueMapping(t *testing.T) {
	for _, tc := range []struct {
		category relay.ChannelStatisticsErrorCategory
		want     string
	}{
		{relay.ChannelStatisticsTimeout, "timeout"}, {relay.ChannelStatisticsCanceled, "timeout"},
		{relay.ChannelStatisticsRateLimited, "rate_limited"}, {relay.ChannelStatisticsUpstreamError, "upstream_error"},
		{relay.ChannelStatisticsMissingAmount, "missing_amount"}, {relay.ChannelStatisticsInvalidAmount, "invalid_amount"},
		{relay.ChannelStatisticsInvalidResponse, "invalid_response"}, {relay.ChannelStatisticsLocalStorage, "local_storage"},
		{relay.ChannelStatisticsInvalidInput, "invalid_input"}, {relay.ChannelStatisticsConfigurationChanged, "configuration_changed"},
	} {
		t.Run(string(tc.category), func(t *testing.T) {
			err := relay.NewChannelStatisticsError(relay.ChannelStatisticsErrorDetails{Category: tc.category, Stage: relay.ChannelStatisticsStageRequest}, errors.New("fixture-secret"))
			if got := statisticsIssue(fmt.Errorf("fixture-private-key: %w", err)); got != tc.want {
				t.Fatalf("statisticsIssue=%s, want=%s", got, tc.want)
			}
		})
	}
	if statisticsIssue(context.Canceled) != "timeout" || statisticsIssue(context.DeadlineExceeded) != "timeout" || statisticsIssue(errors.New("fixture-secret")) != "upstream_error" {
		t.Fatal("legacy context/fallback issue mapping changed")
	}
}

func TestStatisticsErrorRefreshLogAndFailurePreserveOldSnapshot(t *testing.T) {
	for _, category := range []relay.ChannelStatisticsErrorCategory{relay.ChannelStatisticsRateLimited, relay.ChannelStatisticsMissingAmount, relay.ChannelStatisticsInvalidAmount, relay.ChannelStatisticsInvalidResponse, relay.ChannelStatisticsLocalStorage} {
		t.Run(string(category), func(t *testing.T) {
			f := newStatisticsFixture()
			store := &memoryStatisticsStore{}
			svc, old := seedStatistics(t, f, store, "today")
			capture := &statisticsErrorLogCapture{state: svc.snapshots}
			svc.log = slog.New(capture)
			account := int64(8)
			failure := relay.NewChannelStatisticsError(relay.ChannelStatisticsErrorDetails{Category: category,
				Stage: relay.ChannelStatisticsStageRequest, StationID: 3, AccountID: &account, RequestKind: relay.ChannelStatisticsRequestAccount,
				HTTPStatus: 429, TaskCount: 104, StartedTaskCount: 6, CompletedTaskCount: 6, SuccessfulTaskCount: 2,
				Elapsed: 120 * time.Millisecond, RetryAfter: 7 * time.Second, Field: relay.ChannelStatisticsFieldActualCost,
			}, errors.New("fixture-secret https://fixture-private-key:fixture-secret@upstream.test SQL INSERT INTO body-secret"))
			f.mu.Lock()
			f.collectErr = failure
			f.usage.TotalUserCharge = 888
			f.consumption[1], f.recharge[1] = 444, 999
			f.mu.Unlock()
			f.advance(61 * time.Second)
			readStatistics(t, svc, "today")
			awaitStatisticsIdle(t, svc)
			// Idle is published before the lock-free logger; joining background
			// work ensures the record is complete without racing that handoff.
			svc.snapshots.wg.Wait()
			view := readStatistics(t, svc, "today")
			if !view.Complete || !view.DisplayComplete || !view.Stale || view.Refreshing || view.CollectionIssue != string(category) ||
				view.UpdatedAt == nil || !view.UpdatedAt.Equal(*old.UpdatedAt) || !reflect.DeepEqual(view.Summary, old.Summary) || !reflect.DeepEqual(view.Metrics, old.Metrics) {
				t.Fatalf("failed collection changed old values/time: %+v", view)
			}
			store.mu.Lock()
			saves := store.saves
			store.mu.Unlock()
			if saves != 1 {
				t.Fatalf("failed collection persisted a new snapshot: saves=%d", saves)
			}
			record, fields := statisticsSafeLogFields(t, capture)
			if record.Message != "channel statistics refresh failed" || fields["category"] != string(category) || fields["stage"] != "request" ||
				fields["station_id"] != uint64(3) || fields["account_id"] != int64(8) || fields["request_kind"] != "account" || fields["http_status"] != int64(429) ||
				fields["task_count"] != int64(104) || fields["started_task_count"] != int64(6) || fields["completed_task_count"] != int64(6) ||
				fields["successful_task_count"] != int64(2) || fields["task_elapsed_ms"] != int64(120) || fields["retry_after_ms"] != int64(7000) {
				t.Fatalf("missing diagnostic fields: %+v", fields)
			}
		})
	}
}

func TestStatisticsErrorInvalidLocalAmountKeepsOldSnapshot(t *testing.T) {
	f := newStatisticsFixture()
	svc, old := seedStatistics(t, f, &memoryStatisticsStore{}, "today")
	capture := &statisticsErrorLogCapture{state: svc.snapshots}
	svc.log = slog.New(capture)
	f.mu.Lock()
	f.consumption[1] = math.NaN()
	f.mu.Unlock()
	f.advance(61 * time.Second)
	readStatistics(t, svc, "today")
	awaitStatisticsIdle(t, svc)
	svc.snapshots.wg.Wait()
	view := readStatistics(t, svc, "today")
	if view.CollectionIssue != "invalid_amount" || !view.UpdatedAt.Equal(*old.UpdatedAt) || !reflect.DeepEqual(view.Summary, old.Summary) {
		t.Fatal("invalid local amount replaced the old snapshot")
	}
	_, fields := statisticsSafeLogFields(t, capture)
	if fields["category"] != "invalid_amount" || fields["stage"] != "validate" || fields["field"] != "consumption_amount" {
		t.Fatalf("invalid local amount did not retain its safe field: %+v", fields)
	}
}

type statisticsErrorSaveStore struct {
	memoryStatisticsStore
	err error
}

func (s *statisticsErrorSaveStore) Save(context.Context, storage.ChannelStatisticsSnapshot) error {
	return s.err
}

func TestStatisticsErrorPersistenceLogIsLocalStorage(t *testing.T) {
	f := newStatisticsFixture()
	store := &statisticsErrorSaveStore{err: errors.New("SQL INSERT INTO snapshots fixture-secret https://fixture-private-key")}
	svc := f.service(store)
	defer svc.StopStatisticsBackgroundWork()
	capture := &statisticsErrorLogCapture{state: svc.snapshots}
	svc.log = slog.New(capture)
	readStatistics(t, svc, "today")
	awaitStatisticsIdle(t, svc)
	svc.snapshots.wg.Wait()
	view := readStatistics(t, svc, "today")
	if !view.Complete || view.UpdatedAt == nil || view.Summary.UserChargeAmount != 17 {
		t.Fatal("safe logging changed successful memory publication on persistence failure")
	}
	record, fields := statisticsSafeLogFields(t, capture)
	if record.Message != "channel statistics persistence failed" || fields["category"] != "local_storage" || fields["stage"] != "snapshot_save" {
		t.Fatalf("incorrect persistence diagnostics: %+v", fields)
	}
}
