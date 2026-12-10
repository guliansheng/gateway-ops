package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// Keep history independent from the Service, but let a local snapshot read fail
// without pretending the row is missing. Every fixture upstream remains loopback.
type pricingSafetySnapshotStore struct {
	*memoryPricingSnapshots
	stateMu   sync.Mutex
	failLoads map[uint]bool
	loads     map[uint]int
	saves     int
}

func newPricingSafetySnapshotStore() *pricingSafetySnapshotStore {
	return &pricingSafetySnapshotStore{
		memoryPricingSnapshots: newMemoryPricingSnapshots(),
		failLoads:              make(map[uint]bool),
		loads:                  make(map[uint]int),
	}
}

func (s *pricingSafetySnapshotStore) LoadPublicPricingSnapshot(ctx context.Context, station, group uint, scope string, now time.Time) (*storage.RelayPublicPricingSnapshot, error) {
	s.stateMu.Lock()
	s.loads[group]++
	fail := s.failLoads[group]
	s.stateMu.Unlock()
	if fail {
		return nil, errors.New("injected public pricing snapshot read failure")
	}
	return s.memoryPricingSnapshots.LoadPublicPricingSnapshot(ctx, station, group, scope, now)
}

func (s *pricingSafetySnapshotStore) SavePublicPricingSnapshot(ctx context.Context, row storage.RelayPublicPricingSnapshot) error {
	s.stateMu.Lock()
	s.saves++
	s.stateMu.Unlock()
	return s.memoryPricingSnapshots.SavePublicPricingSnapshot(ctx, row)
}

func (s *pricingSafetySnapshotStore) failGroupLoad(group uint, fail bool) {
	s.stateMu.Lock()
	s.failLoads[group] = fail
	s.stateMu.Unlock()
}

func (s *pricingSafetySnapshotStore) calls(group uint) (loads, saves int) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.loads[group], s.saves
}

func (s *pricingSafetySnapshotStore) durableRows() map[string]storage.RelayPublicPricingSnapshot {
	s.memoryPricingSnapshots.mu.Lock()
	defer s.memoryPricingSnapshots.mu.Unlock()
	rows := make(map[string]storage.RelayPublicPricingSnapshot, len(s.rows))
	for key, row := range s.rows {
		rows[key] = row
	}
	return rows
}

func pricingSafetyExpireRetry(svc *Service, stationID uint) {
	svc.publicPricingMu.Lock()
	defer svc.publicPricingMu.Unlock()
	if cached, exists := svc.publicPricingCache[stationID]; exists {
		cached.ExpiresAt = time.Time{}
		cached.SnapshotRetryAt = time.Time{}
		svc.publicPricingCache[stationID] = cached
	}
	if refresh := svc.publicPricingRefreshes[stationID]; refresh != nil {
		refresh.nextAttempt = time.Time{}
	}
}

// Unlike awaitPricingRefresh, an aborted cold refresh has no completed timestamp.
func awaitPricingSafetyIdle(t *testing.T, svc *Service, stationID uint) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		svc.publicPricingMu.Lock()
		refresh := svc.publicPricingRefreshes[stationID]
		idle := refresh != nil && !refresh.running
		svc.publicPricingMu.Unlock()
		if idle {
			return
		}
		select {
		case <-poll.C:
		case <-deadline.C:
			t.Fatal("timed out waiting for aborted public pricing refresh")
		}
	}
}

