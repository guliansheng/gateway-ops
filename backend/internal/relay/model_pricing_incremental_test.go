package relay

import (
	"context"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/gorm"
)

// The gate blocks one exact local-fixture request while retaining the real
// worker, shared HTTP budget, raw-price cache and snapshot publication paths.
type pricingIncrementalGate struct {
	match       func(*http.Request) bool
	started     chan struct{}
	release     chan struct{}
	once        sync.Once
	releaseOnce sync.Once
}

func (g *pricingIncrementalGate) unblock() { g.releaseOnce.Do(func() { close(g.release) }) }

func (g *pricingIncrementalGate) block(r *http.Request) {
	if !g.match(r) {
		return
	}
	g.once.Do(func() { close(g.started) })
	select {
	case <-g.release:
	case <-r.Context().Done():
	}
}

type pricingIncrementalUpstream struct {
	upstream *pricingSnapshotUpstream
	mu       sync.Mutex
	gate     *pricingIncrementalGate
}

func (f *pricingIncrementalUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		gate.block(r)
	}
	f.upstream.ServeHTTP(w, r)
}

func (f *pricingIncrementalUpstream) setGate(gate *pricingIncrementalGate) {
	f.mu.Lock()
	f.gate = gate
	f.mu.Unlock()
}

func waitPricingIncrementalSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for local fixture request")
	}
}

func expirePricingIncrementalRetry(svc *Service, stationID uint, preservePartial bool) {
	svc.publicPricingMu.Lock()
	if cached, ok := svc.publicPricingCache[stationID]; ok {
		cached.ExpiresAt = time.Time{}
		svc.publicPricingCache[stationID] = cached
	}
	if refresh := svc.publicPricingRefreshes[stationID]; refresh != nil {
		refresh.nextAttempt = time.Time{}
		if !preservePartial {
			refresh.partial = false
		}
	}
	svc.publicPricingMu.Unlock()
}

// Commit a local fixture change under the same short config lock and dependency
// observation contract as the service writer, without issuing an upstream PUT.
func updatePricingRate(t *testing.T, svc *Service, db *gorm.DB, stationID, groupID uint, rate float64) {
	t.Helper()
	svc.publicPricingConfigMu.Lock()
	defer svc.publicPricingConfigMu.Unlock()
	if err := db.Model(&storage.RelayGroup{}).Where("id = ?", groupID).Update("rate_multiplier", rate).Error; err != nil {
		t.Fatalf("update local pricing rate: %v", err)
	}
	config, err := svc.loadPublicPricingConfig(context.Background(), stationID)
	if err != nil {
		t.Fatalf("reload local pricing config: %v", err)
	}
	svc.observePublicPricingDependencies(config)
	svc.invalidatePublicModelPricing(stationID)
}

func expirePricingIncrementalBase(t *testing.T, svc *Service, station storage.RelayStation, model string) {
	t.Helper()
	key, err := svc.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		t.Fatal(err)
	}
	svc.deletePublicPricingBase(pricingBaseCacheKey(station.BaseURL, key, model, false))
}

