package channelstats

import (
	"context"
	"testing"
	"time"
)

// Cost statistics must not turn repeated snapshot reads into another financial
// collector. Only the existing scheduler (or explicit financial page) may queue.
func TestStatisticsReadSnapshotDoesNotCollect(t *testing.T) {
	for _, rangeName := range []string{"today", "yesterday", "24h", "7d", "30d", "all"} {
		t.Run(rangeName, func(t *testing.T) {
			fixture := newStatisticsFixture()
			service := fixture.service(nil)
			t.Cleanup(service.StopStatisticsBackgroundWork)
			for i := 0; i < 3; i++ {
				view, err := service.ReadSnapshot(context.Background(), rangeName)
				if err != nil || view.Complete || view.DisplayComplete || view.Refreshing || view.UpdatedAt != nil {
					t.Fatalf("cold local read: view=%+v err=%v", view, err)
				}
			}
			service.snapshots.mu.Lock()
			running, active := len(service.snapshots.running), len(service.snapshots.active)
			service.snapshots.mu.Unlock()
			fixture.mu.Lock()
			calls, legacy := fixture.calls, fixture.legacyCalls
			fixture.mu.Unlock()
			if running != 0 || active != 0 || calls != 0 || legacy != 0 {
				t.Fatalf("local reads queued work: running=%d active=%d calls=%d legacy=%d", running, active, calls, legacy)
			}
		})
	}
}

func TestStatisticsReadSnapshotKeepsOriginalCaptureAndHistory(t *testing.T) {
	fixture := newStatisticsFixture()
	service, original := seedStatistics(t, fixture, &memoryStatisticsStore{}, "today")
	view, err := service.ReadSnapshot(context.Background(), "today")
	if err != nil || !view.Complete || view.Stale || view.Summary.UserChargeAmount != original.Summary.UserChargeAmount || !view.UpdatedAt.Equal(*original.UpdatedAt) || view.Refreshing {
		t.Fatalf("fresh local read: view=%+v err=%v", view, err)
	}
	// Exceed both the response freshness and collector's next-attempt deadline.
	// A read-only consumer must retain history rather than queue a new capture.
	fixture.advance(2 * time.Minute)
	for i := 0; i < 3; i++ {
		view, err = service.ReadSnapshot(context.Background(), "today")
		if err != nil || !view.DisplayComplete || !view.Stale || view.Refreshing || view.Summary.UserChargeAmount != original.Summary.UserChargeAmount || !view.UpdatedAt.Equal(*original.UpdatedAt) || !view.RangeEnd.Equal(*original.RangeEnd) {
			t.Fatalf("historical local read: view=%+v err=%v", view, err)
		}
	}
	fixture.mu.Lock()
	calls := fixture.calls
	fixture.mu.Unlock()
	if calls != 1 {
		t.Fatalf("historical local reads collected %d times, want original single collection", calls)
	}
	service.snapshots.mu.Lock()
	running := len(service.snapshots.running)
	service.snapshots.mu.Unlock()
	if running != 0 {
		t.Fatalf("historical reads queued %d tasks", running)
	}
}
