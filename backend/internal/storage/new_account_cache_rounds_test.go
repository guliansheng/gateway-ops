package storage

import (
	"context"
	"testing"
	"time"
)

func TestNewAccountCacheClaudeAndRoundNormalization(t *testing.T) {
	legacy := DefaultNewAccountTestsConfig()
	legacy.Cache.Rounds = 0
	normalized, err := NormalizeNewAccountTestsConfig(legacy)
	if err != nil || normalized.Cache.Rounds != 3 {
		t.Fatalf("legacy rounds not normalized: %+v %v", normalized.Cache, err)
	}
	for _, rounds := range []int{3, 4, 5} {
		config := DefaultNewAccountTestsConfig()
		config.Profiles = nil
		config.CacheEnabled = true
		config.Cache.Model, config.Cache.Protocol, config.Cache.Rounds = "claude-fixture", "anthropic", rounds
		if _, err := NormalizeNewAccountTestsConfig(config); err != nil {
			t.Fatalf("valid Claude template rejected: %v", err)
		}
	}
	for _, rounds := range []int{-1, 1, 2, 6, 100} {
		config := DefaultNewAccountTestsConfig()
		config.Cache.Rounds = rounds
		if _, err := NormalizeNewAccountTestsConfig(config); err == nil {
			t.Fatalf("invalid rounds accepted: %d", rounds)
		}
	}
	for _, test := range []struct {
		platform, kind string
		supported      bool
	}{
		{"anthropic", "apikey", true}, {"openai", "apikey", true}, {" ANTHROPIC ", "APIKEY", true},
		{"anthropic", "oauth", false}, {"gemini", "apikey", false},
	} {
		if got := newAccountCacheSupported(RelayAccount{Platform: test.platform, Type: test.kind}); got != test.supported {
			t.Fatalf("platform=%s kind=%s supported=%t", test.platform, test.kind, got)
		}
	}
}

func TestNewAccountTestsPostgresClaudeRoundsSnapshotAndMigration(t *testing.T) {
	repo := newAccountTestsPostgres(t)
	ctx := context.Background()
	newAccountTestsStationFixture(t, repo, 1)
	if err := newAccountTestsSnapshotFixture(repo, 1); err != nil {
		t.Fatal(err)
	}
	config := newAccountTestsPolicy(false, true)
	config.Cache.Model, config.Cache.Protocol, config.Cache.Rounds = "claude-fixture", "anthropic", 5
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, config); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := repo.ReplaceSnapshot(1, nil, nil, nil, []RelayAccount{{RelayStationID: 1, ExternalID: 11, Name: "claude-key", Platform: "anthropic", Type: "apikey", SyncedAt: now}}, nil, "keyword", "", now); err != nil {
		t.Fatal(err)
	}
	config.Cache.Rounds = 3
	if _, err := repo.SaveNewAccountTestsConfig(ctx, 1, config); err != nil {
		t.Fatal(err)
	}
	claims, err := repo.ClaimNewAccountCacheTasks(ctx, 2)
	if err != nil || len(claims) != 1 || claims[0].Rounds != 5 || claims[0].Status != "running" {
		t.Fatalf("queued Claude task lost original authorized rounds: %+v %v", claims, err)
	}
	allowed, reason, err := repo.NewAccountCacheTaskAllowed(ctx, claims[0])
	if err != nil || !allowed {
		t.Fatalf("Claude task not allowed: %t %s %v", allowed, reason, err)
	}
	// Simulate an old application insert omitting the newly added column.
	if err := repo.db.Exec(`INSERT INTO account_cache_tasks (station_id, account_external_id, model, protocol, status, created_at) VALUES (1, 99, 'legacy', 'responses', 'pending', CURRENT_TIMESTAMP)`).Error; err != nil {
		t.Fatal(err)
	}
	var task AccountCacheTask
	if err := repo.db.Where("station_id = ? AND account_external_id = ?", 1, 99).First(&task).Error; err != nil || task.Rounds != 3 {
		t.Fatalf("migration did not preserve legacy three-round default: %+v %v", task, err)
	}
}