func TestPublicPricingIncrementalRateChangeReusesDirectoryAndRawPrice(t *testing.T) {
	upstream := newPricingSnapshotUpstream(t)
	svc, db, station := pricingIntegrationService(t, upstream)
	groups := createPricingSnapshotGroups(t, db, station)
	store := newMemoryPricingSnapshots()
	svc.publicPricingSnapshotStore = store
	cold := pricingSnapshotGet(t, svc, station.ID)
	if len(cold.Items) != 0 || cold.DataComplete {
		t.Fatalf("first response is not cold: %#v", cold)
	}
	first := awaitPricingRefresh(t, svc, station.ID)
	if !first.DataComplete {
		t.Fatalf("initial A/B refresh incomplete: %#v", first)
	}
	firstA, firstB := pricingSnapshotGroup(t, first, groups[0].ID), pricingSnapshotGroup(t, first, groups[1].ID)
	oldB := pricingSnapshotItem(t, first, "B", "pricing-model-b")

	upstream.mu.Lock()
	modelRequestsBefore := upstream.requests["/v1/models"]
	priceARequestsBefore := upstream.priceRequests["pricing-model-a"]
	priceBRequestsBefore := upstream.priceRequests["pricing-model-b"]
	upstream.mu.Unlock()
	newRate := 5.0
	updatePricingRate(t, svc, db, station.ID, groups[0].ID, newRate)
	pricingSnapshotGet(t, svc, station.ID)
	incremental := awaitPricingRefresh(t, svc, station.ID)
	upstream.mu.Lock()
	modelRequestsAfter := upstream.requests["/v1/models"]
	priceARequestsAfter := upstream.priceRequests["pricing-model-a"]
	priceBRequestsAfter := upstream.priceRequests["pricing-model-b"]
	upstream.mu.Unlock()
	if modelRequestsAfter != modelRequestsBefore || priceARequestsAfter != priceARequestsBefore || priceBRequestsAfter != priceBRequestsBefore {
		t.Fatalf("rate-only refresh made new upstream requests: directories=%d->%d A-prices=%d->%d B-prices=%d->%d", modelRequestsBefore, modelRequestsAfter, priceARequestsBefore, priceARequestsAfter, priceBRequestsBefore, priceBRequestsAfter)
	}
	currentA, currentB := pricingSnapshotGroup(t, incremental, groups[0].ID), pricingSnapshotGroup(t, incremental, groups[1].ID)
	if !incremental.DataComplete || currentA.RateMultiplier != newRate || !currentA.UpdatedAt.After(firstA.UpdatedAt) {
		t.Fatalf("changed A was not incrementally republished: first=%#v current=%#v", firstA, currentA)
	}
	if currentB.UpdatedAt != firstB.UpdatedAt || !reflect.DeepEqual(pricingSnapshotItem(t, incremental, "B", "pricing-model-b"), oldB) {
		t.Fatalf("unaffected B changed during A-only update: first=%#v current=%#v", firstB, currentB)
	}
	rowA, err := store.LoadPublicPricingSnapshot(context.Background(), station.ID, groups[0].ID, incremental.GroupScopes[groups[0].ID], time.Now())
	if err != nil || rowA == nil || !rowA.SnapshotAt.Equal(currentA.UpdatedAt) {
		t.Fatalf("updated A was not persisted in its exact current scope: row=%#v error=%v", rowA, err)
	}
	if rowB := pricingSnapshotRow(t, store, station.ID, groups[1].ID); !rowB.SnapshotAt.Equal(firstB.UpdatedAt) {
		t.Fatalf("unaffected B durable time changed: %#v", rowB)
	}
}

func TestPublicPricingIncrementalPublishesAndPersistsAWhileBPriceIsBlocked(t *testing.T) {
	base := newPricingSnapshotUpstream(t)
	upstream := &pricingIncrementalUpstream{upstream: base}
	svc, db, station := pricingIntegrationService(t, upstream)
	groups := createPricingSnapshotGroups(t, db, station)
	store := newMemoryPricingSnapshots()
	svc.publicPricingSnapshotStore = store
	pricingSnapshotGet(t, svc, station.ID)
	first := awaitPricingRefresh(t, svc, station.ID)
	if !first.DataComplete {
		t.Fatalf("initial refresh incomplete: %#v", first)
	}
	firstA, firstB := pricingSnapshotGroup(t, first, groups[0].ID), pricingSnapshotGroup(t, first, groups[1].ID)

	// A scheduled refresh keeps both original scopes but forces fresh reads.
	// A must be saved and visible before B's outstanding price request returns.
	expirePricingIncrementalRetry(svc, station.ID, false)
	gate := &pricingIncrementalGate{
		match: func(r *http.Request) bool {
			return r.URL.Path == "/api/v1/admin/channels/model-pricing" && r.URL.Query().Get("model") == "pricing-model-b"
		},
		started: make(chan struct{}), release: make(chan struct{}),
	}
	upstream.setGate(gate)
	t.Cleanup(gate.unblock)
	pricingSnapshotGet(t, svc, station.ID)
	waitPricingIncrementalSignal(t, gate.started)

	var visible PublicModelPricing
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		visible = pricingSnapshotGet(t, svc, station.ID)
		if group := pricingSnapshotGroup(t, visible, groups[0].ID); !group.Stale && group.UpdatedAt.After(firstA.UpdatedAt) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	groupA, groupB := pricingSnapshotGroup(t, visible, groups[0].ID), pricingSnapshotGroup(t, visible, groups[1].ID)
	if groupA.Stale || !groupA.UpdatedAt.After(firstA.UpdatedAt) {
		t.Fatalf("A was not visible while B remained blocked: %#v", visible)
	}
	if !groupB.Stale || !groupB.UpdatedAt.Equal(firstB.UpdatedAt) || !svc.publicPricingRefreshRunning(station.ID) {
		t.Fatalf("B should retain its original history while its worker is running: %#v", visible)
	}
	if rowA := pricingSnapshotRow(t, store, station.ID, groups[0].ID); !rowA.SnapshotAt.Equal(groupA.UpdatedAt) {
		t.Fatalf("A was visible but not durably saved before B completed: row=%#v A=%#v", rowA, groupA)
	}
	if item := pricingSnapshotItem(t, visible, "A", "pricing-model-a"); item.InputPrice == nil || *item.InputPrice != 1e-6 {
		t.Fatalf("published A lacks its system price: %#v", item)
	}
	gate.unblock()
	final := awaitPricingRefresh(t, svc, station.ID)
	if !final.DataComplete || !pricingSnapshotGroup(t, final, groups[1].ID).UpdatedAt.After(firstB.UpdatedAt) {
		t.Fatalf("refresh did not finish after unblocking B: %#v", final)
	}
}

