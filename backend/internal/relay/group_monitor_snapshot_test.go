package relay

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

type snapshotTestTransport func(*http.Request) (*http.Response, error)

func (transport snapshotTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func snapshotFixtureInputs(t *testing.T, id uint) (*crypto.Cipher, publicMonitorInputs) {
	t.Helper()
	cipher, err := crypto.NewCipher("offline-public-snapshot-tests")
	if err != nil {
		t.Fatal(err)
	}
	key, err := cipher.Encrypt("fake-admin-key")
	if err != nil {
		t.Fatal(err)
	}
	inputs := publicMonitorInputs{
		station: storage.RelayStation{ID: id, Name: "Fixture", BaseURL: "https://offline.invalid", APIKeyCipher: key},
		groups:  []storage.RelayGroup{{ExternalID: 42, Name: "Monitored", Description: "fixture", Platform: "openai", Status: "active", RateMultiplier: .5, MonitorEnabled: true}},
	}
	inputs.scope = publicMonitorScope(inputs.station, inputs.groups)
	return cipher, inputs
}

func snapshotInputSteps(inputs publicMonitorInputs) []degradationRunSQLStep {
	rows := make([][]driver.Value, 0, len(inputs.groups))
	for _, group := range inputs.groups {
		rows = append(rows, []driver.Value{group.ExternalID, group.Name, group.Description, group.Platform, group.Status, group.RateMultiplier, group.MonitorEnabled, int64(group.SortOrder)})
	}
	return []degradationRunSQLStep{
		{contains: `FROM "relay_stations"`, columns: []string{"id", "name", "base_url", "api_key_cipher"}, rows: [][]driver.Value{{int64(inputs.station.ID), inputs.station.Name, inputs.station.BaseURL, inputs.station.APIKeyCipher}}},
		{contains: `FROM "relay_groups"`, columns: []string{"external_id", "name", "description", "platform", "status", "rate_multiplier", "monitor_enabled", "sort_order"}, rows: rows},
	}
}

func awaitSnapshotSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(3 * time.Second):
		t.Fatal("background collection did not reach fixture")
	}
}

