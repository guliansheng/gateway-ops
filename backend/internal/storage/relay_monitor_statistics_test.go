package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func relayMonitorTestHash(s string) string {
	hash := sha256.Sum256([]byte(s))
	return hex.EncodeToString(hash[:])
}

func relayMonitorCoverageRows(segments []relayCoverageSegment) []relayMonitorCoverageRow {
	rows := make([]relayMonitorCoverageRow, 0, len(segments))
	for i, seg := range segments {
		rows = append(rows, relayMonitorCoverageRow{ID: uint(i + 1), Start: seg.start, End: seg.end, CollectedAt: seg.at, LatestCollectedAt: seg.latest})
	}
	return rows
}

func TestReplaceRelayCoverageSegmentsPreservesBothSidesAndMergesAdjacent(t *testing.T) {
	old := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	newer := old.Add(time.Hour)
	rows := []relayMonitorCoverageRow{
		{Start: 0, End: 100, CollectedAt: old, LatestCollectedAt: old},
		{Start: 200, End: 300, CollectedAt: newer, LatestCollectedAt: newer},
	}
	got, err := replaceRelayCoverageSegments(rows, 40, 240, newer.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := []relayCoverageSegment{
		{start: 0, end: 40, at: old, latest: old},
		{start: 40, end: 240, at: newer.Add(time.Hour), latest: newer.Add(time.Hour)},
		{start: 240, end: 300, at: newer, latest: newer},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("coverage replacement=%+v want=%+v", got, want)
	}
	adjacent, err := replaceRelayCoverageSegments([]relayMonitorCoverageRow{{Start: 0, End: 40, CollectedAt: old, LatestCollectedAt: old}}, 40, 80, old)
	if err != nil || len(adjacent) != 1 || adjacent[0].start != 0 || adjacent[0].end != 80 {
		t.Fatalf("equal adjacent coverage not coalesced: %+v error=%v", adjacent, err)
	}
}

func TestReplaceRelayCoverageSegmentsCompactsOldestTimestampWithoutFillingHoles(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rows := make([]relayMonitorCoverageRow, 0, 129)
	for i := 0; i < 129; i++ {
		at := base.Add(time.Duration(i+1) * time.Second)
		rows = append(rows, relayMonitorCoverageRow{Start: int64(i * 10), End: int64((i + 1) * 10), CollectedAt: at, LatestCollectedAt: at})
	}
	got, err := replaceRelayCoverageSegments(rows, 1290, 1300, base.Add(1000*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != maxRelayMonitorCoverageRanges {
		t.Fatalf("coverage segment count=%d", len(got))
	}
	if got[0].start != 0 || got[0].end != 30 || !got[0].at.Equal(base.Add(time.Second)) || !got[0].latest.Equal(base.Add(3*time.Second)) {
		t.Fatalf("expected oldest adjacent fragments to merge with oldest shown and latest guarded: %+v", got[0])
	}
	for _, row := range relayMonitorCoverageRows(got) {
		if relayCoverageLatest(row).Before(row.CollectedAt) {
			t.Fatalf("latest collection guard precedes display collection: %+v", row)
		}
	}
}

func TestReplaceRelayCoverageSegmentsRefusesToFillHoles(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rows := make([]relayMonitorCoverageRow, 0, 129)
	for i := 0; i < 129; i++ {
		at := base.Add(time.Duration(i+1) * time.Second)
		rows = append(rows, relayMonitorCoverageRow{Start: int64(i * 10), End: int64(i*10 + 5), CollectedAt: at, LatestCollectedAt: at})
	}
	if _, err := replaceRelayCoverageSegments(rows, 2000, 2005, base.Add(1000*time.Second)); err == nil {
		t.Fatal("coverage fragmentation with holes must not be compacted")
	}
}

func TestRelayMonitorCoverageIdempotenceUsesLatestCollectionGuard(t *testing.T) {
	oldest := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	latest := oldest.Add(time.Hour)
	rows := []relayMonitorCoverageRow{{Start: 10, End: 20, CollectedAt: oldest, LatestCollectedAt: latest}}
	if !relayCoverageHasCollection(rows, 10, 20, latest) || relayCoverageHasCollection(rows, 10, 20, latest.Add(time.Nanosecond)) {
		t.Fatal("coverage replay guard must use the latest represented collection, not display oldest")
	}
}

func TestSplitRelayMonitorIntervalEventsUsesExactEqualTimestampBoundaries(t *testing.T) {
	mk := func(ts int64, index int) RelayMonitorMetricEvent {
		return RelayMonitorMetricEvent{GroupID: 7, Kind: 0, Identity: relayMonitorTestHash(fmt.Sprintf("split-%d-%d", ts, index)), CreatedAt: ts}
	}
	var events []RelayMonitorMetricEvent
	for index := 0; index < 4; index++ {
		events = append(events, mk(20, index), mk(10, index))
	}
	chunks, err := splitRelayMonitorIntervalEvents(0, 30, events)
	if err != nil || len(chunks) != 1 {
		t.Fatalf("small interval chunks=%+v err=%v", chunks, err)
	}
	// Use a bounded test cap to exercise deterministic cuts without allocating
	// a production-sized fixture for the pure partition helper.
	chunks, err = splitRelayMonitorIntervalEventsWithLimits(0, 30, events, 10, 1400)
	if err != nil || len(chunks) != 2 {
		t.Fatalf("bounded interval chunks=%+v err=%v", chunks, err)
	}
	if chunks[0].start != 0 || chunks[0].end != 20 || len(chunks[0].events) != 4 || chunks[1].start != 20 || chunks[1].end != 30 || len(chunks[1].events) != 4 {
		t.Fatalf("timestamp groups were split or coverage has a gap: %+v", chunks)
	}
	for _, chunk := range chunks {
		for _, event := range chunk.events {
			if event.CreatedAt < chunk.start || event.CreatedAt >= chunk.end {
				t.Fatalf("event %d outside exact coverage [%d,%d)", event.CreatedAt, chunk.start, chunk.end)
			}
		}
	}
	tooLarge := []RelayMonitorMetricEvent{mk(10, 0), mk(10, 1), mk(10, 2), mk(10, 3)}
	if _, err := splitRelayMonitorIntervalEventsWithLimits(0, 30, tooLarge, 3, maxRelayMonitorStatisticsBytes); err == nil {
		t.Fatal("an unsplittable equal-timestamp run must fail closed")
	}
}

func TestRelayMonitorEventEstimatedBytesMatchesLargeUsageThreshold(t *testing.T) {
	first, duration := int64(0), int64(0)
	event := RelayMonitorMetricEvent{Identity: strings.Repeat("a", 64), FirstTokenMS: &first, DurationMS: &duration}
	if got := relayMonitorEventEstimatedBytes(event); got != 336 {
		t.Fatalf("base event estimate=%d, want 336", got)
	}
	event.RequestHash = strings.Repeat("b", 64)
	if got := relayMonitorEventEstimatedBytes(event); got != 400 {
		t.Fatalf("one-identifier event estimate=%d, want 400", got)
	}
	event.ClientHash = strings.Repeat("c", 64)
	if got := relayMonitorEventEstimatedBytes(event); got != 464 {
		t.Fatalf("two-identifier event estimate=%d, want 464", got)
	}
	const events = 170951
	if total := int64(events) * 400; total != 68380400 || total <= maxRelayMonitorStatisticsBytes {
		t.Fatalf("representative daily batch estimate=%d, expected to exceed %d", total, maxRelayMonitorStatisticsBytes)
	}
}

func TestDedupeRelayMonitorInputByGroupIdentity(t *testing.T) {
	events := []RelayMonitorMetricEvent{
		{GroupID: 1, Identity: relayMonitorTestHash("one"), RequestHash: relayMonitorTestHash("old")},
		{GroupID: 1, Identity: relayMonitorTestHash("one"), RequestHash: relayMonitorTestHash("new")},
		{GroupID: 2, Identity: relayMonitorTestHash("one")},
	}
	got := dedupeRelayMonitorInput(events)
	if len(got) != 2 || got[0].RequestHash != relayMonitorTestHash("new") || got[1].GroupID != 2 {
		t.Fatalf("deduped event input=%+v", got)
	}
}

func TestRelayMonitorStatisticsPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	migration, err := os.ReadFile("../../migrations/0031_relay_monitor_statistics.sql")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := db.Exec(string(migration)).Error; err != nil {
			t.Fatalf("SQL migration attempt %d: %v", attempt, err)
		}
		if err := db.AutoMigrate(&relayMonitorMetricFact{}, &relayMonitorCoverageRow{}); err != nil {
			t.Fatalf("AutoMigrate attempt %d: %v", attempt, err)
		}
	}
	// AutoMigrate-first then explicit SQL is also a supported deployment order.
	if err := db.AutoMigrate(&relayMonitorMetricFact{}, &relayMonitorCoverageRow{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(string(migration)).Error; err != nil {
		t.Fatalf("migration after AutoMigrate: %v", err)
	}
	if err := db.AutoMigrate(&RelayStation{}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-2 * time.Second).Truncate(time.Microsecond)
	station := RelayStation{Name: "monitor-stats-test", BaseURL: "http://example.invalid", APIKeyCipher: "fixture"}
	if err := db.Create(&station).Error; err != nil {
		t.Fatal(err)
	}
	store := NewRelayStations(db)
	ctx := context.Background()
	groupIDs := []int64{7}
	const start, end = int64(100), int64(200)
	requestA, requestB := relayMonitorTestHash("request-a"), relayMonitorTestHash("request-b")
	clientA, clientB := relayMonitorTestHash("client-a"), relayMonitorTestHash("client-b")
	metric := func(identity, request, client string, ts int64, success bool, model string, input, read int64) RelayMonitorMetricEvent {
		return RelayMonitorMetricEvent{GroupID: 7, Kind: 0, Identity: relayMonitorTestHash(identity), RequestHash: request, ClientHash: client, CreatedAt: ts, Success: success, Model: model, Stream: true, InputTokens: input, CacheReadTokens: read}
	}
	events := []RelayMonitorMetricEvent{
		metric("success-old", requestA, clientA, 120, true, "ok-model", 10, 2),
		metric("success-new", requestA, clientA, 121, true, "ok-model", 10, 3),
		metric("failure", requestB, clientB, 130, false, "ok-model", 100, 100),
		metric("excluded-model", "", "", 140, true, " GPT-5.6-LUNA ", 30, 5),
		{GroupID: 7, Kind: 1, Identity: relayMonitorTestHash("matched-error"), RequestHash: requestA, CreatedAt: 150, Success: false, FailureReason: "matched"},
		{GroupID: 7, Kind: 1, Identity: relayMonitorTestHash("orphan-error"), RequestHash: relayMonitorTestHash("orphan-request"), CreatedAt: 151, Success: false, FailureReason: "orphan"},
	}
	if err := store.SaveMonitorInterval(ctx, station.ID, relayMonitorTestHash("source"), groupIDs, 0, start, end, now, events[:4]); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMonitorInterval(ctx, station.ID, relayMonitorTestHash("source"), groupIDs, 1, start, end, now, events[4:]); err != nil {
		t.Fatal(err)
	}
	got, err := store.ReadMonitorStatistics(ctx, station.ID, relayMonitorTestHash("source"), groupIDs, start, end, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Coverage) != 2 || len(got.Buckets) != 1 || len(got.Recent) != 4 {
		t.Fatalf("projection sizes: coverage=%d buckets=%+v recent=%d", len(got.Coverage), got.Buckets, len(got.Recent))
	}
	bucket := got.Buckets[0]
	if bucket.Total != 4 || bucket.SuccessCount != 2 || bucket.FailureCount != 2 || bucket.CacheSampleCount != 1 || bucket.CachePromptTokens != 13 || bucket.CacheReadTokens != 3 {
		t.Fatalf("usage dedup/cache/failed usage projection=%+v", bucket)
	}
	for _, recent := range got.Recent {
		if recent.Kind == 1 && recent.FailureReason == "matched" {
			t.Fatal("request-error matched by successful usage was not excluded")
		}
		if recent.Kind == 1 && recent.FailureReason != "orphan" {
			t.Fatalf("unexpected error projection %+v", recent)
		}
	}
	// Replaying identical interval/time must not rewrite rows; a newer interval
	// time for a segment raises latest while preserving the display oldest.
	if err := store.SaveMonitorInterval(ctx, station.ID, relayMonitorTestHash("source"), groupIDs, 0, start, end, now, events[:4]); err != nil {
		t.Fatal(err)
	}
	newer := now.Add(time.Second)
	if err := store.SaveMonitorInterval(ctx, station.ID, relayMonitorTestHash("source"), groupIDs, 0, start, end, newer, events[:4]); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMonitorInterval(ctx, station.ID, relayMonitorTestHash("source"), groupIDs, 0, start, end, now, events); err == nil {
		t.Fatal("older replay was accepted")
	}
	var coverage []relayMonitorCoverageRow
	if err := db.Where("station_id = ? AND source_hash = ? AND kind = 0", station.ID, relayMonitorTestHash("source")).Find(&coverage).Error; err != nil {
		t.Fatal(err)
	}
	if len(coverage) != 1 || !coverage[0].CollectedAt.Equal(newer) || !coverage[0].LatestCollectedAt.Equal(newer) {
		t.Fatalf("display/latest collection tracking=%+v", coverage)
	}
	if err := store.SaveMonitorInterval(ctx, station.ID, relayMonitorTestHash("source"), groupIDs, 0, start, end, now.Add(time.Hour), nil); err == nil {
		t.Fatal("future collection accepted")
	}
	// Retention clipping and orphan station cleanup remain in the same store.
	oldFact := RelayMonitorMetricEvent{GroupID: 7, Kind: 0, Identity: relayMonitorTestHash("old"), CreatedAt: now.Add(-36 * 24 * time.Hour).UnixNano(), Success: true}
	cutoff := now.Add(-35 * 24 * time.Hour)
	oldFact.CreatedAt = cutoff.Add(-time.Second).UnixNano()
	if err := store.SaveMonitorInterval(ctx, station.ID, relayMonitorTestHash("source"), groupIDs, 0, oldFact.CreatedAt-1, oldFact.CreatedAt+1, cutoff.Add(-time.Second), []RelayMonitorMetricEvent{oldFact}); err != nil {
		t.Fatal(err)
	}
	if err := store.PruneMonitorStatistics(ctx, now); err != nil {
		t.Fatal(err)
	}
	var oldCount int64
	if err := db.Model(&relayMonitorMetricFact{}).Where("station_id = ? AND created_at_ns < ?", station.ID, cutoff.UnixNano()).Count(&oldCount).Error; err != nil || oldCount != 0 {
		t.Fatalf("expired facts remain: %d %v", oldCount, err)
	}
}

func TestRelayMonitorStatisticsChunkedIntervalPersistencePostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	if err := db.AutoMigrate(&RelayStation{}, &relayMonitorMetricFact{}, &relayMonitorCoverageRow{}); err != nil {
		t.Fatal(err)
	}
	station := RelayStation{Name: "chunked-monitor-fixture", BaseURL: "http://example.invalid", APIKeyCipher: "fixture"}
	if err := db.Create(&station).Error; err != nil {
		t.Fatal(err)
	}
	store := NewRelayStations(db)
	source := relayMonitorTestHash("chunked-source")
	collected := time.Now().UTC().Add(-5 * time.Second).Truncate(time.Microsecond)
	const start, end int64 = 0, 100
	mk := func(ts int64, n int) []RelayMonitorMetricEvent {
		out := make([]RelayMonitorMetricEvent, 0, n)
		for index := 0; index < n; index++ {
			out = append(out, RelayMonitorMetricEvent{GroupID: 7, Kind: 0, Identity: relayMonitorTestHash(fmt.Sprintf("chunk-%d-%d", ts, index)), CreatedAt: ts})
		}
		return out
	}
	firstChunk := mk(10, 2)
	secondChunk := mk(20, 2)
	later := collected.Add(time.Second)
	if err := store.SaveMonitorInterval(context.Background(), station.ID, source, []int64{7}, 0, 20, end, later, secondChunk); err != nil {
		t.Fatal(err)
	}
	// The second timestamp segment is newer, so a split write at the older
	// collection time commits the first segment and rejects the second one.
	all := append(append([]RelayMonitorMetricEvent(nil), firstChunk...), secondChunk...)
	if err := store.saveMonitorIntervalWithLimits(context.Background(), station.ID, source, []int64{7}, 0, start, end, collected, all, 3, 700); err == nil {
		t.Fatal("older second segment must fail after the first exact segment commits")
	}
	var coverage []relayMonitorCoverageRow
	if err := db.Where("station_id = ? AND source_hash = ? AND kind = 0", station.ID, source).Order("start_ns ASC").Find(&coverage).Error; err != nil {
		t.Fatal(err)
	}
	var facts int64
	if err := db.Model(&relayMonitorMetricFact{}).Where("station_id = ? AND source_hash = ? AND kind = 0", station.ID, source).Count(&facts).Error; err != nil {
		t.Fatal(err)
	}
	if len(coverage) != 2 || coverage[0].Start != start || coverage[0].End != 20 || coverage[1].Start != 20 || coverage[1].End != end || facts != 4 || relayCoverageHasCollection(coverage, start, end, collected.Add(time.Nanosecond)) {
		t.Fatalf("failed later chunk claimed missing coverage: coverage=%+v facts=%d", coverage, facts)
	}
	// A retry after the conflicting coverage time restores a merged exact
	// interval, with each source identity stored only once.
	if err := store.saveMonitorIntervalWithLimits(context.Background(), station.ID, source, []int64{7}, 0, start, end, later.Add(time.Second), all, 3, 700); err != nil {
		t.Fatal(err)
	}
	coverage = nil
	if err := db.Where("station_id = ? AND source_hash = ? AND kind = 0", station.ID, source).Find(&coverage).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&relayMonitorMetricFact{}).Where("station_id = ? AND source_hash = ? AND kind = 0", station.ID, source).Count(&facts).Error; err != nil {
		t.Fatal(err)
	}
	if len(coverage) != 1 || coverage[0].Start != start || coverage[0].End != end || facts != 4 || !relayCoverageHasCollection(coverage, start, end, later.Add(time.Second)) {
		t.Fatalf("retry did not restore full exact interval: coverage=%+v facts=%d", coverage, facts)
	}
}

func TestRelayMonitorStatisticsLargeIntervalChunkingPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	if err := db.AutoMigrate(&RelayStation{}, &relayMonitorMetricFact{}, &relayMonitorCoverageRow{}); err != nil {
		t.Fatal(err)
	}
	station := RelayStation{Name: "large-chunked-monitor-fixture", BaseURL: "http://example.invalid", APIKeyCipher: "fixture"}
	if err := db.Create(&station).Error; err != nil {
		t.Fatal(err)
	}
	store := NewRelayStations(db)
	source := relayMonitorTestHash("large-chunked-source")
	collected := time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond)
	start := collected.Add(-24 * time.Hour).UnixNano()
	end := collected.UnixNano()
	first, duration := int64(17), int64(42)
	requestHash := relayMonitorTestHash("large-request")
	clientHash := relayMonitorTestHash("large-client")
	const eventCount = 170951
	events := make([]RelayMonitorMetricEvent, 0, eventCount)
	for index := 0; index < eventCount; index++ {
		events = append(events, RelayMonitorMetricEvent{
			GroupID: 7, Kind: 0,
			Identity: relayMonitorTestHash(fmt.Sprintf("large-event-%d", index)), RequestHash: requestHash, ClientHash: clientHash,
			CreatedAt: start + int64(index)*500_000_000, Success: true, Model: "fixture-model",
			FirstTokenMS: &first, DurationMS: &duration,
		})
	}
	if estimated := int64(eventCount) * relayMonitorEventEstimatedBytes(events[0]); estimated <= maxRelayMonitorStatisticsBytes {
		t.Fatalf("fixture must exceed the production byte cap: bytes=%d cap=%d", estimated, maxRelayMonitorStatisticsBytes)
	}
	if err := store.SaveMonitorInterval(context.Background(), station.ID, source, []int64{7}, 0, start, end, collected, events); err != nil {
		t.Fatalf("large interval segmented save: %v", err)
	}
	var coverage []relayMonitorCoverageRow
	if err := db.Where("station_id = ? AND source_hash = ? AND kind = 0", station.ID, source).Find(&coverage).Error; err != nil {
		t.Fatal(err)
	}
	var facts int64
	if err := db.Model(&relayMonitorMetricFact{}).Where("station_id = ? AND source_hash = ? AND kind = 0", station.ID, source).Count(&facts).Error; err != nil {
		t.Fatal(err)
	}
	if facts != eventCount || len(coverage) != 1 || coverage[0].Start != start || coverage[0].End != end || !relayCoverageHasCollection(coverage, start, end, collected) {
		t.Fatalf("large segmented interval was not stored as full continuous coverage: coverage=%+v facts=%d want=%d", coverage, facts, eventCount)
	}
}