func TestPublicPricingSnapshotSafetyLoadFailurePreservesSameScopeCache(t *testing.T) {
	for _, failure := range []string{"model-directory", "price-500"} {
		t.Run(failure, func(t *testing.T) {
			upstream := newPricingSnapshotUpstream(t)
			svc, db, station := pricingIntegrationService(t, upstream)
			groups := createPricingSnapshotGroups(t, db, station)
			store := newPricingSafetySnapshotStore()
			svc.publicPricingSnapshotStore = store
			pricingSnapshotGet(t, svc, station.ID)
			first := awaitPricingRefresh(t, svc, station.ID)
			if !first.DataComplete || len(first.Items) != 2 {
				t.Fatalf("initial A/B snapshot incomplete: %#v", first)
			}
			firstA := pricingSnapshotGroup(t, first, groups[0].ID)
			firstB := pricingSnapshotGroup(t, first, groups[1].ID)
			oldB := pricingSnapshotItem(t, first, "B", "pricing-model-b")
			rowsBefore := store.durableRows()
			loadsBefore, savesBefore := store.calls(groups[1].ID)
			upstream.mu.Lock()
			requestsBefore := make(map[string]int, len(upstream.requests))
			for path, count := range upstream.requests {
				requestsBefore[path] = count
			}
			pricesBefore := upstream.priceRequests["pricing-model-b"]
			upstream.prices["pricing-model-a"] = 7e-6
			if failure == "model-directory" {
				upstream.modelStatus[22] = http.StatusServiceUnavailable
			} else {
				upstream.priceStatus["pricing-model-b"] = http.StatusInternalServerError
			}
			upstream.mu.Unlock()
			store.failGroupLoad(groups[1].ID, true)

			failed := forcePricingSnapshotRefresh(t, svc, station.ID)
			if !failed.UpdatedAt.Equal(first.UpdatedAt) || !reflect.DeepEqual(failed.Items, first.Items) {
				t.Fatalf("snapshot read error replaced cached prices or collection time: before=%#v after=%#v", first, failed)
			}
			svc.publicPricingMu.Lock()
			cached := svc.publicPricingCache[station.ID]
			svc.publicPricingMu.Unlock()
			if !reflect.DeepEqual(cached.View, first) {
				t.Fatalf("snapshot read error rewrote the last completed memory projection: before=%#v after=%#v", first, cached.View)
			}
			loadsAfter, savesAfter := store.calls(groups[1].ID)
			if loadsAfter <= loadsBefore || savesAfter != savesBefore || !reflect.DeepEqual(store.durableRows(), rowsBefore) {
				t.Fatalf("failed history read did not abort before durable writes: loads=%d->%d saves=%d->%d rows=%#v", loadsBefore, loadsAfter, savesBefore, savesAfter, store.durableRows())
			}
			upstream.mu.Lock()
			requestsUnchanged := reflect.DeepEqual(upstream.requests, requestsBefore)
			upstream.mu.Unlock()
			if !requestsUnchanged {
				t.Fatal("refresh continued to upstream after a local history read failed")
			}

			// The next healthy local read can collect A while retaining B's real
			// historical price and timestamp through the independent upstream failure.
			store.failGroupLoad(groups[1].ID, false)
			recovered := forcePricingSnapshotRefresh(t, svc, station.ID)
			newA := pricingSnapshotGroup(t, recovered, groups[0].ID)
			newB := pricingSnapshotGroup(t, recovered, groups[1].ID)
			itemA := pricingSnapshotItem(t, recovered, "A", "pricing-model-a")
			if newA.Stale || !newA.UpdatedAt.After(firstA.UpdatedAt) || itemA.InputPrice == nil || *itemA.InputPrice != 7e-6 {
				t.Fatalf("healthy retry did not advance A: before=%#v after=%#v item=%#v", firstA, newA, itemA)
			}
			if !newB.Stale || !newB.UpdatedAt.Equal(firstB.UpdatedAt) || !reflect.DeepEqual(pricingSnapshotItem(t, recovered, "B", "pricing-model-b"), oldB) {
				t.Fatalf("healthy retry erased B's history: before=%#v after=%#v items=%#v", firstB, newB, recovered.Items)
			}
			if recovered.DataComplete || !recovered.Stale {
				t.Fatalf("failed B was presented as a complete new sample: %#v", recovered)
			}
			rowB := pricingSnapshotRow(t, store.memoryPricingSnapshots, station.ID, groups[1].ID)
			if !reflect.DeepEqual(rowB, rowsBefore[store.key(station.ID, groups[1].ID, rowB.ScopeHash)]) {
				t.Fatalf("B's durable payload or timestamps changed after retry: %#v", rowB)
			}
			rowA := pricingSnapshotRow(t, store.memoryPricingSnapshots, station.ID, groups[0].ID)
			_, savesAfter = store.calls(groups[1].ID)
			if !rowA.SnapshotAt.Equal(newA.UpdatedAt) || savesAfter != savesBefore+1 {
				t.Fatalf("retry did not persist only successful A: row=%#v saves=%d->%d", rowA, savesBefore, savesAfter)
			}
			upstream.mu.Lock()
			pricesAfter := upstream.priceRequests["pricing-model-b"]
			upstream.mu.Unlock()
			if failure == "price-500" && pricesAfter <= pricesBefore {
				t.Fatal("retry did not exercise B's failed price lookup")
			}
		})
	}
}

