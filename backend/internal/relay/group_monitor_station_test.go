package relay

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

func seedStationMonitorWindows(service *Service, baseURL string, now time.Time) ([]storage.RelayGroup, []int, monitorWindowConfig) {
	config, _ := monitorWindowConfigFor("90m")
	groups := make([]storage.RelayGroup, monitorStationMinGroups)
	monitored := make([]int, len(groups))
	for index := range groups {
		groupID := int64(index + 1)
		groups[index] = storage.RelayGroup{ExternalID: groupID, MonitorEnabled: true}
		monitored[index] = index
		for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
			events := []monitorEvent{{groupID: groupID, rowID: groupID, requestID: "old", createdAt: now.Add(-30 * time.Minute), success: kind == monitorFetchUsage}}
			service.storeMonitorWindow(monitorWindowCacheKey(baseURL, "fixture-key", groupID, kind, config.key), monitorWindowSnapshot{Start: monitorWindowStart(now, config), End: now, FullReadAt: now, Events: events})
		}
	}
	return groups, monitored, config
}

func TestMonitorStationDeltaSharesTwoReadsAndPreservesGroupIdentity(t *testing.T) {
	now := time.Date(2026, 11, 30, 4, 3, 0, 0, time.UTC)
	current := now.Add(30 * time.Second)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Query().Has("group_id") {
			t.Errorf("station delta sent group filter %q", r.URL.Query().Get("group_id"))
		}
		if r.URL.Path == "/api/v1/admin/ops/request-errors" {
			if r.URL.Query().Get("start_time") != now.Add(-monitorWindowOverlap).Format(time.RFC3339Nano) {
				t.Errorf("incorrect shared overlap %s", r.URL.Query().Get("start_time"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": remoteRequestErrorPage{Total: 0}})
			return
		}
		page := remoteUsagePage{Page: 1, Pages: 1, PageSize: 1000}
		for groupID := int64(1); groupID <= monitorStationMinGroups; groupID++ {
			// Different groups may contain the same request/client and row IDs.
			page.Items = append(page.Items, remoteUsage{ID: 99, GroupID: groupID, RequestID: "shared-request", ClientRequestID: "shared-client", CreatedAt: current.Add(-time.Second).Format(time.RFC3339Nano), Stream: true, InputTokens: 1000, CacheReadTokens: 9000})
		}
		page.Items = append(page.Items, remoteUsage{ID: 100, GroupID: 999, CreatedAt: current.Add(-2 * time.Second).Format(time.RFC3339Nano)})
		page.Total = len(page.Items)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	groups, monitored, config := seedStationMonitorWindows(service, server.URL, now)
	results, done := service.fetchMonitorStationDeltas(context.Background(), server.URL, "fixture-key", groups, monitored, current, config)
	if !done[monitorFetchUsage] || !done[monitorFetchErrors] || requests.Load() != 2 || len(results) != len(groups)*2 {
		t.Fatalf("shared reads: done=%v requests=%d results=%d", done, requests.Load(), len(results))
	}
	for _, result := range results {
		groupID := groups[result.index].ExternalID
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.kind == monitorFetchUsage {
			if len(result.usage) != 2 || result.usage[1].groupID != groupID || result.usage[1].requestID != "shared-request" {
				t.Fatalf("cross-group attribution lost: group=%d events=%#v", groupID, result.usage)
			}
		}
		cached := service.monitorWindows[monitorWindowCacheKey(server.URL, "fixture-key", groupID, result.kind, config.key)]
		if !cached.End.Equal(current) || !cached.FullReadAt.Equal(now) {
			t.Fatalf("incremental coverage changed full refresh: %+v", cached)
		}
	}
	if len(service.monitorWindows) != len(groups)*2 {
		t.Fatal("station delta stored another copy of the raw station window")
	}
}

func TestMonitorStationColdSharesPagedHistoryAndOnlyCachesMonitoredGroups(t *testing.T) {
	const total = 75_500
	now := time.Date(2026, 11, 30, 4, 3, 0, 0, time.UTC)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Query().Has("group_id") {
			t.Error("cold station history was read per group")
		}
		if r.URL.Path == "/api/v1/admin/ops/request-errors" {
			config, _ := monitorWindowConfigFor("90m")
			if r.URL.Query().Get("start_time") != monitorWindowStart(now, config).Format(time.RFC3339Nano) {
				t.Error("cold error history inherited an overlap")
			}
			_, _ = w.Write([]byte(`{"data":{"items":[],"total":0}}`))
			return
		}
		pageNumber, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pageSize := monitorWindowPageSize
		reported := min(total, pageNumber*pageSize+1)
		page := remoteUsagePage{Page: pageNumber, PageSize: pageSize, Total: reported, Pages: (reported + pageSize - 1) / pageSize}
		for index := (pageNumber - 1) * pageSize; index < min(total, pageNumber*pageSize); index++ {
			groupID := int64(index%monitorStationMinGroups + 1)
			if index%10 == 0 {
				groupID = 999
			}
			page.Items = append(page.Items, remoteUsage{ID: int64(index + 1), GroupID: groupID, RequestID: fmt.Sprintf("row-%d", index), CreatedAt: now.Add(-time.Duration(index) * time.Millisecond).Format(time.RFC3339Nano)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
	}))
	defer server.Close()
	// Exercise paged history/correct attribution without a production pacing
	// wall clock; real-HTTP budget tests cover the send interval separately.
	service := &Service{client: server.Client(), adminReadInterval: time.Nanosecond}
	groups := make([]storage.RelayGroup, monitorStationMinGroups)
	monitored := make([]int, len(groups))
	for index := range groups {
		groups[index] = storage.RelayGroup{ExternalID: int64(index + 1), MonitorEnabled: true}
		monitored[index] = index
	}
	config, _ := monitorWindowConfigFor("90m")
	results, done := service.fetchMonitorStationDeltas(context.Background(), server.URL, "fixture-key", groups, monitored, now, config)
	if !done[0] || !done[1] || requests.Load() < 77 || requests.Load() > 79 || len(results) != len(groups)*2 {
		t.Fatalf("cold history: done=%v requests=%d results=%d", done, requests.Load(), len(results))
	}
	count := 0
	for _, result := range results {
		if result.err != nil {
			t.Fatal(result.err)
		}
		for _, event := range result.usage {
			if event.groupID != groups[result.index].ExternalID {
				t.Fatal("cold history crossed groups")
			}
			count++
		}
	}
	if count != total-total/10 || len(service.monitorWindows) != len(groups)*2 {
		t.Fatalf("unmonitored rows retained or coverage omitted: events=%d snapshots=%d", count, len(service.monitorWindows))
	}
	for _, snapshot := range service.monitorWindows {
		if !snapshot.End.Equal(now) || !snapshot.FullReadAt.Equal(now) {
			t.Fatal("cold full coverage was not established")
		}
	}
}

func TestMonitorStationDeltaRejectsUnknownRawGroupBeforeFiltering(t *testing.T) {
	now := time.Date(2026, 11, 30, 4, 3, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/admin/usage" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": remoteUsagePage{Total: 1, Items: []remoteUsage{{ID: 1, CreatedAt: now.Format(time.RFC3339Nano)}}}})
		} else {
			// This row would be excluded by the client-error filter, but a missing
			// attribution still must not establish empty complete group coverage.
			_ = json.NewEncoder(w).Encode(map[string]any{"data": remoteRequestErrorPage{Total: 1, Items: []remoteRequestError{{ID: 1, CreatedAt: now.Format(time.RFC3339Nano), ErrorOwner: "client"}}}})
		}
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	groups, monitored, config := seedStationMonitorWindows(service, server.URL, now)
	results, done := service.fetchMonitorStationDeltas(context.Background(), server.URL, "fixture-key", groups, monitored, now.Add(time.Second), config)
	if done[0] || done[1] || len(results) != 0 {
		t.Fatalf("unknown attribution claimed coverage: done=%v results=%d", done, len(results))
	}
	for _, snapshot := range service.monitorWindows {
		if !snapshot.End.Equal(now) {
			t.Fatal("compatibility fallback advanced a watermark")
		}
	}
}

func TestMonitorStationColdAndDeltaKindsKeepIndependentCoverage(t *testing.T) {
	now := time.Date(2026, 11, 30, 4, 3, 0, 0, time.UTC)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"data":{"items":[],"total":0}}`))
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	groups, monitored, config := seedStationMonitorWindows(service, server.URL, now)
	delete(service.monitorWindows, monitorWindowCacheKey(server.URL, "fixture-key", 1, monitorFetchUsage, config.key))
	current := now.Add(time.Second)
	results, done := service.fetchMonitorStationDeltas(context.Background(), server.URL, "fixture-key", groups, monitored, current, config)
	if !done[monitorFetchUsage] || !done[monitorFetchErrors] || requests.Load() != 2 || len(results) != len(groups)*2 {
		t.Fatalf("mixed coverage: done=%v requests=%d results=%d", done, requests.Load(), len(results))
	}
	for _, group := range groups {
		usage := service.monitorWindows[monitorWindowCacheKey(server.URL, "fixture-key", group.ExternalID, monitorFetchUsage, config.key)]
		failures := service.monitorWindows[monitorWindowCacheKey(server.URL, "fixture-key", group.ExternalID, monitorFetchErrors, config.key)]
		if len(usage.Events) != 0 || !usage.FullReadAt.Equal(current) || len(failures.Events) != 1 || !failures.FullReadAt.Equal(now) {
			t.Fatal("full reread did not replace stale rows independently of the error overlap")
		}
	}
	// New ranges/credentials must read their entire window instead of inheriting
	// the old per-group events or full-read anchor.
	otherRange, _ := monitorWindowConfigFor("24h")
	for index, scope := range []struct {
		key    string
		config monitorWindowConfig
	}{{"fixture-key", otherRange}, {"other-key", config}} {
		_, done = service.fetchMonitorStationDeltas(context.Background(), server.URL, scope.key, groups, monitored, current.Add(time.Second), scope.config)
		if !done[0] || !done[1] || requests.Load() != int32(4+index*2) {
			t.Fatal("new scope was not read independently")
		}
		for _, group := range groups {
			for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
				cached := service.monitorWindows[monitorWindowCacheKey(server.URL, scope.key, group.ExternalID, kind, scope.config.key)]
				if len(cached.Events) != 0 || !cached.FullReadAt.Equal(current.Add(time.Second)) {
					t.Fatal("scope inherited previous coverage")
				}
			}
		}
	}
	// Advance the wall-clock task-result TTL as well as the simulated window.
	service.monitorBootstrapMu.Lock()
	for _, job := range service.monitorBootstraps {
		job.finished = time.Now().Add(-monitorBootstrapResultTTL - time.Second)
	}
	service.monitorBootstrapMu.Unlock()
	refreshed := current.Add(monitorWindowFullRefresh)
	_, done = service.fetchMonitorStationDeltas(context.Background(), server.URL, "fixture-key", groups, monitored, refreshed, config)
	if !done[0] || !done[1] || requests.Load() != 8 {
		t.Fatal("full refresh was bypassed")
	}
	for _, group := range groups {
		for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
			cached := service.monitorWindows[monitorWindowCacheKey(server.URL, "fixture-key", group.ExternalID, kind, config.key)]
			if len(cached.Events) != 0 || !cached.FullReadAt.Equal(refreshed) {
				t.Fatal("periodic full read retained deleted rows")
			}
		}
	}
}

func TestMonitorStationDeltaUnequalCoverageUsesOldestWatermark(t *testing.T) {
	now := time.Date(2026, 11, 30, 4, 3, 0, 0, time.UTC)
	oldest := now.Add(-3 * time.Minute)
	var errorReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/admin/ops/request-errors" {
			errorReads.Add(1)
			if r.URL.Query().Get("start_time") != oldest.Add(-monitorWindowOverlap).Format(time.RFC3339Nano) {
				t.Errorf("oldest coverage gap skipped: %s", r.URL.Query().Get("start_time"))
			}
			page := remoteRequestErrorPage{Total: 1, Items: []remoteRequestError{{ID: 2, GroupID: 1, RequestID: "late", CreatedAt: now.Add(-7 * time.Minute).Format(time.RFC3339Nano), ErrorOwner: "provider", StatusCode: 502, Message: "fixture upstream failure"}}}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
			return
		}
		_, _ = w.Write([]byte(`{"data":{"items":[],"total":0}}`))
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	groups, monitored, config := seedStationMonitorWindows(service, server.URL, now)
	cacheKey := monitorWindowCacheKey(server.URL, "fixture-key", 1, monitorFetchErrors, config.key)
	snapshot := service.monitorWindows[cacheKey]
	snapshot.End, snapshot.FullReadAt = oldest, oldest
	service.monitorWindows[cacheKey] = snapshot
	results, done := service.fetchMonitorStationDeltas(context.Background(), server.URL, "fixture-key", groups, monitored, now.Add(time.Second), config)
	if !done[0] || !done[1] || errorReads.Load() != 1 {
		t.Fatalf("unequal coverage not read: %v", done)
	}
	foundLate := false
	for _, result := range results {
		if result.index == 0 && result.kind == monitorFetchErrors {
			for _, event := range result.errors {
				if event.requestID == "late" {
					foundLate = true
				}
			}
		}
	}
	if !foundLate || !service.monitorWindows[cacheKey].FullReadAt.Equal(oldest) {
		t.Fatal("late event or independent full-read anchor lost")
	}
}

func TestMonitorStationDeltaUnmonitoredPaginationDoesNotEstablishCoverage(t *testing.T) {
	now := time.Date(2026, 11, 30, 4, 3, 0, 0, time.UTC)
	var usageReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/admin/usage" {
			id := usageReads.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": remoteUsagePage{Total: 1_000_000, Pages: 1_000_000, Items: []remoteUsage{{ID: int64(id), GroupID: 999, CreatedAt: now.Format(time.RFC3339Nano)}}}})
			return
		}
		_, _ = w.Write([]byte(`{"data":{"items":[],"total":0}}`))
	}))
	defer server.Close()
	// Exhaust the page budget rather than the pacing wall clock; real-HTTP
	// budget tests cover the production send interval separately.
	service := &Service{client: server.Client(), adminReadInterval: time.Nanosecond}
	groups, monitored, config := seedStationMonitorWindows(service, server.URL, now)
	results, done := service.fetchMonitorStationDeltas(context.Background(), server.URL, "fixture-key", groups, monitored, now.Add(time.Second), config)
	if done[monitorFetchUsage] || !done[monitorFetchErrors] || usageReads.Load() != monitorWindowMaxPages || len(results) != len(groups) {
		t.Fatalf("unmonitored pagination claimed completeness: done=%v reads=%d results=%d", done, usageReads.Load(), len(results))
	}
	for index := range groups {
		cached := service.monitorWindows[monitorWindowCacheKey(server.URL, "fixture-key", groups[index].ExternalID, monitorFetchUsage, config.key)]
		if !cached.End.Equal(now) || !cached.FullReadAt.Equal(now) || len(cached.Events) != 1 {
			t.Fatal("incomplete station read changed known usage")
		}
	}
}

func TestMonitorStationBackgroundPaginationLimitDoesNotRestartPerGroup(t *testing.T) {
	now := time.Date(2026, 11, 30, 4, 3, 0, 0, time.UTC)
	var usageReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/admin/usage" {
			id := usageReads.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": remoteUsagePage{Total: 1_000_000, Pages: 1_000_000, Items: []remoteUsage{{ID: int64(id), GroupID: 999, CreatedAt: now.Format(time.RFC3339Nano)}}}})
			return
		}
		_, _ = w.Write([]byte(`{"data":{"items":[],"total":0}}`))
	}))
	defer server.Close()
	service := &Service{client: server.Client(), adminReadInterval: time.Nanosecond}
	groups, monitored, config := seedStationMonitorWindows(service, server.URL, now)
	var scopedFallbacks atomic.Int32
	ctx := context.WithValue(context.Background(), monitorBackgroundCollectionKey{}, true)
	ctx = context.WithValue(ctx, monitorGroupScheduleKey{}, monitorGroupScheduleFunc(func(int, monitorFetchKind) {
		scopedFallbacks.Add(1)
	}))
	results, done := service.fetchMonitorStationDeltas(ctx, server.URL, "fixture-key", groups, monitored, now.Add(time.Second), config)
	if done[monitorFetchUsage] || !done[monitorFetchErrors] || usageReads.Load() != monitorBackgroundMaxPages || len(results) != len(groups)*2 {
		t.Fatalf("bounded background scan did not preserve partial completeness: done=%v reads=%d results=%d", done, usageReads.Load(), len(results))
	}
	if scopedFallbacks.Load() != 0 {
		t.Fatalf("pagination limit restarted %d group-scoped scans", scopedFallbacks.Load())
	}
	for _, result := range results {
		if result.kind == monitorFetchUsage && monitorCollectionIssue(result.err) != "pagination_limit" {
			t.Fatalf("usage result lost incomplete reason: %q", monitorCollectionIssue(result.err))
		}
	}
}

func TestPublicMonitorStationDeltaFallsBackToGroupScopedMissingAttribution(t *testing.T) {
	cipher, err := crypto.NewCipher("offline-station-monitor-fixture")
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := cipher.Encrypt("fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	var globalReads, groupReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.Query().Has("group_id") {
			globalReads.Add(1)
			// An older compatible source omits group attribution in the global list.
			_, _ = fmt.Fprintf(w, `{"data":{"items":[{"id":99,"created_at":%q}],"total":1}}`, now.Format(time.RFC3339Nano))
			return
		}
		groupReads.Add(1)
		_, _ = w.Write([]byte(`{"data":{"items":[],"total":0}}`))
	}))
	defer server.Close()
	rows := make([][]driver.Value, monitorStationMinGroups)
	for index := range rows {
		rows[index] = []driver.Value{int64(index + 1), int64(1), int64(index + 1), "Fixture group", "active", true}
	}
	repo, _ := newDegradationRunSQL(t,
		degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id", "name", "base_url", "api_key_cipher"}, rows: [][]driver.Value{{int64(1), "Fixture station", server.URL, ciphertext}}},
		degradationRunSQLStep{contains: `FROM "relay_groups"`, columns: []string{"id", "relay_station_id", "external_id", "name", "status", "monitor_enabled"}, rows: rows},
	)
	service := NewService(repo, cipher)
	seedStationMonitorWindows(service, server.URL, now.Add(-time.Second))
	view, err := service.PublicGroupMonitorForRange(context.Background(), 1, "90m")
	if err != nil || globalReads.Load() != 2 || groupReads.Load() != monitorStationMinGroups*2 || len(view.Groups) != monitorStationMinGroups {
		t.Fatalf("group fallback: global=%d groups=%d err=%v view=%d", globalReads.Load(), groupReads.Load(), err, len(view.Groups))
	}
	for _, group := range view.Groups {
		if !group.DataComplete {
			t.Fatal("valid per-group fallback remained incomplete")
		}
	}
}

func TestPublicMonitorStationDeltaSeparatesCacheCoverageFromErrorQuota(t *testing.T) {
	cipher, err := crypto.NewCipher("offline-station-monitor-mixed-fixture")
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := cipher.Encrypt("fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	usageWritten := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/admin/usage" {
			_, _ = w.Write([]byte(`{"data":{"items":[],"total":0}}`))
			close(usageWritten)
			return
		}
		<-usageWritten
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	rows := make([][]driver.Value, monitorStationMinGroups)
	for index := range rows {
		rows[index] = []driver.Value{int64(index + 1), int64(1), int64(index + 1), "Fixture group", "active", true}
	}
	repo, _ := newDegradationRunSQL(t,
		degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id", "name", "base_url", "api_key_cipher"}, rows: [][]driver.Value{{int64(1), "Fixture station", server.URL, ciphertext}}},
		degradationRunSQLStep{contains: `FROM "relay_groups"`, columns: []string{"id", "relay_station_id", "external_id", "name", "status", "monitor_enabled"}, rows: rows},
	)
	service := NewService(repo, cipher)
	groups, _, config := seedStationMonitorWindows(service, server.URL, now.Add(-time.Second))
	for _, group := range groups {
		cacheKey := monitorWindowCacheKey(server.URL, "fixture-key", group.ExternalID, monitorFetchUsage, config.key)
		cached := service.monitorWindows[cacheKey]
		cached.Events[0].inputTokens, cached.Events[0].cacheReadTokens = 10_000_000, 10_000_000
		service.monitorWindows[cacheKey] = cached
	}
	view, err := service.PublicGroupMonitorForRange(context.Background(), 1, "90m")
	if err != nil || len(view.Groups) != monitorStationMinGroups {
		t.Fatalf("mixed station result: %v", err)
	}
	for _, group := range view.Groups {
		if group.DataComplete || group.CollectionIssue != "rate_limited" || group.CacheSampleStatus == cacheSampleStatusIncomplete {
			t.Fatalf("error quota contaminated independent cache coverage: %+v", group)
		}
		usage := service.monitorWindows[monitorWindowCacheKey(server.URL, "fixture-key", group.ExternalID, monitorFetchUsage, config.key)]
		failures := service.monitorWindows[monitorWindowCacheKey(server.URL, "fixture-key", group.ExternalID, monitorFetchErrors, config.key)]
		if !usage.End.After(failures.End) {
			t.Fatal("successful usage did not advance independently")
		}
	}
}

func TestMonitorStationExpiredFullRateLimitRetainsRowsAndWatermarks(t *testing.T) {
	now := time.Date(2026, 11, 30, 4, 3, 0, 0, time.UTC)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "300")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	groups, monitored, config := seedStationMonitorWindows(service, server.URL, now)
	current := now.Add(monitorWindowFullRefresh)
	results, done := service.fetchMonitorStationDeltas(context.Background(), server.URL, "fixture-key", groups, monitored, current, config)
	if !done[0] || !done[1] || requests.Load() > 2 || len(results) != len(groups)*2 {
		t.Fatalf("stale full read: done=%v requests=%d results=%d", done, requests.Load(), len(results))
	}
	for _, result := range results {
		if monitorCollectionIssue(result.err) != "rate_limited" || len(result.usage)+len(result.errors) != 1 {
			t.Fatal("expired full refresh dropped known rows")
		}
		key := monitorWindowCacheKey(server.URL, "fixture-key", groups[result.index].ExternalID, result.kind, config.key)
		cached, reusable := service.cachedMonitorWindow(key, monitorWindowStart(current, config), current)
		if reusable || len(cached.Events) != 1 || !cached.End.Equal(now) || !cached.FullReadAt.Equal(now) {
			t.Fatal("expired full read advanced coverage")
		}
	}
}

func TestMonitorStationColdTaskSurvivesForegroundDeadline(t *testing.T) {
	now := time.Now().UTC()
	var requests atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/admin/ops/request-errors" {
			_, _ = w.Write([]byte(`{"data":{"items":[],"total":0}}`))
			return
		}
		if requests.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": remoteUsagePage{Total: 1, Items: []remoteUsage{{ID: 1, GroupID: 1, CreatedAt: now.Add(-time.Second).Format(time.RFC3339Nano)}}}})
	}))
	defer server.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	// This verifies detached-task cancellation/coverage, not send pacing; the
	// real-HTTP budget tests cover the production interval separately.
	service := &Service{client: server.Client(), adminReadInterval: time.Nanosecond}
	groups, monitored, config := seedStationMonitorWindows(service, server.URL, now)
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		delete(service.monitorWindows, monitorWindowCacheKey(server.URL, "fixture-key", 1, kind, config.key))
	}
	ctx, cancel := context.WithTimeout(context.Background(), monitorStationFullFallback+100*time.Millisecond)
	defer cancel()
	results, done := service.fetchMonitorStationDeltas(ctx, server.URL, "fixture-key", groups, monitored, now.Add(time.Second), config)
	select {
	case <-started:
	default:
		t.Fatal("cold task did not start")
	}
	if !done[0] || !done[1] || requests.Load() != 1 || ctx.Err() != nil {
		t.Fatalf("cold task restarted or blocked caller: done=%v calls=%d err=%v", done, requests.Load(), ctx.Err())
	}
	for _, result := range results {
		if result.kind == monitorFetchUsage && monitorCollectionIssue(result.err) != "collecting" {
			t.Fatal("running task was claimed complete")
		}
	}
	ids := make([]int64, len(groups))
	for i := range groups {
		ids[i] = groups[i].ExternalID
	}
	job := service.monitorBootstrapFor(server.URL, "fixture-key", ids, monitorFetchUsage, now.Add(2*time.Second), config)
	cancel()
	close(release)
	select {
	case <-job.done:
	case <-time.After(time.Second):
		t.Fatal("background task was canceled with foreground")
	}
	if job.err != nil || requests.Load() != 1 {
		t.Fatalf("background task failed: %v calls=%d", job.err, requests.Load())
	}
	cached, _ := service.cachedMonitorWindow(monitorWindowCacheKey(server.URL, "fixture-key", 1, monitorFetchUsage, config.key), monitorWindowStart(now, config), now.Add(2*time.Second))
	if len(cached.Events) != 1 || !cached.End.Equal(now.Add(time.Second)) {
		t.Fatal("background coverage did not retain its fixed cutoff")
	}
}

func TestMonitorStationShortDeadlineLeavesParentUsableForFallback(t *testing.T) {
	now := time.Now().UTC()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"data":{"items":[],"total":0}}`))
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	groups, monitored, config := seedStationMonitorWindows(service, server.URL, now)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	results, done := service.fetchMonitorStationDeltas(ctx, server.URL, "fixture-key", groups, monitored, now.Add(time.Second), config)
	if done[0] || done[1] || len(results) != 0 || requests.Load() != 0 || ctx.Err() != nil {
		t.Fatal("station phase consumed the reserved fallback budget")
	}
	_, err := service.fetchMonitorWindowForConfig(ctx, server.URL, "fixture-key", 1, monitorFetchUsage, now.Add(time.Second), config)
	if err != nil || requests.Load() != 1 {
		t.Fatalf("parent fallback context unusable: requests=%d err=%v", requests.Load(), err)
	}
}

func TestMonitorStationDeltaRateLimitRetainsKnownRowsWithoutRetry(t *testing.T) {
	now := time.Date(2026, 11, 30, 4, 3, 0, 0, time.UTC)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	groups, monitored, config := seedStationMonitorWindows(service, server.URL, now)
	results, done := service.fetchMonitorStationDeltas(context.Background(), server.URL, "fixture-key", groups, monitored, now.Add(time.Second), config)
	if !done[0] || !done[1] || requests.Load() > 2 || len(results) != len(groups)*2 {
		t.Fatalf("quota retry multiplied: done=%v requests=%d results=%d", done, requests.Load(), len(results))
	}
	for _, result := range results {
		if monitorCollectionIssue(result.err) != "rate_limited" || len(result.usage)+len(result.errors) != 1 {
			t.Fatalf("rate-limited delta lost known data: %#v", result)
		}
	}
	for _, snapshot := range service.monitorWindows {
		if !snapshot.End.Equal(now) {
			t.Fatal("limited delta advanced coverage")
		}
	}
}
