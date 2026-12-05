package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// These opt-in tests use only the explicitly disposable test URL. They create a
// new schema, never read app configuration/credentials, and never call upstream.
// Run in a cached Go container sharing the loopback of a network-none, tmpfs-only
// PostgreSQL test container, without published ports or an application database.
func financialHistoryPostgresDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("GATEWAYOPS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set GATEWAYOPS_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	address, err := url.Parse(dsn)
	if err != nil || address.Scheme != "postgres" {
		t.Fatal("financial history tests require an explicit postgres:// disposable database URL")
	}
	base, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	connection, err := base.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	schema := fmt.Sprintf("account_financial_history_test_%d", time.Now().UnixNano())
	if err := base.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	query := address.Query()
	query.Set("search_path", schema)
	address.RawQuery = query.Encode()
	db, err := gorm.Open(postgres.Open(address.String()), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func financialHistoryPostgresMigrate(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.AutoMigrate(&RelayStation{}); err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("../../migrations/0028_relay_account_financial_history.sql")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := db.Exec(string(migration)).Error; err != nil {
			t.Fatalf("0028 attempt %d: %v", i, err)
		}
		if err := db.AutoMigrate(&RelayAccountFinancialBinding{}, &relayAccountFinancialObservation{}, &RelayAccountUsageArchive{}); err != nil {
			t.Fatalf("financial AutoMigrate attempt %d: %v", i, err)
		}
		if err := migrateRelayAccountFinancialHistory(db); err != nil {
			t.Fatalf("financial guards attempt %d: %v", i, err)
		}
	}
	for _, station := range []RelayStation{{ID: 1, Name: "fixture-1", BaseURL: "https://station-1.invalid"}, {ID: 2, Name: "fixture-2", BaseURL: "https://station-2.invalid"}, {ID: 3, Name: "retired", BaseURL: "https://retired.invalid", DeletedAt: gorm.DeletedAt{Time: time.Now().Add(-time.Hour), Valid: true}}} {
		if err := db.Create(&station).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func financialHistoryBindings(t *testing.T, repo *RelayStations, station uint) []RelayAccountFinancialBinding {
	t.Helper()
	byStation, err := repo.ListAccountFinancialBindings(context.Background(), []uint{station})
	if err != nil {
		t.Fatal(err)
	}
	return byStation[station]
}

func TestRelayAccountFinancialBindingsPostgres(t *testing.T) {
	db := financialHistoryPostgresDB(t)
	financialHistoryPostgresMigrate(t, db)
	repo := NewRelayStations(db)
	ctx := context.Background()
	source, otherSource := strings.Repeat("a", 64), strings.Repeat("b", 64)
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	channel, multiplier := uint(42), 0.5
	original := RelayAccountFinancialBinding{AccountExternalID: 11, MonitorChannelID: &channel, UpstreamGroup: "fixture-group", CostMultiplier: &multiplier, UserChargeExcluded: true, Evidence: "channel_group"}
	observe := func(station uint, source string, rows []RelayAccountFinancialBinding, live []int64, observedAt time.Time) {
		t.Helper()
		if err := repo.ObserveAccountFinancialBindings(ctx, station, source, rows, live, observedAt); err != nil {
			t.Fatal(err)
		}
	}
	observe(1, source, []RelayAccountFinancialBinding{original}, []int64{11}, at)
	first := financialHistoryBindings(t, repo, 1)[0]
	if first.ID == 0 || !first.ValidFrom.Equal(at) || !first.LastObservedAt.Equal(at) || first.DeletedAt != nil || first.ValidUntil != nil {
		t.Fatalf("invalid initial version: %+v", first)
	}
	observe(1, source, []RelayAccountFinancialBinding{original}, []int64{11}, at.Add(time.Minute))
	same := financialHistoryBindings(t, repo, 1)[0]
	if same.ID != first.ID || !same.ValidFrom.Equal(at) || !same.LastObservedAt.Equal(at.Add(time.Minute)) {
		t.Fatalf("same values created new version: %+v", same)
	}

	// A resolved nil is explicit no association, never inherit the old channel.
	unbound := RelayAccountFinancialBinding{AccountExternalID: 11, Evidence: "unbound"}
	observe(1, source, []RelayAccountFinancialBinding{unbound}, []int64{11}, at.Add(2*time.Minute))
	current := financialHistoryBindings(t, repo, 1)[0]
	if current.ID == first.ID || current.MonitorChannelID != nil || current.CostMultiplier != nil || current.UpstreamGroup != "" || current.UserChargeExcluded || current.Evidence != "unbound" {
		t.Fatalf("nil resolved mapping borrowed old values: %+v", current)
	}
	var closed RelayAccountFinancialBinding
	if err := db.First(&closed, first.ID).Error; err != nil {
		t.Fatal(err)
	}
	if closed.ValidUntil == nil || !closed.ValidUntil.Equal(at.Add(2*time.Minute)) || !sameAccountFinancialBinding(closed, original) || !closed.ValidFrom.Equal(at) || !closed.LastObservedAt.Equal(at.Add(time.Minute)) {
		t.Fatalf("historical values changed on version close: %+v", closed)
	}
	observe(1, source, []RelayAccountFinancialBinding{original}, []int64{11}, at.Add(time.Minute))
	observe(1, source, []RelayAccountFinancialBinding{original}, []int64{11}, at.Add(2*time.Minute))
	if got := financialHistoryBindings(t, repo, 1)[0]; got.ID != current.ID || !got.LastObservedAt.Equal(at.Add(2*time.Minute)) || got.MonitorChannelID != nil {
		t.Fatalf("old/equal observation rolled back version: %+v", got)
	}

	// Missing live IDs mark only current tombstones; repeated absence must not
	// manufacture a version or overwrite the first removal time.
	observe(1, source, nil, nil, at.Add(3*time.Minute))
	observe(1, source, nil, nil, at.Add(4*time.Minute))
	deleted := financialHistoryBindings(t, repo, 1)[0]
	if deleted.ID != current.ID || deleted.DeletedAt == nil || !deleted.DeletedAt.Equal(at.Add(3*time.Minute)) || !deleted.LastObservedAt.Equal(at.Add(2*time.Minute)) || deleted.ValidUntil != nil {
		t.Fatalf("tombstone hidden or removal timestamp changed: %+v", deleted)
	}
	observe(1, source, []RelayAccountFinancialBinding{unbound}, []int64{11}, at.Add(3*time.Minute+time.Second))
	if got := financialHistoryBindings(t, repo, 1)[0]; got.DeletedAt == nil || got.ID != current.ID {
		t.Fatal("older complete list resurrected tombstone")
	}
	observe(1, source, []RelayAccountFinancialBinding{unbound}, []int64{11}, at.Add(5*time.Minute))
	reappeared := financialHistoryBindings(t, repo, 1)[0]
	if reappeared.ID != current.ID || reappeared.DeletedAt != nil || !reappeared.LastObservedAt.Equal(at.Add(5*time.Minute)) {
		t.Fatalf("same values on reappearance lost identity: %+v", reappeared)
	}

	// Same external ID, different source/station remain independently versioned.
	observe(1, otherSource, []RelayAccountFinancialBinding{original}, []int64{11}, at.Add(6*time.Minute))
	observe(2, source, []RelayAccountFinancialBinding{original}, []int64{11}, at.Add(6*time.Minute))
	rows := financialHistoryBindings(t, repo, 1)
	if len(rows) != 2 || rows[0].ID >= rows[1].ID || rows[0].SourceKey != source || rows[1].SourceKey != otherSource || len(financialHistoryBindings(t, repo, 2)) != 1 {
		t.Fatalf("station/source isolation or stable IDs failed: %+v", rows)
	}
	if err := repo.MarkAccountFinancialDeleted(ctx, 1, source, 11, at.Add(7*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkAccountFinancialDeleted(ctx, 1, source, 11, at.Add(8*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkAccountFinancialDeleted(ctx, 1, source, 999, at.Add(8*time.Minute)); err != nil {
		t.Fatal("missing binding delete not idempotent", err)
	}
	observe(1, source, []RelayAccountFinancialBinding{unbound}, []int64{11}, at.Add(6*time.Minute+time.Second))
	got := financialHistoryBindings(t, repo, 1)
	if got[0].DeletedAt == nil || !got[0].DeletedAt.Equal(at.Add(7*time.Minute)) || got[1].DeletedAt != nil || financialHistoryBindings(t, repo, 2)[0].DeletedAt != nil {
		t.Fatalf("explicit delete crossed scope or stale list resurrected: %+v", got)
	}
	observe(1, source, []RelayAccountFinancialBinding{original}, []int64{11}, at.Add(9*time.Minute))
	got = financialHistoryBindings(t, repo, 1)
	if got[0].ID != rows[1].ID || got[1].ID == current.ID || got[1].DeletedAt != nil || got[1].SourceKey != source || !sameAccountFinancialBinding(got[1], original) {
		t.Fatalf("changed values on reappearance not versioned: %+v", got)
	}

	// Empty first observations are durable too, including across a new DB handle.
	emptySource := strings.Repeat("c", 64)
	observe(2, emptySource, nil, nil, at.Add(10*time.Minute))
	dsn := db.Dialector.(*postgres.Dialector).Config.DSN
	reopened, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	reopenedSQL, err := reopened.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopenedSQL.Close() })
	restarted := NewRelayStations(reopened)
	if err := restarted.ObserveAccountFinancialBindings(ctx, 2, emptySource, []RelayAccountFinancialBinding{unbound}, []int64{11}, at.Add(9*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(financialHistoryBindings(t, restarted, 2)) != 1 {
		t.Fatal("restart forgot newer empty observation")
	}
	if !reflect.DeepEqual(financialHistoryBindings(t, repo, 1), financialHistoryBindings(t, restarted, 1)) {
		t.Fatal("restart changed binding history")
	}

	for _, station := range []uint{3, 999} {
		if err := repo.ObserveAccountFinancialBindings(ctx, station, source, []RelayAccountFinancialBinding{unbound}, []int64{11}, at); !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("removed station observation accepted: %d %v", station, err)
		}
		if err := repo.MarkAccountFinancialDeleted(ctx, station, source, 11, at); !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("removed station deletion accepted: %d %v", station, err)
		}
	}

	// DB guards enforce immutable values and one current row, even without repo.
	for _, statement := range []string{
		fmt.Sprintf("UPDATE relay_account_financial_bindings SET monitor_channel_id = 99 WHERE id = %d", first.ID),
		fmt.Sprintf("UPDATE relay_account_financial_bindings SET valid_until = NULL WHERE id = %d", first.ID),
		fmt.Sprintf("UPDATE relay_account_financial_bindings SET last_observed_at = valid_from - interval '1 second' WHERE id = %d", first.ID),
		fmt.Sprintf("DELETE FROM relay_account_financial_bindings WHERE id = %d", first.ID),
	} {
		if err := db.Exec(statement).Error; err == nil {
			t.Fatalf("database allowed immutable financial mutation: %s", statement)
		}
	}
	duplicate := original
	duplicate.RelayStationID, duplicate.SourceKey, duplicate.ValidFrom, duplicate.LastObservedAt = 1, source, at, at
	if err := db.Create(&duplicate).Error; err == nil {
		t.Fatal("partial current-version uniqueness not enforced")
	}
	for _, change := range []func(*RelayAccountFinancialBinding){
		func(r *RelayAccountFinancialBinding) { r.CostMultiplier = financialFloat(math.NaN()) },
		func(r *RelayAccountFinancialBinding) { r.CostMultiplier = financialFloat(math.Inf(1)) },
		func(r *RelayAccountFinancialBinding) { r.CostMultiplier = financialFloat(-1) },
		func(r *RelayAccountFinancialBinding) { r.ValidUntil = financialTime(at.Add(-time.Second)) },
		func(r *RelayAccountFinancialBinding) { r.UpstreamGroup = strings.Repeat("g", 257) },
		func(r *RelayAccountFinancialBinding) { r.Evidence = "raw\nresponse" },
	} {
		invalid := duplicate
		invalid.ID, invalid.AccountExternalID = 0, 12345
		change(&invalid)
		if err := db.Create(&invalid).Error; err == nil {
			t.Fatalf("database allowed invalid binding: %+v", invalid)
		}
	}
	if err := db.Model(&RelayStation{}).Where("id = 1").Update("deleted_at", time.Now()).Error; err != nil {
		t.Fatal(err)
	}
	if len(financialHistoryBindings(t, repo, 1)) != 0 {
		t.Fatal("removed station financial rows still exposed")
	}
	var historyCount int64
	if err := db.Model(&RelayAccountFinancialBinding{}).Where("relay_station_id = 1").Count(&historyCount).Error; err != nil || historyCount != 4 {
		t.Fatalf("station removal deleted financial history: count=%d %v", historyCount, err)
	}
}

func financialFloat(value float64) *float64    { return &value }
func financialTime(value time.Time) *time.Time { return &value }

func TestRelayAccountFinancialConcurrencyAndBatchPostgres(t *testing.T) {
	db := financialHistoryPostgresDB(t)
	financialHistoryPostgresMigrate(t, db)
	repo := NewRelayStations(db)
	ctx := context.Background()
	source := strings.Repeat("a", 64)
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	var wg sync.WaitGroup
	errOut := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			row := RelayAccountFinancialBinding{AccountExternalID: 11, Evidence: fmt.Sprintf("version-%02d", i)}
			errOut <- repo.ObserveAccountFinancialBindings(ctx, 1, source, []RelayAccountFinancialBinding{row}, []int64{11}, at.Add(time.Duration(i)*time.Second))
		}(i)
	}
	wg.Wait()
	close(errOut)
	for err := range errOut {
		if err != nil {
			t.Fatal(err)
		}
	}
	current := financialHistoryBindings(t, repo, 1)
	if len(current) != 1 || current[0].Evidence != "version-19" || !current[0].LastObservedAt.Equal(at.Add(19*time.Second)) {
		t.Fatalf("concurrent observation newest did not win: %+v", current)
	}
	var invalid int64
	if err := db.Raw(`SELECT count(*) FROM relay_account_financial_bindings WHERE valid_until IS NOT NULL AND valid_until <= valid_from`).Scan(&invalid).Error; err != nil || invalid != 0 {
		t.Fatalf("concurrent invalid version interval: %d %v", invalid, err)
	}

	// Full supported batches are actually inserted, not merely validated.
	batchSource := strings.Repeat("d", 64)
	bindings := make([]RelayAccountFinancialBinding, MaxRelayAccountFinancialBatch)
	live := make([]int64, MaxRelayAccountFinancialBatch)
	for i := range bindings {
		live[i] = int64(i + 1)
		bindings[i] = RelayAccountFinancialBinding{AccountExternalID: live[i], UpstreamGroup: strings.Repeat("g", 256), Evidence: strings.Repeat("e", 128)}
	}
	if err := repo.ObserveAccountFinancialBindings(ctx, 2, batchSource, bindings, live, at); err != nil {
		t.Fatal(err)
	}
	got := financialHistoryBindings(t, repo, 2)
	if len(got) != MaxRelayAccountFinancialBatch || len(got[0].UpstreamGroup) != 256 || len(got[0].Evidence) != 128 {
		t.Fatalf("full batch or exact size boundary lost: %d", len(got))
	}
}

func TestRelayAccountUsageArchivesPostgres(t *testing.T) {
	db := financialHistoryPostgresDB(t)
	financialHistoryPostgresMigrate(t, db)
	repo := NewRelayStations(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	at := now.Add(-3 * time.Hour)
	day := at.Format(time.DateOnly)
	source, otherSource := strings.Repeat("a", 64), strings.Repeat("b", 64)
	channel, multiplier := uint(42), 0.5
	binding := RelayAccountFinancialBinding{AccountExternalID: 11, MonitorChannelID: &channel, UpstreamGroup: "fixture-group", CostMultiplier: &multiplier, Evidence: "channel_group"}
	if err := repo.ObserveAccountFinancialBindings(ctx, 1, source, []RelayAccountFinancialBinding{binding}, []int64{11}, at.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	current := financialHistoryBindings(t, repo, 1)[0]
	original := financialHistoryFixtureArchive(t, "UTC", day, day, at)
	original.BindingID, original.MonitorChannelID, original.UpstreamGroup, original.CostMultiplier, original.Evidence = &current.ID, current.MonitorChannelID, current.UpstreamGroup, current.CostMultiplier, current.Evidence
	save := func(rows ...RelayAccountUsageArchive) {
		t.Helper()
		if err := repo.SaveAccountUsageArchives(ctx, rows); err != nil {
			t.Fatal(err)
		}
	}
	load := func(station uint, source string, account int64, limit int) []RelayAccountUsageArchive {
		t.Helper()
		rows, err := NewRelayStations(db).ListAccountUsageArchives(ctx, station, source, account, limit)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	save(original, original)
	first := load(1, source, 11, 200)[0]
	if first.ID == 0 || first.UserCharge != 10 || first.AccountCost != 4 || !first.CapturedAt.Equal(at) || first.BindingID == nil || *first.BindingID != current.ID {
		t.Fatalf("original amount/capture attribution lost: %+v", first)
	}
	unchanged := original
	unchanged.CapturedAt, unchanged.Until = at.Add(90*time.Minute), at.Add(90*time.Minute)
	save(unchanged)
	if got := load(1, source, 11, 200); len(got) != 1 || got[0].ID != first.ID || !got[0].CapturedAt.Equal(at) {
		t.Fatal("identical projection manufactured moving-capture rows")
	}
	older := original
	older.CapturedAt, older.Until, older.UserCharge = at.Add(-time.Second), at.Add(-time.Second), 99
	save(older)
	equal := original
	equal.UserCharge = 99
	save(equal)
	if len(load(1, source, 11, 200)) != 1 {
		t.Fatal("old/equal capture mutated or appended original")
	}
	changed := original
	changed.CapturedAt, changed.Until, changed.UserCharge = at.Add(59*time.Minute), at.Add(59*time.Minute), 20
	save(changed)
	if len(load(1, source, 11, 200)) != 1 {
		t.Fatal("open query amounts sampled more than hourly")
	}
	changed.CapturedAt, changed.Until = at.Add(time.Hour), at.Add(time.Hour)
	save(changed)
	if got := load(1, source, 11, 1); len(got) != 1 || got[0].UserCharge != 20 || !got[0].CapturedAt.Equal(changed.CapturedAt) {
		t.Fatalf("hourly new amount not sampled: %+v", got)
	}
	// BindingID can refer to a closed version; captured attribution is immutable
	// even if the current version is now explicitly unbound.
	newBinding := RelayAccountFinancialBinding{AccountExternalID: 11, Evidence: "unbound", UserChargeExcluded: true}
	if err := repo.ObserveAccountFinancialBindings(ctx, 1, source, []RelayAccountFinancialBinding{newBinding}, []int64{11}, at.Add(time.Hour+time.Second)); err != nil {
		t.Fatal(err)
	}
	newCurrent := financialHistoryBindings(t, repo, 1)[0]
	remapped := changed
	remapped.CapturedAt, remapped.Until = at.Add(time.Hour+2*time.Second), at.Add(time.Hour+2*time.Second)
	remapped.BindingID, remapped.MonitorChannelID, remapped.CostMultiplier, remapped.UpstreamGroup, remapped.Evidence, remapped.UserChargeExcluded = &newCurrent.ID, nil, nil, "", "unbound", true
	save(remapped)
	if len(load(1, source, 11, 200)) != 3 || load(1, source, 11, 1)[0].MonitorChannelID != nil {
		t.Fatal("attribution change throttled or inherited old mapping")
	}
	// Same source/account/query captures in other stations remain independent.
	otherStation := original
	otherStation.RelayStationID, otherStation.BindingID = 2, nil
	otherStation.SourceKey = source
	otherSourceRow := original
	otherSourceRow.SourceKey, otherSourceRow.BindingID = otherSource, nil
	save(otherStation, otherSourceRow)
	if len(load(2, source, 11, 200)) != 1 || len(load(1, otherSource, 11, 200)) != 1 {
		t.Fatal("usage station/source isolation failed")
	}

	// Late corrections of an ended native day need not wait for the next hour.
	yesterday := now.AddDate(0, 0, -1).Format(time.DateOnly)
	closed := financialHistoryFixtureArchive(t, "UTC", yesterday, yesterday, at)
	closed.AccountExternalID = 12
	save(closed)
	closed.CapturedAt, closed.AccountCost = at.Add(time.Second), 7
	save(closed)
	save(closed)
	if got := load(1, source, 12, 200); len(got) != 2 || got[0].AccountCost != 7 {
		t.Fatalf("closed final value throttled or failed dedup: %+v", got)
	}

	// Overlapping date queries remain separate, never a sum or a query fallback.
	window := financialHistoryFixtureArchive(t, "UTC", now.AddDate(0, 0, -7).Format(time.DateOnly), day, at)
	window.AccountExternalID = 11
	save(window)
	if len(load(1, source, 11, 200)) != 4 {
		t.Fatal("overlapping queries were overwritten or aggregated")
	}

	// Validate the whole batch before any write and roll back ownership failures.
	newRow := original
	newRow.AccountExternalID, newRow.BindingID = 999, nil
	invalid := newRow
	invalid.AccountExternalID, invalid.BaseCost = 998, math.NaN()
	if err := repo.SaveAccountUsageArchives(ctx, []RelayAccountUsageArchive{newRow, invalid}); err == nil || len(load(1, source, 999, 200)) != 0 {
		t.Fatal("invalid batch partially wrote records")
	}
	invalid = newRow
	invalid.RelayStationID = 999
	if err := repo.SaveAccountUsageArchives(ctx, []RelayAccountUsageArchive{newRow, invalid}); !errors.Is(err, gorm.ErrRecordNotFound) || len(load(1, source, 999, 200)) != 0 {
		t.Fatal("missing station batch did not roll back", err)
	}
	invalid = newRow
	invalid.RelayStationID = 3
	if err := repo.SaveAccountUsageArchives(ctx, []RelayAccountUsageArchive{invalid}); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatal("deleted station archive accepted", err)
	}
	for _, mutate := range []func(*RelayAccountUsageArchive){
		func(r *RelayAccountUsageArchive) { r.BindingID = &current.ID; r.RelayStationID = 2 },
		func(r *RelayAccountUsageArchive) { r.BindingID = &current.ID; r.SourceKey = otherSource },
		func(r *RelayAccountUsageArchive) { r.BindingID = &current.ID },
		func(r *RelayAccountUsageArchive) { id := uint(9999999); r.BindingID = &id },
		func(r *RelayAccountUsageArchive) {
			r.AccountExternalID = 11
			r.BindingID = &current.ID
			r.MonitorChannelID = nil
		},
	} {
		row := newRow
		mutate(&row)
		if err := repo.SaveAccountUsageArchives(ctx, []RelayAccountUsageArchive{row}); err == nil {
			t.Fatal("mismatched binding ownership accepted")
		}
	}

	for _, sql := range []string{
		fmt.Sprintf("UPDATE relay_account_usage_archives SET user_charge = 999 WHERE id = %d", first.ID),
		fmt.Sprintf("UPDATE relay_account_usage_archives SET monitor_channel_id = NULL WHERE id = %d", first.ID),
		fmt.Sprintf("UPDATE relay_account_usage_archives SET captured_at = captured_at + interval '1 second' WHERE id = %d", first.ID),
		fmt.Sprintf("DELETE FROM relay_account_usage_archives WHERE id = %d", first.ID),
	} {
		if err := db.Exec(sql).Error; err == nil {
			t.Fatalf("database accepted immutable archive mutation: %s", sql)
		}
	}
	var originalPersisted RelayAccountUsageArchive
	if err := db.First(&originalPersisted, first.ID).Error; err != nil || !reflect.DeepEqual(originalPersisted, first) {
		t.Fatal("original record was mutated", err)
	}
	for i, mutate := range []func(*RelayAccountUsageArchive){
		func(r *RelayAccountUsageArchive) { r.UserCharge = math.NaN() },
		func(r *RelayAccountUsageArchive) { r.BaseCost = math.Inf(1) },
		func(r *RelayAccountUsageArchive) { r.AccountCost = -1 },
		func(r *RelayAccountUsageArchive) { r.CostMultiplier = financialFloat(math.Inf(1)) },
		func(r *RelayAccountUsageArchive) { r.Until = r.Since },
		func(r *RelayAccountUsageArchive) { r.Until = r.CapturedAt.Add(time.Second) },
		func(r *RelayAccountUsageArchive) { r.CapturedAt = now.Add(time.Hour) },
		func(r *RelayAccountUsageArchive) { r.QueryStartDate = "2026-02-29" },
		func(r *RelayAccountUsageArchive) { r.QueryTimezone = "Local" },
		func(r *RelayAccountUsageArchive) { r.UpstreamGroup = strings.Repeat("g", 257) },
		func(r *RelayAccountUsageArchive) { r.Evidence = "raw\nresponse" },
	} {
		row := original
		row.AccountExternalID, row.BindingID = int64(1000+i), nil
		mutate(&row)
		if err := db.Create(&row).Error; err == nil {
			t.Fatalf("database accepted invalid archive %d", i)
		}
	}
	// Financial tables have no FK coupling to account snapshots or station loss.
	var foreignKeys int64
	if err := db.Raw(`SELECT count(*) FROM pg_constraint WHERE contype = 'f' AND conrelid IN ('relay_account_financial_bindings'::regclass, 'relay_account_financial_observations'::regclass, 'relay_account_usage_archives'::regclass)`).Scan(&foreignKeys).Error; err != nil || foreignKeys != 0 {
		t.Fatalf("financial history has cascading/ephemeral foreign keys: %d %v", foreignKeys, err)
	}
	dsn := db.Dialector.(*postgres.Dialector).Config.DSN
	reopened, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := reopened.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	restartedRows, err := NewRelayStations(reopened).ListAccountUsageArchives(ctx, 1, source, 11, 200)
	if err != nil || !reflect.DeepEqual(restartedRows, load(1, source, 11, 200)) {
		t.Fatal("restart lost usage evidence", err)
	}
	if err := db.Unscoped().Delete(&RelayStation{}, 1).Error; err != nil {
		t.Fatal(err)
	}
	if len(load(1, source, 11, 200)) != 0 {
		t.Fatal("removed station archive still exposed")
	}
	if err := db.First(&originalPersisted, first.ID).Error; err != nil {
		t.Fatal("station removal erased archive", err)
	}
}

func TestRelayAccountUsageArchiveBatchAndLimitPostgres(t *testing.T) {
	db := financialHistoryPostgresDB(t)
	financialHistoryPostgresMigrate(t, db)
	repo := NewRelayStations(db)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	day := at.AddDate(0, 0, -1).Format(time.DateOnly)
	base := financialHistoryFixtureArchive(t, "UTC", day, day, at)
	base.UpstreamGroup, base.Evidence = strings.Repeat("g", 256), strings.Repeat("e", 128)
	rows := make([]RelayAccountUsageArchive, MaxRelayAccountFinancialBatch)
	for i := range rows {
		rows[i] = base
		rows[i].AccountExternalID = int64(i + 1)
	}
	if err := repo.SaveAccountUsageArchives(ctx, rows); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveAccountUsageArchives(ctx, rows); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := db.Model(&RelayAccountUsageArchive{}).Count(&count).Error; err != nil || count != MaxRelayAccountFinancialBatch {
		t.Fatalf("10000-row transaction/dedup failed: %d %v", count, err)
	}
	more := make([]RelayAccountUsageArchive, 205)
	for i := range more {
		more[i] = base
		more[i].AccountExternalID, more[i].CapturedAt, more[i].UserCharge = 20000, at.Add(time.Duration(i)*time.Second), float64(i)
	}
	if err := repo.SaveAccountUsageArchives(ctx, more); err != nil {
		t.Fatal(err)
	}
	latest, err := repo.ListAccountUsageArchives(ctx, 1, base.SourceKey, 20000, 200)
	if err != nil || len(latest) != 200 || latest[0].UserCharge != 204 || latest[199].UserCharge != 5 {
		t.Fatalf("newest-first bounded listing failed: count=%d %v", len(latest), err)
	}
	var wg sync.WaitGroup
	out := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			row := base
			row.AccountExternalID, row.CapturedAt, row.UserCharge = 30000, at.Add(time.Duration(i)*time.Second), float64(i)
			out <- repo.SaveAccountUsageArchives(ctx, []RelayAccountUsageArchive{row})
		}(i)
	}
	wg.Wait()
	close(out)
	for err := range out {
		if err != nil {
			t.Fatal(err)
		}
	}
	latest, err = repo.ListAccountUsageArchives(ctx, 1, base.SourceKey, 30000, 1)
	if err != nil || len(latest) != 1 || latest[0].UserCharge != 11 {
		t.Fatalf("concurrent newest archive failed: %+v %v", latest, err)
	}
}

func TestRelayAccountFinancialSourceMarkerPostgres(t *testing.T) {
	db := financialHistoryPostgresDB(t)
	if err := db.AutoMigrate(&RelayStation{}); err != nil {
		t.Fatal(err)
	}
	station := RelayStation{Name: "legacy-source-marker", BaseURL: "https://old-source.invalid", LastError: "fixture-status", AutoPriorityEnabled: true}
	if err := db.Create(&station).Error; err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-0028 station with an already existing local mirror. The
	// additive migration must not manufacture a new endpoint identity for it.
	if err := db.Migrator().DropColumn(&RelayStation{}, "FinancialSourceKey"); err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("../../migrations/0028_relay_account_financial_history.sql")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := db.Exec(string(migration)).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.AutoMigrate(&RelayStation{}, &RelayAccountFinancialBinding{}, &relayAccountFinancialObservation{}, &RelayAccountUsageArchive{}); err != nil {
			t.Fatal(err)
		}
	}
	var before RelayStation
	if err := db.First(&before, station.ID).Error; err != nil || before.FinancialSourceKey != "" {
		t.Fatal("legacy migration did not keep the empty bootstrap marker", err)
	}
	repo := NewRelayStations(db)
	ctx := context.Background()
	oldSource, newSource := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for i := 0; i < 2; i++ {
		if err := repo.SetAccountFinancialSourceKey(ctx, station.ID, oldSource); err != nil {
			t.Fatal(err)
		}
		var after RelayStation
		if err := db.First(&after, station.ID).Error; err != nil {
			t.Fatal(err)
		}
		if after.FinancialSourceKey != oldSource {
			t.Fatal("source bootstrap did not persist")
		}
		after.FinancialSourceKey = ""
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("SetAccountFinancialSourceKey changed other station columns: before=%+v after=%+v", before, after)
		}
	}
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	if err := repo.ObserveAccountFinancialBindings(ctx, station.ID, oldSource, []RelayAccountFinancialBinding{{AccountExternalID: 11, Evidence: "unbound"}}, []int64{11}, at); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&RelayStation{}).Where("id = ?", station.ID).UpdateColumn("base_url", "https://new-source.invalid").Error; err != nil {
		t.Fatal(err)
	}
	var changed RelayStation
	if err := db.First(&changed, station.ID).Error; err != nil || changed.FinancialSourceKey != oldSource {
		t.Fatal("URL update silently relabeled the old mirror", err)
	}
	encoded, err := json.Marshal(changed)
	if err != nil || strings.Contains(string(encoded), "financial_source") || strings.Contains(string(encoded), oldSource) {
		t.Fatal("private source marker leaked through station JSON", err)
	}
	for _, invalid := range []string{"", strings.Repeat("A", 64), strings.Repeat("f", 65), "https://fixture.invalid"} {
		if err := repo.SetAccountFinancialSourceKey(ctx, station.ID, invalid); err == nil {
			t.Fatalf("invalid marker accepted: %q", invalid)
		}
	}
	if err := db.Model(&RelayStation{}).Where("id = ?", station.ID).UpdateColumn("financial_source_key", "not-a-hash").Error; err == nil {
		t.Fatal("database accepted a non-hash source marker")
	}
	if err := repo.SetAccountFinancialSourceKey(ctx, station.ID, newSource); err != nil {
		t.Fatal(err)
	}
	if got := financialHistoryBindings(t, repo, station.ID); len(got) != 1 || got[0].SourceKey != oldSource {
		t.Fatal("source marker switch rewrote durable financial ownership")
	}
	var restarted RelayStation
	if err := db.Session(&gorm.Session{NewDB: true}).First(&restarted, station.ID).Error; err != nil || restarted.FinancialSourceKey != newSource {
		t.Fatal("reloaded station lost source marker", err)
	}
	if err := db.Delete(&RelayStation{}, station.ID).Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []uint{station.ID, 99999} {
		if err := repo.SetAccountFinancialSourceKey(ctx, id, oldSource); !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("missing/removed station marker accepted: %d %v", id, err)
		}
	}
}

