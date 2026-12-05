package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
)

func TestChannelPinsPostgres(t *testing.T) {
	dsn := os.Getenv("GATEWAYOPS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set GATEWAYOPS_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	db := groupSettingsAcceptanceDB(t)
	if err := db.Exec(`CREATE TABLE channels (
		id BIGSERIAL PRIMARY KEY, name VARCHAR(128) NOT NULL, type VARCHAR(32) NOT NULL, site_url VARCHAR(512) NOT NULL,
		site_aliases JSONB NOT NULL DEFAULT '[]', username VARCHAR(256) NOT NULL DEFAULT '', password_cipher VARCHAR(4096) NOT NULL DEFAULT '',
		credential_mode VARCHAR(16) NOT NULL DEFAULT 'password', login_headers_json TEXT, login_params_json TEXT,
		balance_mode VARCHAR(16) NOT NULL DEFAULT 'auto', manual_balance DOUBLE PRECISION NOT NULL DEFAULT 0,
		recharge_multiplier DOUBLE PRECISION NOT NULL DEFAULT 1, manual_usage_baseline DOUBLE PRECISION, manual_usage_basis VARCHAR(64) NOT NULL DEFAULT '',
		remark VARCHAR(512), turnstile_enabled BOOLEAN NOT NULL DEFAULT false, captcha_config_id BIGINT,
		balance_threshold DOUBLE PRECISION NOT NULL DEFAULT 0, monitor_enabled BOOLEAN NOT NULL DEFAULT true,
		last_balance DOUBLE PRECISION, last_balance_at TIMESTAMPTZ, last_error TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ, updated_at TIMESTAMPTZ, deleted_at TIMESTAMPTZ)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO channels (name,type,site_url,last_balance,manual_usage_baseline,created_at,updated_at)
		VALUES ('legacy','newapi','https://legacy.example',88.5,12.25,now(),now())`).Error; err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("../../migrations/0029_channel_pins.sql")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := db.Exec(string(migration)).Error; err != nil {
			t.Fatalf("migration attempt %d: %v", attempt, err)
		}
		if err := db.AutoMigrate(&Channel{}); err != nil {
			t.Fatalf("AutoMigrate attempt %d: %v", attempt, err)
		}
	}
	var column struct{ DataType, IsNullable, ColumnDefault string }
	if err := db.Raw(`SELECT data_type,is_nullable,COALESCE(column_default,'') AS column_default FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='channels' AND column_name='pinned'`).Scan(&column).Error; err != nil {
		t.Fatal(err)
	}
	if column.DataType != "boolean" || column.IsNullable != "YES" || column.ColumnDefault != "" {
		t.Fatalf("unexpected pinned schema: %+v", column)
	}
	var legacyPinned sql.NullBool
	if err := db.Raw("SELECT pinned FROM channels WHERE name='legacy'").Scan(&legacyPinned).Error; err != nil || legacyPinned.Valid {
		t.Fatalf("legacy pin not NULL: %+v err=%v", legacyPinned, err)
	}
	repo := NewChannels(db)
	now := time.Now().UTC().Truncate(time.Microsecond)
	falsePin, truePin := false, true
	channels := []Channel{
		{Name: "null", Type: ChannelTypeNewAPI, SiteURL: "https://null.example", PasswordCipher: "cipher", LastBalance: floatPtr(45), ManualUsageBaseline: floatPtr(22), CreatedAt: now, UpdatedAt: now},
		{Name: "false-old", Type: ChannelTypeNewAPI, SiteURL: "https://false.example", PasswordCipher: "cipher", Pinned: &falsePin, CreatedAt: now, UpdatedAt: now},
		{Name: "true", Type: ChannelTypeNewAPI, SiteURL: "https://true.example", PasswordCipher: "cipher", Pinned: &truePin, CreatedAt: now, UpdatedAt: now},
	}
	for i := range channels {
		if err := repo.Create(&channels[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec(`CREATE TABLE rate_snapshots (id BIGSERIAL PRIMARY KEY, channel_id BIGINT NOT NULL, model_name TEXT NOT NULL, ratio DOUBLE PRECISION NOT NULL)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TABLE rate_change_logs (id BIGSERIAL PRIMARY KEY, channel_id BIGINT NOT NULL, model_name TEXT NOT NULL, old_ratio DOUBLE PRECISION, new_ratio DOUBLE PRECISION NOT NULL, changed_at TIMESTAMPTZ NOT NULL)`).Error; err != nil {
		t.Fatal(err)
	}
	for i, ch := range channels {
		at := now.Add(time.Duration(i+1) * time.Hour)
		if err := db.Exec(`INSERT INTO rate_snapshots(channel_id,model_name,ratio) VALUES (?, 'm', 2)`, ch.ID).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(`INSERT INTO rate_change_logs(channel_id,model_name,old_ratio,new_ratio,changed_at) VALUES (?, 'm', 1, 2, ?)`, ch.ID, at).Error; err != nil {
			t.Fatal(err)
		}
	}
	listed, err := repo.ListForManagement()
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(channelNames(listed)); got != "[true false-old null legacy]" {
		t.Fatalf("management order = %s", got)
	}
	// The latest-ratio order remains intact within the false/NULL bucket.
	if err := db.Exec(`UPDATE rate_change_logs SET changed_at=? WHERE channel_id=?`, now.Add(10*time.Hour), channels[0].ID).Error; err != nil {
		t.Fatal(err)
	}
	listed, err = repo.ListForManagement()
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(channelNames(listed)); got != "[true null false-old legacy]" {
		t.Fatalf("mixed false/NULL sort changed: %s", got)
	}

	// Pin-only writes preserve all balance/runtime sentinels and UpdatedAt.
	before, err := repo.FindByID(channels[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	balance, baseline, updatedAt := *before.LastBalance, *before.ManualUsageBaseline, before.UpdatedAt
	got, err := repo.SetPinned(context.Background(), before.ID, true, true)
	if err != nil || !got {
		t.Fatalf("conditional NULL->true = %v, %v", got, err)
	}
	got, err = repo.SetPinned(context.Background(), before.ID, false, true)
	if err != nil || !got {
		t.Fatalf("stale conditional should preserve true: %v, %v", got, err)
	}
	current, err := repo.FindByID(before.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Pinned == nil || !*current.Pinned || current.LastBalance == nil || *current.LastBalance != balance || current.ManualUsageBaseline == nil || *current.ManualUsageBaseline != baseline || !current.UpdatedAt.Equal(updatedAt) {
		t.Fatalf("pin mutation altered row sentinels: %+v", current)
	}
	if _, err := repo.SetPinned(context.Background(), before.ID, false, false); err != nil {
		t.Fatal(err)
	}
	got, err = repo.SetPinned(context.Background(), before.ID, true, true)
	if err != nil || got {
		t.Fatalf("false must not be resurrected: %v, %v", got, err)
	}

	// Stale ORM save and alias save must not overwrite an independent pin.
	stale, err := repo.FindByID(channels[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SetPinned(context.Background(), stale.ID, true, false); err != nil {
		t.Fatal(err)
	}
	stale.Pinned = &falsePin
	stale.Remark = "stale update"
	if err := repo.Update(stale); err != nil {
		t.Fatal(err)
	}
	current, err = repo.FindByID(stale.ID)
	if err != nil || current.Pinned == nil || !*current.Pinned {
		t.Fatalf("stale Update overwrote pin: %+v err=%v", current, err)
	}
	if err := db.Model(&Channel{}).Where("id = ?", stale.ID).UpdateColumn("pinned", false).Error; err != nil {
		t.Fatal(err)
	}
	stale, err = repo.FindByID(stale.ID)
	if err != nil {
		t.Fatal(err)
	}
	stale.Pinned = &truePin
	stale.SiteAliases = []string{"alias.false.example"}
	if err := repo.SaveWithSiteAliases(stale, false, false); err != nil {
		t.Fatal(err)
	}
	current, err = repo.FindByID(stale.ID)
	if err != nil || current.Pinned == nil || *current.Pinned {
		t.Fatalf("alias save overwrote pin: %+v err=%v", current, err)
	}

	// Only one concurrent legacy migration wins; subsequent requests return its value.
	var concurrent Channel
	if err := db.Create(&Channel{Name: "concurrent", Type: ChannelTypeNewAPI, SiteURL: "https://concurrent.example", PasswordCipher: "cipher"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("name = ?", "concurrent").First(&concurrent).Error; err != nil {
		t.Fatal(err)
	}
	const workers = 12
	results := make(chan bool, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			value, err := repo.SetPinned(context.Background(), concurrent.ID, i%2 == 0, true)
			results <- value
			errs <- err
		}(i)
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	final, err := repo.FindByID(concurrent.ID)
	if err != nil || final.Pinned == nil {
		t.Fatalf("concurrent migration did not persist: %+v err=%v", final, err)
	}
	for value := range results {
		if value != *final.Pinned {
			t.Fatalf("conditional caller observed %v but final pin is %v", value, *final.Pinned)
		}
	}

	// Ensure the API-shaped JSON model remains nullable for legacy reads.
	var decoded Channel
	if err := json.Unmarshal([]byte(`{"pinned":null}`), &decoded); err != nil || decoded.Pinned != nil {
		t.Fatalf("legacy JSON decode: %+v err=%v", decoded, err)
	}
	_ = gorm.ErrRecordNotFound
}

func floatPtr(v float64) *float64 { return &v }
func channelNames(channels []Channel) []string {
	names := make([]string, len(channels))
	for i, ch := range channels {
		names[i] = ch.Name
	}
	return names
}
