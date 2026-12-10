package storage

import (
	"context"
	"crypto/sha256"
	"fmt"
	"reflect"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Opt in only with GATEWAYOPS_TEST_DATABASE_URL pointing to disposable PostgreSQL.
// The fixture has its own schema and never contacts an application or upstream.
func TestReplaceSnapshotPricingIdentityPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	if err := db.AutoMigrate(&RelayStation{}, &NewAccountTestsSettings{}, &SeenRelayAccount{}, &RelayGroup{}, &RelayChannel{}, &RelayAccount{}, &RelayChannelGroup{}, &RelayAccountGroup{}, &RelayChannelPricingChange{}, &RelayPublicPricingSnapshot{}); err != nil {
		t.Fatal(err)
	}
	// AutoMigrate does not infer associations from these ID-only join models.
	// Exercise the same cascading foreign keys as the SQL schema.
	for _, statement := range []string{
		"ALTER TABLE relay_channel_groups ADD FOREIGN KEY (relay_channel_id) REFERENCES relay_channels(id) ON DELETE CASCADE",
		"ALTER TABLE relay_channel_groups ADD FOREIGN KEY (relay_group_id) REFERENCES relay_groups(id) ON DELETE CASCADE",
		"ALTER TABLE relay_account_groups ADD FOREIGN KEY (relay_account_id) REFERENCES relay_accounts(id) ON DELETE CASCADE",
		"ALTER TABLE relay_account_groups ADD FOREIGN KEY (relay_group_id) REFERENCES relay_groups(id) ON DELETE CASCADE",
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	repo := NewRelayStations(db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond).Add(-3 * time.Minute)
	changedAt := now.Add(-time.Hour)
	stations := []RelayStation{
		{Name: "pricing-identity", BaseURL: "https://identity.invalid"},
		{Name: "pricing-identity-other", BaseURL: "https://other.invalid"},
	}
	if err := db.Create(&stations).Error; err != nil {
		t.Fatal(err)
	}
	stationID := stations[0].ID
	snapshot := func(id uint, at time.Time) error {
		// Fresh slices deliberately carry no local IDs or local group settings.
		return repo.ReplaceSnapshot(id,
			[]RelayGroup{
				{RelayStationID: id, ExternalID: 11, Name: "public", Status: "active", RateMultiplier: 1, SyncedAt: at},
				{RelayStationID: id, ExternalID: 12, Name: "exclusive", Status: "active", IsExclusive: true, RateMultiplier: 2, SyncedAt: at},
			},
			[]RelayChannel{
				{RelayStationID: id, ExternalID: 22, Name: "shared", PricingHash: "unchanged-second", PricingJSON: `{"fixture":2}`, SyncedAt: at},
				{RelayStationID: id, ExternalID: 21, Name: "shared", PricingHash: "unchanged-first", PricingJSON: `{"fixture":1}`, SyncedAt: at},
			},
			[]RelaySnapshotLink{{ChannelExternalID: 21, GroupExternalID: 11}, {ChannelExternalID: 22, GroupExternalID: 12}},
			[]RelayAccount{
				{RelayStationID: id, ExternalID: 31, Name: "account-first", SyncedAt: at},
				{RelayStationID: id, ExternalID: 32, Name: "account-second", SyncedAt: at},
			},
			[]RelayAccountSnapshotLink{{AccountExternalID: 31, GroupExternalID: 11}, {AccountExternalID: 32, GroupExternalID: 12}},
			"keyword", "", at)
	}
	for _, station := range stations {
		if err := snapshot(station.ID, now); err != nil {
			t.Fatal(err)
		}
	}
	for externalID, settings := range map[int64]map[string]any{
		11: {"model_types_json": `["claude"]`, "monitor_enabled": true, "model_pricing_enabled": false},
		12: {"model_types_json": `["gpt"]`, "monitor_enabled": false, "model_pricing_enabled": true},
	} {
		if err := db.Model(&RelayGroup{}).Where("relay_station_id = ? AND external_id = ?", stationID, externalID).Updates(settings).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Model(&RelayChannel{}).Where("relay_station_id = ?", stationID).Update("pricing_changed_at", changedAt).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&RelayAccount{}).Where("relay_station_id = ?", stationID).Updates(map[string]any{"model_type": "manual", "user_charge_excluded": true}).Error; err != nil {
		t.Fatal(err)
	}
	read := func(id uint) (map[int64]RelayGroup, map[int64]RelayChannel) {
		t.Helper()
		groups, err := repo.ListGroups(id)
		if err != nil {
			t.Fatal(err)
		}
		channels, err := repo.ListChannels(id)
		if err != nil {
			t.Fatal(err)
		}
		if len(groups) != 2 || len(channels) != 2 {
			t.Fatalf("station %d: groups=%d channels=%d", id, len(groups), len(channels))
		}
		if channels[0].Name != "shared" || channels[1].Name != "shared" || channels[0].ExternalID != 21 || channels[1].ExternalID != 22 {
			t.Fatalf("station %d: same-name channels are not ordered by external ID: %+v", id, channels)
		}
		groupByExternalID := make(map[int64]RelayGroup, len(groups))
		channelByExternalID := make(map[int64]RelayChannel, len(channels))
		for _, group := range groups {
			groupByExternalID[group.ExternalID] = group
		}
		for _, channel := range channels {
			channelByExternalID[channel.ExternalID] = channel
		}
		return groupByExternalID, channelByExternalID
	}
	originalGroups, originalChannels := read(stationID)
	otherGroups, otherChannels := read(stations[1].ID)
	if originalGroups[11].ID == otherGroups[11].ID || originalChannels[21].ID == otherChannels[21].ID {
		t.Fatal("stations with identical external IDs must have distinct local IDs")
	}
	originalAccounts, err := repo.ListAccounts(stationID)
	if err != nil {
		t.Fatal(err)
	}
	accountIDs := make(map[int64]uint, len(originalAccounts))
	for _, account := range originalAccounts {
		accountIDs[account.ExternalID] = account.ID
	}
	// Include both local group and channel IDs in the private pricing scope.
	scope := func(group RelayGroup, channel RelayChannel) string {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d/%d/%d/%s", group.RelayStationID, group.ID, channel.ID, channel.PricingHash))))
	}
	capturedAt := now.Add(-24 * time.Hour)
	originalSnapshots := make(map[int64]RelayPublicPricingSnapshot, len(originalGroups))
	for externalID, group := range originalGroups {
		key := scope(group, originalChannels[externalID+10])
		if err := repo.SavePublicPricingSnapshot(ctx, RelayPublicPricingSnapshot{RelayStationID: stationID, GroupID: group.ID, ScopeHash: key, Version: 1, Payload: `{"models":["fixture"]}`, SnapshotAt: capturedAt}); err != nil {
			t.Fatal(err)
		}
		stored, err := repo.LoadPublicPricingSnapshot(ctx, stationID, group.ID, key, time.Now())
		if err != nil || stored == nil {
			t.Fatalf("initial group %d pricing snapshot=%+v, error=%v", externalID, stored, err)
		}
		originalSnapshots[externalID] = *stored
	}
	for pass := 1; pass <= 2; pass++ {
		syncedAt := now.Add(time.Duration(pass) * time.Minute)
		if err := snapshot(stationID, syncedAt); err != nil {
			t.Fatal(err)
		}
		groups, channels := read(stationID)
		wantLinks := make(map[RelayChannelGroup]bool, len(groups))
		for externalID, group := range groups {
			previous := originalGroups[externalID]
			if group.ID != previous.ID || group.ModelTypesJSON != previous.ModelTypesJSON || group.MonitorEnabled != previous.MonitorEnabled || group.ModelPricingEnabled != previous.ModelPricingEnabled || !group.SyncedAt.Equal(syncedAt) {
				t.Fatalf("sync %d changed group identity/settings or failed to refresh: before=%+v after=%+v", pass, previous, group)
			}
			channel := channels[externalID+10]
			if channel.ID != originalChannels[channel.ExternalID].ID || channel.PricingChangedAt == nil || !channel.PricingChangedAt.Equal(changedAt) || !channel.SyncedAt.Equal(syncedAt) {
				t.Fatalf("sync %d changed channel identity/pricing time or failed to refresh: %+v", pass, channel)
			}
			wantLinks[RelayChannelGroup{RelayChannelID: channel.ID, RelayGroupID: group.ID}] = true
			loaded, err := NewRelayStations(db).LoadPublicPricingSnapshot(ctx, stationID, group.ID, scope(group, channel), time.Now())
			before := originalSnapshots[externalID]
			if err != nil || loaded == nil || loaded.ID != before.ID || loaded.Payload != before.Payload || !loaded.SnapshotAt.Equal(capturedAt) {
				t.Fatalf("sync %d lost group %d pricing history/original time: snapshot=%+v error=%v", pass, externalID, loaded, err)
			}
		}
		links, err := repo.ListLinks(stationID)
		if err != nil {
			t.Fatal(err)
		}
		gotLinks := make(map[RelayChannelGroup]bool, len(links))
		for _, link := range links {
			gotLinks[link] = true
		}
		if !reflect.DeepEqual(gotLinks, wantLinks) {
			t.Fatalf("sync %d channel/group links=%+v, want %+v", pass, gotLinks, wantLinks)
		}
		accounts, err := repo.ListAccounts(stationID)
		if err != nil || len(accounts) != 2 {
			t.Fatalf("sync %d accounts=%+v error=%v", pass, accounts, err)
		}
		wantAccountLinks := make(map[RelayAccountGroup]bool, len(accounts))
		for _, account := range accounts {
			if account.ID != accountIDs[account.ExternalID] || account.ModelType != "manual" || !account.UserChargeExcluded {
				t.Fatalf("sync %d changed surviving account identity/settings: %+v", pass, account)
			}
			accountIDs[account.ExternalID] = account.ID
			wantAccountLinks[RelayAccountGroup{RelayAccountID: account.ID, RelayGroupID: groups[account.ExternalID-20].ID}] = true
		}
		accountLinks, err := repo.ListAccountLinks(stationID)
		if err != nil {
			t.Fatal(err)
		}
		gotAccountLinks := make(map[RelayAccountGroup]bool, len(accountLinks))
		for _, link := range accountLinks {
			gotAccountLinks[link] = true
		}
		if !reflect.DeepEqual(gotAccountLinks, wantAccountLinks) {
			t.Fatalf("sync %d account/group links=%+v, want %+v", pass, gotAccountLinks, wantAccountLinks)
		}
	}
	unchangedGroups, unchangedChannels := read(stations[1].ID)
	if !reflect.DeepEqual(unchangedGroups, otherGroups) || !reflect.DeepEqual(unchangedChannels, otherChannels) {
		t.Fatal("sync changed another station with identical external IDs")
	}
	var changes int64
	if err := db.Model(&RelayChannelPricingChange{}).Where("relay_station_id = ?", stationID).Count(&changes).Error; err != nil || changes != 0 {
		t.Fatalf("unchanged sync emitted pricing changes: count=%d error=%v", changes, err)
	}
}