func TestPublicPricingIncrementalPartialRetryRequestsOnlyFailedB(t *testing.T) {
	base := newPricingSnapshotUpstream(t)
	svc, db, station := pricingIntegrationService(t, base)
	groups := createPricingSnapshotGroups(t, db, station)
	store := newMemoryPricingSnapshots()
	svc.publicPricingSnapshotStore = store
	pricingSnapshotGet(t, svc, station.ID)
	first := awaitPricingRefresh(t, svc, station.ID)
	if !first.DataComplete {
		t.Fatalf("initial refresh incomplete: %#v", first)
	}
	firstA, firstB := pricingSnapshotGroup(t, first, groups[0].ID), pricingSnapshotGroup(t, first, groups[1].ID)
	oldB := pricingSnapshotItem(t, first, "B", "pricing-model-b")

	// A full scheduled read succeeds for A and fails for B. No scope changes:
	// failed B must retain its old price/time, not borrow a differently rated row.
	expirePricingIncrementalRetry(svc, station.ID, false)
	base.mu.Lock()
	base.priceStatus["pricing-model-b"] = http.StatusInternalServerError
	base.mu.Unlock()
	pricingSnapshotGet(t, svc, station.ID)
	partial := awaitPricingRefresh(t, svc, station.ID)
	base.mu.Lock()
	afterA, afterB, afterDir := base.priceRequests["pricing-model-a"], base.priceRequests["pricing-model-b"], base.requests["/v1/models"]
	base.priceStatus["pricing-model-b"] = 0
	base.mu.Unlock()
	newA, failedB := pricingSnapshotGroup(t, partial, groups[0].ID), pricingSnapshotGroup(t, partial, groups[1].ID)
	if !partial.Stale || !newA.UpdatedAt.After(firstA.UpdatedAt) || !failedB.Stale || !failedB.UpdatedAt.Equal(firstB.UpdatedAt) || !reflect.DeepEqual(pricingSnapshotItem(t, partial, "B", "pricing-model-b"), oldB) {
		t.Fatalf("failed B did not retain its previous projection: %#v", partial)
	}

	// Preserve the real partial-retry state: only B should be requested, and its
	// successful directory should be reused. A's published capture must not renew.
	expirePricingIncrementalRetry(svc, station.ID, true)
	pricingSnapshotGet(t, svc, station.ID)
	retried := awaitPricingRefresh(t, svc, station.ID)
	base.mu.Lock()
	finalA, finalB, finalDir := base.priceRequests["pricing-model-a"], base.priceRequests["pricing-model-b"], base.requests["/v1/models"]
	base.mu.Unlock()
	if !retried.DataComplete || !pricingSnapshotGroup(t, retried, groups[1].ID).UpdatedAt.After(firstB.UpdatedAt) {
		t.Fatalf("B retry did not complete: %#v", retried)
	}
	if finalA != afterA || finalB != afterB+1 || finalDir != afterDir {
		t.Fatalf("partial retry re-requested unaffected inputs: A=%d->%d B=%d->%d directories=%d->%d", afterA, finalA, afterB, finalB, afterDir, finalDir)
	}
	if !pricingSnapshotRow(t, store, station.ID, groups[0].ID).SnapshotAt.Equal(newA.UpdatedAt) {
		t.Fatal("natural B retry advanced A's persisted capture time")
	}
}