func TestPublicPricingSnapshotSafetyColdLoadFailureRetriesHistory(t *testing.T) {
	upstream := newPricingSnapshotUpstream(t)
	svc, db, station := pricingIntegrationService(t, upstream)
	groups := createPricingSnapshotGroups(t, db, station)
	store := newPricingSafetySnapshotStore()
	svc.publicPricingSnapshotStore = store
	pricingSnapshotGet(t, svc, station.ID)
	first := awaitPricingRefresh(t, svc, station.ID)
	svc.StopMonitorBackgroundWork()
	rowsBefore := store.durableRows()
	_, savesBefore := store.calls(groups[0].ID)
	upstream.mu.Lock()
	upstream.modelStatus[11], upstream.modelStatus[22] = http.StatusServiceUnavailable, http.StatusServiceUnavailable
	upstream.mu.Unlock()

	restarted := pricingSnapshotRestart(t, svc, store)
	store.failGroupLoad(groups[0].ID, true)
	cold := pricingSnapshotGet(t, restarted, station.ID)
	if len(cold.Items) != 0 || !cold.UpdatedAt.IsZero() || cold.DataComplete {
		t.Fatalf("failed first restoration fabricated a completed snapshot: %#v", cold)
	}
	awaitPricingSafetyIdle(t, restarted, station.ID)
	restarted.publicPricingMu.Lock()
	cached, exists := restarted.publicPricingCache[station.ID]
	restarted.publicPricingMu.Unlock()
	if exists && cached.SnapshotLoaded {
		t.Fatalf("transient first Load error permanently marked history loaded: %#v", cached)
	}
	if !reflect.DeepEqual(store.durableRows(), rowsBefore) {
		t.Fatal("first cold restoration error changed durable history")
	}

	store.failGroupLoad(groups[0].ID, false)
	pricingSafetyExpireRetry(restarted, station.ID)
	restored := pricingSnapshotGet(t, restarted, station.ID)
	if !restored.PublicGroupsAuthoritative || !restored.UpdatedAt.Equal(first.UpdatedAt) || !reflect.DeepEqual(restored.Items, first.Items) {
		t.Fatalf("healthy local retry did not recover history while upstream was down: before=%#v restored=%#v", first, restored)
	}
	for _, original := range first.PublicGroups {
		if group := pricingSnapshotGroup(t, restored, original.ID); !group.UpdatedAt.Equal(original.UpdatedAt) {
			t.Fatalf("restoration advanced a historical capture time: before=%#v after=%#v", original, group)
		}
	}
	awaitPricingSafetyIdle(t, restarted, station.ID)
	afterFailure := pricingSnapshotGet(t, restarted, station.ID)
	_, savesAfter := store.calls(groups[0].ID)
	if !afterFailure.UpdatedAt.Equal(first.UpdatedAt) || !reflect.DeepEqual(afterFailure.Items, first.Items) || savesAfter != savesBefore || !reflect.DeepEqual(store.durableRows(), rowsBefore) {
		t.Fatalf("downstream refresh changed recovered history: view=%#v saves=%d->%d", afterFailure, savesBefore, savesAfter)
	}
}

