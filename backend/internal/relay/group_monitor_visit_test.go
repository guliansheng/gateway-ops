package relay

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestPublicMonitorVisitsExpireOnlyExtraWarmup(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	service := &Service{}
	service.rememberPublicMonitorVisit(3, "yesterday", now)
	service.rememberPublicMonitorVisit(3, "24h", now.Add(time.Second))
	service.rememberPublicMonitorVisit(4, "24h", now)
	service.publicMonitorCache = map[string]publicMonitorCacheEntry{
		"3:yesterday": {View: PublicGroupMonitor{StationID: 3, Range: "yesterday", UpdatedAt: now.Add(-time.Hour)}, RetainUntil: now.Add(publicMonitorRetainTTL)},
	}
	original := service.publicMonitorCache["3:yesterday"]
	service.publicMonitorMu.Lock()
	active := service.publicMonitorWarmRangesLocked(3, now.Add(publicMonitorActiveFor-time.Nanosecond))
	other := service.publicMonitorWarmRangesLocked(4, now.Add(time.Second))
	atBoundary := service.publicMonitorWarmRangesLocked(3, now.Add(publicMonitorActiveFor))
	expired := service.publicMonitorWarmRangesLocked(3, now.Add(publicMonitorActiveFor+time.Second))
	service.publicMonitorMu.Unlock()
	if !reflect.DeepEqual(active, []string{"90m", "yesterday", "24h"}) || !reflect.DeepEqual(other, []string{"90m", "24h"}) {
		t.Fatalf("station/range visit isolation: active=%v other=%v", active, other)
	}
	if !reflect.DeepEqual(atBoundary, []string{"90m", "24h"}) || !reflect.DeepEqual(expired, []string{"90m"}) {
		t.Fatalf("extra prewarm did not expire: boundary=%v expired=%v", atBoundary, expired)
	}
	if !reflect.DeepEqual(service.publicMonitorCache["3:yesterday"], original) {
		t.Fatal("visit expiry changed completed projection or its original timestamp")
	}
	// Returning to a range renews scheduling interest, not its capture time.
	service.rememberPublicMonitorVisit(3, "yesterday", now.Add(3*time.Minute))
	service.publicMonitorMu.Lock()
	returned := service.publicMonitorWarmRangesLocked(3, now.Add(3*time.Minute))
	service.publicMonitorMu.Unlock()
	if !reflect.DeepEqual(returned, []string{"90m", "yesterday"}) || !reflect.DeepEqual(service.publicMonitorCache["3:yesterday"], original) {
		t.Fatal("returning viewer did not resume extra prewarming without changing history")
	}
}

func TestPublicMonitorVisitsBoundedAndExistingVisitsRenew(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	service := &Service{}
	for id := 1; id <= publicMonitorCacheEntries; id++ {
		service.rememberPublicMonitorVisit(uint(id), "yesterday", now.Add(time.Duration(id)*time.Millisecond))
	}
	service.rememberPublicMonitorVisit(1, "yesterday", now.Add(time.Second))
	service.rememberPublicMonitorVisit(999, "24h", now.Add(2*time.Second))
	if len(service.publicMonitorVisited) != publicMonitorCacheEntries || !service.publicMonitorVisited["1:yesterday"].Equal(now.Add(time.Second)) {
		t.Fatal("bounded visit set stopped renewing an existing viewer")
	}
	if _, exists := service.publicMonitorVisited["2:yesterday"]; exists {
		t.Fatal("visit capacity did not evict the oldest interest")
	}
	service.rememberPublicMonitorVisit(999, "24h", now.Add(5*time.Minute))
	if len(service.publicMonitorVisited) != 1 || service.publicMonitorVisited[fmt.Sprintf("%d:24h", 999)].IsZero() {
		t.Fatal("expired interests were not pruned without retaining permanent visitors")
	}
}
