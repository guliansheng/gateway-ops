package channelstats

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func assertStatisticsCapture(t *testing.T, got, want Snapshot) {
	t.Helper()
	equalTime := func(a, b *time.Time) bool { return (a == nil && b == nil) || (a != nil && b != nil && a.Equal(*b)) }
	if !got.Complete || got.UpdatedAt == nil || want.UpdatedAt == nil || !equalTime(got.UpdatedAt, want.UpdatedAt) || !equalTime(got.RangeStart, want.RangeStart) || !equalTime(got.RangeEnd, want.RangeEnd) || !equalTime(got.CollectionStartedAt, want.CollectionStartedAt) || !reflect.DeepEqual(got.Metrics, want.Metrics) || !reflect.DeepEqual(got.Summary, want.Summary) || got.ConfigurationKey != want.ConfigurationKey || got.DisplayConfigurationKey != want.DisplayConfigurationKey {
		t.Fatalf("display changed the captured projection: got=%+v want=%+v", got, want)
	}
}

func TestStatisticsHistoryRestartAfterDisplayAgePreservesCaptureUntilComplete(t *testing.T) {
	for _, rangeName := range []string{"today", "yesterday", "24h", "7d", "30d", "all"} {
		t.Run(rangeName, func(t *testing.T) {
			f := newStatisticsFixture()
			store := &memoryStatisticsStore{}
			first, old := seedStatistics(t, f, store, rangeName)
			first.StopStatisticsBackgroundWork()
			f.advance(73*time.Hour + 17*time.Minute)
			gate := make(chan struct{})
			f.mu.Lock()
			f.gate = gate
			f.collectErr = errors.New("isolated fixture failure")
			f.mu.Unlock()
			svc := f.service(store)
			defer svc.StopStatisticsBackgroundWork()
			started := time.Now()
			view := readStatistics(t, svc, rangeName)
			if time.Since(started) > time.Second || !view.Stale || !view.Refreshing {
				t.Fatalf("old persistent local restore was not fast/stale/refreshing: %+v", view)
			}
			assertStatisticsCapture(t, view, old)
			current, err := svc.prepareStatistics(context.Background(), rangeName)
			if err != nil {
				t.Fatal(err)
			}
			if view.ConfigurationKey == statisticsConfigurationKey(current.scope) || validStatisticsSnapshot(view, current, f.clock()) {
				t.Fatal("historical interval was treated as current complete coverage")
			}
			close(gate)
			awaitStatisticsIdle(t, svc)
			view = readStatistics(t, svc, rangeName)
			assertStatisticsCapture(t, view, old)
			if !view.Stale || view.Refreshing || view.CollectionIssue != "upstream_error" {
				t.Fatalf("failure removed history or lost failure status: %+v", view)
			}
			store.mu.Lock()
			saves := store.saves
			store.mu.Unlock()
			if saves != 1 {
				t.Fatalf("failed collection persisted a new projection: saves=%d", saves)
			}
			f.mu.Lock()
			f.collectErr, f.gate = nil, nil
			f.usage.TotalUserCharge = 27
			f.mu.Unlock()
			f.advance(16 * time.Second)
			readStatistics(t, svc, rangeName)
			awaitStatisticsIdle(t, svc)
			newView := readStatistics(t, svc, rangeName)
			if !newView.Complete || newView.Stale || !newView.UpdatedAt.After(*old.UpdatedAt) || newView.Summary.UserChargeAmount != 24 || newView.ConfigurationKey != statisticsConfigurationKey(current.scope) || newView.DisplayConfigurationKey != old.DisplayConfigurationKey {
				t.Fatalf("new complete capture did not replace history: %+v", newView)
			}
		})
	}
}

func TestStatisticsHistoryHourRolloverKeepsOriginalRangeInMemory(t *testing.T) {
	f := newStatisticsFixture()
	svc, old := seedStatistics(t, f, &memoryStatisticsStore{}, "24h")
	f.advance(2 * time.Hour)
	gate := make(chan struct{})
	f.mu.Lock()
	f.gate = gate
	f.mu.Unlock()
	view := readStatistics(t, svc, "24h")
	assertStatisticsCapture(t, view, old)
	if !view.Stale || !view.Refreshing {
		t.Fatalf("hour rollover history must be stale while refreshing: %+v", view)
	}
	close(gate)
	awaitStatisticsIdle(t, svc)
	newView := readStatistics(t, svc, "24h")
	if !newView.Complete || newView.Stale || !newView.RangeEnd.After(*old.RangeEnd) || !newView.RangeStart.After(*old.RangeStart) || newView.ConfigurationKey == old.ConfigurationKey || newView.DisplayConfigurationKey != old.DisplayConfigurationKey {
		t.Fatalf("next complete hour did not replace history: %+v", newView)
	}
}