func TestPublicPricingSnapshotSafetyColdGroupsAuthoritativeWithoutHistory(t *testing.T) {
	upstream := newPricingSnapshotUpstream(t)
	svc, db, station := pricingIntegrationService(t, upstream)
	groups := createPricingSnapshotGroups(t, db, station)
	hidden := storage.RelayGroup{RelayStationID: station.ID, ExternalID: 33, Name: "private", Platform: "openai", Status: "active", IsExclusive: true, ModelPricingEnabled: true, RateMultiplier: 3}
	if err := db.Create(&hidden).Error; err != nil {
		t.Fatal(err)
	}
	svc.publicPricingSnapshotStore = newPricingSafetySnapshotStore()
	blocked := newPricingSnapshotBlockingTransport()
	svc.client = &http.Client{Transport: blocked}
	loaded, err := svc.loadPublicPricingSnapshotView(context.Background(), station.ID)
	if err != nil {
		t.Fatal(err)
	}
	cold := pricingSnapshotGet(t, svc, station.ID)
	for _, view := range []PublicModelPricing{loaded, cold} {
		if !view.PublicGroupsAuthoritative || len(view.PublicGroups) != 2 || len(view.Items) != 0 || !view.UpdatedAt.IsZero() || view.DataComplete {
			t.Fatalf("cold history lost the current authoritative public groups or fabricated a date: %#v", view)
		}
		for _, expected := range groups {
			group := pricingSnapshotGroup(t, view, expected.ID)
			if group.Name != expected.Name || group.RateMultiplier != expected.RateMultiplier || !group.UpdatedAt.IsZero() {
				t.Fatalf("cold public group metadata incorrect: expected=%#v got=%#v", expected, group)
			}
		}
	}
	awaitPricingSnapshotSignal(t, blocked.started)
}

type pricingSafetyRequestGate struct {
	kind        string
	started     chan struct{}
	release     chan struct{}
	startedOnce sync.Once
	releaseOnce sync.Once
}

func (g *pricingSafetyRequestGate) unblock() {
	g.releaseOnce.Do(func() { close(g.release) })
}

func (g *pricingSafetyRequestGate) matches(r *http.Request) bool {
	if g.kind == "models" {
		return r.URL.Path == "/v1/models" && r.Header.Get("Authorization") == "Bearer fixture-group-11"
	}
	return r.URL.Path == "/api/v1/admin/channels/model-pricing" && r.URL.Query().Get("model") == "pricing-model-a"
}

type pricingSafetyGatedUpstream struct {
	upstream *pricingSnapshotUpstream
	mu       sync.Mutex
	gate     *pricingSafetyRequestGate
}

func (f *pricingSafetyGatedUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	gate := f.gate
	f.mu.Unlock()
	if gate != nil && gate.matches(r) {
		gate.startedOnce.Do(func() { close(gate.started) })
		select {
		case <-gate.release:
		case <-r.Context().Done():
			return
		}
	}
	f.upstream.ServeHTTP(w, r)
}

