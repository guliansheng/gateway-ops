package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// Observe the context that the real background worker gives a blocking local
// read, without making the test sleep for the old two-minute wall-clock limit.
type pricingBudgetSnapshotStore struct {
	*memoryPricingSnapshots
	once    sync.Once
	entered chan context.Context
	release chan struct{}
}

func (s *pricingBudgetSnapshotStore) LoadPublicPricingSnapshot(ctx context.Context, station, group uint, scope string, now time.Time) (*storage.RelayPublicPricingSnapshot, error) {
	s.once.Do(func() {
		s.entered <- ctx
		select {
		case <-s.release:
		case <-ctx.Done():
		}
	})
	return s.memoryPricingSnapshots.LoadPublicPricingSnapshot(ctx, station, group, scope, now)
}

func TestPublicPricingWorkerBudgetPostgres(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "complete"
		if stop {
			name = "canceled"
		}
		t.Run(name, func(t *testing.T) {
			upstream := newPricingSnapshotUpstream(t)
			svc, db, station := pricingIntegrationService(t, upstream)
			svc.adminReadInterval = time.Nanosecond
			createPricingSnapshotGroups(t, db, station)
			store := &pricingBudgetSnapshotStore{
				memoryPricingSnapshots: newMemoryPricingSnapshots(),
				entered:                make(chan context.Context, 1),
				release:                make(chan struct{}),
			}
			svc.publicPricingSnapshotStore = store
			var logs bytes.Buffer
			svc.SetAdminReadLogger(slog.New(slog.NewJSONHandler(&logs, nil)))
			if !svc.queuePublicPricingRefresh(station.ID) {
				t.Fatal("background pricing worker was not queued")
			}
			var worker context.Context
			select {
			case worker = <-store.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("background worker did not reach the snapshot store")
			}
			deadline, ok := worker.Deadline()
			if remaining := time.Until(deadline); !ok || remaining <= 2*time.Minute || remaining > publicPricingRefreshTimeout {
				t.Fatalf("worker cannot span the shared metadata queue: deadline=%v remaining=%s", ok, remaining)
			}
			if stop {
				stopped := make(chan struct{})
				go func() { svc.StopMonitorBackgroundWork(); close(stopped) }()
				select {
				case <-stopped:
				case <-time.After(time.Second):
					t.Fatal("extended background deadline prevented prompt shutdown")
				}
				if worker.Err() != context.Canceled {
					t.Fatalf("shutdown did not cancel the actual worker: %v", worker.Err())
				}
			} else {
				close(store.release)
				view := awaitPricingRefresh(t, svc, station.ID)
				if !view.DataComplete || len(view.Items) != 2 {
					t.Fatalf("worker failed to finish and publish pricing: %#v", view)
				}
			}
			store.mu.Lock()
			rows := len(store.rows)
			store.mu.Unlock()
			if (!stop && rows != 2) || (stop && rows != 0) {
				t.Fatalf("unexpected persisted groups after %s: %d", name, rows)
			}
			var diagnostic struct {
				Message string `json:"msg"`
				Outcome string `json:"outcome"`
				Station uint   `json:"station_id"`
			}
			if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &diagnostic); err != nil {
				t.Fatalf("expected one bounded refresh diagnostic: %v", err)
			}
			if diagnostic.Message != "public model pricing refresh finished" || diagnostic.Outcome != name || diagnostic.Station != station.ID {
				t.Fatalf("wrong refresh diagnostic: %#v", diagnostic)
			}
			for _, secret := range []string{station.BaseURL, "metadata-test-key", "fixture-group-", "pricing-model-"} {
				if strings.Contains(logs.String(), secret) {
					t.Fatalf("refresh diagnostic disclosed fixture details %q", secret)
				}
			}
		})
	}
}
