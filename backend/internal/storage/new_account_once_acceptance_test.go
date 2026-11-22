package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

// These opt-in tests use only the explicitly supplied disposable PostgreSQL
// database. They exercise complete snapshot transactions, never model traffic.
func onceAcceptancePolicy(quality, cache bool) NewAccountTestsConfig {
	config := DefaultNewAccountTestsConfig()
	config.DegradationEnabled, config.CacheEnabled = quality, cache
	config.Profiles = map[string]NewAccountTestProfile{}
	for _, platform := range []string{"openai", "anthropic"} {
		profile := NewAccountTestProfile{DegradationEnabled: quality, CacheEnabled: cache, Degradation: DefaultAccountDegradationConfig(), Cache: NewAccountCacheTemplate{Model: platform + "-cache-fixture", Protocol: "auto", Rounds: 3}}
		profile.Degradation.Model = platform + "-quality-fixture"
		profile.Degradation.JudgeModel = platform + "-judge-fixture"
		profile.Degradation.Method = "both"
		profile.Degradation.Enabled = false // Selection authorizes a one-off, not a schedule.
		config.Profiles[platform] = profile
	}
	return config
}

func onceAcceptanceSnapshot(repo *RelayStations, stationID uint, platforms map[int64]string) error {
	now := time.Now().UTC()
	accounts := make([]RelayAccount, 0, len(platforms))
	for id, platform := range platforms {
		accounts = append(accounts, RelayAccount{RelayStationID: stationID, ExternalID: id, Name: fmt.Sprintf("once-fixture-%d", id), Type: "apikey", Platform: platform, SyncedAt: now})
	}
	return repo.ReplaceSnapshot(stationID, nil, nil, nil, accounts, nil, "keyword", "", now)
}

func assertOnceAcceptanceCount(t *testing.T, repo *RelayStations, model any, expected int64) {
	t.Helper()
	var count int64
	if err := repo.db.Model(model).Count(&count).Error; err != nil || count != expected {
		t.Fatalf("%T count=%d want=%d error=%v", model, count, expected, err)
	}
}

func TestNewAccountOncePostgresIndependentTypedSwitches(t *testing.T) {
	for _, quality := range []bool{false, true} {
		for _, cache := range []bool{false, true} {
			t.Run(fmt.Sprintf("quality_%t_cache_%t", quality, cache), func(t *testing.T) {
				repo := newAccountTestsPostgres(t)
				newAccountTestsStationFixture(t, repo, 1)
				if err := onceAcceptanceSnapshot(repo, 1, map[int64]string{1: "openai"}); err != nil {
					t.Fatal(err)
				}
				if _, err := repo.SaveNewAccountTestsConfig(context.Background(), 1, onceAcceptancePolicy(quality, cache)); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if err := onceAcceptanceSnapshot(repo, 1, map[int64]string{1: "openai", 11: "openai", 12: "anthropic", 13: "gemini"}); err != nil {
						t.Fatal(err)
					}
				}
				qualityCount, cacheCount := int64(0), int64(0)
				if quality {
					qualityCount = 2
				}
				if cache {
					cacheCount = 2
				}
				assertOnceAcceptanceCount(t, repo, &AccountDegradationTask{}, qualityCount)
				assertOnceAcceptanceCount(t, repo, &AccountCacheTask{}, cacheCount)
				assertOnceAcceptanceCount(t, repo, &AccountDegradationConfig{}, 0)
				assertOnceAcceptanceCount(t, repo, &AccountDegradationResult{}, 0)
				due, err := repo.ClaimDueAccountDegradation(context.Background(), 4, time.Minute)
				if err != nil || len(due) != 0 {
					t.Fatalf("new accounts unexpectedly enabled recurring schedules: %+v %v", due, err)
				}
			})
		}
	}
}

