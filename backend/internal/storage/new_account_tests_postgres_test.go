package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
)

// Opt in with GATEWAYOPS_TEST_DATABASE_URL pointing at a disposable database.
// Each test gets a fresh schema; no application credentials or model requests.
func newAccountTestsPostgres(t *testing.T) *RelayStations {
	t.Helper()
	db := groupSettingsAcceptanceDB(t)
	for _, name := range []string{"0017_new_account_tests.sql", "0018_account_cache_conversation_rounds.sql", "0018_account_cache_conversation_rounds.sql", "0019_new_account_once_profiles.sql", "0019_new_account_once_profiles.sql"} {
		migration, err := os.ReadFile("../../migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(string(migration)).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AutoMigrate(&RelayStation{}, &RelayGroup{}, &RelayAccount{}, &RelayChannel{}, &RelayChannelGroup{}, &RelayAccountGroup{}, &RelayChannelPricingChange{}, &AccountDegradationConfig{}, &AccountDegradationRun{}, &AccountDegradationResult{}, &NewAccountTestsSettings{}, &SeenRelayAccount{}, &AccountCacheTask{}, &AccountDegradationTask{}); err != nil {
		t.Fatal(err)
	}
	return NewRelayStations(db)
}

func newAccountTestsStationFixture(t *testing.T, repo *RelayStations, id uint) {
	t.Helper()
	station := RelayStation{ID: id, Name: fmt.Sprintf("new-account-fixture-%d", id), BaseURL: "https://fixture.invalid"}
	if err := repo.db.Create(&station).Error; err != nil {
		t.Fatal(err)
	}
}

func newAccountTestsSnapshotFixture(repo *RelayStations, stationID uint, ids ...int64) error {
	now := time.Now().UTC()
	accounts := make([]RelayAccount, 0, len(ids))
	for _, id := range ids {
		accounts = append(accounts, RelayAccount{RelayStationID: stationID, ExternalID: id, Name: fmt.Sprintf("account-%d", id), Type: "apikey", Platform: "openai", SyncedAt: now})
	}
	return repo.ReplaceSnapshot(stationID, nil, nil, nil, accounts, nil, "keyword", "", now)
}

func newAccountTestsPolicy(quality, cache bool) NewAccountTestsConfig {
	c := DefaultNewAccountTestsConfig()
	c.Profiles = nil // Legacy template migration is still accepted.
	c.DegradationEnabled, c.CacheEnabled = quality, cache
	c.Degradation.Model, c.Cache.Model = "quality-fixture", "cache-fixture"
	c.Degradation.Method = "both"
	c.Cache.Protocol = "responses"
	return c
}

func TestNewAccountTestsPostgresIndependentSwitches(t *testing.T) {
	for _, quality := range []bool{false, true} {
		for _, cache := range []bool{false, true} {
			t.Run(fmt.Sprintf("quality_%t_cache_%t", quality, cache), func(t *testing.T) {
				repo := newAccountTestsPostgres(t)
				newAccountTestsStationFixture(t, repo, 1)
				if err := newAccountTestsSnapshotFixture(repo, 1, 10); err != nil {
					t.Fatal(err)
				}
				if _, err := repo.SaveNewAccountTestsConfig(context.Background(), 1, newAccountTestsPolicy(quality, cache)); err != nil {
					t.Fatal(err)
				}
				if err := newAccountTestsSnapshotFixture(repo, 1, 10, 11); err != nil {
					t.Fatal(err)
				}
				// Replacing all local rows must not create a second paid intent.
				if err := newAccountTestsSnapshotFixture(repo, 1, 10, 11); err != nil {
					t.Fatal(err)
				}
				var plans []AccountDegradationTask
				var tasks []AccountCacheTask
				if err := repo.db.Find(&plans).Error; err != nil {
					t.Fatal(err)
				}
				if err := repo.db.Find(&tasks).Error; err != nil {
					t.Fatal(err)
				}
				if (len(plans) == 1) != quality || len(plans) > 1 || (len(tasks) == 1) != cache || len(tasks) > 1 {
					t.Fatalf("switches not independent: plans=%+v tasks=%+v", plans, tasks)
				}
				if quality {
					plan := plans[0]
					if plan.AccountExternalID != 11 || plan.Status != "pending" || plan.Model != "quality-fixture" || plan.AccountPlatform != "openai" {
						t.Fatalf("wrong once quality task: %+v", plan)
					}
					due, err := repo.ClaimNewAccountDegradationTasks(context.Background(), 2)
					if err != nil || len(due) != 1 || due[0].AccountExternalID != 11 {
						t.Fatalf("cannot claim once task: %+v %v", due, err)
					}
					recurring, err := repo.ClaimDueAccountDegradation(context.Background(), 4, time.Minute)
					if err != nil || len(recurring) != 0 {
						t.Fatalf("automatic account got a recurring schedule: %+v %v", recurring, err)
					}
				}
				if cache && (tasks[0].AccountExternalID != 11 || tasks[0].Model != "cache-fixture" || tasks[0].Protocol != "responses" || tasks[0].Status != "pending") {
					t.Fatalf("wrong cache intent: %+v", tasks)
				}
			})
		}
	}
}

func TestNewAccountTestsPostgresBaselineAndOnce(t *testing.T) {
	repo := newAccountTestsPostgres(t)
	ctx := context.Background()
	newAccountTestsStationFixture(t, repo, 1)
	// A previously-synced station can have snapshot rows before this feature.
	now := time.Now().UTC()
	if err := repo.db.Model(&RelayStation{}).Where("id = ?", 1).Update("last_synced_at", now).Error; err != nil {
		t.Fatal(err)
	}
	if err := repo.db.Create(&RelayAccount{RelayStationID: 1, ExternalID: 1, Name: "legacy", SyncedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, newAccountTestsPolicy(true, true)); err != nil {
		t.Fatal(err)
	}
	if err := newAccountTestsSnapshotFixture(repo, 1, 1, 2); err != nil {
		t.Fatal(err)
	}
	// Unknown accounts seen while disabled never become eligible retroactively.
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, newAccountTestsPolicy(false, false)); err != nil {
		t.Fatal(err)
	}
	if err := newAccountTestsSnapshotFixture(repo, 1, 1, 2, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, newAccountTestsPolicy(true, true)); err != nil {
		t.Fatal(err)
	}
	// Account 2 vanishes and returns; the seen ledger must survive.
	if err := newAccountTestsSnapshotFixture(repo, 1, 1, 3); err != nil {
		t.Fatal(err)
	}
	if err := newAccountTestsSnapshotFixture(repo, 1, 1, 2, 3, 4); err != nil {
		t.Fatal(err)
	}
	var tasks []AccountCacheTask
	if err := repo.db.Order("account_external_id").Find(&tasks).Error; err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 || tasks[0].AccountExternalID != 2 || tasks[0].Status != "cancelled" || tasks[1].AccountExternalID != 4 || tasks[1].Status != "pending" {
		t.Fatalf("baseline/once/cancel failed: %+v", tasks)
	}
	// Reloading the repository models a process restart without losing seen IDs.
	repo = NewRelayStations(repo.db)
	if err := newAccountTestsSnapshotFixture(repo, 1, 1, 2, 3, 4); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := repo.db.Model(&AccountCacheTask{}).Count(&count).Error; err != nil || count != 2 {
		t.Fatalf("restart duplicated tasks: %d %v", count, err)
	}

	newAccountTestsStationFixture(t, repo, 2)
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 2, newAccountTestsPolicy(true, true)); err != nil {
		t.Fatal(err)
	}
	if err := newAccountTestsSnapshotFixture(repo, 2, 21, 22); err != nil {
		t.Fatal(err)
	}
	if err := repo.db.Model(&AccountCacheTask{}).Where("station_id = ?", 2).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("first complete sync was not baseline: %d %v", count, err)
	}
	if err := newAccountTestsSnapshotFixture(repo, 2, 21, 22, 23); err != nil {
		t.Fatal(err)
	}
	if err := repo.db.Model(&AccountCacheTask{}).Where("station_id = ?", 2).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("future addition not queued: %d %v", count, err)
	}
}

