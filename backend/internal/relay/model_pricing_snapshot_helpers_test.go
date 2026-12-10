package relay

import (
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestPublicPricingViewExpiresWithEarliestSample(t *testing.T) {
	now := time.Now().UTC()
	older := now.Add(-8 * time.Minute)
	view := PublicModelPricing{
		DataComplete: true,
		PublicGroups: []PublicPricingGroup{
			{ID: 1, UpdatedAt: older},
			{ID: 2, UpdatedAt: now},
		},
	}
	if got, want := publicPricingViewExpiresAt(view, now), older.Add(publicModelPricingTTL); !got.Equal(want) {
		t.Fatalf("updating one group extended another sample: got %s want %s", got, want)
	}
	view.PublicGroups[0].UpdatedAt = now.Add(-publicModelPricingTTL - time.Minute)
	marked := pricingViewMarkPending(view, nil)
	if marked.DataComplete || !marked.Stale {
		t.Fatal("a recent sibling disguised an expired sample")
	}
	if got, want := publicPricingViewExpiresAt(marked, now), now.Add(publicPricingRetryDelay); !got.Equal(want) {
		t.Fatalf("incomplete view lost its bounded retry: got %s want %s", got, want)
	}
}

func TestPublicPricingUnknownCommitAdvancesDependencyEpoch(t *testing.T) {
	svc := &Service{}
	group := storage.RelayGroup{ID: 2, ExternalID: 11, Name: "A", ModelPricingEnabled: true}
	config := publicPricingConfig{
		station: storage.RelayStation{ID: 1, BaseURL: "https://fixture.invalid", APIKeyCipher: "fixture-cipher"},
		groups:  []storage.RelayGroup{group},
		scopes:  map[uint]string{group.ID: "original-price-scope"},
	}
	original := svc.observePublicPricingDependencies(config)[group.ID]
	svc.invalidatePublicPricingDependencies(config.station.ID)
	restored := svc.observePublicPricingDependencies(config)[group.ID]
	if restored.Price != original.Price || restored.Directory != original.Directory {
		t.Fatal("fixture did not return to the exact same inputs")
	}
	if pricingDependencyKey(restored) == pricingDependencyKey(original) || pricingDirectoryKey(restored) == pricingDirectoryKey(original) {
		t.Fatal("an unobservable intervening commit resurrected an old request or directory")
	}
}
