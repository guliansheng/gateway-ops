package relay

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func pricingSyncInputFixture() (publicPricingConfig, []remoteGroup, []remoteAccount) {
	station := storage.RelayStation{ID: 1, BaseURL: "https://pricing.fixture.test", APIKeyCipher: "fake-cipher"}
	groups := []storage.RelayGroup{{ID: 2, ExternalID: 11, Name: "A\t", Status: "active", Platform: "openai", ModelPricingEnabled: true, RateMultiplier: 1}}
	channels := []storage.RelayChannel{{ID: 3, ExternalID: 21, Name: "fixture-channel", Status: "active", PricingJSON: `{}`}}
	links := []storage.RelayChannelGroup{{RelayChannelID: 3, RelayGroupID: 2}}
	config := publicPricingConfig{station: station, groups: groups, channels: channels, links: links}
	config.scopes = map[uint]string{2: publicPricingGroupScope(station, groups[0], channels, links)}
	parent := int64(12)
	remoteGroups := []remoteGroup{{ID: 11, ModelAllowlist: remoteGroupModelAllowlist{Enabled: true, Models: []string{"model-b", "model-a"}}}}
	accounts := []remoteAccount{
		{ID: 11, ParentAccountID: &parent, Platform: "openai", Type: "apikey", Status: "active", Schedulable: true, GroupIDs: []int64{99, 11, 11}, Credentials: remoteAccountCredentials{BaseURL: "https://provider.fixture.test", Raw: map[string]any{"model_mapping": map[string]any{"alias": "model-a"}, "access_token": "fixture-token"}}},
		{ID: 12, Platform: "openai", Type: "oauth", Status: "active", Schedulable: true, Credentials: remoteAccountCredentials{Raw: map[string]any{"model_mapping": map[string]any{"parent-alias": "model-b"}}}},
		{ID: 13, Platform: "openai", Type: "apikey", Status: "active", Schedulable: true, GroupIDs: []int64{99}},
	}
	return config, remoteGroups, accounts
}

func TestPublicPricingSyncInputStableInventory(t *testing.T) {
	config, groups, accounts := pricingSyncInputFixture()
	before := publicPricingSyncInput(config, groups, accounts)
	at := time.Now()
	accounts[0].Name, accounts[0].Concurrency, accounts[0].CurrentConcurrency, accounts[0].Priority = "renamed", 30, 9, 20
	accounts[0].LastUsedAt, accounts[0].CreatedAt, accounts[0].RateMultiplier = &at, &at, floatPointer(.3)
	accounts[0].Extra = map[string]any{"upstream_billing_probe": map[string]any{"status": "ok"}, "cache_hit_rate": .5}
	accounts[0].Credentials.Raw["access_token"] = "rotated-fixture-token"
	accounts[0].GroupIDs = []int64{11, 99}
	accounts[2].Status = "inactive" // unrelated private account
	accounts[2].Credentials.Raw = map[string]any{"model_mapping": map[string]any{"private": "changed"}}
	groups[0].ModelAllowlist.Models = []string{" MODEL-A ", "model-b", "model-a"}
	config.groups[0].SyncedAt, config.groups[0].SortOrder, config.groups[0].ModelTypesJSON = at, 55, `["claude"]`
	config.scopes[2] = publicPricingGroupScope(config.station, config.groups[0], config.channels, config.links)
	accounts[0], accounts[2] = accounts[2], accounts[0]
	if after := publicPricingSyncInput(config, groups, accounts); before != after {
		t.Fatal("inventory telemetry, token rotation, local classification or ordering invalidated pricing")
	}
}