func TestNewAccountOncePostgresTypeSelectionsAndSnapshots(t *testing.T) {
	repo := newAccountTestsPostgres(t)
	ctx := context.Background()
	newAccountTestsStationFixture(t, repo, 1)
	if err := onceAcceptanceSnapshot(repo, 1, map[int64]string{1: "openai"}); err != nil {
		t.Fatal(err)
	}
	config := onceAcceptancePolicy(true, true)
	gpt, claude := config.Profiles["openai"], config.Profiles["anthropic"]
	gpt.CacheEnabled, claude.DegradationEnabled = false, false
	claude.Cache.Protocol, claude.Cache.Rounds = "anthropic", 5
	config.Profiles["openai"], config.Profiles["anthropic"] = gpt, claude
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, config); err != nil {
		t.Fatal(err)
	}
	if err := onceAcceptanceSnapshot(repo, 1, map[int64]string{1: "openai", 11: "openai", 12: "anthropic"}); err != nil {
		t.Fatal(err)
	}
	var quality AccountDegradationTask
	var cache AccountCacheTask
	if err := repo.db.First(&quality).Error; err != nil {
		t.Fatal(err)
	}
	if err := repo.db.First(&cache).Error; err != nil {
		t.Fatal(err)
	}
	if quality.AccountExternalID != 11 || quality.AccountPlatform != "openai" || quality.Model != "openai-quality-fixture" || quality.Status != "pending" {
		t.Fatalf("wrong GPT quality task: %+v", quality)
	}
	if cache.AccountExternalID != 12 || cache.AccountPlatform != "anthropic" || cache.Model != "anthropic-cache-fixture" || cache.Rounds != 5 || cache.Protocol != "anthropic" || cache.Status != "pending" {
		t.Fatalf("wrong Claude cache task: %+v", cache)
	}
	var template map[string]any
	if err := json.Unmarshal([]byte(quality.TemplateJSON), &template); err != nil || template["model"] != "openai-quality-fixture" || template["judge_model"] != "openai-judge-fixture" {
		t.Fatalf("one-off template not snapshotted: %v %v", template, err)
	}

	gpt.Degradation.Model = "new-gpt-model"
	claude.Cache.Model, claude.Cache.Rounds = "new-claude-model", 3
	config.Profiles["openai"], config.Profiles["anthropic"] = gpt, claude
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, config); err != nil {
		t.Fatal(err)
	}
	if err := repo.db.First(&quality, quality.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := repo.db.First(&cache, cache.ID).Error; err != nil {
		t.Fatal(err)
	}
	if quality.Model != "openai-quality-fixture" || cache.Model != "anthropic-cache-fixture" || cache.Rounds != 5 {
		t.Fatalf("template edit retargeted authorized tasks: %+v %+v", quality, cache)
	}
	// A disappearance, reappearance, and repository restart are not new accounts.
	if err := onceAcceptanceSnapshot(repo, 1, map[int64]string{1: "openai"}); err != nil {
		t.Fatal(err)
	}
	repo = NewRelayStations(repo.db)
	if err := onceAcceptanceSnapshot(repo, 1, map[int64]string{1: "openai", 11: "openai", 12: "anthropic"}); err != nil {
		t.Fatal(err)
	}
	assertOnceAcceptanceCount(t, repo, &AccountDegradationTask{}, 1)
	assertOnceAcceptanceCount(t, repo, &AccountCacheTask{}, 1)
	assertOnceAcceptanceCount(t, repo, &AccountDegradationConfig{}, 0)

	gpt.DegradationEnabled = false
	claude.DegradationEnabled = true
	claude.Degradation.Model = "claude-future-quality"
	config.Profiles["openai"], config.Profiles["anthropic"] = gpt, claude
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, config); err != nil {
		t.Fatal(err)
	}
	if err := repo.db.First(&quality, quality.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := repo.db.First(&cache, cache.ID).Error; err != nil {
		t.Fatal(err)
	}
	if quality.Status != "cancelled" || cache.Status != "pending" {
		t.Fatalf("type cancellation crossed feature boundary: quality=%s cache=%s", quality.Status, cache.Status)
	}
}

