package relay

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"
)

func TestWaitChannelStatisticsBudgetSerializesSameSourceAcrossRanges(t *testing.T) {
	svc := &Service{}
	endpoints := []string{
		"https://station.example.test/api/v1/admin/usage/stats?range=today",
		"https://station.example.test/api/v1/admin/usage/stats?range=yesterday",
	}
	started := make(chan time.Time, len(endpoints))
	var wg sync.WaitGroup
	for _, endpoint := range endpoints {
		wg.Add(1)
		go func(endpoint string) {
			defer wg.Done()
			if err := svc.waitChannelStatisticsBudget(context.Background(), endpoint, "same-credential"); err != nil {
				t.Errorf("waitChannelStatisticsBudget(%q): %v", endpoint, err)
				return
			}
			started <- time.Now()
		}(endpoint)
	}
	wg.Wait()
	close(started)
	var grants []time.Time
	for at := range started {
		grants = append(grants, at)
	}
	if len(grants) != len(endpoints) {
		t.Fatalf("grants=%d, want %d", len(grants), len(endpoints))
	}
	sort.Slice(grants, func(i, j int) bool { return grants[i].Before(grants[j]) })
	if gap := grants[1].Sub(grants[0]); gap < channelStatisticsReadInterval-50*time.Millisecond {
		t.Fatalf("same-source grants were only %s apart, want at least %s", gap, channelStatisticsReadInterval-50*time.Millisecond)
	}
}

func TestWaitChannelStatisticsBudgetWaitingDoesNotOccupyAdminSlots(t *testing.T) {
	svc := &Service{monitorPageSlots: make(chan struct{}, monitorPageConcurrency)}
	for i := 0; i < monitorPageConcurrency; i++ {
		svc.monitorPageSlots <- struct{}{}
	}
	endpoint := "https://station.example.test/api/v1/admin/usage/stats"
	if err := svc.waitChannelStatisticsBudget(context.Background(), endpoint, "same-credential"); err != nil {
		t.Fatalf("initial budget grant: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- svc.waitChannelStatisticsBudget(ctx, endpoint+"?range=next", "same-credential") }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waiting request error=%v, want deadline exceeded", err)
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatal("budget waiter did not honor cancellation")
	}
	if got := len(svc.monitorPageSlots); got != monitorPageConcurrency {
		t.Fatalf("budget waiter changed occupied admin slots from %d to %d", monitorPageConcurrency, got)
	}
}

func TestWaitChannelStatisticsBudgetCancellationDoesNotReserveFutureRead(t *testing.T) {
	svc := &Service{}
	endpoint := "https://station.example.test/api/v1/admin/usage/stats"
	if err := svc.waitChannelStatisticsBudget(context.Background(), endpoint, "same-credential"); err != nil {
		t.Fatalf("initial budget grant: %v", err)
	}
	source := monitorSourceKey(endpoint, "same-credential")
	svc.channelStatisticsBudgetMu.Lock()
	reservedUntil := svc.channelStatisticsNextRead[source]
	svc.channelStatisticsBudgetMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	err := svc.waitChannelStatisticsBudget(ctx, endpoint+"?range=next", "same-credential")
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled waiter error=%v, want deadline exceeded", err)
	}
	svc.channelStatisticsBudgetMu.Lock()
	gotUntil := svc.channelStatisticsNextRead[source]
	svc.channelStatisticsBudgetMu.Unlock()
	if !gotUntil.Equal(reservedUntil) {
		t.Fatalf("canceled waiter changed reservation from %s to %s", reservedUntil, gotUntil)
	}
}

func TestWaitChannelStatisticsBudgetReturnsTyped429BeforeAndAfterGrant(t *testing.T) {
	svc := &Service{}
	endpoint := "https://station.example.test/api/v1/admin/usage/stats"
	svc.coolDownMonitorSource(endpoint, "same-credential", "60")
	for _, phase := range []string{"before", "after"} {
		err := svc.waitChannelStatisticsBudget(context.Background(), endpoint, "same-credential")
		var limited *UpstreamRateLimitError
		if !errors.As(err, &limited) {
			t.Fatalf("%s: error=%v, want *UpstreamRateLimitError", phase, err)
		}
		if limited.RetryAfter <= 0 {
			t.Fatalf("%s: retry-after=%s, want positive duration", phase, limited.RetryAfter)
		}
		if phase == "before" {
			if len(svc.channelStatisticsNextRead) != 0 {
				t.Fatalf("cooldown rejection reserved a budget: %#v", svc.channelStatisticsNextRead)
			}
			// Let the first cooldown expire, then grant a budget and install a
			// fresh cooldown to verify the post-grant recheck path.
			svc.monitorSourceMu.Lock()
			svc.monitorSourceCooldowns[monitorSourceKey(endpoint, "same-credential")] = time.Now().Add(-time.Second)
			svc.monitorSourceMu.Unlock()
			if err := svc.waitChannelStatisticsBudget(context.Background(), endpoint, "same-credential"); err != nil {
				t.Fatalf("grant after expired cooldown: %v", err)
			}
			svc.coolDownMonitorSource(endpoint, "same-credential", "60")
		}
	}
}

func TestWaitChannelStatisticsBudgetIsolatesSourceAndCredential(t *testing.T) {
	svc := &Service{}
	cases := []struct {
		endpoint string
		key      string
	}{
		{"https://station-a.example.test/api/v1/admin/usage/stats", "same-credential"},
		{"https://station-a.example.test/api/v1/admin/usage/stats?range=other", "other-credential"},
		{"https://station-b.example.test/api/v1/admin/usage/stats", "same-credential"},
	}
	started := time.Now()
	for _, tc := range cases {
		if err := svc.waitChannelStatisticsBudget(context.Background(), tc.endpoint, tc.key); err != nil {
			t.Fatalf("wait(%q,%q): %v", tc.endpoint, tc.key, err)
		}
	}
	if elapsed := time.Since(started); elapsed >= channelStatisticsReadInterval {
		t.Fatalf("isolated source/credential grants serialized for %s", elapsed)
	}
	if got := len(svc.channelStatisticsNextRead); got != len(cases) {
		t.Fatalf("budget keys=%d, want %d", got, len(cases))
	}
}

func TestWaitChannelStatisticsBudgetCapsKeyMap(t *testing.T) {
	svc := &Service{}
	for i := 0; i < monitorWindowCacheEntries; i++ {
		endpoint := fmt.Sprintf("https://station-%03d.example.test/api/v1/admin/usage/stats", i)
		if err := svc.waitChannelStatisticsBudget(context.Background(), endpoint, "credential"); err != nil {
			t.Fatalf("grant %d: %v", i, err)
		}
	}
	if got := len(svc.channelStatisticsNextRead); got != monitorWindowCacheEntries {
		t.Fatalf("budget keys=%d, want cap %d", got, monitorWindowCacheEntries)
	}
	if err := svc.waitChannelStatisticsBudget(context.Background(), "https://station-over-cap.example.test/api/v1/admin/usage/stats", "credential"); err != nil {
		t.Fatalf("over-cap grant: %v", err)
	}
	if got := len(svc.channelStatisticsNextRead); got > monitorWindowCacheEntries {
		t.Fatalf("budget keys=%d exceeded cap %d", got, monitorWindowCacheEntries)
	}
}