func TestPublicPricingSyncInputTracksDependencies(t *testing.T) {
	changes := map[string]func(*publicPricingConfig, []remoteGroup, []remoteAccount){
		"group-rate": func(c *publicPricingConfig, _ []remoteGroup, _ []remoteAccount) { c.groups[0].RateMultiplier = 2 },
		"group-name": func(c *publicPricingConfig, _ []remoteGroup, _ []remoteAccount) { c.groups[0].Name = "A" },
		"group-image": func(c *publicPricingConfig, _ []remoteGroup, _ []remoteAccount) {
			c.groups[0].ImagePrice1K = floatPointer(.2)
		},
		"source": func(c *publicPricingConfig, _ []remoteGroup, _ []remoteAccount) {
			c.station.BaseURL = "https://other.fixture.test"
		},
		"credential": func(c *publicPricingConfig, _ []remoteGroup, _ []remoteAccount) {
			c.station.APIKeyCipher = "different-fake-cipher"
		},
		"channel-price": func(c *publicPricingConfig, _ []remoteGroup, _ []remoteAccount) {
			c.channels[0].PricingJSON = `{"restrict_models":true}`
		},
		"channel-link": func(c *publicPricingConfig, _ []remoteGroup, _ []remoteAccount) { c.links = nil },
		"allowlist": func(_ *publicPricingConfig, g []remoteGroup, _ []remoteAccount) {
			g[0].ModelAllowlist.Models = []string{"other-model"}
		},
		"mapping": func(_ *publicPricingConfig, _ []remoteGroup, a []remoteAccount) {
			a[0].Credentials.Raw["model_mapping"] = map[string]any{"alias": "different"}
		},
		"parent-mapping": func(_ *publicPricingConfig, _ []remoteGroup, a []remoteAccount) {
			a[1].Credentials.Raw["model_mapping"] = map[string]any{"parent-alias": "different"}
		},
		"account-source": func(_ *publicPricingConfig, _ []remoteGroup, a []remoteAccount) {
			a[0].Credentials.BaseURL = "https://other-provider.fixture.test"
		},
		"account-group":       func(_ *publicPricingConfig, _ []remoteGroup, a []remoteAccount) { a[0].GroupIDs = []int64{99} },
		"account-status":      func(_ *publicPricingConfig, _ []remoteGroup, a []remoteAccount) { a[0].Status = "inactive" },
		"account-schedulable": func(_ *publicPricingConfig, _ []remoteGroup, a []remoteAccount) { a[0].Schedulable = false },
		"account-platform":    func(_ *publicPricingConfig, _ []remoteGroup, a []remoteAccount) { a[0].Platform = "antigravity" },
		"account-type":        func(_ *publicPricingConfig, _ []remoteGroup, a []remoteAccount) { a[0].Type = "oauth" },
		"account-mixed": func(_ *publicPricingConfig, _ []remoteGroup, a []remoteAccount) {
			a[0].Extra = map[string]any{"mixed_scheduling": true}
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			config, groups, accounts := pricingSyncInputFixture()
			before := publicPricingSyncInput(config, groups, accounts)
			change(&config, groups, accounts)
			config.scopes[2] = publicPricingGroupScope(config.station, config.groups[0], config.channels, config.links)
			if publicPricingSyncInput(config, groups, accounts) == before {
				t.Fatal("pricing dependency change did not invalidate collection")
			}
		})
	}
}

// All API routes, credentials and data are fixtures. The database helper insists
// on an explicit disposable loopback PostgreSQL and migrates its own schema.
type pricingSyncUpstream struct {
	t       *testing.T
	mu      sync.Mutex
	group   remoteGroup
	account remoteAccount
	channel remoteChannel
	gate    *pricingSafetyRequestGate
}

func newPricingSyncUpstream(t *testing.T) *pricingSyncUpstream {
	return &pricingSyncUpstream{t: t,
		group:   remoteGroup{ID: 11, Name: "A\t", Status: "active", Platform: "openai", RateMultiplier: 1},
		account: remoteAccount{ID: 11, Name: "fixture-account", Status: "active", Platform: "openai", Type: "apikey", Schedulable: true, GroupIDs: []int64{11}, Credentials: remoteAccountCredentials{BaseURL: "https://provider.fixture.test", Raw: map[string]any{"model_mapping": map[string]any{"alias": "pricing-model-a"}}}},
		channel: remoteChannel{ID: 21, Name: "fixture-channel", Status: "active", GroupIDs: []int64{11}},
	}
}

