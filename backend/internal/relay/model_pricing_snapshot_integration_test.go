package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/gorm"
)

// Only loopback HTTP fixtures and the explicitly supplied disposable PostgreSQL
// database are used. The snapshot store survives Service instances independently.
type pricingSnapshotUpstream struct {
	t                 *testing.T
	mu                sync.Mutex
	models            map[int64][]string
	modelStatus       map[int64]int
	prices            map[string]float64
	priceStatus       map[string]int
	requests          map[string]int
	priceRequests     map[string]int
	priceASuccess     chan struct{}
	priceASuccessOnce sync.Once
}

func newPricingSnapshotUpstream(t *testing.T) *pricingSnapshotUpstream {
	return &pricingSnapshotUpstream{
		t:           t,
		models:      map[int64][]string{11: {"pricing-model-a"}, 22: {"pricing-model-b"}},
		modelStatus: map[int64]int{},
		prices:      map[string]float64{"pricing-model-a": 1e-6, "pricing-model-b": 2e-6},
		priceStatus: map[string]int{}, requests: map[string]int{}, priceRequests: map[string]int{},
	}
}

func (f *pricingSnapshotUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		f.t.Errorf("pricing fixture received non-read-only request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path != "/v1/models" && r.Header.Get("x-api-key") != "metadata-test-key" {
		f.t.Error("pricing fixture did not receive its fake admin credential")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	f.mu.Lock()
	f.requests[r.URL.Path]++
	f.mu.Unlock()
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/v1/admin/groups/") && strings.HasSuffix(r.URL.Path, "/api-keys"):
		id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/admin/groups/"), "/api-keys"), 10, 64)
		if err != nil || (id != 11 && id != 22) {
			f.t.Errorf("hidden or unknown group was queried: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, `{"code":0,"data":{"items":[{"key":"fixture-group-%d","status":"active","group_id":%d,"user":{"role":"admin"}}],"pages":1}}`, id, id)
	case r.URL.Path == "/v1/models":
		id, err := strconv.ParseInt(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer fixture-group-"), 10, 64)
		f.mu.Lock()
		models, status := append([]string{}, f.models[id]...), f.modelStatus[id]
		f.mu.Unlock()
		if err != nil || (id != 11 && id != 22) {
			f.t.Error("model directory did not receive a fake group-scoped credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if status != 0 {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":{"message":"fixture directory failed: fixture-group-22 metadata-test-key"}}`)
			return
		}
		items := make([]map[string]string, 0, len(models))
		for _, model := range models {
			items = append(items, map[string]string{"id": model})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": items})
	case r.URL.Path == "/api/v1/admin/channels/model-pricing":
		model := r.URL.Query().Get("model")
		f.mu.Lock()
		f.priceRequests[model]++
		price, status, success := f.prices[model], f.priceStatus[model], f.priceASuccess
		f.mu.Unlock()
		// Make the 429 fixture deterministic: A's successful HTTP response has
		// completed before B establishes the shared source cooldown.
		if status == http.StatusTooManyRequests && success != nil {
			select {
			case <-success:
			case <-r.Context().Done():
				return
			}
		}
		if status != 0 {
			if status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "1")
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"message":"fixture price lookup failed"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"found": true, "billing_mode": "token", "input_price": price, "output_price": price * 3}})
		if model == "pricing-model-a" && success != nil {
			f.priceASuccessOnce.Do(func() { close(success) })
		}
	default:
		f.t.Errorf("unexpected pricing snapshot fixture request: %s", r.URL.String())
		w.WriteHeader(http.StatusNotFound)
	}
}

func createPricingSnapshotGroups(t *testing.T, db *gorm.DB, station storage.RelayStation) []storage.RelayGroup {
	t.Helper()
	groups := []storage.RelayGroup{
		{RelayStationID: station.ID, ExternalID: 11, Name: "A", Platform: "openai", Status: "active", ModelPricingEnabled: true, RateMultiplier: 1},
		{RelayStationID: station.ID, ExternalID: 22, Name: "B", Platform: "openai", Status: "active", ModelPricingEnabled: true, RateMultiplier: 2},
	}
	if err := db.Create(&groups).Error; err != nil {
		t.Fatal(err)
	}
	return groups
}

func pricingSnapshotRow(t *testing.T, store *memoryPricingSnapshots, stationID, groupID uint) storage.RelayPublicPricingSnapshot {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, row := range store.rows {
		if row.RelayStationID == stationID && row.GroupID == groupID {
			return row
		}
	}
	t.Fatalf("no durable fixture snapshot for station=%d group=%d", stationID, groupID)
	return storage.RelayPublicPricingSnapshot{}
}

func pricingSnapshotGroup(t *testing.T, view PublicModelPricing, id uint) PublicPricingGroup {
	t.Helper()
	for _, group := range view.PublicGroups {
		if group.ID == id {
			return group
		}
	}
	t.Fatalf("public pricing group %d missing: %#v", id, view.PublicGroups)
	return PublicPricingGroup{}
}

func pricingSnapshotItem(t *testing.T, view PublicModelPricing, groupName, model string) PublicModelPricingItem {
	t.Helper()
	var found *PublicModelPricingItem
	for _, item := range view.Items {
		if item.Model != model {
			continue
		}
		for _, group := range item.Groups {
			if group == groupName {
				if found != nil {
					t.Fatalf("duplicate row for %s/%s: %#v", groupName, model, view.Items)
				}
				copy := item
				found = &copy
			}
		}
	}
	if found == nil {
		t.Fatalf("price missing for %s/%s: %#v", groupName, model, view.Items)
	}
	return *found
}

func pricingSnapshotGet(t *testing.T, svc *Service, stationID uint) PublicModelPricing {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started := time.Now()
	view, err := svc.PublicModelPricing(ctx, stationID)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed >= time.Second {
		t.Fatalf("local pricing GET waited for upstream: %s", elapsed)
	}
	return view
}

func forcePricingSnapshotRefresh(t *testing.T, svc *Service, stationID uint) PublicModelPricing {
	t.Helper()
	svc.publicPricingMu.Lock()
	cached := svc.publicPricingCache[stationID]
	cached.ExpiresAt = time.Time{}
	svc.publicPricingCache[stationID] = cached
	if refresh := svc.publicPricingRefreshes[stationID]; refresh != nil {
		refresh.nextAttempt = time.Time{}
		// This helper explicitly forces a complete fresh collection. Natural
		// partial retries are tested independently without resetting this bit.
		refresh.partial = false
	}
	svc.publicPricingMu.Unlock()
	pricingSnapshotGet(t, svc, stationID)
	awaitPricingRefresh(t, svc, stationID)
	return pricingSnapshotGet(t, svc, stationID)
}

func pricingSnapshotRestart(t *testing.T, original *Service, store publicPricingSnapshotStore) *Service {
	t.Helper()
	restarted := NewService(original.stations, original.cipher)
	restarted.publicPricingSnapshotStore = store
	restarted.client = original.client
	t.Cleanup(restarted.StopMonitorBackgroundWork)
	return restarted
}

func assertPricingSnapshotPublic(t *testing.T, view PublicModelPricing, station storage.RelayStation, rows ...storage.RelayPublicPricingSnapshot) {
	t.Helper()
	body, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	encoded := string(body)
	for _, row := range rows {
		encoded += row.Payload
	}
	for _, secret := range []string{"metadata-test-key", "fixture-group-", station.APIKeyCipher, station.BaseURL} {
		if secret != "" && strings.Contains(encoded, secret) {
			t.Fatalf("public pricing projection or durable payload exposed private fixture data %q", secret)
		}
	}
}

func TestPublicPricingSnapshotGroupsPreserveFailedPricesAndCaptureTimes(t *testing.T) {
	for _, failure := range []string{"model-directory", "price-500", "price-429"} {
		t.Run(failure, func(t *testing.T) {
			upstream := newPricingSnapshotUpstream(t)
			svc, db, station := pricingIntegrationService(t, upstream)
			groups := createPricingSnapshotGroups(t, db, station)
			store := newMemoryPricingSnapshots()
			svc.publicPricingSnapshotStore = store
			cold := pricingSnapshotGet(t, svc, station.ID)
			if len(cold.Items) != 0 || !cold.UpdatedAt.IsZero() || cold.DataComplete {
				t.Fatalf("first GET must be cold: %#v", cold)
			}
			first := awaitPricingRefresh(t, svc, station.ID)
			if !first.DataComplete || len(first.Items) != 2 {
				t.Fatalf("initial pricing collection incomplete: %#v", first)
			}
			firstA := pricingSnapshotGroup(t, first, groups[0].ID)
			firstB := pricingSnapshotGroup(t, first, groups[1].ID)
			oldB := pricingSnapshotItem(t, first, "B", "pricing-model-b")
			if price := pricingSnapshotItem(t, first, "A", "pricing-model-a").InputPrice; price == nil || *price != 1e-6 || oldB.InputPrice == nil || *oldB.InputPrice != 2e-6 {
				t.Fatalf("initial independent prices wrong: %#v", first.Items)
			}
			oldRowB := pricingSnapshotRow(t, store, station.ID, groups[1].ID)
			upstream.mu.Lock()
			beforePriceB := upstream.priceRequests["pricing-model-b"]
			upstream.prices["pricing-model-a"], upstream.prices["pricing-model-b"] = 7e-6, 9e-6
			switch failure {
			case "model-directory":
				upstream.modelStatus[22] = http.StatusServiceUnavailable
			case "price-500":
				upstream.priceStatus["pricing-model-b"] = http.StatusInternalServerError
			case "price-429":
				upstream.priceStatus["pricing-model-b"] = http.StatusTooManyRequests
				upstream.priceASuccess = make(chan struct{})
			}
			upstream.mu.Unlock()
			partial := forcePricingSnapshotRefresh(t, svc, station.ID)
			upstream.mu.Lock()
			afterPriceB := upstream.priceRequests["pricing-model-b"]
			upstream.mu.Unlock()
			if failure != "model-directory" && afterPriceB <= beforePriceB {
				t.Fatal("fixture price failure was not exercised by the refresh")
			}
			newA := pricingSnapshotGroup(t, partial, groups[0].ID)
			newB := pricingSnapshotGroup(t, partial, groups[1].ID)
			if newA.Stale || !newA.UpdatedAt.After(firstA.UpdatedAt) || pricingSnapshotItem(t, partial, "A", "pricing-model-a").InputPrice == nil || *pricingSnapshotItem(t, partial, "A", "pricing-model-a").InputPrice != 7e-6 {
				t.Fatalf("successful A did not advance independently: first=%#v current=%#v items=%#v", firstA, newA, partial.Items)
			}
			if !newB.Stale || !newB.UpdatedAt.Equal(firstB.UpdatedAt) || !reflect.DeepEqual(pricingSnapshotItem(t, partial, "B", "pricing-model-b"), oldB) {
				t.Fatalf("failed B changed its original row or capture time: first=%#v current=%#v items=%#v", firstB, newB, partial.Items)
			}
			if partial.DataComplete || !partial.Stale || len(partial.Warnings) == 0 {
				t.Fatalf("partial collection was presented as complete: %#v", partial)
			}
			if row := pricingSnapshotRow(t, store, station.ID, groups[1].ID); !reflect.DeepEqual(row, oldRowB) {
				t.Fatalf("failed group advanced its durable row or timestamp: before=%#v after=%#v", oldRowB, row)
			}
			if row := pricingSnapshotRow(t, store, station.ID, groups[0].ID); !row.SnapshotAt.After(firstA.UpdatedAt) {
				t.Fatalf("successful group was not persisted independently: %#v", row)
			}
			assertPricingSnapshotPublic(t, partial, station, oldRowB)
		})
	}
}

func TestPublicPricingSnapshotRepeatedFailuresDoNotAdvanceDurableTimes(t *testing.T) {
	upstream := newPricingSnapshotUpstream(t)
	svc, db, station := pricingIntegrationService(t, upstream)
	groups := createPricingSnapshotGroups(t, db, station)
	store := newMemoryPricingSnapshots()
	svc.publicPricingSnapshotStore = store
	pricingSnapshotGet(t, svc, station.ID)
	first := awaitPricingRefresh(t, svc, station.ID)
	rows := []storage.RelayPublicPricingSnapshot{pricingSnapshotRow(t, store, station.ID, groups[0].ID), pricingSnapshotRow(t, store, station.ID, groups[1].ID)}
	upstream.mu.Lock()
	upstream.modelStatus[11], upstream.modelStatus[22] = http.StatusServiceUnavailable, http.StatusServiceUnavailable
	upstream.prices["pricing-model-a"], upstream.prices["pricing-model-b"] = 30e-6, 40e-6
	upstream.mu.Unlock()
	for round := 0; round < 2; round++ {
		current := forcePricingSnapshotRefresh(t, svc, station.ID)
		if !current.UpdatedAt.Equal(first.UpdatedAt) || !reflect.DeepEqual(current.Items, first.Items) || current.DataComplete {
			t.Fatalf("failed refresh %d changed completed prices/time or claimed completeness: first=%#v current=%#v", round, first, current)
		}
		for index, group := range groups {
			if row := pricingSnapshotRow(t, store, station.ID, group.ID); !reflect.DeepEqual(row, rows[index]) {
				t.Fatalf("failed refresh %d changed durable data: before=%#v after=%#v", round, rows[index], row)
			}
		}
	}
}

func TestPublicPricingSnapshotValidEmptyDirectoryClearsDeletedModels(t *testing.T) {
	upstream := newPricingSnapshotUpstream(t)
	svc, db, station := pricingIntegrationService(t, upstream)
	groups := createPricingSnapshotGroups(t, db, station)
	store := newMemoryPricingSnapshots()
	svc.publicPricingSnapshotStore = store
	pricingSnapshotGet(t, svc, station.ID)
	first := awaitPricingRefresh(t, svc, station.ID)
	firstB := pricingSnapshotGroup(t, first, groups[1].ID)
	upstream.mu.Lock()
	upstream.models[22] = []string{}
	upstream.mu.Unlock()
	current := forcePricingSnapshotRefresh(t, svc, station.ID)
	if !current.DataComplete || len(current.Items) != 1 || current.Items[0].Model != "pricing-model-a" {
		t.Fatalf("valid empty directory did not remove deleted model: %#v", current)
	}
	groupB := pricingSnapshotGroup(t, current, groups[1].ID)
	if groupB.Stale || !groupB.UpdatedAt.After(firstB.UpdatedAt) {
		t.Fatalf("authoritative empty result was not a new successful sample: %#v", groupB)
	}
	row := pricingSnapshotRow(t, store, station.ID, groups[1].ID)
	var payload pricingAvailabilitySnapshot
	if err := json.Unmarshal([]byte(row.Payload), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Models == nil || len(payload.Models) != 0 || len(payload.Items) != 0 || !row.SnapshotAt.Equal(groupB.UpdatedAt) {
		t.Fatalf("old model survived in the durable empty snapshot: row=%#v payload=%#v", row, payload)
	}
	svc.StopMonitorBackgroundWork()
	restarted := pricingSnapshotRestart(t, svc, store)
	if restored := pricingSnapshotGet(t, restarted, station.ID); len(restored.Items) != 1 || restored.Items[0].Model != "pricing-model-a" {
		t.Fatalf("restart resurrected the deleted model: %#v", restored)
	}
}

func TestPublicPricingSnapshotEqualRowsMergeAndFailedGroupSplits(t *testing.T) {
	upstream := newPricingSnapshotUpstream(t)
	upstream.models[22] = []string{"pricing-model-a"}
	svc, db, station := pricingIntegrationService(t, upstream)
	groups := createPricingSnapshotGroups(t, db, station)
	store := newMemoryPricingSnapshots()
	svc.publicPricingSnapshotStore = store
	pricingSnapshotGet(t, svc, station.ID)
	first := awaitPricingRefresh(t, svc, station.ID)
	if len(first.Items) != 1 || !reflect.DeepEqual(first.Items[0].Groups, []string{"A", "B"}) {
		t.Fatalf("equal rows were not merged across groups: %#v", first.Items)
	}
	firstB := pricingSnapshotGroup(t, first, groups[1].ID)
	upstream.mu.Lock()
	upstream.modelStatus[22] = http.StatusServiceUnavailable
	upstream.prices["pricing-model-a"] = 8e-6
	upstream.mu.Unlock()
	current := forcePricingSnapshotRefresh(t, svc, station.ID)
	if len(current.Items) != 2 {
		t.Fatalf("failed historical group was not split from successful new price: %#v", current.Items)
	}
	for _, expected := range []struct {
		group string
		price float64
	}{{"A", 8e-6}, {"B", 1e-6}} {
		item := pricingSnapshotItem(t, current, expected.group, "pricing-model-a")
		if !reflect.DeepEqual(item.Groups, []string{expected.group}) || item.InputPrice == nil || *item.InputPrice != expected.price {
			t.Fatalf("merged row leaked another group's freshness or price: %#v", item)
		}
	}
	if group := pricingSnapshotGroup(t, current, groups[1].ID); !group.Stale || !group.UpdatedAt.Equal(firstB.UpdatedAt) {
		t.Fatalf("split failed group lost capture time: %#v", group)
	}
}

type pricingSnapshotBlockingTransport struct {
	started   chan struct{}
	cancelled chan struct{}
	release   <-chan struct{}
	requests  atomic.Int32
	once      sync.Once
}

func (f *pricingSnapshotBlockingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.requests.Add(1)
	f.once.Do(func() { close(f.started) })
	<-r.Context().Done()
	select {
	case f.cancelled <- struct{}{}:
	default:
	}
	if f.release != nil {
		<-f.release
	}
	return nil, r.Context().Err()
}

func newPricingSnapshotBlockingTransport() *pricingSnapshotBlockingTransport {
	return &pricingSnapshotBlockingTransport{started: make(chan struct{}), cancelled: make(chan struct{}, 8)}
}

func awaitPricingSnapshotSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pricing fixture signal")
	}
}

func TestPublicPricingSnapshotRestartRestoresWithoutWaitingForUpstream(t *testing.T) {
	upstream := newPricingSnapshotUpstream(t)
	svc, db, station := pricingIntegrationService(t, upstream)
	groups := createPricingSnapshotGroups(t, db, station)
	store := newMemoryPricingSnapshots()
	svc.publicPricingSnapshotStore = store
	pricingSnapshotGet(t, svc, station.ID)
	first := awaitPricingRefresh(t, svc, station.ID)
	svc.StopMonitorBackgroundWork()
	rowsBefore := []storage.RelayPublicPricingSnapshot{pricingSnapshotRow(t, store, station.ID, groups[0].ID), pricingSnapshotRow(t, store, station.ID, groups[1].ID)}
	for round := 0; round < 2; round++ {
		restarted := pricingSnapshotRestart(t, svc, store)
		blocked := newPricingSnapshotBlockingTransport()
		restarted.client = &http.Client{Transport: blocked}
		got := pricingSnapshotGet(t, restarted, station.ID)
		if !got.UpdatedAt.Equal(first.UpdatedAt) || !reflect.DeepEqual(got.Items, first.Items) {
			t.Fatalf("restart changed persisted prices or collection time: before=%#v restored=%#v", first, got)
		}
		for _, original := range first.PublicGroups {
			if group := pricingSnapshotGroup(t, got, original.ID); !group.UpdatedAt.Equal(original.UpdatedAt) {
				t.Fatalf("restart rewrote a group's capture time: before=%#v restored=%#v", original, group)
			}
		}
		awaitPricingSnapshotSignal(t, blocked.started)
		second := pricingSnapshotGet(t, restarted, station.ID)
		if !reflect.DeepEqual(second.Items, first.Items) || !second.UpdatedAt.Equal(first.UpdatedAt) {
			t.Fatal("GET waited for or replaced historical pricing during blocked refresh")
		}
		restarted.StopMonitorBackgroundWork()
		for index, group := range groups {
			if row := pricingSnapshotRow(t, store, station.ID, group.ID); !reflect.DeepEqual(row, rowsBefore[index]) {
				t.Fatalf("interrupted refresh advanced durable data: before=%#v after=%#v", rowsBefore[index], row)
			}
		}
	}
}

func TestPublicPricingSnapshotPrivateDisabledAndScopeIsolation(t *testing.T) {
	upstream := newPricingSnapshotUpstream(t)
	svc, db, station := pricingIntegrationService(t, upstream)
	groups := createPricingSnapshotGroups(t, db, station)
	hidden := []storage.RelayGroup{
		{RelayStationID: station.ID, ExternalID: 33, Name: "private", Platform: "openai", Status: "active", IsExclusive: true, ModelPricingEnabled: true, RateMultiplier: 1},
		{RelayStationID: station.ID, ExternalID: 44, Name: "disabled", Platform: "openai", Status: "disabled", ModelPricingEnabled: true, RateMultiplier: 1},
		{RelayStationID: station.ID, ExternalID: 55, Name: "pricing disabled", Platform: "openai", Status: "active", MonitorEnabled: true, ModelPricingEnabled: false, RateMultiplier: 1},
	}
	if err := db.Create(&hidden).Error; err != nil {
		t.Fatal(err)
	}
	store := newMemoryPricingSnapshots()
	svc.publicPricingSnapshotStore = store
	pricingSnapshotGet(t, svc, station.ID)
	first := awaitPricingRefresh(t, svc, station.ID)
	if len(first.PublicGroups) != 2 || len(first.Items) != 2 || !first.DataComplete {
		t.Fatalf("private, disabled or pricing-disabled groups entered the public collection: %#v", first)
	}
	svc.StopMonitorBackgroundWork()

	for _, change := range []string{"station", "base-url", "credential", "group-rate", "channel-pricing", "private", "disabled", "pricing-disabled"} {
		t.Run(change, func(t *testing.T) {
			currentStation := station
			currentGroup := groups[0]
			var channel storage.RelayChannel
			t.Cleanup(func() {
				if err := db.Model(&storage.RelayStation{}).Where("id = ?", station.ID).Updates(map[string]any{"base_url": station.BaseURL, "api_key_cipher": station.APIKeyCipher}).Error; err != nil {
					t.Error(err)
				}
				if err := db.Model(&storage.RelayGroup{}).Where("id = ?", groups[0].ID).Updates(map[string]any{"rate_multiplier": groups[0].RateMultiplier, "is_exclusive": false, "status": "active", "model_pricing_enabled": true}).Error; err != nil {
					t.Error(err)
				}
				if channel.ID != 0 {
					// Preserve fixture rows while removing this case's active pricing.
					if err := db.Model(&storage.RelayChannel{}).Where("id = ?", channel.ID).Update("status", "disabled").Error; err != nil {
						t.Error(err)
					}
				}
			})
			switch change {
			case "station":
				currentStation.ID = 0
				currentStation.Name += "-other"
				if err := db.Create(&currentStation).Error; err != nil {
					t.Fatal(err)
				}
				currentGroup.ID = 0
				currentGroup.RelayStationID = currentStation.ID
				if err := db.Create(&currentGroup).Error; err != nil {
					t.Fatal(err)
				}
			case "base-url":
				if err := db.Model(&storage.RelayStation{}).Where("id = ?", station.ID).Update("base_url", station.BaseURL+"/other-source").Error; err != nil {
					t.Fatal(err)
				}
			case "credential":
				key, err := svc.cipher.Encrypt("different-fake-admin-key")
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Model(&storage.RelayStation{}).Where("id = ?", station.ID).Update("api_key_cipher", key).Error; err != nil {
					t.Fatal(err)
				}
			case "group-rate":
				if err := db.Model(&storage.RelayGroup{}).Where("id = ?", currentGroup.ID).Update("rate_multiplier", 9).Error; err != nil {
					t.Fatal(err)
				}
			case "channel-pricing":
				channel = storage.RelayChannel{RelayStationID: station.ID, ExternalID: 701, Name: "changed pricing", Status: "active", PricingJSON: `{"model_pricing":[{"platform":"openai","models":["pricing-model-a"],"input_price":0.000099}]}`}
				if err := db.Create(&channel).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&storage.RelayChannelGroup{RelayChannelID: channel.ID, RelayGroupID: currentGroup.ID}).Error; err != nil {
					t.Fatal(err)
				}
			case "private":
				if err := db.Model(&storage.RelayGroup{}).Where("id = ?", currentGroup.ID).Update("is_exclusive", true).Error; err != nil {
					t.Fatal(err)
				}
			case "disabled":
				if err := db.Model(&storage.RelayGroup{}).Where("id = ?", currentGroup.ID).Update("status", "disabled").Error; err != nil {
					t.Fatal(err)
				}
			case "pricing-disabled":
				if err := db.Model(&storage.RelayGroup{}).Where("id = ?", currentGroup.ID).Update("model_pricing_enabled", false).Error; err != nil {
					t.Fatal(err)
				}
			}
			restarted := pricingSnapshotRestart(t, svc, store)
			blocked := newPricingSnapshotBlockingTransport()
			restarted.client = &http.Client{Transport: blocked}
			view := pricingSnapshotGet(t, restarted, currentStation.ID)
			restarted.StopMonitorBackgroundWork()
			for _, item := range view.Items {
				if item.Model == "pricing-model-a" {
					t.Fatalf("historical prices crossed %s scope: %#v", change, view)
				}
			}
			for _, hidden := range []string{"private", "disabled", "pricing-disabled"} {
				if change == hidden {
					for _, group := range view.PublicGroups {
						if group.ID == currentGroup.ID {
							t.Fatalf("hidden group remained publicly listed after %s: %#v", change, view.PublicGroups)
						}
					}
				}
			}
			if change == "group-rate" || change == "channel-pricing" || change == "private" || change == "disabled" || change == "pricing-disabled" {
				if item := pricingSnapshotItem(t, view, "B", "pricing-model-b"); item.InputPrice == nil || *item.InputPrice != 2e-6 {
					t.Fatal("unaffected group's durable snapshot was lost")
				}
			}
			assertPricingSnapshotPublic(t, view, station)
		})
	}
}

func TestPublicPricingSnapshotConcurrentGETSharesWorkerAndStopWaitsForCancellation(t *testing.T) {
	upstream := newPricingSnapshotUpstream(t)
	svc, db, station := pricingIntegrationService(t, upstream)
	groups := createPricingSnapshotGroups(t, db, station)
	// One eligible group makes every actual metadata request correspond to one
	// station worker; B is hidden before any upstream metadata is requested.
	if err := db.Model(&storage.RelayGroup{}).Where("id = ?", groups[1].ID).Update("model_pricing_enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	blocked := newPricingSnapshotBlockingTransport()
	blocked.release = release
	svc.client = &http.Client{Transport: blocked}
	const callers = 24
	var callersDone sync.WaitGroup
	callersDone.Add(callers)
	errors := make(chan error, callers)
	for index := 0; index < callers; index++ {
		go func() {
			defer callersDone.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			view, err := svc.PublicModelPricing(ctx, station.ID)
			if err != nil {
				errors <- err
			} else if len(view.Items) != 0 || !view.UpdatedAt.IsZero() {
				errors <- fmt.Errorf("cold GET fabricated a completed snapshot: %#v", view)
			}
		}()
	}
	allReturned := make(chan struct{})
	go func() { callersDone.Wait(); close(allReturned) }()
	awaitPricingSnapshotSignal(t, allReturned)
	close(errors)
	for err := range errors {
		t.Error(err)
	}
	awaitPricingSnapshotSignal(t, blocked.started)
	if got := blocked.requests.Load(); got != 1 {
		t.Fatalf("concurrent GETs started %d upstream requests, want one shared worker", got)
	}
	select {
	case <-blocked.cancelled:
		t.Fatal("a returned GET caller cancelled the shared background refresh")
	default:
	}
	stopped := make(chan struct{})
	go func() { svc.StopMonitorBackgroundWork(); close(stopped) }()
	awaitPricingSnapshotSignal(t, blocked.cancelled)
	select {
	case <-stopped:
		t.Fatal("Stop returned before the actual upstream worker exited")
	default:
	}
	// The transport has observed cancellation but intentionally has not returned.
	// Releasing it is what lets Stop's background-work join complete.
	releaseOnce.Do(func() { close(release) })
	awaitPricingSnapshotSignal(t, stopped)
	svc.publicPricingMu.Lock()
	active := svc.publicPricingActiveRefreshes
	running := svc.publicPricingRefreshes[station.ID].running
	svc.publicPricingMu.Unlock()
	if active != 0 || running {
		t.Fatalf("stopped pricing worker remained active: count=%d running=%v", active, running)
	}
	svc.publicPricingMu.Lock()
	svc.publicPricingRefreshes[station.ID].nextAttempt = time.Time{}
	svc.publicPricingMu.Unlock()
	if svc.queuePublicPricingRefresh(station.ID) {
		t.Fatal("stopped service accepted another pricing worker")
	}
	if got := blocked.requests.Load(); got != 1 {
		t.Fatalf("stopped service issued a new upstream read: %d", got)
	}
}