func TestNewAccountOncePostgresTerminalAndInterruptedNeverRepeat(t *testing.T) {
	repo := newAccountTestsPostgres(t)
	ctx := context.Background()
	newAccountTestsStationFixture(t, repo, 1)
	if err := onceAcceptanceSnapshot(repo, 1, map[int64]string{1: "openai"}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, onceAcceptancePolicy(true, false)); err != nil {
		t.Fatal(err)
	}
	if err := onceAcceptanceSnapshot(repo, 1, map[int64]string{1: "openai", 11: "openai", 12: "anthropic"}); err != nil {
		t.Fatal(err)
	}
	claims, err := repo.ClaimNewAccountDegradationTasks(ctx, 99)
	if err != nil || len(claims) != 2 {
		t.Fatalf("bounded one-off claim: %+v %v", claims, err)
	}
	if err := repo.FinishNewAccountDegradationTask(ctx, claims[0], "skipped", "所选模型不在该账号可用列表中；未发送请求", 0, ""); err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().Add(-30 * time.Minute)
	if err := repo.db.Model(&AccountDegradationTask{}).Where("id = ?", claims[1].ID).Updates(map[string]any{"started_at": old, "updated_at": old}).Error; err != nil {
		t.Fatal(err)
	}
	repo = NewRelayStations(repo.db)
	for range 2 {
		repeated, err := repo.ClaimNewAccountDegradationTasks(ctx, 2)
		if err != nil || len(repeated) != 0 {
			t.Fatalf("terminal/interrupted task was repeated: %+v %v", repeated, err)
		}
	}
	latest, err := repo.LatestNewAccountDegradationTask(ctx, 1, claims[0].AccountExternalID)
	if err != nil || latest == nil || latest.Status != "skipped" || latest.ResultID != 0 {
		t.Fatalf("model skip became result/error: %+v %v", latest, err)
	}
	interrupted, err := repo.LatestNewAccountDegradationTask(ctx, 1, claims[1].AccountExternalID)
	if err != nil || interrupted == nil || interrupted.Status != "failed" {
		t.Fatalf("interrupted task not terminal: %+v %v", interrupted, err)
	}
	// A late worker must not restore a finalized possibly-billed task to pending.
	if err := repo.FinishNewAccountDegradationTask(ctx, claims[1], "pending", "late busy", 0, ""); err != nil {
		t.Fatal(err)
	}
	var saved AccountDegradationTask
	if err := repo.db.First(&saved, claims[1].ID).Error; err != nil || saved.Status != "failed" {
		t.Fatalf("late completion resurrected task: %+v %v", saved, err)
	}
	assertOnceAcceptanceCount(t, repo, &AccountDegradationResult{}, 0)
	assertOnceAcceptanceCount(t, repo, &AccountDegradationConfig{}, 0)
}

func TestNewAccountOncePostgresRollbackConcurrencyAndManualSchedule(t *testing.T) {
	repo := newAccountTestsPostgres(t)
	ctx := context.Background()
	newAccountTestsStationFixture(t, repo, 1)
	if err := onceAcceptanceSnapshot(repo, 1, map[int64]string{1: "openai"}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, onceAcceptancePolicy(true, true)); err != nil {
		t.Fatal(err)
	}
	manual := DefaultAccountDegradationConfig()
	next := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	manual.StationID, manual.AccountExternalID, manual.Enabled, manual.Model = 1, 2, true, "operator-periodic-model"
	manual.PelicanNextRunAt = &next
	if err := repo.db.Create(&manual).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	duplicate := []RelayAccount{{RelayStationID: 1, ExternalID: 2, Platform: "openai", Type: "apikey", SyncedAt: now}, {RelayStationID: 1, ExternalID: 2, Platform: "openai", Type: "apikey", SyncedAt: now}}
	if err := repo.ReplaceSnapshot(1, nil, nil, nil, duplicate, nil, "keyword", "", now); err == nil {
		t.Fatal("expected duplicate snapshot rollback")
	}
	assertOnceAcceptanceCount(t, repo, &AccountDegradationTask{}, 0)
	assertOnceAcceptanceCount(t, repo, &AccountCacheTask{}, 0)
	var seen int64
	if err := repo.db.Model(&SeenRelayAccount{}).Where("station_id = ? AND account_external_id = ?", 1, 2).Count(&seen).Error; err != nil || seen != 0 {
		t.Fatalf("rollback leaked seen marker: %d %v", seen, err)
	}
	var wg sync.WaitGroup
	errorsC := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errorsC <- onceAcceptanceSnapshot(repo, 1, map[int64]string{1: "openai", 2: "openai"})
		}()
	}
	wg.Wait()
	close(errorsC)
	for err := range errorsC {
		if err != nil {
			t.Fatal(err)
		}
	}
	assertOnceAcceptanceCount(t, repo, &AccountDegradationTask{}, 1)
	assertOnceAcceptanceCount(t, repo, &AccountCacheTask{}, 1)
	assertOnceAcceptanceCount(t, repo, &AccountDegradationConfig{}, 1)
	var saved AccountDegradationConfig
	if err := repo.db.First(&saved, manual.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !saved.Enabled || saved.Model != manual.Model || saved.PelicanNextRunAt == nil || !saved.PelicanNextRunAt.Equal(next) {
		t.Fatalf("one-off handling changed operator schedule: %+v", saved)
	}
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, onceAcceptancePolicy(false, false)); err != nil {
		t.Fatal(err)
	}
	if err := repo.db.First(&saved, manual.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !saved.Enabled || saved.Model != manual.Model {
		t.Fatalf("turning off once tests changed operator schedule: %+v", saved)
	}
}