func TestPublicMonitorSnapshotDoesNotWaitForUpstreamAndSharesRefresh(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 1)
	steps := append(snapshotInputSteps(inputs), snapshotInputSteps(inputs)...)
	repo, _ := newDegradationRunSQL(t, steps...)
	service := NewService(repo, cipher)
	t.Cleanup(service.StopMonitorBackgroundWork)
	arrived := make(chan struct{}, 4)
	release := make(chan struct{})
	var requests atomic.Int32
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		requests.Add(1)
		arrived <- struct{}{}
		select {
		case <-release:
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"items":[],"total":0,"pages":1}}`))}, nil
	})}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	cold, err := service.PublicGroupMonitorSnapshotForRange(ctx, 1, "90m")
	if err != nil {
		t.Fatal(err)
	}
	if !cold.Refreshing || !cold.UpdatedAt.IsZero() || len(cold.Groups) != 1 || cold.Groups[0].DataComplete || cold.Groups[0].CollectionIssue != "collecting" {
		t.Fatalf("bad cold view: %+v", cold)
	}
	awaitSnapshotSignal(t, arrived)
	awaitSnapshotSignal(t, arrived)
	second, err := service.PublicGroupMonitorSnapshotForRange(ctx, 1, "90m")
	if err != nil || !second.Refreshing || second.Groups[0].DataComplete {
		t.Fatalf("shared cold view=%+v error=%v", second, err)
	}
	close(release)
	config, _ := monitorWindowConfigFor("90m")
	// Join the same revision/scope singleflight without another SQL read.
	fresh, err := service.publicGroupMonitorForRange(ctx, 1, config, 0, &inputs)
	if err != nil || !publicMonitorComplete(fresh) || fresh.Refreshing {
		t.Fatalf("fresh=%+v error=%v", fresh, err)
	}
	if requests.Load() != 2 {
		t.Fatalf("made %d HTTP calls, want usage + errors once", requests.Load())
	}
	fresh.Groups[0].Name = "caller mutation"
	cached, ok := service.cachedPublicMonitorSnapshot("1:90m", inputs.scope, 0, time.Now())
	if !ok || cached.Groups[0].Name != "Monitored" {
		t.Fatal("caller owns cache backing memory")
	}
	body, err := json.Marshal(cached)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "fake-admin-key") || strings.Contains(string(body), inputs.station.APIKeyCipher) || strings.Contains(string(body), "offline.invalid") {
		t.Fatal("public snapshot contains source or credential")
	}
}

func TestPublicMonitorSnapshotRetainsCompleteAfterFailureWithoutExtendingIt(t *testing.T) {
	service := &Service{}
	now := time.Now().UTC()
	percentage := 100.0
	fresh := PublicGroupMonitor{StationID: 1, Range: "90m", UpdatedAt: now, SummaryComplete: true, Summary: PublicGroupMonitorSummary{Total: 1, Available: 1}, Groups: []PublicGroupMonitorGroup{{ExternalID: 42, GroupStatus: "active", Status: "available", UpdatedAt: now, DataComplete: true, SuccessCount: 7, CacheSampleStatus: "ready", CacheRate: &percentage, Buckets: []PublicGroupMonitorBucket{{Total: 7, DataComplete: true, Availability: &percentage}}}}}
	if !service.storePublicMonitorRevision(1, "90m", fresh, 0, "scope") {
		t.Fatal("store fresh")
	}
	first := service.publicMonitorCache["1:90m"]
	partial := clonePublicGroupMonitor(fresh)
	partial.UpdatedAt = now.Add(time.Second)
	partial.Groups[0].DataComplete, partial.Groups[0].SuccessCount = false, 2
	partial.Groups[0].CollectionIssue = "upstream_error"
	if !service.storePublicMonitorRevision(1, "90m", partial, 0, "scope") {
		t.Fatal("store partial")
	}
	entry := service.publicMonitorCache["1:90m"]
	if !entry.LastKnownUntil.Equal(first.RetainUntil) || !entry.LastKnownExpiresAt.Equal(first.ExpiresAt) {
		t.Fatal("partial extended complete snapshot retention or freshness")
	}
	beforeExpiry, ok := service.cachedPublicMonitorSnapshot("1:90m", "scope", 0, first.ExpiresAt.Add(-time.Nanosecond))
	if !ok || beforeExpiry.Stale || !beforeExpiry.Groups[0].DataComplete || beforeExpiry.Groups[0].SuccessCount != 7 || !beforeExpiry.UpdatedAt.Equal(now) {
		t.Fatalf("early failed refresh invalidated a still-fresh snapshot: %+v", beforeExpiry)
	}
	last, ok := service.cachedPublicMonitorSnapshot("1:90m", "scope", 0, first.ExpiresAt)
	if !ok || !last.Stale || last.Refreshing || !last.Groups[0].DataComplete || last.Groups[0].SuccessCount != 7 || !last.UpdatedAt.Equal(now) {
		t.Fatalf("last known=%+v", last)
	}
	if last.Summary.Available != 1 || last.Summary.Unknown != 0 || last.Groups[0].CacheSampleStatus != "ready" || !last.Groups[0].Buckets[0].DataComplete || last.Groups[0].Buckets[0].Availability == nil {
		t.Fatal("stale historical projection lost completed metrics")
	}
	last.Groups[0].Buckets[0].Total = 999
	if entry.LastKnown.Groups[0].Buckets[0].Total != 7 {
		t.Fatal("stale projection mutates retained data")
	}
	if _, ok := service.cachedPublicMonitorSnapshot("1:24h", "scope", 0, time.Now()); ok {
		t.Fatal("cross-range reuse")
	}
	if _, ok := service.cachedPublicMonitorSnapshot("1:90m", "other", 0, time.Now()); ok {
		t.Fatal("cross-source reuse")
	}
	if _, ok := service.cachedPublicMonitorSnapshot("1:90m", "scope", 1, time.Now()); ok {
		t.Fatal("cross-revision reuse")
	}
	if _, ok := service.cachedPublicMonitorSnapshot("1:90m", "scope", 0, entry.RetainUntil.Add(time.Second)); ok {
		t.Fatal("retention never expires")
	}
}

func TestPublicMonitorSnapshotConfigurationChangeRejectsOldPublish(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 1)
	changed := inputs
	changed.groups = append([]storage.RelayGroup(nil), inputs.groups...)
	changed.groups[0].MonitorEnabled = false
	changed.groups = nil // MonitorInputs only returns enabled groups.
	changed.scope = publicMonitorScope(changed.station, changed.groups)
	steps := append(snapshotInputSteps(inputs), snapshotInputSteps(changed)...)
	repo, _ := newDegradationRunSQL(t, steps...)
	service := NewService(repo, cipher)
	service.StopMonitorBackgroundWork() // inspect responses without starting HTTP
	if _, err := service.PublicGroupMonitorSnapshotForRange(context.Background(), 1, "90m"); err != nil {
		t.Fatal(err)
	}
	old := persistenceCompleteView(inputs, time.Now().UTC())
	if !service.storePublicMonitorRevision(1, "90m", old, 0, inputs.scope) {
		t.Fatal("initial publish")
	}
	view, err := service.PublicGroupMonitorSnapshotForRange(context.Background(), 1, "90m")
	if err != nil || len(view.Groups) != 0 || view.Refreshing {
		t.Fatalf("removed monitor remained visible: %+v, %v", view, err)
	}
	if service.monitorRevision(1) != 1 {
		t.Fatal("scope change did not invalidate generation")
	}
	if service.storePublicMonitorRevision(1, "90m", old, 0, inputs.scope) {
		t.Fatal("old in-flight task overwrote new scope")
	}
}

func TestPublicMonitorSnapshotCapacityAndOlderWrite(t *testing.T) {
	service := &Service{}
	for index := 0; index < publicMonitorCacheEntries+10; index++ {
		service.storePublicMonitor(uint(index+1), "90m", PublicGroupMonitor{UpdatedAt: time.Now()})
	}
	if len(service.publicMonitorCache) != publicMonitorCacheEntries {
		t.Fatalf("entries=%d", len(service.publicMonitorCache))
	}
	service.storePublicMonitor(1000, "90m", PublicGroupMonitor{UpdatedAt: time.Now(), StationName: strings.Repeat("x", int(publicMonitorCacheBytes)+1)})
	var bytes int64
	for _, entry := range service.publicMonitorCache {
		bytes += entry.EstimatedBytes
	}
	if bytes > publicMonitorCacheBytes {
		t.Fatalf("unbounded public bytes: %d", bytes)
	}
	newer := PublicGroupMonitor{UpdatedAt: time.Now()}
	if !service.storePublicMonitorRevision(1, "90m", newer, 0, "scope") {
		t.Fatal("newer store")
	}
	older := newer
	older.UpdatedAt = newer.UpdatedAt.Add(-time.Minute)
	if service.storePublicMonitorRevision(1, "90m", older, 0, "scope") {
		t.Fatal("older result overwrote newer")
	}
}

func TestPublicMonitorRefreshGenerationCapacityAndStop(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 1)
	service := NewService(nil, cipher)
	t.Cleanup(service.StopMonitorBackgroundWork)
	arrived := make(chan struct{}, 12)
	exitCtx, allowExit := context.WithCancel(context.Background())
	defer allowExit()
	var active, peak atomic.Int32
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		count := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); count > old && !peak.CompareAndSwap(old, count); old = peak.Load() {
		}
		arrived <- struct{}{}
		<-request.Context().Done()
		// Invalidation now cancels obsolete work. Hold its cleanup deliberately
		// to prove that cancellation alone does not release the refresh slot.
		<-exitCtx.Done()
		return nil, request.Context().Err()
	})}
	config, _ := monitorWindowConfigFor("90m")
	if !service.queuePublicMonitorRefresh(inputs, config, 0) {
		t.Fatal("first queue")
	}
	awaitSnapshotSignal(t, arrived)
	awaitSnapshotSignal(t, arrived)
	service.invalidatePublicMonitor(1)
	if !service.queuePublicMonitorRefresh(inputs, config, 1) {
		t.Fatal("second generation queue")
	}
	awaitSnapshotSignal(t, arrived)
	awaitSnapshotSignal(t, arrived)
	service.invalidatePublicMonitor(1)
	if service.queuePublicMonitorRefresh(inputs, config, 2) {
		t.Fatal("invalidation hid running work from global cap")
	}
	stopped := make(chan struct{})
	go func() { service.StopMonitorBackgroundWork(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("Stop returned before canceled paging exited")
	case <-time.After(20 * time.Millisecond):
	}
	allowExit()
	awaitSnapshotSignal(t, stopped)
	if active.Load() != 0 || peak.Load() > 4 {
		t.Fatalf("HTTP active=%d peak=%d", active.Load(), peak.Load())
	}
	if service.queuePublicMonitorRefresh(inputs, config, 2) {
		t.Fatal("queued after Stop")
	}
	if _, _, ok := service.beginMonitorBackgroundWork(); ok {
		t.Fatal("background Add after Stop")
	}
}

func TestPublicMonitorStatisticsRefreshSerializesRangesPerStation(t *testing.T) {
	cipher, firstInputs := snapshotFixtureInputs(t, 1)
	_, secondInputs := snapshotFixtureInputs(t, 2)
	secondInputs.station.BaseURL = "https://second.offline.invalid"
	secondInputs.scope = publicMonitorScope(secondInputs.station, secondInputs.groups)

	service := NewService(nil, cipher)
	t.Cleanup(service.StopMonitorBackgroundWork)
	service.monitorStatisticsStore = &monitorStatisticsMemoryStore{}
	service.publicMonitorScopes = map[uint]string{firstInputs.station.ID: firstInputs.scope, secondInputs.station.ID: secondInputs.scope}
	arrived := make(chan string, 16)
	release := map[string]chan struct{}{
		"offline.invalid":        make(chan struct{}),
		"second.offline.invalid": make(chan struct{}),
	}
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		arrived <- request.URL.Host
		select {
		case <-release[request.URL.Host]:
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}

	firstConfig, _ := monitorWindowConfigFor("24h")
	otherRangeConfig, _ := monitorWindowConfigFor("yesterday")
	if !service.queuePublicMonitorRefresh(firstInputs, firstConfig, 0) {
		t.Fatal("first station refresh was not queued")
	}
	awaitMonitorRefreshHost(t, arrived, "offline.invalid")
	if service.queuePublicMonitorRefresh(firstInputs, otherRangeConfig, 0) {
		t.Fatal("same-station range refresh overlapped a running statistics refresh")
	}

	if !service.queuePublicMonitorRefresh(secondInputs, firstConfig, 0) {
		t.Fatal("different station could not use the second refresh slot")
	}
	awaitMonitorRefreshHost(t, arrived, "second.offline.invalid")

	close(release["offline.invalid"])
	firstKey := fmt.Sprintf("1:24h:0:%s", firstInputs.scope)
	awaitSnapshotRefreshFinished(t, service, firstKey)
	close(release["second.offline.invalid"])
	secondKey := fmt.Sprintf("2:24h:0:%s", secondInputs.scope)
	awaitSnapshotRefreshFinished(t, service, secondKey)

	if !service.queuePublicMonitorRefresh(firstInputs, otherRangeConfig, 0) {
		t.Fatal("same-station range did not queue after the previous refresh exited")
	}
	awaitMonitorRefreshHost(t, arrived, "offline.invalid")
	otherKey := fmt.Sprintf("1:yesterday:0:%s", firstInputs.scope)
	awaitSnapshotRefreshFinished(t, service, otherKey)
}

func awaitMonitorRefreshHost(t *testing.T, arrived <-chan string, expected string) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case host := <-arrived:
			if host == expected {
				return
			}
		case <-deadline.C:
			t.Fatalf("refresh did not reach host %q", expected)
		}
	}
}

func TestPublicMonitorWarmupAdvancesCursorUnderSaturation(t *testing.T) {
	_, inputs := snapshotFixtureInputs(t, 3)
	steps := []degradationRunSQLStep{{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(3)}}}}
	steps = append(steps, snapshotInputSteps(inputs)...)
	repo, _ := newDegradationRunSQL(t, steps...)
	service := &Service{
		stations: repo, monitorStatisticsStore: &monitorStatisticsMemoryStore{},
		publicMonitorRefreshes:  map[string]*publicMonitorRefresh{"busy-a": {running: true}, "busy-b": {running: true}},
		publicMonitorWarmRanges: map[uint]int{3: 2},
	}
	queued, err := service.WarmPublicMonitors(context.Background())
	if err != nil || queued != 0 || service.monitorWarmCursor != 3 {
		t.Fatalf("queued=%d cursor=%d error=%v", queued, service.monitorWarmCursor, err)
	}
	if service.publicMonitorWarmRanges[3] != 2 {
		t.Fatal("saturated scan consumed a range turn without queuing work")
	}
}

func TestPublicMonitorWarmupAdvancesAfterTheRangeActuallyQueued(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 1)
	steps := []degradationRunSQLStep{{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}}}
	steps = append(steps, snapshotInputSteps(inputs)...)
	repo, _ := newDegradationRunSQL(t, steps...)
	service := NewService(repo, cipher)
	t.Cleanup(service.StopMonitorBackgroundWork)
	service.monitorStatisticsStore = &monitorStatisticsMemoryStore{}
	service.publicMonitorWarmRanges = map[uint]int{1: 1}
	yesterdayKey := fmt.Sprintf("1:yesterday:0:%s", inputs.scope)
	service.publicMonitorRefreshes = map[string]*publicMonitorRefresh{
		yesterdayKey: {revision: 0, scope: inputs.scope, nextAttempt: time.Now().Add(time.Hour)},
	}
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}
	queued, err := service.WarmPublicMonitors(context.Background())
	if err != nil || queued != 1 {
		t.Fatalf("queued=%d error=%v", queued, err)
	}
	awaitSnapshotRefreshFinished(t, service, fmt.Sprintf("1:24h:0:%s", inputs.scope))
	service.publicMonitorMu.Lock()
	next := service.publicMonitorWarmRanges[1]
	service.publicMonitorMu.Unlock()
	if next != 0 {
		t.Fatalf("next range index=%d, want the range after the queued 24h turn", next)
	}
}

func awaitSnapshotRefreshFinished(t *testing.T, service *Service, key string) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		service.publicMonitorMu.Lock()
		refresh := service.publicMonitorRefreshes[key]
		finished := refresh != nil && !refresh.running
		service.publicMonitorMu.Unlock()
		if finished {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("refresh fixture did not finish")
		case <-ticker.C:
		}
	}
}

func TestPublicMonitorWarmupRefreshesBeforeExpiryWithoutWaitingForViewer(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 1)
	steps := []degradationRunSQLStep{{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}}}
	steps = append(steps, snapshotInputSteps(inputs)...)
	repo, _ := newDegradationRunSQL(t, steps...)
	service := NewService(repo, cipher)
	t.Cleanup(service.StopMonitorBackgroundWork)
	config, _ := monitorWindowConfigFor("90m")
	old := persistenceCompleteView(inputs, time.Now().UTC().Add(-10*time.Second))
	service.storePublicMonitorRevision(1, "90m", old, 0, inputs.scope)
	entry := service.publicMonitorCache["1:90m"]
	if service.publicMonitorNeedsWarmup("1:90m", inputs.scope, 0, entry.ExpiresAt.Add(-publicMonitorRefreshAhead-time.Nanosecond)) {
		t.Fatal("refresh before the ahead window")
	}
	entry.ExpiresAt = time.Now().Add(4 * time.Second)
	service.publicMonitorCache["1:90m"] = entry
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	var requests atomic.Int32
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		requests.Add(1)
		arrived <- struct{}{}
		select {
		case <-release:
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"items":[],"total":0,"pages":1}}`))}, nil
	})}
	queued, err := service.WarmPublicMonitors(context.Background())
	if err != nil || queued != 1 {
		t.Fatalf("queued=%d error=%v", queued, err)
	}
	awaitSnapshotSignal(t, arrived)
	awaitSnapshotSignal(t, arrived)
	whileRunning, ok := service.cachedPublicMonitorSnapshot("1:90m", inputs.scope, 0, time.Now())
	if !ok || whileRunning.Stale || !whileRunning.UpdatedAt.Equal(old.UpdatedAt) || !service.publicMonitorWorkRunning(inputs, config, 0) {
		t.Fatalf("ahead refresh discarded readable data: %+v", whileRunning)
	}
	close(release)
	key := fmt.Sprintf("1:90m:0:%s", inputs.scope)
	awaitSnapshotRefreshFinished(t, service, key)
	current, ok := service.cachedPublicMonitorSnapshot("1:90m", inputs.scope, 0, time.Now())
	if !ok || current.Stale || !publicMonitorComplete(current) || !current.UpdatedAt.After(old.UpdatedAt) || requests.Load() != 2 {
		t.Fatalf("warm refresh reused the old cache: %+v requests=%d", current, requests.Load())
	}
	service.publicMonitorMu.Lock()
	next := service.publicMonitorRefreshes[key].nextAttempt
	service.publicMonitorMu.Unlock()
	if next.After(time.Now().Add(publicMonitorRefreshAhead)) || next.Before(time.Now().Add(6*time.Second)) {
		t.Fatalf("successful warm refresh has wrong retry deadline: %s", next)
	}
}