func TestStatisticsHistoryLegacyScopeAndConfigurationIsolation(t *testing.T) {
	f := newStatisticsFixture()
	svc := f.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	ctx := context.Background()
	oldInputs, err := svc.prepareStatistics(ctx, "today")
	if err != nil {
		t.Fatal(err)
	}
	oldView, err := svc.collectStatistics(ctx, oldInputs)
	if err != nil {
		t.Fatal(err)
	}
	// Rows written before the stable identity column contain neither stable
	// metadata field, but their exact version-2 source/range scope is verifiable.
	oldView.DisplayConfigurationKey = ""
	body, err := json.Marshal(oldView)
	if err != nil {
		t.Fatal(err)
	}
	legacy := storage.ChannelStatisticsSnapshot{RangeKey: "today", ScopeHash: oldInputs.scope, SnapshotVersion: 1, SnapshotJSON: string(body), SnapshotAt: *oldView.UpdatedAt}
	f.advance(49 * time.Hour)
	current, err := svc.prepareStatistics(ctx, "today")
	if err != nil {
		t.Fatal(err)
	}
	view, valid := decodeStatisticsDisplaySnapshot(&legacy, current, f.clock())
	if !valid || view.DisplayConfigurationKey != current.configurationHash || !view.UpdatedAt.Equal(*oldView.UpdatedAt) || !view.RangeStart.Equal(*oldView.RangeStart) {
		t.Fatalf("old v2 row without stable metadata did not recover safely: %+v", view)
	}
	if _, valid := decodeStatisticsSnapshot(&legacy, current, f.clock()); valid {
		t.Fatal("strict current-interval decoder accepted history")
	}
	// A pre-alias version-3 relay source may only be accepted when the current
	// actual configuration explicitly supplied its recomputed legacy digest.
	legacyInputs := oldInputs
	legacyInputs.usage.ScopeHash = "old-version-3-source"
	legacyInputs.scope, err = statisticsScopeForInterval(legacyInputs, legacyInputs.since, legacyInputs.until, legacyInputs.usage.ScopeHash, 2)
	if err != nil {
		t.Fatal(err)
	}
	oldView.ConfigurationKey = statisticsConfigurationKey(legacyInputs.scope)
	body, _ = json.Marshal(oldView)
	legacy.ScopeHash, legacy.SnapshotJSON = legacyInputs.scope, string(body)
	current.usage.LegacyScopeHash = legacyInputs.usage.ScopeHash
	if _, valid := decodeStatisticsDisplaySnapshot(&legacy, current, f.clock()); !valid {
		t.Fatal("safe recomputed v3 scope did not restore legacy row")
	}
	current.usage.LegacyScopeHash = ""
	if _, valid := decodeStatisticsDisplaySnapshot(&legacy, current, f.clock()); valid {
		t.Fatal("alias/config boundary accepted a legacy source without compatibility identity")
	}

	for _, mutation := range []string{"source or credentials", "channel set", "multiplier", "channel name", "stable hash claim", "row scope", "wrong interval", "invalid amount"} {
		t.Run(mutation, func(t *testing.T) {
			inputs := current
			inputs.channels = append([]storage.Channel(nil), current.channels...)
			row := legacy
			inputs.usage.LegacyScopeHash = legacyInputs.usage.ScopeHash
			candidate := cloneStatistics(oldView)
			switch mutation {
			case "source or credentials":
				inputs.usage.ScopeHash, inputs.usage.LegacyScopeHash = "other-source", "other-legacy-source"
			case "channel set":
				inputs.channels[0].ID = 99
			case "multiplier":
				inputs.channels[0].RechargeMultiplier = 7
			case "channel name":
				inputs.channels[0].Name = "other"
			case "stable hash claim":
				row.ConfigurationHash = "not-current"
			case "row scope":
				row.ScopeHash = current.scope
			case "wrong interval":
				candidate.RangeStart = candidate.RangeEnd
			case "invalid amount":
				candidate.Summary.UserChargeAmount = -1
			}
			body, _ := json.Marshal(candidate)
			row.SnapshotJSON = string(body)
			if _, valid := decodeStatisticsDisplaySnapshot(&row, inputs, f.clock()); valid {
				t.Fatalf("history accepted changed %s", mutation)
			}
		})
	}
}

func TestStatisticsHistorySelectsNewestValidCandidateRatherThanNewestClaim(t *testing.T) {
	f := newStatisticsFixture()
	svc := f.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	ctx := context.Background()
	inputs, _ := svc.prepareStatistics(ctx, "24h")
	view, err := svc.collectStatistics(ctx, inputs)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(view)
	valid := storage.ChannelStatisticsSnapshot{RangeKey: "24h", ScopeHash: inputs.scope, ConfigurationHash: inputs.configurationHash, SnapshotVersion: 1, SnapshotJSON: string(body), SnapshotAt: *view.UpdatedAt}
	f.advance(48 * time.Hour)
	current, _ := svc.prepareStatistics(ctx, "24h")
	wrong := valid
	wrong.ScopeHash = "wrong"
	wrong.SnapshotAt = f.clock().Add(-time.Minute)
	rows := []storage.ChannelStatisticsSnapshot{wrong, valid}
	if got := newestValidStatisticsHistory(rows, current, f.clock()); got == nil || got.ScopeHash != valid.ScopeHash || !got.SnapshotAt.Equal(valid.SnapshotAt) {
		t.Fatalf("invalid newest candidate hid valid prior capture: %+v", got)
	}
}

func TestStatisticsWarmupPrewarmsEveryRangeWithoutRecentVisitors(t *testing.T) {
	f := newStatisticsFixture()
	svc := f.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	for tick := 0; tick < 6; tick++ {
		f.mu.Lock()
		before := f.calls
		f.mu.Unlock()
		if _, err := svc.WarmChannelStatistics(context.Background()); err != nil {
			t.Fatal(err)
		}
		awaitStatisticsIdle(t, svc)
		f.mu.Lock()
		after := f.calls
		f.mu.Unlock()
		if after-before > 2 {
			t.Fatalf("one warmup tick started %d scans", after-before)
		}
	}
	svc.snapshots.mu.Lock()
	defer svc.snapshots.mu.Unlock()
	seen := make(map[string]bool)
	for _, entry := range svc.snapshots.entries {
		if entry.view.Complete {
			seen[entry.view.Range] = true
		}
	}
	for _, key := range []string{"today", "yesterday", "24h", "7d", "30d", "all"} {
		if !seen[key] {
			t.Fatalf("range %s did not prewarm without a visitor: %v", key, seen)
		}
	}
}