func TestRelayMonitorStatisticsAutoMigrateBeforeSQLPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	if err := db.AutoMigrate(&relayMonitorMetricFact{}, &relayMonitorCoverageRow{}); err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("../../migrations/0031_relay_monitor_statistics.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(string(migration)).Error; err != nil {
		t.Fatalf("SQL after AutoMigrate: %v", err)
	}
	for _, table := range []string{"relay_monitor_metric_facts", "relay_monitor_coverage"} {
		if !db.Migrator().HasTable(table) {
			t.Fatalf("missing table %s", table)
		}
	}
	for _, column := range []string{"created_at_ns", "collected_at"} {
		if !db.Migrator().HasColumn(&relayMonitorMetricFact{}, column) {
			t.Fatalf("missing metric fact column %s", column)
		}
	}
	for _, column := range []string{"start_ns", "end_ns", "collected_at", "latest_collected_at"} {
		if !db.Migrator().HasColumn(&relayMonitorCoverageRow{}, column) {
			t.Fatalf("missing coverage column %s", column)
		}
	}
}

func TestRelayMonitorStatisticsCombinedProjectionKeepsCanonicalRecentPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	if err := db.AutoMigrate(&RelayStation{}, &relayMonitorMetricFact{}, &relayMonitorCoverageRow{}); err != nil {
		t.Fatal(err)
	}
	station := RelayStation{Name: "combined-monitor-fixture", BaseURL: "http://example.invalid", APIKeyCipher: "fixture"}
	if err := db.Create(&station).Error; err != nil {
		t.Fatal(err)
	}
	store := NewRelayStations(db)
	ctx := context.Background()
	source := relayMonitorTestHash("combined-source")
	groups := []int64{7, 8}
	collected := time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond)
	const start, end = int64(1000), int64(3000)
	var usage, failures []RelayMonitorMetricEvent
	for _, group := range groups {
		for index := 0; index < 80; index++ {
			first, duration := int64(index), int64(index*2)
			event := RelayMonitorMetricEvent{
				GroupID: group, Kind: 0, Identity: relayMonitorTestHash(fmt.Sprintf("usage-%d-%d", group, index)),
				RequestHash: relayMonitorTestHash(fmt.Sprintf("request-%d-%d", group, index)),
				ClientHash:  relayMonitorTestHash(fmt.Sprintf("client-%d-%d", group, index)),
				CreatedAt:   start + int64(index*10), Success: true, Model: "fixture-model", Stream: true,
				FirstTokenMS: &first, DurationMS: &duration,
				InputTokens: 10, CacheReadTokens: 2, CacheCreationTokens: 3,
			}
			switch index {
			case 0:
				event.Stream = false
			case 1:
				event.Model = " GPT-5.6-LUNA "
			case 2:
				event.Model = "gpt-6-luna"
			}
			usage = append(usage, event)
			if index >= 77 {
				latest := event
				latest.Identity = relayMonitorTestHash(fmt.Sprintf("usage-latest-%d-%d", group, index))
				latest.CreatedAt++
				latest.Model = "latest-model"
				latestFirst, latestDuration := first+100, duration+200
				latest.FirstTokenMS, latest.DurationMS = &latestFirst, &latestDuration
				latest.InputTokens, latest.CacheReadTokens, latest.CacheCreationTokens = 20, 3, 7
				usage = append(usage, latest)
			}
		}
		failures = append(failures,
			RelayMonitorMetricEvent{GroupID: group, Kind: 1, Identity: relayMonitorTestHash(fmt.Sprintf("matched-%d", group)), RequestHash: relayMonitorTestHash(fmt.Sprintf("request-%d-0", group)), CreatedAt: 1950, FailureReason: "matched"},
			RelayMonitorMetricEvent{GroupID: group, Kind: 1, Identity: relayMonitorTestHash(fmt.Sprintf("orphan-old-%d", group)), ClientHash: relayMonitorTestHash(fmt.Sprintf("orphan-client-%d", group)), CreatedAt: 1900, FailureReason: "old"},
			RelayMonitorMetricEvent{GroupID: group, Kind: 1, Identity: relayMonitorTestHash(fmt.Sprintf("orphan-new-%d", group)), ClientHash: relayMonitorTestHash(fmt.Sprintf("orphan-client-%d", group)), CreatedAt: 1901, FailureReason: "orphan-new"},
		)
	}
	if err := store.SaveMonitorInterval(ctx, station.ID, source, groups, 0, start, end, collected, usage); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMonitorInterval(ctx, station.ID, source, groups, 1, start, end, collected, failures); err != nil {
		t.Fatal(err)
	}
	got, err := store.ReadMonitorStatistics(ctx, station.ID, source, groups, start, end, end-start)
	if err != nil {
		t.Fatal(err)
	}
	coverage, err := store.ReadMonitorCoverage(ctx, station.ID, strings.ToUpper(source), []int64{8, 7, 7}, start, end)
	if err != nil || !reflect.DeepEqual(coverage, got.Coverage) {
		t.Fatalf("planning coverage differs from transactional coverage: rows=%+v error=%v", coverage, err)
	}
	if len(got.Coverage) != 4 || len(got.Buckets) != 2 || len(got.Recent) != 120 {
		t.Fatalf("projection sizes coverage=%d buckets=%d recent=%d", len(got.Coverage), len(got.Buckets), len(got.Recent))
	}
	for _, bucket := range got.Buckets {
		if bucket.Total != 81 || bucket.SuccessCount != 80 || bucket.FailureCount != 1 || bucket.CacheSampleCount != 77 || bucket.CachePromptTokens != 1200 || bucket.CacheReadTokens != 157 || bucket.FirstTokenSum != 3460 || bucket.FirstTokenCount != 80 || bucket.DurationSum != 6920 || bucket.DurationCount != 80 {
			t.Fatalf("combined aggregate changed canonical metrics: %+v", bucket)
		}
	}
	for _, group := range groups {
		var recent []RelayMonitorMetricEvent
		for _, event := range got.Recent {
			if event.GroupID == group {
				recent = append(recent, event)
			}
		}
		if len(recent) != 60 || recent[0].CreatedAt != 1901 || recent[0].FailureReason != "orphan-new" || recent[59].CreatedAt != 1210 {
			t.Fatalf("group %d recent limit applied before canonical de-duplication: %+v", group, recent)
		}
		if recent[1].Model != "latest-model" || recent[1].FirstTokenMS == nil || *recent[1].FirstTokenMS != 179 {
			t.Fatalf("group %d recent detail does not match chosen canonical row: %+v", group, recent[1])
		}
	}
	missing, err := store.ReadMonitorStatistics(ctx, station.ID, relayMonitorTestHash("different-source"), groups, start, end, end-start)
	if err != nil || len(missing.Coverage) != 0 || len(missing.Buckets) != 0 || len(missing.Recent) != 0 {
		t.Fatalf("empty or isolated projection changed: %+v error=%v", missing, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.ReadMonitorCoverage(canceled, station.ID, source, groups, start, end); err == nil {
		t.Fatal("canceled planning read unexpectedly succeeded")
	}
}
