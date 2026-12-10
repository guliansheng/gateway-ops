package relay

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestPublicPricingGroupNamesPreserveExactIdentity(t *testing.T) {
	names := map[uint]string{1: " Fast 1\t", 2: "Fast 1", 3: "\t "}
	availability := []pricingGroupAvailability{}
	for _, id := range []uint{1, 2, 1, 3} {
		availability = append(availability, pricingGroupAvailability{
			group:  storage.RelayGroup{ID: id, Name: names[id]},
			models: map[string]struct{}{"shared-model": {}},
		})
	}
	want := []string{" Fast 1\t", "Fast 1"}
	if got := pricingGroupNamesForModel(availability, "shared-model"); !reflect.DeepEqual(got, want) {
		t.Fatalf("live group join keys changed: got %q, want %q", got, want)
	}
	items := coalescePricingItems([]PublicModelPricingItem{
		{Model: "shared-model", GroupIDs: []uint{1}},
		{Model: "shared-model", GroupIDs: []uint{2, 1, 3}},
	}, names)
	if len(items) != 1 || !reflect.DeepEqual(items[0].Groups, want) {
		t.Fatalf("restored group join keys changed: %#v", items)
	}
}

func TestPublicPricingSnapshotClassificationScopeCompatibility(t *testing.T) {
	station := storage.RelayStation{ID: 1, BaseURL: "https://fixture.invalid", APIKeyCipher: "fake-cipher"}
	group := storage.RelayGroup{ID: 2, RelayStationID: 1, ExternalID: 22, Name: "Grok", Platform: "grok", Status: "active", ModelPricingEnabled: true, RateMultiplier: 0.14}
	originalScope := publicPricingGroupScope(station, group, nil, nil)
	group.ModelTypesJSON = `["grok"]`
	config := publicPricingConfig{station: station, groups: []storage.RelayGroup{group}, scopes: map[uint]string{group.ID: publicPricingGroupScope(station, group, nil, nil)}}
	if config.scopes[group.ID] != originalScope {
		t.Fatal("local classification invalidated otherwise identical prices")
	}
	legacyScope := publicPricingGroupScopeWithModelTypes(station, group, nil, nil)
	if legacyScope == originalScope {
		t.Fatal("fixture does not exercise legacy typed snapshots")
	}
	store := newMemoryPricingSnapshots()
	svc := &Service{publicPricingSnapshotStore: store}
	captured := time.Now().Add(-time.Hour).UTC()
	old := storage.RelayPublicPricingSnapshot{RelayStationID: station.ID, GroupID: group.ID, ScopeHash: legacyScope, Version: 1, Payload: `{"models":[],"items":[]}`, SnapshotAt: captured}
	if err := store.SavePublicPricingSnapshot(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	got, err := svc.loadCompatiblePublicPricingSnapshot(context.Background(), config, group, time.Now())
	if err != nil || got == nil || !reflect.DeepEqual(*got, old) {
		t.Fatalf("legacy scope lost prices or original time: %#v, %v", got, err)
	}
	for name, change := range map[string]func(*publicPricingConfig, *storage.RelayGroup){
		"rate":       func(_ *publicPricingConfig, g *storage.RelayGroup) { g.RateMultiplier = 9 },
		"visibility": func(_ *publicPricingConfig, g *storage.RelayGroup) { g.IsExclusive = true },
		"platform":   func(_ *publicPricingConfig, g *storage.RelayGroup) { g.Platform = "openai" },
		"source":     func(c *publicPricingConfig, _ *storage.RelayGroup) { c.station.BaseURL = "https://other.invalid" },
		"credential": func(c *publicPricingConfig, _ *storage.RelayGroup) { c.station.APIKeyCipher = "other-fake-cipher" },
		"image":      func(_ *publicPricingConfig, g *storage.RelayGroup) { g.ImageRateIndependent = true },
		"channel": func(c *publicPricingConfig, g *storage.RelayGroup) {
			c.channels = []storage.RelayChannel{{ID: 3, ExternalID: 33, Status: "active", PricingJSON: `{}`}}
			c.links = []storage.RelayChannelGroup{{RelayChannelID: 3, RelayGroupID: g.ID}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			changedConfig, changedGroup := config, group
			change(&changedConfig, &changedGroup)
			changedConfig.scopes = map[uint]string{group.ID: publicPricingGroupScope(changedConfig.station, changedGroup, changedConfig.channels, changedConfig.links)}
			got, err := svc.loadCompatiblePublicPricingSnapshot(context.Background(), changedConfig, changedGroup, time.Now())
			if err != nil || got != nil {
				t.Fatalf("incompatible %s restored old prices: %#v, %v", name, got, err)
			}
		})
	}
	newer := old
	newer.ScopeHash, newer.SnapshotAt, newer.Payload = originalScope, captured.Add(time.Minute), `{"models":["new"],"items":[]}`
	if err := store.SavePublicPricingSnapshot(context.Background(), newer); err != nil {
		t.Fatal(err)
	}
	got, err = svc.loadCompatiblePublicPricingSnapshot(context.Background(), config, group, time.Now())
	if err != nil || got == nil || !reflect.DeepEqual(*got, newer) {
		t.Fatalf("legacy fallback replaced newer canonical snapshot: %#v, %v", got, err)
	}
	old.SnapshotAt = newer.SnapshotAt.Add(time.Minute)
	if err := store.SavePublicPricingSnapshot(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	got, err = svc.loadCompatiblePublicPricingSnapshot(context.Background(), config, group, time.Now())
	if err != nil || got == nil || !reflect.DeepEqual(*got, old) {
		t.Fatalf("older canonical snapshot hid newer compatible legacy prices: %#v, %v", got, err)
	}
}

func TestPublicPricingSnapshotGroupNamesRoundTrip(t *testing.T) {
	upstream := newPricingSnapshotUpstream(t)
	upstream.models[22] = []string{"pricing-model-a"}
	svc, db, station := pricingIntegrationService(t, upstream)
	groups := createPricingSnapshotGroups(t, db, station)
	for index, name := range []string{" Fast 1\t", "Fast 1"} {
		groups[index].Name = name
		if err := db.Model(&groups[index]).Update("name", name).Error; err != nil {
			t.Fatal(err)
		}
	}
	store := newMemoryPricingSnapshots()
	svc.publicPricingSnapshotStore = store
	pricingSnapshotGet(t, svc, station.ID)
	first := awaitPricingRefresh(t, svc, station.ID)
	check := func(label string, view PublicModelPricing) {
		t.Helper()
		for _, group := range groups {
			metadata := pricingSnapshotGroup(t, view, group.ID)
			if metadata.Name != group.Name || !metadata.UpdatedAt.Equal(pricingSnapshotGroup(t, first, group.ID).UpdatedAt) {
				t.Fatalf("%s changed group identity/time: %#v", label, metadata)
			}
			price := pricingSnapshotItem(t, view, metadata.Name, "pricing-model-a")
			if price.InputPrice == nil || *price.InputPrice != 1e-6 {
				t.Fatalf("%s lost exact-name group price: %#v", label, price)
			}
		}
	}
	check("fresh", first)
	upstream.modelStatus[11], upstream.modelStatus[22] = http.StatusServiceUnavailable, http.StatusServiceUnavailable
	check("failed refresh", forcePricingSnapshotRefresh(t, svc, station.ID))
	restarted := pricingSnapshotRestart(t, svc, store)
	restarted.StopMonitorBackgroundWork()
	check("restart", pricingSnapshotGet(t, restarted, station.ID))
}

func TestPublicPricingSnapshotLocalClassificationPreservesHistory(t *testing.T) {
	upstream := newPricingSnapshotUpstream(t)
	svc, db, station := pricingIntegrationService(t, upstream)
	groups := createPricingSnapshotGroups(t, db, station)
	groups[1].ModelTypesJSON = `["openai"]`
	if err := db.Model(&groups[1]).Update("model_types_json", groups[1].ModelTypesJSON).Error; err != nil {
		t.Fatal(err)
	}
	store := newMemoryPricingSnapshots()
	svc.publicPricingSnapshotStore = store
	pricingSnapshotGet(t, svc, station.ID)
	first := awaitPricingRefresh(t, svc, station.ID)
	// Simulate the prior release's typed snapshot for B. A's old snapshot used
	// an empty classification, exactly as a newly classified group does today.
	legacy := pricingSnapshotRow(t, store, station.ID, groups[1].ID)
	store.mu.Lock()
	delete(store.rows, store.key(station.ID, groups[1].ID, legacy.ScopeHash))
	legacy.ScopeHash = publicPricingGroupScopeWithModelTypes(station, groups[1], nil, nil)
	store.rows[store.key(station.ID, groups[1].ID, legacy.ScopeHash)] = legacy
	store.mu.Unlock()
	if err := db.Model(&groups[0]).Update("model_types_json", `["grok"]`).Error; err != nil {
		t.Fatal(err)
	}
	restarted := pricingSnapshotRestart(t, svc, store)
	restarted.StopMonitorBackgroundWork()
	current := pricingSnapshotGet(t, restarted, station.ID)
	for index, group := range groups {
		before, after := pricingSnapshotGroup(t, first, group.ID), pricingSnapshotGroup(t, current, group.ID)
		if !after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("classification or legacy restore changed collection time: %#v -> %#v", before, after)
		}
		model := []string{"pricing-model-a", "pricing-model-b"}[index]
		if !reflect.DeepEqual(pricingSnapshotItem(t, current, group.Name, model), pricingSnapshotItem(t, first, group.Name, model)) {
			t.Fatalf("classification or legacy restore changed prices: %#v", current.Items)
		}
	}
	upstream.modelStatus[11], upstream.modelStatus[22] = http.StatusServiceUnavailable, http.StatusServiceUnavailable
	failed, err := svc.buildPublicModelPricing(context.Background(), station.ID)
	if err != nil || failed.DataComplete || !reflect.DeepEqual(failed.Items, first.Items) || !failed.UpdatedAt.Equal(first.UpdatedAt) {
		t.Fatalf("failed refresh lost compatible history after classification: %#v, %v", failed, err)
	}
}