func TestPublicMonitorSnapshotFailedCollectionDoesNotClaimActiveWork(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 1)
	steps := append(snapshotInputSteps(inputs), snapshotInputSteps(inputs)...)
	repo, _ := newDegradationRunSQL(t, steps...)
	service := NewService(repo, cipher)
	t.Cleanup(service.StopMonitorBackgroundWork)
	var requests atomic.Int32
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		requests.Add(1)
		return &http.Response{StatusCode: 401, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}
	if _, err := service.PublicGroupMonitorSnapshotForRange(context.Background(), 1, "90m"); err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("1:90m:0:%s", inputs.scope)
	awaitSnapshotRefreshFinished(t, service, key)
	view, err := service.PublicGroupMonitorSnapshotForRange(context.Background(), 1, "90m")
	if err != nil || view.Refreshing || view.Stale || view.Groups[0].DataComplete || view.Groups[0].CollectionIssue != "upstream_error" || requests.Load() != 2 {
		t.Fatalf("failed collection claimed active work: %+v error=%v requests=%d", view, err, requests.Load())
	}
	body, err := json.Marshal(view)
	if err != nil || !strings.Contains(string(body), `"refreshing":false`) {
		t.Fatalf("missing authoritative false: %s %v", body, err)
	}
	config, _ := monitorWindowConfigFor("90m")
	bootstrapKey := monitorBootstrapKey(inputs.station.BaseURL, "fake-admin-key", []int64{42}, monitorFetchUsage, config.key)
	service.monitorBootstraps = map[string]*monitorBootstrap{bootstrapKey: {done: make(chan struct{})}}
	if !service.publicMonitorWorkRunning(inputs, config, 0) {
		t.Fatal("active historical task was hidden")
	}
	service.monitorBootstraps[bootstrapKey].finished = time.Now()
	if service.publicMonitorWorkRunning(inputs, config, 0) {
		t.Fatal("finished historical task claimed running")
	}
}

