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
