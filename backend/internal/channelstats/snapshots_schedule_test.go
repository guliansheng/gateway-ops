package channelstats

import (
	"context"
	"testing"
	"time"
)

func TestStatisticsWarmupPrioritizesTodayAndVisibleRange(t *testing.T) {
	f := newStatisticsFixture()
	gate := make(chan struct{})
	f.gate = gate
	svc := f.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	svc.snapshots.mu.Lock()
	svc.snapshots.warmCursor = 4 // The old fixed pair would select 30d/all.
	svc.snapshots.active["24h"] = f.clock()
	svc.snapshots.mu.Unlock()
	if queued, err := svc.WarmChannelStatistics(context.Background()); err != nil || queued != 2 {
		t.Fatalf("queued=%d err=%v", queued, err)
	}
	awaitStatistics(t, svc, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.calls == 2 })
	f.mu.Lock()
	intervals := append([][2]time.Time(nil), f.intervals...)
	f.mu.Unlock()
	seen := map[string]bool{}
	for _, name := range []string{"today", "24h"} {
		inputs, err := svc.prepareStatistics(context.Background(), name)
		if err != nil {
			t.Fatal(err)
		}
		for _, interval := range intervals {
			if interval[0].Equal(inputs.since) && interval[1].Equal(inputs.until) {
				seen[name] = true
			}
		}
	}
	close(gate)
	awaitStatisticsIdle(t, svc)
	if !seen["today"] || !seen["24h"] {
		t.Fatalf("active ranges were displaced by unattended long ranges: %v", intervals)
	}
}

func TestStatisticsIdleIntervalDoesNotBlockExplicitReads(t *testing.T) {
	f := newStatisticsFixture()
	svc := f.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	inputs, err := svc.prepareStatistics(context.Background(), "all")
	if err != nil || !svc.queueStatisticsRefresh(inputs, true) {
		t.Fatalf("initial warmup: %v", err)
	}
	awaitStatisticsIdle(t, svc)
	f.advance(61 * time.Second)
	if svc.queueStatisticsRefresh(inputs, true) {
		t.Fatal("inactive range repeated the full scan at the active cadence")
	}
	if !svc.queueStatistics(inputs) {
		t.Fatal("an explicit read could not bypass the inactive-range interval")
	}
	awaitStatisticsIdle(t, svc)
	f.advance(statisticsIdleRefreshInterval)
	if !svc.queueStatisticsRefresh(inputs, true) {
		t.Fatal("unattended range was never offered again after its interval")
	}
	awaitStatisticsIdle(t, svc)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls != 3 {
		t.Fatalf("unexpected number of real scans: %d", f.calls)
	}
}

func TestStatisticsSameRangeConfigurationChangeDoesNotStartSecondWorker(t *testing.T) {
	f := newStatisticsFixture()
	gate := make(chan struct{})
	f.gate = gate
	svc := f.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	readStatistics(t, svc, "today")
	awaitStatistics(t, svc, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.calls == 1 })
	f.mu.Lock()
	f.scope = "source-b"
	f.mu.Unlock()
	readStatistics(t, svc, "today")
	svc.snapshots.mu.Lock()
	running := len(svc.snapshots.running)
	svc.snapshots.mu.Unlock()
	if running != 1 {
		t.Fatalf("configuration change started %d workers for one range", running)
	}
	close(gate)
	awaitStatisticsIdle(t, svc)
	readStatistics(t, svc, "today")
	awaitStatisticsIdle(t, svc)
	view := readStatistics(t, svc, "today")
	if !view.Complete || view.Stale {
		t.Fatalf("the next generation did not complete after the old worker exited: %+v", view)
	}
}