func TestPublicMonitorSnapshotEmptyGroupsStayCurrentAfterTTL(t *testing.T) {
	cipher, inputs := snapshotFixtureInputs(t, 1)
	inputs.groups = nil
	inputs.scope = publicMonitorScope(inputs.station, inputs.groups)
	repo, _ := newDegradationRunSQL(t, snapshotInputSteps(inputs)...)
	service := NewService(repo, cipher)
	t.Cleanup(service.StopMonitorBackgroundWork)
	service.client = &http.Client{Transport: snapshotTestTransport(func(request *http.Request) (*http.Response, error) {
		t.Error("empty monitor attempted upstream HTTP")
		return nil, context.Canceled
	})}
	service.storePublicMonitorRevision(1, "90m", PublicGroupMonitor{StationID: 1, Range: "90m", UpdatedAt: time.Now().Add(-time.Minute)}, 0, inputs.scope)
	entry := service.publicMonitorCache["1:90m"]
	entry.ExpiresAt = time.Now().Add(-time.Second)
	service.publicMonitorCache["1:90m"] = entry
	view, err := service.PublicGroupMonitorSnapshotForRange(context.Background(), 1, "90m")
	if err != nil || view.Stale || view.Refreshing || len(view.Groups) != 0 || !publicMonitorComplete(view) || len(service.publicMonitorRefreshes) != 0 {
		t.Fatalf("empty local snapshot treated as stale: %+v error=%v", view, err)
	}
}

