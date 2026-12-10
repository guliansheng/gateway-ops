package relay

import "time"

func allPublicPricingGroupsFresh(groups []PublicPricingGroup) bool {
	for _, group := range groups {
		if group.Stale || group.UpdatedAt.IsZero() || group.UpdatedAt.Before(time.Now().Add(-publicModelPricingTTL)) {
			return false
		}
	}
	return true
}

// Skipping an unchanged group must not extend its original sample lifetime.
// A complete mixed-age view expires with its earliest group, not its last write.
func publicPricingViewExpiresAt(view PublicModelPricing, now time.Time) time.Time {
	if !view.DataComplete {
		return now.Add(publicPricingRetryDelay)
	}
	expiresAt := now.Add(publicModelPricingTTL)
	for _, group := range view.PublicGroups {
		if candidate := group.UpdatedAt.Add(publicModelPricingTTL); candidate.Before(expiresAt) {
			expiresAt = candidate
		}
	}
	return expiresAt
}