func TestNewAccountTestsPostgresTransactionAndExistingPlan(t *testing.T) {
	repo := newAccountTestsPostgres(t)
	ctx := context.Background()
	newAccountTestsStationFixture(t, repo, 1)
	if err := newAccountTestsSnapshotFixture(repo, 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, newAccountTestsPolicy(true, true)); err != nil {
		t.Fatal(err)
	}
	existing := DefaultAccountDegradationConfig()
	existing.StationID, existing.AccountExternalID, existing.Model = 1, 2, "keep-operator-choice"
	if err := repo.db.Create(&existing).Error; err != nil {
		t.Fatal(err)
	}
	// Duplicate incoming IDs fail snapshot insertion after intents were staged.
	if err := newAccountTestsSnapshotFixture(repo, 1, 1, 2, 2); err == nil {
		t.Fatal("expected duplicate snapshot failure")
	}
	var count int64
	if err := repo.db.Model(&SeenRelayAccount{}).Where("station_id = ? AND account_external_id = ?", 1, 2).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("failed snapshot leaked seen marker: %d %v", count, err)
	}
	if err := repo.db.Model(&AccountCacheTask{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("failed snapshot leaked paid intent: %d %v", count, err)
	}
	if err := newAccountTestsSnapshotFixture(repo, 1, 1, 2); err != nil {
		t.Fatal(err)
	}
	var saved AccountDegradationConfig
	if err := repo.db.First(&saved, existing.ID).Error; err != nil {
		t.Fatal(err)
	}
	if saved.Enabled || saved.Model != "keep-operator-choice" {
		t.Fatalf("overwrote explicit per-account plan: %+v", saved)
	}
	// Concurrent complete syncs serialize on station rows and keep one intent.
	var wg sync.WaitGroup
	errorsC := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); errorsC <- newAccountTestsSnapshotFixture(repo, 1, 1, 2, 3) }()
	}
	wg.Wait()
	close(errorsC)
	for err := range errorsC {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.db.Model(&AccountCacheTask{}).Where("account_external_id = ?", 3).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("concurrent sync duplicated new account: %d %v", count, err)
	}
}