func TestPublicPricingSnapshotSafetyConfigChangeRejectsBlockedCollection(t *testing.T) {
	for _, blockedRequest := range []string{"models", "price"} {
		for _, change := range []string{"visibility", "rate"} {
			t.Run(blockedRequest+"/"+change, func(t *testing.T) {
				upstream := newPricingSnapshotUpstream(t)
				gated := &pricingSafetyGatedUpstream{upstream: upstream}
				svc, db, station := pricingIntegrationService(t, gated)
				groups := createPricingSnapshotGroups(t, db, station)
				store := newPricingSafetySnapshotStore()
				svc.publicPricingSnapshotStore = store
				pricingSnapshotGet(t, svc, station.ID)
				first := awaitPricingRefresh(t, svc, station.ID)
				if !first.DataComplete || len(first.Items) != 2 {
					t.Fatalf("initial A/B snapshot incomplete: %#v", first)
				}
				rowsBefore := store.durableRows()
				_, savesBefore := store.calls(groups[0].ID)
				upstream.mu.Lock()
				upstream.prices["pricing-model-a"] = 7e-6
				upstream.mu.Unlock()
				gate := &pricingSafetyRequestGate{kind: blockedRequest, started: make(chan struct{}), release: make(chan struct{})}
				t.Cleanup(gate.unblock)
				gated.mu.Lock()
				gated.gate = gate
				gated.mu.Unlock()
				pricingSafetyExpireRetry(svc, station.ID)
				if !svc.queuePublicPricingRefresh(station.ID) {
					t.Fatal("fixture could not start the blocked pricing refresh")
				}
				awaitPricingSnapshotSignal(t, gate.started)

				// Local edits must finish while HTTP is blocked. Visibility uses
				// the real local-only update and revision invalidation. Rate is a
				// protected fixture commit without a revision bump, independently
				// exercising the current-config check before any snapshot save.
				mutation := make(chan error, 1)
				go func() {
					if change == "visibility" {
						enabled := false
						ctx, cancel := context.WithTimeout(context.Background(), time.Second)
						defer cancel()
						group, err := svc.UpdateGroup(ctx, station.ID, groups[0].ExternalID, GroupUpdateInput{ModelPricingEnabled: &enabled})
						if err == nil && group.ModelPricingEnabled {
							err = fmt.Errorf("local pricing visibility update was not applied")
						}
						mutation <- err
						return
					}
					svc.publicPricingConfigMu.Lock()
					err := db.Model(&storage.RelayGroup{}).Where("id = ?", groups[0].ID).Update("rate_multiplier", 9).Error
					svc.publicPricingConfigMu.Unlock()
					mutation <- err
				}()
				select {
				case err := <-mutation:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("local pricing configuration edit waited for blocked upstream GET")
				}
				gate.unblock()
				awaitPricingSafetyIdle(t, svc, station.ID)
				_, savesAfter := store.calls(groups[0].ID)
				// The unchanged B group may finish and publish independently. No
				// old or new scope for affected A may be saved by this old round.
				rowsAfter := store.durableRows()
				if savesAfter < savesBefore || len(rowsAfter) != len(rowsBefore) {
					t.Fatalf("obsolete round added a scope after %s changed during %s GET", change, blockedRequest)
				}
				for key, row := range rowsAfter {
					if row.GroupID == groups[0].ID && !reflect.DeepEqual(row, rowsBefore[key]) {
						t.Fatalf("obsolete collection saved affected A after %s changed during %s GET", change, blockedRequest)
					}
				}
				svc.publicPricingMu.Lock()
				cached, published := svc.publicPricingCache[station.ID]
				svc.publicPricingMu.Unlock()
				if published {
					for _, item := range cached.View.Items {
						if item.Model == "pricing-model-a" {
							t.Fatalf("obsolete A scope remained in current memory projection: %#v", cached.View)
						}
					}
					if !reflect.DeepEqual(pricingSnapshotItem(t, cached.View, "B", "pricing-model-b"), pricingSnapshotItem(t, first, "B", "pricing-model-b")) {
						t.Fatalf("unaffected B price changed: %#v", cached.View)
					}
				}

				// Stop collection before the local read to inspect exactly what
				// history is valid under the newly committed configuration.
				svc.StopMonitorBackgroundWork()
				if change == "rate" {
					svc.publicPricingConfigMu.Lock()
					svc.invalidatePublicModelPricing(station.ID)
					svc.publicPricingConfigMu.Unlock()
				}
				current := pricingSnapshotGet(t, svc, station.ID)
				if !current.PublicGroupsAuthoritative {
					t.Fatalf("current group list is not authoritative: %#v", current)
				}
				for _, item := range current.Items {
					if item.Model == "pricing-model-a" {
						t.Fatalf("obsolete-scope A price appeared after config change: %#v", current)
					}
				}
				if !reflect.DeepEqual(pricingSnapshotItem(t, current, "B", "pricing-model-b"), pricingSnapshotItem(t, first, "B", "pricing-model-b")) {
					t.Fatalf("unaffected B history changed: %#v", current)
				}
				if change == "visibility" {
					if len(current.PublicGroups) != 1 || current.PublicGroups[0].ID != groups[1].ID {
						t.Fatalf("locally hidden group remained public: %#v", current.PublicGroups)
					}
				} else {
					group := pricingSnapshotGroup(t, current, groups[0].ID)
					if group.RateMultiplier != 9 || !group.UpdatedAt.IsZero() {
						t.Fatalf("changed rate reused an old-scope sample: %#v", group)
					}
				}
			})
		}
	}
}
