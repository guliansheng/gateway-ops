package storage

import (
	"testing"
	"time"
)

// This integration test is opt-in and uses the isolated schema created by the
// shared disposable-PostgreSQL fixture. It never reads the application DSN.
func TestReconcileAutomaticChannelAccountBindingsPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t)
	if err := db.AutoMigrate(
		&RelayStation{},
		&RelayAccountCostOverride{},
		&RateSnapshot{},
		&BalanceSnapshot{},
		&RateChangeLog{},
	); err != nil {
		t.Fatal(err)
	}

	stations := []RelayStation{
		{Name: "reconcile-station-a", BaseURL: "https://station-a.invalid"},
		{Name: "reconcile-station-b", BaseURL: "https://station-b.invalid"},
	}
	if err := db.Create(&stations).Error; err != nil {
		t.Fatal(err)
	}
	stationA, stationB := stations[0].ID, stations[1].ID
	channelWrong, channelA, channelB := uint(901), uint(101), uint(202)
	channelOperator := uint(303)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// External account ids are station-scoped. Station A's old auto link and
	// derived rate point at a wrong channel; station B legitimately uses the
	// same external id but must retain its independent target.
	overrides := []RelayAccountCostOverride{
		{RelayStationID: stationA, RelayAccountExternalID: 500, Mode: "auto_link", MonitorChannelID: &channelWrong, UpstreamGroup: "wrong-host-match"},
		{RelayStationID: stationB, RelayAccountExternalID: 500, Mode: "auto_link", MonitorChannelID: &channelB, UpstreamGroup: "Station B account (#500)"},
		{RelayStationID: stationA, RelayAccountExternalID: 501, Mode: "auto_link", MonitorChannelID: &channelA, UpstreamGroup: "Stable A (#501)"},
		{RelayStationID: stationA, RelayAccountExternalID: 600, Mode: "channel_group", MonitorChannelID: &channelOperator, UpstreamGroup: "operator-channel-group"},
		{RelayStationID: stationA, RelayAccountExternalID: 601, Mode: "manual", MonitorChannelID: &channelOperator, UpstreamGroup: "operator-manual-group"},
		{RelayStationID: stationA, RelayAccountExternalID: 900, Mode: "auto_link", MonitorChannelID: &channelWrong, UpstreamGroup: "orphan-auto-link"},
	}
	manualMultiplier := 0.41
	overrides[4].ManualMultiplier = &manualMultiplier
	if err := db.Create(&overrides).Error; err != nil {
		t.Fatal(err)
	}
	overrideIDByKey := map[string]uint{
		automaticBindingKey(stationA, 500): overrides[0].ID,
		automaticBindingKey(stationB, 500): overrides[1].ID,
		automaticBindingKey(stationA, 501): overrides[2].ID,
		automaticBindingKey(stationA, 600): overrides[3].ID,
		automaticBindingKey(stationA, 601): overrides[4].ID,
	}

	stationA500, stationB500 := stationA, stationB
	account500, account501, account900, account901 := int64(500), int64(501), int64(900), int64(901)
	oldWrongRate := RateSnapshot{
		ChannelID: channelWrong, ModelName: "wrong-host-match", Description: "old derived rate",
		Ratio: 0.8, CompletionRatio: 0.8, Source: RateSnapshotSourceRelayAccount,
		RelayStationID: &stationA500, RelayAccountExternalID: &account500,
		FirstSeenAt: now.Add(-time.Hour), LastSeenAt: now.Add(-time.Minute),
	}
	keptStationARate := RateSnapshot{
		ChannelID: channelA, ModelName: "Stable A (#501)", Description: "existing correct derived rate",
		Ratio: 0.8, CompletionRatio: 0.8, Source: RateSnapshotSourceRelayAccount,
		RelayStationID: &stationA, RelayAccountExternalID: &account501,
		FirstSeenAt: now.Add(-time.Hour), LastSeenAt: now.Add(-time.Minute),
	}
	keptStationBRate := RateSnapshot{
		ChannelID: channelB, ModelName: "Station B account (#500)", Description: "station B derived rate",
		Ratio: 0.75, CompletionRatio: 0.75, Source: RateSnapshotSourceRelayAccount,
		RelayStationID: &stationB500, RelayAccountExternalID: &account500,
		FirstSeenAt: now.Add(-time.Hour), LastSeenAt: now.Add(-time.Minute),
	}
	orphanRate := RateSnapshot{
		ChannelID: channelWrong, ModelName: "orphan derived rate",
		Ratio: 0.9, CompletionRatio: 0.9, Source: RateSnapshotSourceRelayAccount,
		RelayStationID: &stationA, RelayAccountExternalID: &account900,
		FirstSeenAt: now.Add(-time.Hour), LastSeenAt: now.Add(-time.Minute),
	}
	orphanNoStationRate := RateSnapshot{
		ChannelID: channelWrong, ModelName: "unscoped derived rate",
		Ratio: 1, CompletionRatio: 1, Source: RateSnapshotSourceRelayAccount,
		RelayAccountExternalID: &account901,
		FirstSeenAt:            now.Add(-time.Hour), LastSeenAt: now.Add(-time.Minute),
	}
	manualRate := RateSnapshot{
		ChannelID: channelOperator, ModelName: "operator-managed-rate",
		Ratio: 1.7, CompletionRatio: 1.2, Source: RateSnapshotSourceManual,
		FirstSeenAt: now.Add(-time.Hour), LastSeenAt: now.Add(-time.Minute),
	}
	rateFixtures := []*RateSnapshot{&oldWrongRate, &keptStationARate, &keptStationBRate, &orphanRate, &orphanNoStationRate, &manualRate}
	// The base names are occupied by operator-managed groups, so derived names
	// must use the account-id suffix rather than colliding with those rows.
	baseNameConflicts := []*RateSnapshot{
		{ChannelID: channelA, ModelName: "Matched A", Description: "operator-owned base name", Ratio: 1.9, CompletionRatio: 1.9, Source: RateSnapshotSourceManual, FirstSeenAt: now.Add(-time.Hour), LastSeenAt: now.Add(-time.Minute)},
		{ChannelID: channelA, ModelName: "Stable A", Description: "operator-owned base name", Ratio: 1.8, CompletionRatio: 1.8, Source: RateSnapshotSourceManual, FirstSeenAt: now.Add(-time.Hour), LastSeenAt: now.Add(-time.Minute)},
		{ChannelID: channelB, ModelName: "Station B account", Description: "operator-owned base name", Ratio: 1.7, CompletionRatio: 1.7, Source: RateSnapshotSourceManual, FirstSeenAt: now.Add(-time.Hour), LastSeenAt: now.Add(-time.Minute)},
	}
	rateFixtures = append(rateFixtures, baseNameConflicts...)
	if err := db.Create(&rateFixtures).Error; err != nil {
		t.Fatal(err)
	}

	balanceHistory := []BalanceSnapshot{
		{ChannelID: channelWrong, Balance: 25.5, SampledAt: now.Add(-2 * time.Hour)},
		{ChannelID: channelA, Balance: 80, SampledAt: now.Add(-time.Hour)},
	}
	if err := db.Create(&balanceHistory).Error; err != nil {
		t.Fatal(err)
	}
	oldRatio, newRatio := 0.7, 0.8
	changeHistory := []RateChangeLog{
		{ChannelID: channelWrong, ModelName: "wrong-host-match", OldRatio: &oldRatio, NewRatio: newRatio, OldCompletionRatio: &oldRatio, NewCompletionRatio: newRatio, ChangedAt: now.Add(-3 * time.Hour)},
		{ChannelID: channelA, ModelName: "Stable A (#501)", OldRatio: &oldRatio, NewRatio: newRatio, OldCompletionRatio: &oldRatio, NewCompletionRatio: newRatio, ChangedAt: now.Add(-2 * time.Hour)},
	}
	if err := db.Create(&changeHistory).Error; err != nil {
		t.Fatal(err)
	}

	var balanceBefore []BalanceSnapshot
	var changesBefore []RateChangeLog
	if err := db.Order("id ASC").Find(&balanceBefore).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Order("id ASC").Find(&changesBefore).Error; err != nil {
		t.Fatal(err)
	}

	bindings := []AutomaticChannelAccountBinding{
		{ChannelID: channelA, RelayStationID: stationA, RelayStationName: "Station A", RelayAccountExternalID: 500, RelayAccountName: "Matched A", RateMultiplier: 1.25},
		{ChannelID: channelA, RelayStationID: stationA, RelayStationName: "Station A", RelayAccountExternalID: 501, RelayAccountName: "Stable A", RateMultiplier: 1.5},
		{ChannelID: channelB, RelayStationID: stationB, RelayStationName: "Station B", RelayAccountExternalID: 500, RelayAccountName: "Station B account", RateMultiplier: 0.75},
		// Explicit operator choices may be included in the candidate set, but
		// reconciliation must not rewrite their binding or multiplier.
		{ChannelID: channelA, RelayStationID: stationA, RelayStationName: "Station A", RelayAccountExternalID: 600, RelayAccountName: "operator-channel-group", RateMultiplier: 1.1},
		{ChannelID: channelA, RelayStationID: stationA, RelayStationName: "Station A", RelayAccountExternalID: 601, RelayAccountName: "operator-manual-group", RateMultiplier: 1.2},
	}
	if err := NewRelayStations(db).ReconcileAutomaticChannelAccountBindings(bindings); err != nil {
		t.Fatal(err)
	}

	var storedOverrides []RelayAccountCostOverride
	if err := db.Order("relay_station_id ASC, relay_account_external_id ASC").Find(&storedOverrides).Error; err != nil {
		t.Fatal(err)
	}
	overrideByKey := make(map[string]RelayAccountCostOverride, len(storedOverrides))
	for _, item := range storedOverrides {
		overrideByKey[automaticBindingKey(item.RelayStationID, item.RelayAccountExternalID)] = item
	}
	keyA500 := automaticBindingKey(stationA, 500)
	repaired := overrideByKey[keyA500]
	if repaired.ID == 0 || repaired.ID == overrideIDByKey[keyA500] || repaired.Mode != "auto_link" || repaired.MonitorChannelID == nil || *repaired.MonitorChannelID != channelA || repaired.UpstreamGroup != "Matched A (#500)" {
		t.Fatalf("stale auto link was not replaced with the current station/account/channel binding: %+v", repaired)
	}
	if _, exists := overrideByKey[automaticBindingKey(stationA, 900)]; exists {
		t.Fatal("unmatched auto_link override was not removed")
	}
	if len(storedOverrides) != 5 {
		t.Fatalf("unexpected override set after reconcile: %+v", storedOverrides)
	}
	stationBOverride := overrideByKey[automaticBindingKey(stationB, 500)]
	if stationBOverride.ID != overrideIDByKey[automaticBindingKey(stationB, 500)] || stationBOverride.Mode != "auto_link" || stationBOverride.MonitorChannelID == nil || *stationBOverride.MonitorChannelID != channelB || stationBOverride.UpstreamGroup != "Station B account (#500)" {
		t.Fatalf("same external id at station B was changed by station A reconciliation: %+v", stationBOverride)
	}
	for _, accountID := range []int64{600, 601} {
		stored := overrideByKey[automaticBindingKey(stationA, accountID)]
		before := overrides[3]
		if accountID == 601 {
			before = overrides[4]
		}
		if stored.ID != before.ID || stored.Mode != before.Mode || stored.MonitorChannelID == nil || before.MonitorChannelID == nil || *stored.MonitorChannelID != *before.MonitorChannelID || stored.UpstreamGroup != before.UpstreamGroup {
			t.Fatalf("operator override %d changed: before=%+v after=%+v", accountID, before, stored)
		}
		if accountID == 601 && (stored.ManualMultiplier == nil || *stored.ManualMultiplier != manualMultiplier) {
			t.Fatalf("operator manual multiplier changed: %+v", stored)
		}
	}

	var storedRates []RateSnapshot
	if err := db.Order("id ASC").Find(&storedRates).Error; err != nil {
		t.Fatal(err)
	}
	rateByKey := make(map[string]RateSnapshot, len(storedRates))
	for _, rate := range storedRates {
		if rate.Source == RateSnapshotSourceRelayAccount && rate.RelayStationID != nil && rate.RelayAccountExternalID != nil {
			rateByKey[automaticBindingKey(*rate.RelayStationID, *rate.RelayAccountExternalID)] = rate
		}
	}
	assertDerived := func(stationID uint, accountID int64, channelID uint, ratio float64, modelName string) RateSnapshot {
		t.Helper()
		rate, ok := rateByKey[automaticBindingKey(stationID, accountID)]
		if !ok || rate.ChannelID != channelID || rate.Ratio != ratio || rate.CompletionRatio != ratio || rate.ModelName != modelName {
			t.Fatalf("derived rate station=%d account=%d: %+v (exists=%t)", stationID, accountID, rate, ok)
		}
		return rate
	}
	newStationARate := assertDerived(stationA, 500, channelA, 1.25, "Matched A (#500)")
	if newStationARate.ID == oldWrongRate.ID {
		t.Fatalf("stale rate from the wrong channel was not replaced: old=%d new=%d", oldWrongRate.ID, newStationARate.ID)
	}
	stationBRate := assertDerived(stationB, 500, channelB, 0.75, "Station B account (#500)")
	if stationBRate.ID != keptStationBRate.ID {
		t.Fatalf("same external id at station B did not retain its independent rate: old=%d new=%d", keptStationBRate.ID, stationBRate.ID)
	}
	correctedExisting := assertDerived(stationA, 501, channelA, 1.5, "Stable A (#501)")
	if correctedExisting.ID != keptStationARate.ID {
		t.Fatalf("correct generated rate was replaced instead of retained: old=%d new=%d", keptStationARate.ID, correctedExisting.ID)
	}
	if _, exists := rateByKey[automaticBindingKey(stationA, 900)]; exists {
		t.Fatal("unmatched relay_account rate was not removed")
	}
	for _, rate := range storedRates {
		if rate.Source == RateSnapshotSourceRelayAccount && (rate.RelayStationID == nil || rate.RelayAccountExternalID == nil) {
			t.Fatalf("unscoped relay_account rate was not removed: %+v", rate)
		}
	}
	var preservedManual RateSnapshot
	if err := db.Where("id = ?", manualRate.ID).First(&preservedManual).Error; err != nil || preservedManual.Source != RateSnapshotSourceManual || preservedManual.Ratio != manualRate.Ratio {
		t.Fatalf("unrelated manual rate changed: %+v err=%v", preservedManual, err)
	}

	var balanceAfter []BalanceSnapshot
	if err := db.Order("id ASC").Find(&balanceAfter).Error; err != nil {
		t.Fatal(err)
	}
	if len(balanceAfter) != len(balanceBefore) {
		t.Fatalf("balance history count changed: before=%d after=%d", len(balanceBefore), len(balanceAfter))
	}
	for index := range balanceBefore {
		if balanceAfter[index] != balanceBefore[index] {
			t.Fatalf("balance history was modified or reassigned at %d: before=%+v after=%+v", index, balanceBefore[index], balanceAfter[index])
		}
	}
	var changesAfter []RateChangeLog
	if err := db.Order("id ASC").Find(&changesAfter).Error; err != nil {
		t.Fatal(err)
	}
	if len(changesAfter) < len(changesBefore) {
		t.Fatalf("rate history was deleted: before=%d after=%d", len(changesBefore), len(changesAfter))
	}
	for index, before := range changesBefore {
		after := changesAfter[index]
		if after.ID != before.ID || after.ChannelID != before.ChannelID || after.ModelName != before.ModelName || after.NewRatio != before.NewRatio || after.NewCompletionRatio != before.NewCompletionRatio || !after.ChangedAt.Equal(before.ChangedAt) || !sameOptionalFloat(after.OldRatio, before.OldRatio) || !sameOptionalFloat(after.OldCompletionRatio, before.OldCompletionRatio) {
			t.Fatalf("historical rate-change log was modified or reassigned at %d: before=%+v after=%+v", index, before, after)
		}
	}
	foundRealChange := false
	for _, change := range changesAfter[len(changesBefore):] {
		if change.ChannelID == channelA && change.ModelName == "Stable A (#501)" && change.OldRatio != nil && *change.OldRatio == 0.8 && change.NewRatio == 1.5 && change.OldCompletionRatio != nil && *change.OldCompletionRatio == 0.8 && change.NewCompletionRatio == 1.5 {
			foundRealChange = true
		}
	}
	if !foundRealChange {
		t.Fatal("expected a new history row for the actual derived multiplier change")
	}
}

func sameOptionalFloat(left, right *float64) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}