func TestNewAccountTestsPostgresClaimsAndSkippedTypes(t *testing.T) {
	repo := newAccountTestsPostgres(t)
	ctx := context.Background()
	newAccountTestsStationFixture(t, repo, 1)
	if err := newAccountTestsSnapshotFixture(repo, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, newAccountTestsPolicy(true, true)); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	accounts := []RelayAccount{
		{RelayStationID: 1, ExternalID: 1, Name: "oauth", Platform: "openai", Type: "oauth", SyncedAt: now},
		{RelayStationID: 1, ExternalID: 2, Name: "other", Platform: "gemini", Type: "apikey", SyncedAt: now},
		{RelayStationID: 1, ExternalID: 3, Name: "openai", Platform: "openai", Type: "apikey", SyncedAt: now},
		{RelayStationID: 1, ExternalID: 4, Name: "openai-two", Platform: "openai", Type: "apikey", SyncedAt: now},
	}
	if err := repo.ReplaceSnapshot(1, nil, nil, nil, accounts, nil, "keyword", "", now); err != nil {
		t.Fatal(err)
	}
	task, err := repo.LatestNewAccountCacheTask(ctx, 1, 1)
	if err != nil || task == nil || task.Status != "skipped" || task.Reason == "" {
		t.Fatalf("unsupported authentication not observable: %+v %v", task, err)
	}
	other, err := repo.LatestNewAccountCacheTask(ctx, 1, 2)
	if err != nil || other != nil {
		t.Fatalf("unselected platform got task: %+v %v", other, err)
	}
	quality, err := repo.LatestNewAccountDegradationTask(ctx, 1, 1)
	if err != nil || quality == nil || quality.Status != "skipped" {
		t.Fatalf("unsupported quality authentication not skipped: %+v %v", quality, err)
	}
	var oauthPlan AccountDegradationConfig
	if err := repo.db.Where("station_id = ? AND account_external_id = ?", 1, 1).First(&oauthPlan).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("unsupported oauth plan was created: %+v %v", oauthPlan, err)
	}
	claims, err := repo.ClaimNewAccountCacheTasks(ctx, 100)
	if err != nil || len(claims) != 2 {
		t.Fatalf("claim bound or supported tasks wrong: %+v %v", claims, err)
	}
	again, err := repo.ClaimNewAccountCacheTasks(ctx, 2)
	if err != nil || len(again) != 0 {
		t.Fatalf("running task was reclaimed: %+v %v", again, err)
	}
	allowed, _, err := repo.NewAccountCacheTaskAllowed(ctx, claims[0])
	if err != nil || !allowed {
		t.Fatalf("supported claim denied: %v %v", allowed, err)
	}
	if err := repo.FinishNewAccountCacheTask(ctx, claims[0], "completed", "", `{"fixture":true}`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, newAccountTestsPolicy(false, false)); err != nil {
		t.Fatal(err)
	}
	allowed, _, err = repo.NewAccountCacheTaskAllowed(ctx, claims[1])
	if err != nil || allowed {
		t.Fatalf("disabled policy authorized call: %v %v", allowed, err)
	}
	// Busy is requeued only with a current enabled policy; never after disable.
	if err := repo.FinishNewAccountCacheTask(ctx, claims[1], "pending", "busy", ""); err != nil {
		t.Fatal(err)
	}
	terminal, err := repo.LatestNewAccountCacheTask(ctx, 1, claims[1].AccountExternalID)
	if err != nil || terminal == nil || terminal.Status != "skipped" {
		t.Fatalf("disabled busy claim returned to pending: %+v %v", terminal, err)
	}
}

