package storage

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

// Runs only with an explicit disposable PostgreSQL URL. The shared fixture
// creates an isolated schema and never reads application database settings.
func TestChannelStatisticsSnapshotsPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t)
	for attempt := 0; attempt < 2; attempt++ {
		for _, name := range []string{"0024_channel_statistics_snapshots.sql", "0026_channel_statistics_snapshot_history.sql"} {
			migration, err := os.ReadFile("../../migrations/" + name)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Exec(string(migration)).Error; err != nil {
				t.Fatalf("migration %s attempt %d: %v", name, attempt, err)
			}
		}
		if err := db.AutoMigrate(&ChannelStatisticsSnapshot{}); err != nil {
			t.Fatalf("model after SQL migration: %v", err)
		}
	}
	if err := db.Exec("CREATE TABLE IF NOT EXISTS channels (id BIGINT PRIMARY KEY, name TEXT NOT NULL, type TEXT NOT NULL, site_url TEXT NOT NULL, site_aliases JSONB NOT NULL DEFAULT '[]', username TEXT NOT NULL DEFAULT '', password_cipher TEXT NOT NULL DEFAULT '', credential_mode TEXT NOT NULL DEFAULT 'password', login_headers_json TEXT, login_params_json TEXT, balance_mode TEXT NOT NULL DEFAULT 'auto', manual_balance DOUBLE PRECISION NOT NULL DEFAULT 0, recharge_multiplier DOUBLE PRECISION NOT NULL DEFAULT 1, monitor_enabled BOOLEAN NOT NULL DEFAULT true, last_balance DOUBLE PRECISION, last_balance_at TIMESTAMPTZ, last_error TEXT NOT NULL DEFAULT '', deleted_at TIMESTAMPTZ)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&BalanceChangeLog{}, &BalanceSnapshot{}, &ChannelDailyBalance{}, &OperationLedgerEntry{}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	scope := func(key string) string { digest := sha256.Sum256([]byte(key)); return fmt.Sprintf("%x", digest[:]) }
	row := func(rangeKey, key string, captured time.Time, payload string) ChannelStatisticsSnapshot {
		return ChannelStatisticsSnapshot{RangeKey: rangeKey, ScopeHash: scope(key), SnapshotVersion: 1, SnapshotJSON: payload, SnapshotAt: captured}
	}
	// A fixed accounting cutoff must exclude later consumption, recharges and
	// live balances, while keeping entries exactly on both interval boundaries.
	since := now.Add(-time.Hour)
	if err := db.Exec(`INSERT INTO channels (id,name,type,site_url,username,password_cipher,login_headers_json,login_params_json,balance_mode,last_balance,last_balance_at,last_error,deleted_at) VALUES
		(7,'fixture','newapi','https://fixture.invalid','private-user','cipher','{"Authorization":"fixture"}','{"password":"fixture"}','manual',1,?,'private-error',NULL),
		(8,'deleted','newapi','https://deleted.invalid','','',NULL,NULL,'manual',NULL,NULL,'',?)`, now.Add(time.Minute), now).Error; err != nil {
		t.Fatal(err)
	}
	channels, err := NewChannels(db).ListForStatistics(ctx)
	if err != nil || len(channels) != 1 || channels[0].ID != 7 || channels[0].PasswordCipher != "" || channels[0].Username != "" || channels[0].LoginHeadersJSON != "" || channels[0].LoginParamsJSON != "" || channels[0].LastError != "" || channels[0].LastBalanceAt != nil {
		t.Fatalf("statistics projection exposes credentials or deleted channel: %+v %v", channels, err)
	}
	for _, sample := range []BalanceSnapshot{
		{ChannelID: 7, Balance: 100, SampledAt: since.Add(-time.Minute)},
		{ChannelID: 7, Balance: 100, SampledAt: since},
		{ChannelID: 7, Balance: 80, SampledAt: now},
		{ChannelID: 7, Balance: 1, SampledAt: now.Add(time.Minute)},
	} {
		if err := db.Create(&sample).Error; err != nil {
			t.Fatal(err)
		}
	}
	for index, change := range []BalanceChangeLog{
		{ChannelID: 7, PreviousBalance: 101, NewBalance: 100, Delta: -1, Kind: "consumption", DetectedAt: since.Add(-time.Microsecond)},
		{ChannelID: 7, PreviousBalance: 100, NewBalance: 95, Delta: -5, Kind: "consumption", DetectedAt: since},
		{ChannelID: 7, PreviousBalance: 95, NewBalance: 80, Delta: -15, Kind: "consumption", DetectedAt: now},
		{ChannelID: 7, PreviousBalance: 80, NewBalance: 1, Delta: -79, Kind: "consumption", DetectedAt: now.Add(time.Microsecond)},
	} {
		change.BalanceSnapshotID = uint(index + 1)
		if err := db.Create(&change).Error; err != nil {
			t.Fatal(err)
		}
	}
	channelID := uint(7)
	for _, entry := range []OperationLedgerEntry{
		{ChannelID: &channelID, Direction: "expense", Category: "upstream_recharge", Amount: 5, OccurredAt: since},
		{ChannelID: &channelID, Direction: "expense", Category: "upstream_recharge", Amount: 10, OccurredAt: now},
		{ChannelID: &channelID, Direction: "expense", Category: "upstream_recharge", Amount: 900, OccurredAt: now.Add(time.Microsecond)},
		{ChannelID: &channelID, Direction: "income", Category: "upstream_recharge", Amount: 100, OccurredAt: since},
		{ChannelID: &channelID, Direction: "expense", Category: "other", Amount: 100, OccurredAt: since},
		{Direction: "expense", Category: "upstream_recharge", Amount: 100, OccurredAt: since},
	} {
		if err := db.Create(&entry).Error; err != nil {
			t.Fatal(err)
		}
	}
	consumption, err := NewRates(db).ChannelConsumptionTotalsAt(ctx, since, now)
	if err != nil || consumption[7] != 35 {
		t.Fatalf("fixed-cutoff consumption=%v err=%v want=35 (100+15-80)", consumption, err)
	}
	recharges, err := NewOperations(db).ChannelRechargeTotalsAt(ctx, now)
	if err != nil || len(recharges) != 1 || recharges[7] != 15 {
		t.Fatalf("fixed-cutoff recharge=%v err=%v want={7:15}", recharges, err)
	}

	store := NewChannelStatisticsSnapshots(db)
	save := func(snapshot ChannelStatisticsSnapshot) {
		t.Helper()
		if err := store.Save(ctx, snapshot); err != nil {
			t.Fatal(err)
		}
	}
	load := func(rangeKey, key string) *ChannelStatisticsSnapshot {
		t.Helper()
		snapshot, err := store.Load(ctx, rangeKey, scope(key), now)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}

	initial := row("24h", "initial", now.Add(-time.Hour), `{"marker":"initial"}`)
	save(initial)
	for i := 0; i < 2; i++ {
		got := load("24h", "initial")
		if got == nil || got.SnapshotJSON != initial.SnapshotJSON || !got.SnapshotAt.Equal(initial.SnapshotAt) {
			t.Fatalf("load changed timestamp/payload: %+v", got)
		}
	}
	for _, older := range []time.Time{initial.SnapshotAt.Add(-time.Second), initial.SnapshotAt} {
		save(row("24h", "initial", older, `{"marker":"should-not-win"}`))
	}
	if got := load("24h", "initial"); got == nil || got.SnapshotJSON != initial.SnapshotJSON {
		t.Fatalf("older/equal write replaced completed snapshot: %+v", got)
	}
	newer := row("24h", "initial", now.Add(-30*time.Minute), `{"marker":"newer"}`)
	save(newer)
	save(row("today", "initial", newer.SnapshotAt, `{"marker":"other-range"}`))
	save(row("24h", "other-scope", newer.SnapshotAt, `{"marker":"other-scope"}`))
	if got := load("24h", "initial"); got == nil || got.SnapshotJSON != newer.SnapshotJSON {
		t.Fatalf("newer snapshot missing: %+v", got)
	}
	for _, tc := range []struct{ rangeKey, key, want string }{
		{"today", "initial", `{"marker":"other-range"}`},
		{"24h", "other-scope", `{"marker":"other-scope"}`},
	} {
		if got := load(tc.rangeKey, tc.key); got == nil || got.SnapshotJSON != tc.want {
			t.Fatalf("range/scope collision: %+v", got)
		}
	}

	// Display age never discards a complete persistent capture.
	old := row("24h", "old", now.Add(-7*24*time.Hour), `{"marker":"week-old"}`)
	old.ConfigurationHash = scope("stable-config")
	save(old)
	if got := load("24h", "old"); got == nil || got.SnapshotJSON != old.SnapshotJSON || !got.SnapshotAt.Equal(old.SnapshotAt) {
		t.Fatalf("old persistent complete capture was discarded: %+v", got)
	}
	history, err := store.LoadHistory(ctx, "24h", old.ConfigurationHash, now, 64)
	if err != nil {
		t.Fatal(err)
	}
	foundOld := false
	for _, candidate := range history {
		foundOld = foundOld || candidate.ScopeHash == old.ScopeHash
	}
	if !foundOld {
		t.Fatal("stable configuration did not load week-old capture")
	}
	// Bypass validation to ensure SQL itself bounds version, future dates,
	// and encoded JSON bytes before any oversized payload reaches Go.
	for _, invalid := range []ChannelStatisticsSnapshot{
		row("24h", "future", now.Add(time.Minute), `{}`),
		row("24h", "oversized", now.Add(-time.Minute), channelStatisticsPaddingJSON(MaxChannelStatisticsSnapshotBytes+1)),
	} {
		if err := db.Create(&invalid).Error; err != nil {
			t.Fatal(err)
		}
		got, err := store.Load(ctx, invalid.RangeKey, invalid.ScopeHash, now)
		if err != nil || got != nil {
			t.Fatalf("SQL accepted future/oversized snapshot: %+v %v", got, err)
		}
	}
	badVersion := row("24h", "old-version", now.Add(-time.Minute), `{}`)
	badVersion.SnapshotVersion = 2
	if err := db.Create(&badVersion).Error; err != nil {
		t.Fatal(err)
	}
	if got := load("24h", "old-version"); got != nil {
		t.Fatal("unsupported version loaded")
	}

	// With fewer than 64 rows, pruning must not remove history for age alone.
	if err := store.Prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	if got := load("24h", "old"); got == nil || !got.SnapshotAt.Equal(old.SnapshotAt) {
		t.Fatal("capacity prune removed a week-old capture despite available capacity")
	}
	// Different stable source configurations and ranges cannot enter this
	// history query. Empty identities are legacy candidates validated upstream.
	other := row("24h", "other-identity", now.Add(-time.Minute), `{}`)
	other.ConfigurationHash = scope("other-stable-config")
	save(other)
	otherRange := row("today", "same-identity", now.Add(-time.Minute), `{}`)
	otherRange.ConfigurationHash = old.ConfigurationHash
	save(otherRange)
	history, err = store.LoadHistory(ctx, "24h", old.ConfigurationHash, now, 64)
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range history {
		if candidate.RangeKey != "24h" || (candidate.ConfigurationHash != "" && candidate.ConfigurationHash != old.ConfigurationHash) || candidate.ScopeHash == other.ScopeHash || candidate.ScopeHash == otherRange.ScopeHash {
			t.Fatalf("history leaked another configuration/range: %+v", candidate)
		}
	}
	// Concurrent competing writers must leave the strictly latest capture.
	var workers sync.WaitGroup
	writeErrors := make(chan error, 16)
	for index := 0; index < 16; index++ {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			writeErrors <- store.Save(ctx, row("7d", "concurrent", now.Add(time.Duration(index-100)*time.Second), fmt.Sprintf(`{"sequence":%d}`, index)))
		}(index)
	}
	workers.Wait()
	close(writeErrors)
	for err := range writeErrors {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := load("7d", "concurrent"); got == nil || got.SnapshotJSON != `{"sequence":15}` {
		t.Fatalf("concurrent stale writer won: %+v", got)
	}

	// Many hourly captures from one stable configuration must not evict a
	// different range that has remained unable to produce a newer complete one.
	failingRange := row("30d", "failing-range", now.Add(-30*24*time.Hour), `{"marker":"last-complete"}`)
	failingRange.ConfigurationHash = old.ConfigurationHash
	save(failingRange)
	var latestHour ChannelStatisticsSnapshot
	for index := 0; index < 75; index++ {
		latestHour = row("24h", fmt.Sprintf("hour-%d", index), now.Add(time.Duration(index-100)*time.Hour), fmt.Sprintf(`{"hour":%d}`, index))
		latestHour.ConfigurationHash = old.ConfigurationHash
		save(latestHour)
	}
	if err := store.Prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	var stableCount int64
	if err := db.Model(&ChannelStatisticsSnapshot{}).Where("range_key = ? AND configuration_hash = ?", "24h", old.ConfigurationHash).Count(&stableCount).Error; err != nil || stableCount != 1 {
		t.Fatalf("hourly stable history was not reduced to one capture: count=%d err=%v", stableCount, err)
	}
	if got := load("24h", "hour-74"); got == nil || got.SnapshotJSON != latestHour.SnapshotJSON || !got.SnapshotAt.Equal(latestHour.SnapshotAt) {
		t.Fatalf("dedup changed newest capture or kept an older one: %+v", got)
	}
	if got := load("30d", "failing-range"); got == nil || got.SnapshotJSON != failingRange.SnapshotJSON || !got.SnapshotAt.Equal(failingRange.SnapshotAt) {
		t.Fatalf("hourly captures evicted another range's last complete history: %+v", got)
	}
	// Unattributed legacy generations remain separate and use the final cap.
	for index := 0; index < 70; index++ {
		save(row("all", fmt.Sprintf("generation-%d", index), now.Add(time.Duration(index-100)*time.Minute), `{}`))
	}
	oldRange := row("30d", "last-known-range", now.Add(-7*24*time.Hour), `{}`)
	if err := db.Create(&oldRange).Error; err != nil {
		t.Fatal(err)
	}
	var beforePrune, retained []ChannelStatisticsSnapshot
	if err := db.Order("snapshot_at DESC,id DESC").Find(&beforePrune).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.Prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := db.Model(&ChannelStatisticsSnapshot{}).Count(&count).Error; err != nil || count != 64 {
		t.Fatalf("prune count=%d err=%v", count, err)
	}
	if got := load("30d", "last-known-range"); got == nil || !got.SnapshotAt.Equal(oldRange.SnapshotAt) || got.SnapshotJSON != oldRange.SnapshotJSON {
		t.Fatalf("busy range evicted the last capture of a cold range: %+v", got)
	}
	if err := db.Order("snapshot_at DESC,id DESC").Find(&retained).Error; err != nil {
		t.Fatal(err)
	}
	// Independently reserve the newest row of each range, then fill remaining
	// capacity with the newest distinct configurations (legacy rows stay distinct).
	firstRange, seenConfiguration := make(map[string]bool), make(map[string]bool)
	var reserved, remaining []ChannelStatisticsSnapshot
	for _, snapshot := range beforePrune {
		first := !firstRange[snapshot.RangeKey]
		firstRange[snapshot.RangeKey] = true
		configuration := snapshot.RangeKey + ":" + snapshot.ConfigurationHash
		if snapshot.ConfigurationHash != "" && seenConfiguration[configuration] {
			continue
		}
		seenConfiguration[configuration] = true
		if first {
			reserved = append(reserved, snapshot)
		} else {
			remaining = append(remaining, snapshot)
		}
	}
	expected := append(reserved, remaining...)
	if len(expected) > 64 {
		expected = expected[:64]
	}
	expectedIDs := make(map[uint]bool, len(expected))
	for _, snapshot := range expected {
		expectedIDs[snapshot.ID] = true
	}
	if len(retained) != len(expectedIDs) {
		t.Fatalf("prune retained %d rows, want %d", len(retained), len(expectedIDs))
	}
	for _, snapshot := range retained {
		if !expectedIDs[snapshot.ID] {
			t.Fatalf("prune retained an unexpected row: id=%d range=%s", snapshot.ID, snapshot.RangeKey)
		}
	}
}