func TestNewAccountOncePostgresLegacyScopeAndUnknownTaskType(t *testing.T) {
	repo := newAccountTestsPostgres(t)
	ctx := context.Background()
	newAccountTestsStationFixture(t, repo, 1)
	if err := onceAcceptanceSnapshot(repo, 1, map[int64]string{1: "openai"}); err != nil {
		t.Fatal(err)
	}
	// A persisted pre-profile configuration is migrated on read, not replaced
	// by a default map which could silently lose or widen paid authorization.
	quality := DefaultAccountDegradationConfig()
	quality.Model, quality.Method, quality.Protocol = "gpt-legacy-quality", "candy", "responses"
	qualityJSON, err := json.Marshal(quality)
	if err != nil {
		t.Fatal(err)
	}
	cacheJSON, err := json.Marshal(NewAccountCacheTemplate{Model: "claude-legacy-cache", Protocol: "anthropic", Rounds: 4})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.db.Model(&NewAccountTestsSettings{}).Where("station_id = ?", 1).Updates(map[string]any{"degradation_enabled": true, "cache_enabled": true, "degradation_json": string(qualityJSON), "cache_json": string(cacheJSON), "profiles_json": ""}).Error; err != nil {
		t.Fatal(err)
	}
	config, err := repo.NewAccountTestsConfig(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !config.Profiles["openai"].DegradationEnabled || config.Profiles["anthropic"].DegradationEnabled || config.Profiles["openai"].CacheEnabled || !config.Profiles["anthropic"].CacheEnabled {
		t.Fatalf("legacy scope widened or authorization lost: %+v", config.Profiles)
	}
	if err := onceAcceptanceSnapshot(repo, 1, map[int64]string{1: "openai", 11: "openai", 12: "anthropic"}); err != nil {
		t.Fatal(err)
	}
	var qualityTask AccountDegradationTask
	var cacheTask AccountCacheTask
	if err := repo.db.First(&qualityTask).Error; err != nil {
		t.Fatal(err)
	}
	if err := repo.db.First(&cacheTask).Error; err != nil {
		t.Fatal(err)
	}
	if qualityTask.AccountExternalID != 11 || qualityTask.Model != "gpt-legacy-quality" || cacheTask.AccountExternalID != 12 || cacheTask.Model != "claude-legacy-cache" || cacheTask.Rounds != 4 {
		t.Fatalf("legacy authorization did not retain typed model/budget: %+v %+v", qualityTask, cacheTask)
	}
	assertOnceAcceptanceCount(t, repo, &AccountDegradationTask{}, 1)
	assertOnceAcceptanceCount(t, repo, &AccountCacheTask{}, 1)
	assertOnceAcceptanceCount(t, repo, &AccountDegradationConfig{}, 0)
	// Legacy pending cache work has no trustworthy type provenance. Do not
	// infer the present account type and redirect an already authorized job.
	legacyTask := AccountCacheTask{StationID: 1, AccountExternalID: 1, Model: "gpt-legacy-cache", Protocol: "auto", Rounds: 3, Status: "pending"}
	if err := repo.db.Create(&legacyTask).Error; err != nil {
		t.Fatal(err)
	}
	allowed, reason, err := repo.NewAccountCacheTaskAllowed(ctx, legacyTask)
	if err != nil || allowed || reason == "" {
		t.Fatalf("unknown type was re-targeted: allowed=%v reason=%s error=%v", allowed, reason, err)
	}
}
