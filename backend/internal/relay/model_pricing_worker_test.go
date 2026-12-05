package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

type memoryPricingSnapshots struct {
	mu   sync.Mutex
	rows map[string]storage.RelayPublicPricingSnapshot
}

func newMemoryPricingSnapshots() *memoryPricingSnapshots {
	return &memoryPricingSnapshots{rows: map[string]storage.RelayPublicPricingSnapshot{}}
}
func (m *memoryPricingSnapshots) key(station, group uint, scope string) string {
	return fmt.Sprintf("%d/%d/%s", station, group, scope)
}
func (m *memoryPricingSnapshots) LoadPublicPricingSnapshot(ctx context.Context, station, group uint, scope string, now time.Time) (*storage.RelayPublicPricingSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.rows[m.key(station, group, scope)]
	if !ok || row.SnapshotAt.After(now) {
		return nil, nil
	}
	copy := row
	return &copy, nil
}
func (m *memoryPricingSnapshots) SavePublicPricingSnapshot(ctx context.Context, row storage.RelayPublicPricingSnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := m.key(row.RelayStationID, row.GroupID, row.ScopeHash)
	if old, ok := m.rows[key]; ok && !row.SnapshotAt.After(old.SnapshotAt) {
		return nil
	}
	m.rows[key] = row
	return nil
}
func (m *memoryPricingSnapshots) PrunePublicPricingSnapshots(context.Context) error { return nil }
func (m *memoryPricingSnapshots) PricingWarmStationIDs(context.Context, uint, int) ([]uint, error) {
	return nil, nil
}

func awaitPricingRefresh(t *testing.T, svc *Service, stationID uint) PublicModelPricing {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		svc.publicPricingMu.Lock()
		cached := svc.publicPricingCache[stationID]
		refresh := svc.publicPricingRefreshes[stationID]
		done := refresh != nil && !refresh.running
		svc.publicPricingMu.Unlock()
		if done && !cached.View.UpdatedAt.IsZero() {
			return cached.View
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for public pricing refresh")
	return PublicModelPricing{}
}

func TestPricingSnapshotPayloadKeepsEmptyCatalogAuthoritative(t *testing.T) {
	payload, err := json.Marshal(pricingAvailabilitySnapshot{Models: []string{}, Group: PublicPricingGroup{ID: 1, Name: "g"}, Items: []PublicModelPricingItem{}})
	if err != nil {
		t.Fatal(err)
	}
	var decoded pricingAvailabilitySnapshot
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Models == nil || len(decoded.Models) != 0 {
		t.Fatalf("empty catalog not retained: %#v", decoded.Models)
	}
}

func TestPricingRefreshConcurrencyIsGloballyBounded(t *testing.T) {
	svc := &Service{publicPricingCache: map[uint]publicModelPricingCacheEntry{}, publicPricingRefreshes: map[uint]*publicPricingRefresh{}, publicPricingRevisions: map[uint]uint64{}, publicPricingActiveRefreshes: publicPricingRefreshConcurrency}
	if svc.queuePublicPricingRefresh(123) {
		t.Fatal("new station bypassed global refresh limit")
	}
}

func TestPricingInvalidationClearsRetryCooldown(t *testing.T) {
	svc := &Service{publicPricingRefreshes: map[uint]*publicPricingRefresh{7: {nextAttempt: time.Now().Add(time.Hour)}}}
	svc.invalidatePublicModelPricing(7)
	if got := svc.publicPricingRefreshes[7].nextAttempt; !got.IsZero() {
		t.Fatalf("retry cooldown survived invalidation: %s", got)
	}
}