func TestNewAccountTestsPostgresInterruptedRunNeverRetries(t *testing.T) {
	repo := newAccountTestsPostgres(t)
	ctx := context.Background()
	newAccountTestsStationFixture(t, repo, 1)
	if err := newAccountTestsSnapshotFixture(repo, 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, newAccountTestsPolicy(false, true)); err != nil {
		t.Fatal(err)
	}
	if err := newAccountTestsSnapshotFixture(repo, 1, 1, 2); err != nil {
		t.Fatal(err)
	}
	claims, err := repo.ClaimNewAccountCacheTasks(ctx, 2)
	if err != nil || len(claims) != 1 {
		t.Fatalf("initial claim: %+v %v", claims, err)
	}
	if err := repo.db.Model(&AccountCacheTask{}).Where("id = ?", claims[0].ID).Update("started_at", time.Now().Add(-11*time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	// Model a crashed worker: its task becomes observable, never executable again.
	repo = NewRelayStations(repo.db)
	again, err := repo.ClaimNewAccountCacheTasks(ctx, 2)
	if err != nil || len(again) != 0 {
		t.Fatalf("interrupted paid run retried: %+v %v", again, err)
	}
	terminal, err := repo.LatestNewAccountCacheTask(ctx, 1, 2)
	if err != nil || terminal == nil || terminal.Status != "failed" || terminal.Reason == "" || terminal.FinishedAt == nil {
		t.Fatalf("interrupted task not observable: %+v %v", terminal, err)
	}
	if err := repo.FinishNewAccountCacheTask(ctx, claims[0], "pending", "late busy", ""); err != nil {
		t.Fatal(err)
	}
	again, err = repo.ClaimNewAccountCacheTasks(ctx, 2)
	if err != nil || len(again) != 0 {
		t.Fatalf("late worker restored failed intent: %+v %v", again, err)
	}
}

func TestNewAccountTestsPostgresStationScope(t *testing.T) {
	repo := newAccountTestsPostgres(t)
	ctx := context.Background()
	for _, stationID := range []uint{1, 2} {
		newAccountTestsStationFixture(t, repo, stationID)
		if err := newAccountTestsSnapshotFixture(repo, stationID, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.SaveNewAccountTestsConfig(ctx, stationID, newAccountTestsPolicy(stationID == 1, stationID == 2)); err != nil {
			t.Fatal(err)
		}
		if err := newAccountTestsSnapshotFixture(repo, stationID, 10, 11); err != nil {
			t.Fatal(err)
		}
	}
	var plans []AccountDegradationTask
	var tasks []AccountCacheTask
	if err := repo.db.Find(&plans).Error; err != nil {
		t.Fatal(err)
	}
	if err := repo.db.Find(&tasks).Error; err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 || plans[0].StationID != 1 || plans[0].AccountExternalID != 11 || plans[0].AccountPlatform != "openai" || plans[0].Model != "quality-fixture" || len(tasks) != 1 || tasks[0].StationID != 2 || tasks[0].AccountExternalID != 11 || tasks[0].AccountPlatform != "openai" || tasks[0].Model != "cache-fixture" {
		t.Fatalf("same external ID crossed station settings: plans=%+v tasks=%+v", plans, tasks)
	}
	var recurring int64
	if err := repo.db.Model(&AccountDegradationConfig{}).Count(&recurring).Error; err != nil || recurring != 0 {
		t.Fatalf("once quality created recurring configs: %d %v", recurring, err)
	}
}