func (f *pricingSyncUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		f.t.Errorf("pricing sync issued non-read-only fixture request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	group, account, channel, gate := f.group, f.account, f.channel, f.gate
	f.mu.Unlock()
	if gate != nil && gate.matches(r) {
		gate.startedOnce.Do(func() { close(gate.started) })
		select {
		case <-gate.release:
		case <-r.Context().Done():
			return
		}
	}
	switch r.URL.Path {
	case "/api/v1/admin/groups/all":
		stationWorkRespond(w, []remoteGroup{group})
	case "/api/v1/admin/channels":
		stationWorkRespond(w, map[string]any{"items": []remoteChannel{channel}, "pages": 1})
	case "/api/v1/admin/accounts":
		// The credential hash must see model mappings from the real JSON path.
		stationWorkRespond(w, map[string]any{"items": []any{map[string]any{
			"id": account.ID, "name": account.Name, "status": account.Status, "platform": account.Platform,
			"type": account.Type, "schedulable": account.Schedulable, "group_ids": account.GroupIDs,
			"current_concurrency": account.CurrentConcurrency, "last_used_at": account.LastUsedAt,
			"credentials": map[string]any{"base_url": account.Credentials.BaseURL, "model_mapping": account.Credentials.Raw["model_mapping"]}, "extra": account.Extra,
		}}, "pages": 1})
	case "/api/v1/admin/groups/11/api-keys":
		stationWorkRespond(w, map[string]any{"items": []any{map[string]any{"key": "fixture-group-11", "status": "active", "group_id": 11, "user": map[string]any{"role": "admin"}}}, "pages": 1})
	case "/v1/models":
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"pricing-model-a"}]}`)
	case "/api/v1/admin/channels/model-pricing":
		stationWorkRespond(w, map[string]any{"found": true, "billing_mode": "token", "input_price": .000001, "output_price": .000003})
	default:
		f.t.Errorf("unexpected pricing sync fixture route %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func pricingSyncService(t *testing.T, upstream *pricingSyncUpstream) *stationWorkPGFixture {
	t.Helper()
	f := newStationWorkPGFixture(t, upstream.ServeHTTP)
	f.svc.StopMonitorBackgroundWork() // Isolate inventory + explicit price collection from optional telemetry.
	f.svc.client.Transport = pricingMetadataTestTransport{base: f.svc.client.Transport}
	f.svc.EnablePublicPricingSnapshotPersistence()
	return f
}

func pricingSyncRun(t *testing.T, f *stationWorkPGFixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := f.svc.SyncSnapshot(ctx, f.station.ID); err != nil {
		t.Fatal(err)
	}
}

func pricingSyncRevision(svc *Service, station uint) uint64 {
	svc.publicPricingMu.Lock()
	defer svc.publicPricingMu.Unlock()
	return svc.publicPricingRevisions[station]
}

func TestPublicPricingSyncPostgresPreservesCollectionAndCache(t *testing.T) {
	for _, kind := range []string{"models", "price"} {
		t.Run(kind, func(t *testing.T) {
			upstream := newPricingSyncUpstream(t)
			f := pricingSyncService(t, upstream)
			pricingSyncRun(t, f)
			revision := pricingSyncRevision(f.svc, f.station.ID)
			gate := &pricingSafetyRequestGate{kind: kind, started: make(chan struct{}), release: make(chan struct{})}
			t.Cleanup(gate.unblock)
			upstream.mu.Lock()
			upstream.gate = gate
			upstream.mu.Unlock()
			type result struct {
				view PublicModelPricing
				err  error
			}
			done := make(chan result, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			go func() { view, err := f.svc.buildPublicModelPricing(ctx, f.station.ID); done <- result{view, err} }()
			awaitPricingSnapshotSignal(t, gate.started)
			for pass := 0; pass < 3; pass++ {
				upstream.mu.Lock()
				at := time.Now()
				upstream.account.CurrentConcurrency++
				upstream.account.LastUsedAt = &at
				upstream.account.Extra = map[string]any{"upstream_billing_probe": map[string]any{"status": "ok", "data": map[string]any{"resolved_rate_multiplier": .2, "observed_at": at.Format(time.RFC3339Nano)}}}
				upstream.mu.Unlock()
				pricingSyncRun(t, f)
				if pricingSyncRevision(f.svc, f.station.ID) != revision {
					t.Fatal("unchanged inventory invalidated a price collection in flight")
				}
			}
			gate.unblock()
			var first PublicModelPricing
			select {
			case got := <-done:
				if got.err != nil || !got.view.DataComplete || len(got.view.Items) != 1 {
					t.Fatalf("collection spanning syncs did not publish: %#v %v", got.view, got.err)
				}
				first = got.view
			case <-ctx.Done():
				t.Fatal("collection did not finish after ordinary syncs")
			}
			group := first.PublicGroups[0]
			row, err := f.svc.stations.LoadPublicPricingSnapshot(ctx, f.station.ID, group.ID, first.GroupScopes[group.ID], time.Now())
			if err != nil || row == nil || !row.SnapshotAt.Equal(group.UpdatedAt.Truncate(time.Microsecond)) {
				t.Fatalf("completed pricing was not persisted: row=%#v err=%v", row, err)
			}
			deadline := time.Now().Add(time.Hour)
			f.svc.publicPricingMu.Lock()
			f.svc.publicPricingCache[f.station.ID] = publicModelPricingCacheEntry{View: first, ExpiresAt: deadline, SnapshotLoaded: true}
			f.svc.publicPricingRefreshes = map[uint]*publicPricingRefresh{f.station.ID: {nextAttempt: deadline}}
			f.svc.publicPricingMu.Unlock()
			pricingSyncRun(t, f)
			f.svc.publicPricingMu.Lock()
			cached := f.svc.publicPricingCache[f.station.ID]
			next := f.svc.publicPricingRefreshes[f.station.ID].nextAttempt
			f.svc.publicPricingMu.Unlock()
			if !reflect.DeepEqual(cached.View, first) || !cached.ExpiresAt.Equal(deadline) || !next.Equal(deadline) {
				t.Fatal("ordinary sync cleared the confirmed cache, sample time or retry deadline")
			}
		})
	}
}

func TestPublicPricingSyncPostgresRejectsChangedDependencies(t *testing.T) {
	for _, change := range []string{"rate", "name", "channel-price", "allowlist", "model-mapping", "account-group", "schedulable"} {
		t.Run(change, func(t *testing.T) {
			upstream := newPricingSyncUpstream(t)
			f := pricingSyncService(t, upstream)
			pricingSyncRun(t, f)
			revision := pricingSyncRevision(f.svc, f.station.ID)
			gate := &pricingSafetyRequestGate{kind: "price", started: make(chan struct{}), release: make(chan struct{})}
			t.Cleanup(gate.unblock)
			upstream.mu.Lock()
			upstream.gate = gate
			upstream.mu.Unlock()
			done := make(chan error, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			go func() { _, err := f.svc.buildPublicModelPricing(ctx, f.station.ID); done <- err }()
			awaitPricingSnapshotSignal(t, gate.started)
			upstream.mu.Lock()
			switch change {
			case "rate":
				upstream.group.RateMultiplier = 2
			case "name":
				upstream.group.Name = "renamed"
			case "channel-price":
				upstream.channel.RestrictModels = true
			case "allowlist":
				upstream.group.ModelAllowlist = remoteGroupModelAllowlist{Enabled: true, Models: []string{"different"}}
			case "model-mapping":
				upstream.account.Credentials.Raw = map[string]any{"model_mapping": map[string]any{"alias": "different"}}
			case "account-group":
				upstream.account.GroupIDs = nil
			case "schedulable":
				upstream.account.Schedulable = false
			}
			upstream.mu.Unlock()
			pricingSyncRun(t, f)
			if pricingSyncRevision(f.svc, f.station.ID) != revision+1 {
				t.Fatal("changed pricing dependency did not advance revision")
			}
			gate.unblock()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), "public pricing configuration changed during collection") {
					t.Fatalf("old dependency collection was not rejected: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("obsolete collection did not finish")
			}
			var count int64
			if err := f.db.Model(&storage.RelayPublicPricingSnapshot{}).Where("relay_station_id = ?", f.station.ID).Count(&count).Error; err != nil || count != 0 {
				t.Fatalf("obsolete collection saved snapshot: count=%d err=%v", count, err)
			}
		})
	}
}

// Exercise the JSON shape consumed by ordinary inventory sync.
func TestPublicPricingSyncAllowlistJSON(t *testing.T) {
	var group remoteGroup
	if err := json.Unmarshal([]byte(`{"id":11,"model_allowlist":{"enabled":true,"models":["fixture-*"]}}`), &group); err != nil || !group.ModelAllowlist.Enabled || !reflect.DeepEqual(group.ModelAllowlist.Models, []string{"fixture-*"}) {
		t.Fatalf("group allowlist dependency was not decoded: %#v %v", group.ModelAllowlist, err)
	}
}
