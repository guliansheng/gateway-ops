package storage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

// This opt-in integration test requires an explicitly supplied disposable
// PostgreSQL URL and uses only a private schema from groupSettingsAcceptanceDB.
func TestChannelSiteAliasesPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t)
	legacySchema := `CREATE TABLE channels (
		id BIGSERIAL PRIMARY KEY, name TEXT NOT NULL, type TEXT NOT NULL, site_url TEXT NOT NULL,
		username TEXT NOT NULL DEFAULT '', password_cipher TEXT NOT NULL DEFAULT '',
		credential_mode TEXT NOT NULL DEFAULT 'password', login_headers_json TEXT, login_params_json TEXT,
		balance_mode TEXT NOT NULL DEFAULT 'auto', manual_balance DOUBLE PRECISION NOT NULL DEFAULT 0,
		recharge_multiplier DOUBLE PRECISION NOT NULL DEFAULT 1, manual_usage_baseline DOUBLE PRECISION,
		manual_usage_basis TEXT NOT NULL DEFAULT '', remark TEXT, turnstile_enabled BOOLEAN NOT NULL DEFAULT false,
		captcha_config_id BIGINT, balance_threshold DOUBLE PRECISION NOT NULL DEFAULT 0,
		monitor_enabled BOOLEAN NOT NULL DEFAULT true, last_balance DOUBLE PRECISION,
		last_balance_at TIMESTAMPTZ, last_error TEXT NOT NULL DEFAULT '', created_at TIMESTAMPTZ,
		updated_at TIMESTAMPTZ, deleted_at TIMESTAMPTZ)`
	if err := db.Exec(legacySchema).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO channels (name, type, site_url, last_balance, last_error, created_at, updated_at) VALUES ('Legacy', 'newapi', 'https://legacy.example', 80, 'legacy-error', now(), now())").Error; err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("../../migrations/0025_channel_site_aliases.sql")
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
	var columnType string
	if err := db.Raw("SELECT data_type FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'channels' AND column_name = 'site_aliases'").Scan(&columnType).Error; err != nil || columnType != "jsonb" {
		t.Fatalf("site_aliases database type=%q, err=%v; want jsonb", columnType, err)
	}
	var defaultValue string
	if err := db.Raw("SELECT column_default FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'channels' AND column_name = 'site_aliases'").Scan(&defaultValue).Error; err != nil || !stringsContainJSONEmptyArray(defaultValue) {
		t.Fatalf("site_aliases default=%q, err=%v; want [] jsonb", defaultValue, err)
	}
	var legacy Channel
	if err := db.Where("name = ?", "Legacy").First(&legacy).Error; err != nil || len(legacy.SiteAliases) != 0 || legacy.LastBalance == nil || *legacy.LastBalance != 80 || legacy.LastError != "legacy-error" {
		t.Fatalf("migration changed legacy runtime data or failed to default aliases: %+v err=%v", legacy, err)
	}

	repo := NewChannels(db)
	balance, baseline := 42.5, 17.25
	first := Channel{Name: "First", Type: ChannelTypeNewAPI, SiteURL: "https://first.example", Username: "fixture", PasswordCipher: "cipher", BalanceMode: BalanceModeManual, ManualBalance: 50, RechargeMultiplier: 1, LastBalance: &balance, LastBalanceAt: timePtr(time.Now().UTC().Add(-time.Hour)), ManualUsageBaseline: &baseline, ManualUsageBasis: "historical-basis", LastError: "runtime-error"}
	first.SiteAliases, err = NormalizeChannelSiteAliases(first.SiteURL, []string{"https://api.first.example:443/", "IDN-" + "xn--bcher-kva.de"})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveWithSiteAliases(&first, true, false); err != nil {
		t.Fatalf("create aliases: %v", err)
	}
	var raw string
	if err := db.Raw("SELECT site_aliases::text FROM channels WHERE id = ?", first.ID).Scan(&raw).Error; err != nil {
		t.Fatal(err)
	}
	var stored []string
	if err := json.Unmarshal([]byte(raw), &stored); err != nil || len(stored) != 2 {
		t.Fatalf("JSONB site_aliases=%q parsed=%v err=%v", raw, stored, err)
	}
	var pgType string
	if err := db.Raw("SELECT pg_typeof(site_aliases)::text FROM channels WHERE id = ?", first.ID).Scan(&pgType).Error; err != nil || pgType != "jsonb" {
		t.Fatalf("JSONB update type=%q err=%v", pgType, err)
	}

	// A non-reset configuration edit preserves collector-owned balance and
	// historical accounting fields while writing the JSONB array atomically.
	originalUpdatedAt := first.UpdatedAt
	first.Remark = "updated metadata"
	first.SiteAliases, err = NormalizeChannelSiteAliases(first.SiteURL, []string{"new.first.example", "api.first.example"})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveWithSiteAliases(&first, false, false); err != nil {
		t.Fatalf("update aliases: %v", err)
	}
	if !first.UpdatedAt.After(originalUpdatedAt) {
		t.Fatalf("updated_at did not advance: %v <= %v", first.UpdatedAt, originalUpdatedAt)
	}
	var loaded Channel
	if err := db.First(&loaded, first.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !equalFloatPtr(loaded.LastBalance, &balance) || !equalFloatPtr(loaded.ManualUsageBaseline, &baseline) || loaded.ManualUsageBasis != "historical-basis" || loaded.LastError != "runtime-error" || loaded.Remark != "updated metadata" {
		t.Fatalf("config edit changed runtime balance/accounting fields: %+v", loaded)
	}
	if len(loaded.SiteAliases) != 2 || loaded.SiteAliases[0] != "api.first.example" || loaded.SiteAliases[1] != "new.first.example" {
		t.Fatalf("updated aliases did not round-trip as []string: %#v", loaded.SiteAliases)
	}
	stale := loaded
	if err := db.First(&loaded, first.ID).Error; err != nil {
		t.Fatal(err)
	}
	loaded.Remark = "winner"
	if err := repo.SaveWithSiteAliases(&loaded, false, false); err != nil {
		t.Fatal(err)
	}
	stale.Remark = "stale overwrite"
	if err := repo.SaveWithSiteAliases(&stale, false, false); !errors.Is(err, ErrChannelConfigurationChanged) {
		t.Fatalf("stale update error=%v; want ErrChannelConfigurationChanged", err)
	}

	// Clear is an explicit [] write, not a SQL NULL or omitted update.
	if err := db.First(&loaded, first.ID).Error; err != nil {
		t.Fatal(err)
	}
	loaded.SiteAliases = []string{}
	if err := repo.SaveWithSiteAliases(&loaded, false, false); err != nil {
		t.Fatalf("clear aliases: %v", err)
	}
	if loaded.SiteAliases == nil || len(loaded.SiteAliases) != 0 {
		t.Fatalf("clear did not canonicalize to []: %#v", loaded.SiteAliases)
	}
	var cleared string
	if err := db.Raw("SELECT site_aliases::text FROM channels WHERE id = ?", first.ID).Scan(&cleared).Error; err != nil || cleared != "[]" {
		t.Fatalf("clear persisted %q err=%v; want []", cleared, err)
	}

	// Ownership conflict rollback leaves both aliases and updated_at unchanged.
	if err := db.First(&loaded, first.ID).Error; err != nil {
		t.Fatal(err)
	}
	loaded.SiteAliases = []string{"reserved.first.example"}
	if err := repo.SaveWithSiteAliases(&loaded, false, false); err != nil {
		t.Fatal(err)
	}
	// Compare database timestamps, not the writer's nanosecond-precision clock:
	// PostgreSQL stores timestamptz at microsecond precision.
	if err := db.First(&loaded, first.ID).Error; err != nil {
		t.Fatal(err)
	}
	beforeConflict := loaded.UpdatedAt
	second := Channel{Name: "Second", Type: ChannelTypeNewAPI, SiteURL: "https://reserved.first.example", Username: "", PasswordCipher: "", BalanceMode: BalanceModeAuto, RechargeMultiplier: 1}
	if err := repo.SaveWithSiteAliases(&second, true, false); !errors.Is(err, ErrSiteAliasConflict) {
		t.Fatalf("primary domain conflict error=%v", err)
	}
	var afterConflict Channel
	if err := db.First(&afterConflict, first.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !afterConflict.UpdatedAt.Equal(beforeConflict) || !reflectStringSlices(afterConflict.SiteAliases, []string{"reserved.first.example"}) {
		t.Fatalf("failed conflicting create partially changed owner: %+v", afterConflict)
	}
	if second.ID != 0 {
		t.Fatalf("failed create retained generated ID %d", second.ID)
	}

	// Migration and ORM are idempotent after application data exists.
	if err := db.Exec(string(migration)).Error; err != nil {
		t.Fatalf("repeat migration: %v", err)
	}
	if err := db.AutoMigrate(&Channel{}); err != nil {
		t.Fatalf("repeat AutoMigrate: %v", err)
	}
	if err := db.First(&loaded, first.ID).Error; err != nil || len(loaded.SiteAliases) != 1 || loaded.SiteAliases[0] != "reserved.first.example" {
		t.Fatalf("repeat migration lost aliases: %+v err=%v", loaded.SiteAliases, err)
	}
}

// This one-shot initializer integration test proves the joins use durable
// station/account and group/channel mapping identity, then verifies the marker
// prevents removed aliases from being re-seeded.
func TestInitializeChannelSiteAliasesOncePostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t)
	if err := db.AutoMigrate(&Channel{}, &RelayStation{}, &RelayAccount{}, &RelayAccountCostOverride{}, &RelayGroup{}, &RelayChannel{}, &RelayChannelGroup{}, &RelayAccountGroup{}, &RelayChannelMapping{}, &AppSetting{}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	channels := []Channel{
		{Name: "FlowNode", Type: ChannelTypeNewAPI, SiteURL: "https://flownode.eu.cc", Username: "", PasswordCipher: "", RechargeMultiplier: 1},
		{Name: "Canvas", Type: ChannelTypeNewAPI, SiteURL: "https://canvas.flownode.eu.cc", Username: "", PasswordCipher: "", RechargeMultiplier: 1},
		{Name: "XinAI", Type: ChannelTypeNewAPI, SiteURL: "https://xinai.example.com", Username: "", PasswordCipher: "", RechargeMultiplier: 1},
		{Name: "CrossRoot", Type: ChannelTypeNewAPI, SiteURL: "https://cross-root.example.net", Username: "", PasswordCipher: "", RechargeMultiplier: 1},
		{Name: "NoName", Type: ChannelTypeNewAPI, SiteURL: "https://noname.example.org", Username: "", PasswordCipher: "", RechargeMultiplier: 1},
	}
	if err := db.Create(&channels).Error; err != nil {
		t.Fatal(err)
	}
	stations := []RelayStation{{Name: "alias-station-a", BaseURL: "https://station-a.invalid", APIKeyCipher: "cipher"}, {Name: "alias-station-b", BaseURL: "https://station-b.invalid", APIKeyCipher: "cipher"}}
	if err := db.Create(&stations).Error; err != nil {
		t.Fatal(err)
	}
	mappedGroup, unlinkedGroup := RelayGroup{RelayStationID: stations[0].ID, ExternalID: 1, Name: "mapped group", SyncedAt: now}, RelayGroup{RelayStationID: stations[0].ID, ExternalID: 2, Name: "unlinked group", SyncedAt: now}
	if err := db.Create(&[]RelayGroup{mappedGroup, unlinkedGroup}).Error; err != nil {
		t.Fatal(err)
	}
	// Reload generated local group IDs for associations.
	var groups []RelayGroup
	if err := db.Order("external_id ASC").Find(&groups).Error; err != nil {
		t.Fatal(err)
	}
	var mapped, unlinked RelayGroup
	for _, group := range groups {
		if group.ExternalID == 1 {
			mapped = group
		} else {
			unlinked = group
		}
	}
	relayChannels := []RelayChannel{
		{RelayStationID: stations[0].ID, ExternalID: 101, Name: "Xin-AI", SyncedAt: now},
		{RelayStationID: stations[0].ID, ExternalID: 102, Name: "NoName", SyncedAt: now},
	}
	if err := db.Create(&relayChannels).Error; err != nil {
		t.Fatal(err)
	}
	var accountMapped RelayAccount
	var accountNoName RelayAccount
	var accountCrossRoot RelayAccount
	var accountUnlinked RelayAccount
	var accountNoMapping RelayAccount
	var accountUnassociatedMapping RelayAccount
	if err := db.Create(&[]RelayAccount{
		{RelayStationID: stations[0].ID, ExternalID: 201, Name: "Xin-AI (#201)", BaseURL: "https://mapped.xinai.example.org/v1", SyncedAt: now},
		{RelayStationID: stations[0].ID, ExternalID: 202, Name: "NoName (#202)", BaseURL: "https://unmapped.noname.example.edu/v1", SyncedAt: now},
		{RelayStationID: stations[1].ID, ExternalID: 201, Name: "", BaseURL: "https://cross-root.invalid/v1", SyncedAt: now},
		{RelayStationID: stations[0].ID, ExternalID: 203, Name: "Xin-AI [unlinked]", BaseURL: "https://unlinked.xinai.example.com/v1", SyncedAt: now},
		{RelayStationID: stations[0].ID, ExternalID: 204, Name: "", BaseURL: "https://nameless.noname.example.org/v2", SyncedAt: now},
		{RelayStationID: stations[0].ID, ExternalID: 205, Name: "XinAI [no group]", BaseURL: "https://no-group.example.edu/v1", SyncedAt: now},
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("relay_station_id = ? AND external_id = ?", stations[0].ID, int64(201)).First(&accountMapped).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("relay_station_id = ? AND external_id = ?", stations[0].ID, int64(202)).First(&accountNoName).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("relay_station_id = ? AND external_id = ?", stations[1].ID, int64(201)).First(&accountCrossRoot).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("relay_station_id = ? AND external_id = ?", stations[0].ID, int64(203)).First(&accountUnlinked).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("relay_station_id = ? AND external_id = ?", stations[0].ID, int64(204)).First(&accountNoMapping).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("relay_station_id = ? AND external_id = ?", stations[0].ID, int64(205)).First(&accountUnassociatedMapping).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&[]RelayChannelGroup{{RelayChannelID: relayChannels[0].ID, RelayGroupID: mapped.ID}, {RelayChannelID: relayChannels[1].ID, RelayGroupID: mapped.ID}}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&[]RelayAccountGroup{{RelayAccountID: accountMapped.ID, RelayGroupID: mapped.ID}, {RelayAccountID: accountNoName.ID, RelayGroupID: unlinked.ID}, {RelayAccountID: accountUnlinked.ID, RelayGroupID: unlinked.ID}}).Error; err != nil {
		t.Fatal(err)
	}
	crossID := channels[3].ID
	if err := db.Create(&[]RelayChannelMapping{
		{RelayStationID: stations[0].ID, RelayChannelExternalID: 101, MonitorChannelID: &channels[2].ID},
		{RelayStationID: stations[0].ID, RelayChannelExternalID: 102, MonitorChannelID: &channels[4].ID},
	}).Error; err != nil {
		t.Fatal(err)
	}
	// Explicit operator override is the only evidence for this cross-root host.
	if err := db.Create(&RelayAccountCostOverride{RelayStationID: stations[1].ID, RelayAccountExternalID: accountCrossRoot.ExternalID, Mode: "manual", MonitorChannelID: &crossID}).Error; err != nil {
		t.Fatal(err)
	}
	// Station A's account 201 has only its matching sales-channel mapping.
	// Station B's account 201 has a separate explicit override. Neither join
	// may attach the other station's monitor channel to the same external ID.
	accounts, err := channelSiteAliasAccounts(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range accounts {
		if account.ExternalID == 201 && account.StationID == stations[0].ID && (len(account.LinkedChannelIDs) != 1 || account.LinkedChannelIDs[0] != channels[2].ID) {
			t.Fatalf("station A mapped-account identity leaked: %+v", account)
		}
		if account.ExternalID == 201 && account.StationID == stations[1].ID && (len(account.LinkedChannelIDs) != 1 || account.LinkedChannelIDs[0] != crossID) {
			t.Fatalf("station B override identity leaked: %+v", account)
		}
		if account.ExternalID == accountNoName.ExternalID || account.ExternalID == accountNoMapping.ExternalID || account.ExternalID == accountUnassociatedMapping.ExternalID {
			if len(account.LinkedChannelIDs) != 0 {
				t.Fatalf("unassociated/nameless account gained a mapping: %+v", account)
			}
		}
	}

	count, err := NewChannels(db).InitializeSiteAliasesOnce(context.Background())
	if err != nil {
		t.Fatalf("initialize aliases: %v", err)
	}
	if count != 3 {
		t.Fatalf("seeded alias count=%d, want mapped + explicit + exact-name unlinked (3)", count)
	}
	var stored []Channel
	if err := db.Order("id ASC").Find(&stored).Error; err != nil {
		t.Fatal(err)
	}
	aliases := make(map[uint][]string, len(stored))
	for _, channel := range stored {
		aliases[channel.ID] = channel.SiteAliases
	}
	want := map[uint][]string{
		channels[2].ID: {"mapped.xinai.example.org", "unlinked.xinai.example.com"},
		channels[3].ID: {"cross-root.invalid"},
	}
	if !reflectChannelAliasMap(aliases, want, channels) {
		t.Fatalf("persisted aliases=%v; want mapped/account-identity scoped aliases %v", aliases, want)
	}
	marker := AppSetting{}
	if err := db.First(&marker, "key = ?", "channels.site_aliases.initialized.v1").Error; err != nil || marker.Value != "true" {
		t.Fatalf("initializer marker missing: %+v err=%v", marker, err)
	}
	// Removing an initialized alias is final; the marker suppresses re-seeding.
	owner := stored[2]
	if owner.ID != channels[2].ID {
		if err := db.First(&owner, channels[2].ID).Error; err != nil {
			t.Fatal(err)
		}
	}
	owner.SiteAliases = []string{}
	if err := NewChannels(db).SaveWithSiteAliases(&owner, false, false); err != nil {
		t.Fatal(err)
	}
	count, err = NewChannels(db).InitializeSiteAliasesOnce(context.Background())
	if err != nil || count != 0 {
		t.Fatalf("second initialization count=%d err=%v; want 0", count, err)
	}
	if err := db.First(&owner, channels[2].ID).Error; err != nil {
		t.Fatal(err)
	}
	if len(owner.SiteAliases) != 0 {
		t.Fatalf("removed alias was re-seeded: %v", owner.SiteAliases)
	}

	// No account with no name, or with a mapping lacking a matching account
	// group, may seed an alias through the channel's root.
	if len(aliases[channels[4].ID]) != 0 {
		t.Fatalf("nameless/unassociated accounts seeded aliases for NoName: %v", aliases[channels[4].ID])
	}
}

func stringsContainJSONEmptyArray(value string) bool { return value == "'[]'::jsonb" || value == "[]" }
func timePtr(value time.Time) *time.Time             { return &value }
func equalFloatPtr(left, right *float64) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}
func reflectStringSlices(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
func reflectChannelAliasMap(actual, want map[uint][]string, channels []Channel) bool {
	for _, channel := range channels {
		if !reflectStringSlices(actual[channel.ID], want[channel.ID]) {
			return false
		}
	}
	return true
}
