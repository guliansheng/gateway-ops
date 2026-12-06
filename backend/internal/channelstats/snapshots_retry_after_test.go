package channelstats

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/relay"
)

func TestStatisticsRefreshRetryAfterRespectsBoundedCooldown(t *testing.T) {
	for _, tc := range []struct {
		name       string
		retryAfter time.Duration
		want       time.Duration
		untyped    bool
	}{
		{"untyped_failure_keeps_default", time.Minute, statisticsRetryAfter, true},
		{"negative_keeps_default", -time.Second, statisticsRetryAfter, false},
		{"zero_keeps_default", 0, statisticsRetryAfter, false},
		{"short_keeps_default", time.Second, statisticsRetryAfter, false},
		{"minimum", statisticsRetryAfter, statisticsRetryAfter, false},
		{"observed_17_seconds", 17 * time.Second, 17 * time.Second, false},
		{"observed_40_seconds", 40 * time.Second, 40 * time.Second, false},
		{"five_minute_limit", 5 * time.Minute, 5 * time.Minute, false},
		{"untrusted_large_value_is_clamped", 24 * time.Hour, 5 * time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStatisticsFixture()
			store := &memoryStatisticsStore{}
			svc, old := seedStatistics(t, f, store, "today")
			f.advance(61 * time.Second)
			failedAt := f.clock()
			var failure error = errors.New("fixture upstream unavailable")
			wantIssue := "upstream_error"
			if !tc.untyped {
				// Bypass constructor normalization to prove refresh itself uses
				// SafeDetails, even if a typed producer supplies an unsafe delay.
				failure = fmt.Errorf("fixture wrapper: %w", &relay.ChannelStatisticsError{ChannelStatisticsErrorDetails: relay.ChannelStatisticsErrorDetails{
					Category: relay.ChannelStatisticsRateLimited, Stage: relay.ChannelStatisticsStageGate, StationID: 3,
					RetryAfter: tc.retryAfter,
				}})
				wantIssue = "rate_limited"
			}
			f.mu.Lock()
			f.collectErr = failure
			f.mu.Unlock()
			readStatistics(t, svc, "today")
			awaitStatisticsIdle(t, svc)
			svc.snapshots.wg.Wait()
			inputs, err := svc.prepareStatistics(context.Background(), "today")
			if err != nil {
				t.Fatal(err)
			}
			svc.snapshots.mu.Lock()
			entry := svc.snapshots.entries[inputs.key]
			nextAttempt, expiresAt := entry.nextAttempt, entry.expiresAt
			svc.snapshots.mu.Unlock()
			if !nextAttempt.Equal(failedAt.Add(tc.want)) {
				t.Fatalf("retry deadline=%v, want=%v", nextAttempt, failedAt.Add(tc.want))
			}
			if !expiresAt.Equal(old.UpdatedAt.Add(statisticsFreshFor)) {
				t.Fatal("cooldown changed the old snapshot freshness deadline")
			}
			f.mu.Lock()
			calls := f.calls
			f.collectErr = nil
			f.usage.TotalUserCharge = 25
			f.mu.Unlock()

			assertOld := func() {
				t.Helper()
				view := readStatistics(t, svc, "today")
				if view.Refreshing || !view.Complete || !view.DisplayComplete || !view.Stale || view.CollectionIssue != wantIssue ||
					view.UpdatedAt == nil || !view.UpdatedAt.Equal(*old.UpdatedAt) || !reflect.DeepEqual(view.Summary, old.Summary) || !reflect.DeepEqual(view.Metrics, old.Metrics) {
					t.Fatalf("cooldown wait changed old amounts/time: %+v", view)
				}
				f.mu.Lock()
				gotCalls := f.calls
				f.mu.Unlock()
				if gotCalls != calls {
					t.Fatalf("explicit read restarted collection before cooldown: calls=%d want=%d", gotCalls, calls)
				}
			}
			assertOld()
			f.advance(tc.want - time.Nanosecond)
			assertOld()
			if svc.queueStatisticsRefresh(inputs, true) {
				t.Fatal("background scan restarted collection before cooldown")
			}
			store.mu.Lock()
			saves := store.saves
			store.mu.Unlock()
			if saves != 1 {
				t.Fatal("failed/waiting collection published a new stored snapshot")
			}

			f.advance(time.Nanosecond)
			readStatistics(t, svc, "today")
			awaitStatisticsIdle(t, svc)
			svc.snapshots.wg.Wait()
			view := readStatistics(t, svc, "today")
			f.mu.Lock()
			gotCalls := f.calls
			f.mu.Unlock()
			if gotCalls != calls+1 || !view.Complete || view.Stale || view.Refreshing || view.CollectionIssue != "" ||
				view.UpdatedAt == nil || !view.UpdatedAt.After(*old.UpdatedAt) || view.Summary.UserChargeAmount != 22 {
				t.Fatalf("collection did not recover exactly at bounded retry deadline: calls=%d view=%+v", gotCalls, view)
			}
		})
	}
}