func TestRelayAccountFinancialAutoMigratePostgres(t *testing.T) {
	db := financialHistoryPostgresDB(t)
	// Exercise the actual storage.AutoMigrate path twice from an empty schema,
	// then the standalone migration twice, in the opposite order to other tests.
	for i := 0; i < 2; i++ {
		if err := AutoMigrate(db); err != nil {
			t.Fatalf("full storage AutoMigrate attempt %d: %v", i, err)
		}
	}
	migration, err := os.ReadFile("../../migrations/0028_relay_account_financial_history.sql")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := db.Exec(string(migration)).Error; err != nil {
			t.Fatalf("0028 after full AutoMigrate attempt %d: %v", i, err)
		}
	}
	var partial, guards int64
	if err := db.Raw(`SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'idx_relay_financial_binding_current' AND indexdef LIKE '%WHERE (valid_until IS NULL)%'`).Scan(&partial).Error; err != nil || partial != 1 {
		t.Fatalf("AutoMigrate missing partial current index: %d %v", partial, err)
	}
	if err := db.Raw(`SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgname IN ('trg_relay_account_financial_binding_guard', 'trg_relay_account_usage_archive_guard') AND tgrelid IN ('relay_account_financial_bindings'::regclass, 'relay_account_usage_archives'::regclass)`).Scan(&guards).Error; err != nil || guards != 2 {
		t.Fatalf("AutoMigrate missing immutable guards: %d %v", guards, err)
	}
	station := RelayStation{Name: "fixture-delete", BaseURL: "https://fixture.invalid"}
	if err := db.Create(&station).Error; err != nil {
		t.Fatal(err)
	}
	repo := NewRelayStations(db)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	source := strings.Repeat("a", 64)
	if err := repo.ObserveAccountFinancialBindings(context.Background(), station.ID, source, []RelayAccountFinancialBinding{{AccountExternalID: 11, Evidence: "unbound"}}, []int64{11}, at); err != nil {
		t.Fatal(err)
	}
	row := financialHistoryFixtureArchive(t, "UTC", at.AddDate(0, 0, -1).Format(time.DateOnly), at.AddDate(0, 0, -1).Format(time.DateOnly), at)
	row.RelayStationID = station.ID
	if err := repo.SaveAccountUsageArchives(context.Background(), []RelayAccountUsageArchive{row}); err != nil {
		t.Fatal(err)
	}
	if err := repo.Delete(station.ID); err != nil {
		t.Fatal("station deletion coupled to financial history", err)
	}
	for _, model := range []any{&RelayAccountFinancialBinding{}, &relayAccountFinancialObservation{}, &RelayAccountUsageArchive{}} {
		var count int64
		if err := db.Model(model).Where("relay_station_id = ?", station.ID).Count(&count).Error; err != nil || count != 1 {
			t.Fatalf("station Delete erased durable history: %T count=%d %v", model, count, err)
		}
	}
	if err := AutoMigrate(db); err != nil {
		t.Fatal("restart migration failed on retained history", err)
	}
}