func TestPublicPricingIncrementalABARateRevisionRejectsObsoleteA(t *testing.T) {
	base := newPricingSnapshotUpstream(t)
	upstream := &pricingIncrementalUpstream{upstream: base}
	svc, db, station := pricingIntegrationService(t, upstream)
	groups := createPricingSnapshotGroups(t, db, station)
	store := newMemoryPricingSnapshots()
	svc.publicPricingSnapshotStore = store
	pricingSnapshotGet(t, svc, station.ID)
	first := awaitPricingRefresh(t, svc, station.ID)
	if !first.DataComplete {
		t.Fatalf("initial refresh incomplete: %#v", first)
	}
	firstB := pricingSnapshotGroup(t, first, groups[1].ID)
	oldA := pricingSnapshotRow(t, store, station.ID, groups[0].ID)

	gate := &pricingIncrementalGate{
		match: func(r *http.Request) bool {
			return r.URL.Path == "/api/v1/admin/channels/model-pricing" && r.URL.Query().Get("model") == "pricing-model-a"
		},
		started: make(chan struct{}), release: make(chan struct{}),
	}
	upstream.setGate(gate)
	t.Cleanup(gate.unblock)
	expirePricingIncrementalBase(t, svc, station, "pricing-model-a")
	updatePricingRate(t, svc, db, station.ID, groups[0].ID, 2)
	pricingSnapshotGet(t, svc, station.ID)
	waitPricingIncrementalSignal(t, gate.started)
	// The final rate equals the blocked request's input, but the intervening
	// committed state must advance its revision and prevent that request saving.
	updatePricingRate(t, svc, db, station.ID, groups[0].ID, 9)
	updatePricingRate(t, svc, db, station.ID, groups[0].ID, 2)
	gate.unblock()
	awaitPricingSafetyIdle(t, svc, station.ID)
	if rowAfter := pricingSnapshotRow(t, store, station.ID, groups[0].ID); !reflect.DeepEqual(rowAfter, oldA) {
		t.Fatalf("obsolete A→B→A price result was persisted: before=%#v after=%#v", oldA, rowAfter)
	}
	if !pricingSnapshotRow(t, store, station.ID, groups[1].ID).SnapshotAt.Equal(firstB.UpdatedAt) {
		t.Fatal("obsolete A result affected B's durable capture time")
	}
}

func TestPublicPricingDirectoryInputSeparatesSourceCredentialAllowlistAndMapping(t *testing.T) {
	directoryInput := func(config publicPricingConfig, remoteGroups []remoteGroup, accounts []remoteAccount) string {
		group := config.groups[0]
		single := config
		single.groups = []storage.RelayGroup{group}
		single.scopes = map[uint]string{group.ID: publicPricingDirectoryScope(config, group)}
		svc := &Service{publicPricingDiscoveryInputs: map[uint]map[uint]string{
			config.station.ID: {group.ID: publicPricingSyncInput(single, remoteGroups, accounts)},
		}}
		return svc.publicPricingDirectoryInput(config, group)
	}
	config, groups, accounts := pricingSyncInputFixture()
	baseInput := directoryInput(config, groups, accounts)
	changes := map[string]func(*publicPricingConfig, []remoteGroup, []remoteAccount){
		"source": func(c *publicPricingConfig, _ []remoteGroup, _ []remoteAccount) {
			c.station.BaseURL = "https://other.fixture.test"
		},
		"credential": func(c *publicPricingConfig, _ []remoteGroup, _ []remoteAccount) {
			c.station.APIKeyCipher = "rotated-fake-cipher"
		},
		"allowlist": func(_ *publicPricingConfig, remote []remoteGroup, _ []remoteAccount) {
			remote[0].ModelAllowlist = remoteGroupModelAllowlist{Enabled: true, Models: []string{"only-new-model"}}
		},
		"mapping": func(_ *publicPricingConfig, _ []remoteGroup, remote []remoteAccount) {
			remote[0].Credentials.Raw["model_mapping"] = map[string]any{"alias": "another-model"}
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			cfg, remoteGroups, remoteAccounts := pricingSyncInputFixture()
			change(&cfg, remoteGroups, remoteAccounts)
			if directoryInput(cfg, remoteGroups, remoteAccounts) == baseInput {
				t.Fatalf("%s change reused discovery input", name)
			}
		})
	}
	config.groups[0].RateMultiplier = 7
	if directoryInput(config, groups, accounts) != baseInput {
		t.Fatal("price-only rate change invalidated model discovery input")
	}
}
