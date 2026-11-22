package storage

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func autoSettingsSteps(t *testing.T, c NewAccountTestsConfig, baseline bool, lastSync driver.Value) []degradationSQLStep {
	t.Helper()
	degradation, _ := json.Marshal(c.Degradation)
	cache, _ := json.Marshal(c.Cache)
	return []degradationSQLStep{
		{contains: `FROM "relay_stations"`, columns: []string{"id", "last_synced_at"}, rows: [][]driver.Value{{int64(1), lastSync}}, check: func(q string, _ []driver.NamedValue) {
			if !strings.Contains(q, "FOR UPDATE") {
				t.Fatal("missing durable station lock")
			}
		}},
		{contains: `INSERT INTO "new_account_tests_settings"`, check: func(q string, _ []driver.NamedValue) {
			if !strings.Contains(q, "ON CONFLICT DO NOTHING") {
				t.Fatal(q)
			}
		}},
		{contains: `FROM "new_account_tests_settings"`, columns: []string{"station_id", "baseline_initialized", "degradation_enabled", "cache_enabled", "degradation_json", "cache_json"}, rows: [][]driver.Value{{int64(1), baseline, c.DegradationEnabled, c.CacheEnabled, string(degradation), string(cache)}}},
	}
}
func autoSeenStep(t *testing.T, inserted bool) degradationSQLStep {
	step := degradationSQLStep{contains: `INSERT INTO "seen_relay_accounts"`, columns: []string{"account_external_id"}, check: func(q string, _ []driver.NamedValue) {
		if !strings.Contains(q, "ON CONFLICT DO NOTHING RETURNING") {
			t.Fatal("seen identity must be durable and unique: " + q)
		}
	}}
	if inserted {
		step.rows = [][]driver.Value{{int64(11)}}
	}
	return step
}
func autoSeedSteps(t *testing.T, c NewAccountTestsConfig, now time.Time) []degradationSQLStep {
	var steps []degradationSQLStep
	if c.DegradationEnabled {
		steps = append(steps, degradationSQLStep{contains: `INSERT INTO "account_degradation_tasks"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(10)}}, check: func(q string, args []driver.NamedValue) {
			if !strings.Contains(q, `ON CONFLICT DO NOTHING`) || strings.Contains(q, "next_run_at") {
				t.Fatal("not a once-only intent: " + q)
			}
			model, platform, template := false, false, false
			for _, arg := range args {
				model = model || arg.Value == "degradation-model"
				platform = platform || arg.Value == "openai"
				if value, ok := arg.Value.(string); ok && strings.Contains(value, `"method":"both"`) && strings.Contains(value, `"enabled":false`) {
					template = true
				}
			}
			if !model || !platform || !template {
				t.Fatalf("missing once-only snapshot: %v", args)
			}
		}})
	}
	if c.CacheEnabled {
		steps = append(steps, degradationSQLStep{contains: `INSERT INTO "account_cache_tasks"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(12)}}, check: func(q string, _ []driver.NamedValue) {
			if !strings.Contains(q, "ON CONFLICT DO NOTHING") {
				t.Fatal(q)
			}
		}})
	}
	return steps
}
func testAutoConfig(degradation, cache bool) NewAccountTestsConfig {
	c := DefaultNewAccountTestsConfig()
	c.Profiles = nil // Exercise the supported legacy templates in these fixtures.
	c.DegradationEnabled = degradation
	c.CacheEnabled = cache
	c.Degradation.Method = "both"
	c.Degradation.Model = "degradation-model"
	c.Cache.Model = "cache-model"
	return c
}
func TestNewAccountTestsFourSwitchCombinationsSeedOnlyOwnWork(t *testing.T) {
	for _, d := range []bool{false, true} {
		for _, c := range []bool{false, true} {
			t.Run(fmt.Sprintf("degradation=%v/cache=%v", d, c), func(t *testing.T) {
				config := testAutoConfig(d, c)
				now := time.Now()
				steps := autoSettingsSteps(t, config, true, now)
				steps = append(steps, autoSeenStep(t, true))
				steps = append(steps, autoSeedSteps(t, config, now)...)
				steps = append(steps, degradationSQLStep{contains: `UPDATE "new_account_tests_settings"`})
				repo, state := newDegradationSQL(t, steps...)
				err := repo.db.Transaction(func(tx *gorm.DB) error {
					return trackNewAccountTests(tx, 1, []RelayAccount{{ID: 999, ExternalID: 11, Type: "apikey", Platform: "openai"}}, now)
				})
				if err != nil || state.commits != 1 {
					t.Fatalf("%v commits=%d", err, state.commits)
				}
			})
		}
	}
}
func TestNewAccountTestsFirstSnapshotBaselineAndDuplicateReappearance(t *testing.T) {
	for _, tc := range []struct {
		name               string
		baseline, inserted bool
	}{{"first full snapshot only baselines", false, true}, {"same ID repeated sync no work", true, false}, {"disappeared ID reappears no work", true, false}, {"off then on does not backfill seen ID", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			steps := autoSettingsSteps(t, testAutoConfig(true, true), tc.baseline, nil)
			if !tc.baseline {
				steps = append(steps, degradationSQLStep{contains: "INSERT INTO seen_relay_accounts", check: func(q string, _ []driver.NamedValue) {
					if !strings.Contains(q, "SELECT relay_station_id, external_id") {
						t.Fatal(q)
					}
				}})
			}
			steps = append(steps, autoSeenStep(t, tc.inserted), degradationSQLStep{contains: `UPDATE "new_account_tests_settings"`})
			repo, _ := newDegradationSQL(t, steps...)
			if err := repo.db.Transaction(func(tx *gorm.DB) error {
				return trackNewAccountTests(tx, 1, []RelayAccount{{ID: 98765, ExternalID: 11, Type: "apikey", Platform: "openai"}}, now)
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestNewAccountTestsExistingSnapshotBaselineDoesNotHideTrulyNewAccount(t *testing.T) {
	now := time.Now()
	c := testAutoConfig(true, true)
	steps := autoSettingsSteps(t, c, false, now)
	steps = append(steps, degradationSQLStep{contains: "INSERT INTO seen_relay_accounts"}, autoSeenStep(t, false), autoSeenStep(t, true))
	steps = append(steps, autoSeedSteps(t, c, now)...)
	steps = append(steps, degradationSQLStep{contains: `UPDATE "new_account_tests_settings"`})
	repo, _ := newDegradationSQL(t, steps...)
	if err := repo.db.Transaction(func(tx *gorm.DB) error {
		return trackNewAccountTests(tx, 1, []RelayAccount{{ExternalID: 10, Type: "apikey", Platform: "openai"}, {ExternalID: 11, Type: "apikey", Platform: "openai"}}, now)
	}); err != nil {
		t.Fatal(err)
	}
}
func TestNewAccountTestsSnapshotRollbackIncludesSeenAndPendingEvents(t *testing.T) {
	now := time.Now()
	c := testAutoConfig(true, true)
	steps := autoSettingsSteps(t, c, true, now)
	steps = append(steps, autoSeenStep(t, true))
	steps = append(steps, autoSeedSteps(t, c, now)...)
	steps = append(steps, degradationSQLStep{contains: `UPDATE "new_account_tests_settings"`}, degradationSQLStep{contains: `FROM "relay_channels"`, err: errors.New("snapshot write failed")})
	repo, state := newDegradationSQL(t, steps...)
	err := repo.ReplaceSnapshot(1, nil, nil, nil, []RelayAccount{{ExternalID: 11, Type: "apikey", Platform: "openai"}}, nil, "keyword", "", now)
	if err == nil || state.rollbacks != 1 || state.commits != 0 {
		t.Fatalf("err=%v rollback=%d commit=%d", err, state.rollbacks, state.commits)
	}
}
func TestNewAccountTestsUnsupportedOAuthCacheIsSkippedWithoutQualityWrite(t *testing.T) {
	now := time.Now()
	steps := autoSettingsSteps(t, testAutoConfig(true, true), true, now)
	steps = append(steps, autoSeenStep(t, true), degradationSQLStep{contains: `INSERT INTO "account_degradation_tasks"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(2)}}}, degradationSQLStep{contains: `INSERT INTO "account_cache_tasks"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(3)}}, check: func(_ string, args []driver.NamedValue) {
		found := false
		for _, arg := range args {
			if arg.Value == "skipped" {
				found = true
			}
		}
		if !found {
			t.Fatal(args)
		}
	}}, degradationSQLStep{contains: `UPDATE "new_account_tests_settings"`})
	repo, _ := newDegradationSQL(t, steps...)
	if err := repo.db.Transaction(func(tx *gorm.DB) error {
		return trackNewAccountTests(tx, 1, []RelayAccount{{ExternalID: 11, Type: "oauth", Platform: "openai"}}, now)
	}); err != nil {
		t.Fatal(err)
	}
}
func TestNewAccountTestsSaveFalseCancelsPendingWithoutTouchingRunning(t *testing.T) {
	c := testAutoConfig(false, false)
	now := time.Now()
	steps := autoSettingsSteps(t, c, false, now)
	steps = append(steps, degradationSQLStep{contains: "INSERT INTO seen_relay_accounts"}, degradationSQLStep{contains: `UPDATE "new_account_tests_settings"`, check: func(q string, args []driver.NamedValue) {
		falseCount := 0
		for _, arg := range args {
			if arg.Value == false {
				falseCount++
			}
		}
		if falseCount != 2 || !strings.Contains(q, "baseline_initialized") {
			t.Fatal(q, args)
		}
	}}, degradationSQLStep{contains: `UPDATE "account_degradation_tasks"`}, degradationSQLStep{contains: `UPDATE "account_cache_tasks"`, check: func(q string, args []driver.NamedValue) {
		if !strings.Contains(q, "status =") {
			t.Fatal(q)
		}
		pending, cancelled := false, false
		for _, arg := range args {
			pending = pending || arg.Value == "pending"
			cancelled = cancelled || arg.Value == "cancelled"
		}
		if !pending || !cancelled {
			t.Fatal(args)
		}
	}})
	repo, state := newDegradationSQL(t, steps...)
	if _, err := repo.SaveNewAccountTestsConfig(context.Background(), 1, c); err != nil || state.commits != 1 {
		t.Fatal(err)
	}
}
func TestNewAccountCacheClaimBoundedAndNeverReclaimsRunning(t *testing.T) {
	repo, _ := newDegradationSQL(t,
		degradationSQLStep{contains: `UPDATE "account_cache_tasks"`, check: func(q string, args []driver.NamedValue) {
			if !strings.Contains(q, "SKIP LOCKED") || !strings.Contains(q, "LIMIT") {
				t.Fatal(q)
			}
			failed := false
			for _, arg := range args {
				failed = failed || arg.Value == "failed"
			}
			if !failed {
				t.Fatal(args)
			}
		}},
		degradationSQLStep{contains: `FROM "account_cache_tasks"`, columns: []string{"id", "station_id", "account_external_id", "status"}, rows: [][]driver.Value{{int64(1), int64(1), int64(11), "pending"}}, check: func(q string, args []driver.NamedValue) {
			if !strings.Contains(q, "SKIP LOCKED") || !strings.Contains(q, "LIMIT") {
				t.Fatal(q)
			}
			for _, a := range args {
				if a.Value == "running" {
					t.Fatal("running task is reclaimable")
				}
			}
		}},
		degradationSQLStep{contains: `UPDATE "account_cache_tasks"`},
	)
	tasks, err := repo.ClaimNewAccountCacheTasks(context.Background(), 10000)
	if err != nil || len(tasks) != 1 || tasks[0].Status != "running" {
		t.Fatal(tasks, err)
	}
}
func TestNewAccountCacheBusyResetChecksPolicyAndUsesStationLock(t *testing.T) {
	c := testAutoConfig(false, true)
	d, _ := json.Marshal(c.Degradation)
	cache, _ := json.Marshal(c.Cache)
	repo, state := newDegradationSQL(t,
		degradationSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}, check: func(q string, _ []driver.NamedValue) {
			if !strings.Contains(q, "FOR UPDATE") {
				t.Fatal(q)
			}
		}},
		degradationSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		degradationSQLStep{contains: `FROM "new_account_tests_settings"`, columns: []string{"cache_enabled", "degradation_json", "cache_json"}, rows: [][]driver.Value{{true, string(d), string(cache)}}},
		degradationSQLStep{contains: `FROM "relay_accounts"`, columns: []string{"external_id", "type", "platform"}, rows: [][]driver.Value{{int64(11), "apikey", "openai"}}},
		degradationSQLStep{contains: `UPDATE "account_cache_tasks"`, check: func(q string, args []driver.NamedValue) {
			if !strings.Contains(q, "status =") {
				t.Fatal(q)
			}
			for _, a := range args {
				if a.Value == "completed" {
					t.Fatal(args)
				}
			}
		}},
	)
	if err := repo.FinishNewAccountCacheTask(context.Background(), AccountCacheTask{ID: 1, StationID: 1, AccountExternalID: 11, AccountPlatform: "openai"}, "pending", "busy", ""); err != nil || state.commits != 1 {
		t.Fatal(err)
	}
}
