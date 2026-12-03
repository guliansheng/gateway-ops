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
	migration, err := os.ReadFile("../../migrations/0024_channel_statistics_snapshots.sql")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := db.Exec(string(migration)).Error; err != nil {
			t.Fatalf("migration attempt %d: %v", attempt, err)
		}
		if err := db.AutoMigrate(&ChannelStatisticsSnapshot{}); err != nil {
			t.Fatalf("model after SQL migration: %v", err)
		}
	}
	if err := db.Exec("CREATE TABLE IF NOT EXISTS channels (id BIGINT PRIMARY KEY, name TEXT NOT NULL, type TEXT NOT NULL, site_url TEXT NOT NULL, username TEXT NOT NULL DEFAULT '', password_cipher TEXT NOT NULL DEFAULT '', credential_mode TEXT NOT NULL DEFAULT 'password', login_headers_json TEXT, login_params_json TEXT, balance_mode TEXT NOT NULL DEFAULT 'auto', manual_balance DOUBLE PRECISION NOT NULL DEFAULT 0, recharge_multiplier DOUBLE PRECISION NOT NULL DEFAULT 1, monitor_enabled BOOLEAN NOT NULL DEFAULT true, last_balance DOUBLE PRECISION, last_balance_at TIMESTAMPTZ, last_error TEXT NOT NULL DEFAULT '', deleted_at TIMESTAMPTZ)").Error; err != nil {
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

	// Bypass validation to ensure SQL itself bounds version, age, future dates,
	// and encoded JSON bytes before any oversized payload reaches Go.
	for _, invalid := range []ChannelStatisticsSnapshot{
		row("24h", "old", now.Add(-ChannelStatisticsSnapshotMaxAge), `{}`),
		row("24h", "future", now.Add(time.Minute), `{}`),
		row("24h", "oversized", now.Add(-time.Minute), channelStatisticsPaddingJSON(MaxChannelStatisticsSnapshotBytes+1)),
	} {
		if err := db.Create(&invalid).Error; err != nil {
			t.Fatal(err)
		}
		got, err := store.Load(ctx, invalid.RangeKey, invalid.ScopeHash, now)
		if err != nil || got != nil {
			t.Fatalf("SQL accepted expired/future/oversized snapshot: %+v %v", got, err)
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

	for index := 0; index < 70; index++ {
		save(row("all", fmt.Sprintf("generation-%d", index), now.Add(time.Duration(index-100)*time.Minute), `{}`))
	}
	tooOld := row("30d", "expired", now.Add(-ChannelStatisticsSnapshotMaxAge), `{}`)
	if err := db.Create(&tooOld).Error; err != nil {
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
	if err := db.Model(&ChannelStatisticsSnapshot{}).Where("scope_hash = ?", scope("expired")).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("expired row retained: %d %v", count, err)
	}
	if err := db.Order("snapshot_at DESC,id DESC").Find(&retained).Error; err != nil {
		t.Fatal(err)
	}
	for index, snapshot := range retained {
		if snapshot.ID != beforePrune[index].ID {
			t.Fatalf("prune retained a different rank at %d: id=%d want=%d", index, snapshot.ID, beforePrune[index].ID)
		}
	}
}