func TestPublicMonitorScopeTracksMetricInputsNotDisplayFields(t *testing.T) {
	_, original := snapshotFixtureInputs(t, 1)
	for _, field := range []string{"source", "credential", "station id", "group id", "monitored group set", "monitor enabled"} {
		t.Run(field, func(t *testing.T) {
			changed := original
			changed.groups = append([]storage.RelayGroup(nil), original.groups...)
			switch field {
			case "source":
				changed.station.BaseURL += "/changed"
			case "credential":
				changed.station.APIKeyCipher += "changed"
			case "station id":
				changed.station.ID++
			case "group id":
				changed.groups[0].ExternalID++
			case "monitored group set":
				changed.groups = append(changed.groups, storage.RelayGroup{ExternalID: 43, MonitorEnabled: true})
			case "monitor enabled":
				changed.groups[0].MonitorEnabled = false
			}
			if publicMonitorScope(changed.station, changed.groups) == original.scope {
				t.Fatalf("scope ignored metric input %s", field)
			}
		})
	}

	for _, field := range []string{"name", "description", "platform", "status", "rate", "order"} {
		t.Run("display "+field, func(t *testing.T) {
			changed := original
			changed.groups = append([]storage.RelayGroup(nil), original.groups...)
			switch field {
			case "name":
				changed.groups[0].Name += "changed"
			case "description":
				changed.groups[0].Description += "changed"
			case "platform":
				changed.groups[0].Platform = "anthropic"
			case "status":
				changed.groups[0].Status = "disabled"
			case "rate":
				changed.groups[0].RateMultiplier = 2
			case "order":
				changed.groups[0].SortOrder++
			}
			if publicMonitorScope(changed.station, changed.groups) != original.scope {
				t.Fatalf("scope changed for non-metric field %s", field)
			}
		})
	}
}
