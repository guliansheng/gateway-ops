package channelstats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

// Only these tests opt in to cross-configuration display history. The existing
// memoryStatisticsStore continues to exercise strict source/configuration reads.
type displayStatisticsStore struct {
	*memoryStatisticsStore
	displayReads []displayStatisticsRead
}

type displayStatisticsRead struct {
	rangeName string
	now       time.Time
	limit     int
}

func (m *displayStatisticsStore) LoadDisplayHistory(ctx context.Context, rangeName string, now time.Time, limit int) ([]storage.ChannelStatisticsSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.displayReads = append(m.displayReads, displayStatisticsRead{rangeName, now, limit})
	rows := make([]storage.ChannelStatisticsSnapshot, 0)
	for _, row := range m.rows {
		if row.RangeKey == rangeName && !row.SnapshotAt.After(now) {
			rows = append(rows, row)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].SnapshotAt.Equal(rows[j].SnapshotAt) {
			return rows[i].ID > rows[j].ID
		}
		return rows[i].SnapshotAt.After(rows[j].SnapshotAt)
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func newDisplayStatisticsFixture() *statisticsFixture {
	f := newStatisticsFixture()
	f.channels = append(f.channels, storage.Channel{ID: 2, Name: "渠道 B", BalanceMode: storage.BalanceModeAuto, RechargeMultiplier: 1.5, MonitorEnabled: true})
	f.consumption[2], f.recharge[2] = 4, 7
	f.usage.Channels[2] = relay.ChannelUsageTotal{Cost: 40, UserCharge: 2, MatchedAccountCount: 1, Complete: true}
	return f
}

func assertPreviousStatisticsCapture(t *testing.T, got, want Snapshot, current statisticsInputs) {
	t.Helper()
	equalTime := func(a, b *time.Time) bool {
		return (a == nil && b == nil) || (a != nil && b != nil && a.Equal(*b))
	}
	if got.Complete || !got.DisplayComplete || !got.Stale || got.Range != want.Range || got.ConfigurationKey != want.ConfigurationKey || got.DisplayConfigurationKey != statisticsDisplayKey(current) || got.IntervalKind != want.IntervalKind || !equalTime(got.UpdatedAt, want.UpdatedAt) || !equalTime(got.CollectionStartedAt, want.CollectionStartedAt) || !equalTime(got.RangeStart, want.RangeStart) || !equalTime(got.RangeEnd, want.RangeEnd) || !reflect.DeepEqual(got.Metrics, want.Metrics) || !reflect.DeepEqual(got.Summary, want.Summary) {
		t.Fatalf("historical display changed the real capture or claimed current completeness: got=%+v want=%+v", got, want)
	}
	if validStatisticsSnapshot(got, current, *got.UpdatedAt) {
		t.Fatal("display-only history qualified as current complete coverage")
	}
}

func mutateDisplayStatisticsConfiguration(f *statisticsFixture, mutation string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	add := func() {
		f.channels = append(f.channels, storage.Channel{ID: 3, Name: "新增渠道", BalanceMode: storage.BalanceModeAuto, RechargeMultiplier: 2, MonitorEnabled: true})
		f.consumption[3], f.recharge[3] = 6, 9
		f.usage.Channels[3] = relay.ChannelUsageTotal{Cost: 60, UserCharge: 1, MatchedAccountCount: 1, Complete: true}
	}
	switch mutation {
	case "account scope":
		f.scope = "account-associations-after-sync"
	case "multiplier":
		f.channels[0].RechargeMultiplier = 9
	case "name":
		f.channels[0].Name = "同步后的名称"
	case "channel added":
		add()
	case "channel removed":
		f.channels = f.channels[1:]
		delete(f.usage.Channels, 1)
	case "combined":
		f.scope = "new-account-generation"
		f.channels[1].RechargeMultiplier, f.channels[1].Name = 7, "同步后保留的渠道"
		f.channels = f.channels[1:]
		delete(f.usage.Channels, 1)
		add()
	default:
		panic("unknown fixture configuration mutation")
	}
}

func TestStatisticsDisplayHistoryFortyDayRestartSurvivesMutableConfigurationUntilComplete(t *testing.T) {
	for _, rangeName := range []string{"today", "yesterday", "24h", "7d", "30d", "all"} {
		for _, mutation := range []string{"account scope", "multiplier", "name", "channel added", "channel removed", "combined"} {
			t.Run(rangeName+"/"+mutation, func(t *testing.T) {
				f := newDisplayStatisticsFixture()
				store := &displayStatisticsStore{memoryStatisticsStore: &memoryStatisticsStore{}}
				first, old := seedStatistics(t, f, store.memoryStatisticsStore, rangeName)
				first.StopStatisticsBackgroundWork()
				f.advance(40*24*time.Hour + 17*time.Minute)
				mutateDisplayStatisticsConfiguration(f, mutation)
				gate := make(chan struct{})
				f.mu.Lock()
				f.gate, f.collectErr = gate, errors.New("isolated history collection failure")
				f.mu.Unlock()
				restarted := f.service(store)
				t.Cleanup(restarted.StopStatisticsBackgroundWork)
				current, err := restarted.prepareStatistics(context.Background(), rangeName)
				if err != nil {
					t.Fatal(err)
				}
				if old.ConfigurationKey == statisticsConfigurationKey(current.scope) {
					t.Fatal("configuration mutation did not change collection identity")
				}
				view := readStatistics(t, restarted, rangeName)
				assertPreviousStatisticsCapture(t, view, old, current)
				if !view.Refreshing {
					t.Fatal("historical display did not queue a fresh complete collection")
				}
				store.mu.Lock()
				reads := append([]displayStatisticsRead(nil), store.displayReads...)
				store.mu.Unlock()
				if len(reads) != 1 || reads[0].rangeName != rangeName || reads[0].limit != 64 || !reads[0].now.Equal(f.clock()) {
					t.Fatalf("cold restart skipped bounded same-range display history: %+v", reads)
				}
				close(gate)
				awaitStatisticsIdle(t, restarted)
				view = readStatistics(t, restarted, rangeName)
				assertPreviousStatisticsCapture(t, view, old, current)
				if view.Refreshing || view.CollectionIssue != "upstream_error" {
					t.Fatalf("failed refresh lost history or retry state: %+v", view)
				}
				restarted.StopStatisticsBackgroundWork()

				// A second cold restart after the failure must recover the same
				// persistent capture, rather than a partial or newly stamped row.
				again := f.service(store)
				t.Cleanup(again.StopStatisticsBackgroundWork)
				assertPreviousStatisticsCapture(t, readStatistics(t, again, rangeName), old, current)
				awaitStatisticsIdle(t, again)
				f.mu.Lock()
				f.collectErr, f.gate = nil, nil
				for id, usage := range f.usage.Channels {
					usage.Complete = false
					f.usage.Channels[id] = usage
				}
				f.mu.Unlock()
				f.advance(16 * time.Second)
				readStatistics(t, again, rangeName)
				awaitStatisticsIdle(t, again)
				assertPreviousStatisticsCapture(t, readStatistics(t, again, rangeName), old, current)
				store.mu.Lock()
				saves := store.saves
				store.mu.Unlock()
				if saves != 1 {
					t.Fatalf("failed or partial collection replaced persistent history: saves=%d", saves)
				}

				f.mu.Lock()
				for id, usage := range f.usage.Channels {
					usage.Complete = true
					f.usage.Channels[id] = usage
				}
				f.usage.TotalUserCharge = 57
				f.mu.Unlock()
				f.advance(16 * time.Second)
				readStatistics(t, again, rangeName)
				awaitStatisticsIdle(t, again)
				fresh := readStatistics(t, again, rangeName)
				current, err = again.prepareStatistics(context.Background(), rangeName)
				if err != nil {
					t.Fatal(err)
				}
				if !fresh.Complete || !fresh.DisplayComplete || fresh.Stale || fresh.Refreshing || fresh.CollectionIssue != "" || fresh.UpdatedAt == nil || !fresh.UpdatedAt.After(*old.UpdatedAt) || fresh.Summary.UserChargeAmount != 54 || fresh.ConfigurationKey != statisticsConfigurationKey(current.scope) || len(fresh.Metrics) != len(current.channels) || !fresh.RangeEnd.Equal(current.until) {
					t.Fatalf("new complete capture did not replace historical display: %+v", fresh)
				}
				for index, channel := range current.channels {
					if fresh.Metrics[index].ChannelID != channel.ID {
						t.Fatalf("complete replacement retained old channel membership: %+v", fresh.Metrics)
					}
				}
				store.mu.Lock()
				saves = store.saves
				store.mu.Unlock()
				if saves != 2 {
					t.Fatalf("only the new complete capture should persist: saves=%d", saves)
				}
			})
		}
	}
}

func displayStatisticsRow(t *testing.T, view Snapshot, inputs statisticsInputs) storage.ChannelStatisticsSnapshot {
	t.Helper()
	body, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	return storage.ChannelStatisticsSnapshot{RangeKey: inputs.rangeName, ScopeHash: inputs.scope, ConfigurationHash: inputs.configurationHash, SnapshotVersion: 1, SnapshotJSON: string(body), SnapshotAt: *view.UpdatedAt}
}

func TestStatisticsPreviousCaptureRejectsCorruptAmountsIdentityIntervalAndIncompleteRows(t *testing.T) {
	for _, rangeName := range []string{"today", "yesterday", "24h", "7d", "30d", "all"} {
		t.Run(rangeName, func(t *testing.T) {
			f := newDisplayStatisticsFixture()
			svc := f.service(nil)
			t.Cleanup(svc.StopStatisticsBackgroundWork)
			capturedInputs, err := svc.prepareStatistics(context.Background(), rangeName)
			if err != nil {
				t.Fatal(err)
			}
			captured, err := svc.collectStatistics(context.Background(), capturedInputs)
			if err != nil {
				t.Fatal(err)
			}
			baseline := displayStatisticsRow(t, captured, capturedInputs)
			f.advance(40 * 24 * time.Hour)
			mutateDisplayStatisticsConfiguration(f, "combined")
			current, err := svc.prepareStatistics(context.Background(), rangeName)
			if err != nil {
				t.Fatal(err)
			}
			if restored, valid := decodeStatisticsPreviousCapture(&baseline, current, f.clock()); !valid {
				t.Fatal("valid previous capture did not restore across mutable configuration")
			} else {
				assertPreviousStatisticsCapture(t, restored, captured, current)
			}
			if _, valid := decodeStatisticsPreviousCapture(nil, current, f.clock()); valid {
				t.Fatal("nil row became display history")
			}
			for _, name := range []string{
				"version", "row range", "scope nonhex", "scope length", "configuration row mismatch", "row time zero", "row time future", "row time mismatch", "missing key", "wrong old key", "view range",
				"missing updated", "zero updated", "future updated", "missing end", "zero end", "missing collection start", "collection after completion", "cutoff after collection start", "interval kind", "invalid original bounds",
				"partial", "display only", "stale", "refreshing", "collection issue", "channel incomplete", "summary incomplete", "breakdown incomplete", "zero channel ID", "duplicate channel IDs", "negative matched", "matched sum",
				"negative consumption", "negative recharge", "negative user charge", "negative summary", "summary sum", "nil unlinked", "negative unlinked", "amount overflow", "empty JSON", "malformed JSON", "oversized JSON",
			} {
				t.Run(name, func(t *testing.T) {
					view := cloneStatistics(captured)
					row := baseline
					switch name {
					case "version":
						row.SnapshotVersion = 2
					case "row range":
						row.RangeKey = "another-range"
					case "scope nonhex":
						row.ScopeHash = strings.Repeat("z", 64)
					case "scope length":
						row.ScopeHash = strings.Repeat("a", 62)
					case "configuration row mismatch":
						row.ConfigurationHash = strings.Repeat("e", 64)
					case "row time zero":
						row.SnapshotAt = time.Time{}
					case "row time future":
						row.SnapshotAt = f.clock().Add(time.Second)
					case "row time mismatch":
						row.SnapshotAt = row.SnapshotAt.Add(time.Second)
					case "missing key":
						view.ConfigurationKey = ""
					case "wrong old key":
						view.ConfigurationKey = statisticsConfigurationKey(current.scope)
					case "view range":
						view.Range = "another-range"
					case "missing updated":
						view.UpdatedAt = nil
					case "zero updated":
						*view.UpdatedAt = time.Time{}
					case "future updated":
						*view.UpdatedAt = f.clock().Add(time.Second)
					case "missing end":
						view.RangeEnd = nil
					case "zero end":
						*view.RangeEnd = time.Time{}
					case "missing collection start":
						view.CollectionStartedAt = nil
					case "collection after completion":
						*view.CollectionStartedAt = view.UpdatedAt.Add(time.Second)
					case "cutoff after collection start":
						*view.CollectionStartedAt = view.RangeEnd.Add(-time.Second)
					case "interval kind":
						view.IntervalKind = "unknown"
					case "invalid original bounds":
						if view.RangeStart == nil {
							view.RangeStart = view.RangeEnd
						} else {
							*view.RangeStart = view.RangeStart.Add(-24 * time.Hour)
						}
					case "partial":
						view.Complete = false
					case "display only":
						view.Complete, view.DisplayComplete = false, true
					case "stale":
						view.Stale = true
					case "refreshing":
						view.Refreshing = true
					case "collection issue":
						view.CollectionIssue = "upstream_error"
					case "channel incomplete":
						view.Metrics[0].UserChargeComplete = false
					case "summary incomplete":
						view.Summary.UserChargeComplete = false
					case "breakdown incomplete":
						view.Summary.UserChargeBreakdown.ChannelComplete = false
					case "zero channel ID":
						view.Metrics[0].ChannelID = 0
					case "duplicate channel IDs":
						view.Metrics[1].ChannelID = view.Metrics[0].ChannelID
					case "negative matched":
						view.Metrics[0].MatchedAccountCount = -1
					case "matched sum":
						view.Summary.MatchedAccountCount++
					case "negative consumption":
						view.Metrics[0].ConsumptionAmount = -1
					case "negative recharge":
						view.Metrics[0].CumulativeRechargeAmount = -1
					case "negative user charge":
						view.Metrics[0].UserChargeAmount = -1
					case "negative summary":
						view.Summary.ExcludedUserChargeAmount = -1
					case "summary sum":
						view.Summary.UserChargeAmount++
					case "nil unlinked":
						view.Summary.UserChargeBreakdown.UnlinkedAmount = nil
					case "negative unlinked":
						*view.Summary.UserChargeBreakdown.UnlinkedAmount = -1
					case "amount overflow":
						view.Metrics[0].ConsumptionAmount, view.Metrics[1].ConsumptionAmount = math.MaxFloat64, math.MaxFloat64
						view.Summary.ConsumptionAmount = math.MaxFloat64
					}
					body, err := json.Marshal(view)
					if err != nil {
						t.Fatal(err)
					}
					row.SnapshotJSON = string(body)
					switch name {
					case "empty JSON":
						row.SnapshotJSON = ""
					case "malformed JSON":
						row.SnapshotJSON = "{"
					case "oversized JSON":
						row.SnapshotJSON += strings.Repeat(" ", storage.MaxChannelStatisticsSnapshotBytes-len(row.SnapshotJSON)+1)
					}
					if _, valid := decodeStatisticsPreviousCapture(&row, current, f.clock()); valid {
						t.Fatalf("%s was accepted as historical real data", name)
					}
				})
			}
		})
	}
}

func TestStatisticsPreviousCaptureOriginalBoundsSurviveChangedProcessTimezone(t *testing.T) {
	for _, rangeName := range []string{"today", "yesterday", "24h", "7d", "30d", "all"} {
		t.Run(rangeName, func(t *testing.T) {
			f := newDisplayStatisticsFixture()
			svc := f.service(nil)
			t.Cleanup(svc.StopStatisticsBackgroundWork)
			inputs, err := svc.prepareStatistics(context.Background(), rangeName)
			if err != nil {
				t.Fatal(err)
			}
			captured, err := svc.collectStatistics(context.Background(), inputs)
			if err != nil {
				t.Fatal(err)
			}
			row := displayStatisticsRow(t, captured, inputs)
			f.mu.Lock()
			f.now = f.now.Add(40 * 24 * time.Hour).In(time.FixedZone("other-process-zone", -7*3600))
			f.scope = "after-timezone-and-account-change"
			f.mu.Unlock()
			current, err := svc.prepareStatistics(context.Background(), rangeName)
			if err != nil {
				t.Fatal(err)
			}
			view, valid := decodeStatisticsPreviousCapture(&row, current, f.clock())
			if !valid {
				t.Fatal("new process timezone rejected the original captured calendar boundaries")
			}
			assertPreviousStatisticsCapture(t, view, captured, current)
		})
	}
}

func TestStatisticsPreviousCaptureAcceptsOneMiBButRejectsLargerEncodedProjection(t *testing.T) {
	f := newDisplayStatisticsFixture()
	svc := f.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	inputs, err := svc.prepareStatistics(context.Background(), "today")
	if err != nil {
		t.Fatal(err)
	}
	captured, err := svc.collectStatistics(context.Background(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	baseline := displayStatisticsRow(t, captured, inputs)
	for _, size := range []int{storage.MaxChannelStatisticsSnapshotBytes, storage.MaxChannelStatisticsSnapshotBytes + 1} {
		t.Run(fmt.Sprintf("bytes=%d", size), func(t *testing.T) {
			row := baseline
			row.SnapshotJSON += strings.Repeat(" ", size-len(row.SnapshotJSON))
			view, valid := decodeStatisticsPreviousCapture(&row, inputs, f.clock())
			if size == storage.MaxChannelStatisticsSnapshotBytes {
				if !valid {
					t.Fatal("exact 1 MiB complete projection was rejected")
				}
				assertPreviousStatisticsCapture(t, view, captured, inputs)
			} else if valid {
				t.Fatal("over-budget projection became display history")
			}
		})
	}
}

type unavailableStatisticsChannels struct{ err error }

func (s unavailableStatisticsChannels) List() ([]storage.Channel, error) {
	return nil, s.err
}

func (s unavailableStatisticsChannels) ListForStatistics(context.Context) ([]storage.Channel, error) {
	return nil, s.err
}

func TestStatisticsDisplayHistoryPreparationFailureRestoresWithoutCurrentScopeOrCollection(t *testing.T) {
	for _, rangeName := range []string{"today", "yesterday", "24h", "7d", "30d", "all"} {
		for _, source := range []string{"cold database", "validated memory"} {
			t.Run(rangeName+"/"+source, func(t *testing.T) {
				f := newDisplayStatisticsFixture()
				store := &displayStatisticsStore{memoryStatisticsStore: &memoryStatisticsStore{}}
				first, captured := seedStatistics(t, f, store.memoryStatisticsStore, rangeName)
				first.StopStatisticsBackgroundWork()
				f.advance(40 * 24 * time.Hour)
				mutateDisplayStatisticsConfiguration(f, "combined")
				restarted := f.service(store)
				defer restarted.StopStatisticsBackgroundWork()
				if source == "validated memory" {
					f.mu.Lock()
					f.collectErr = errors.New("isolated memory refresh failure")
					f.mu.Unlock()
					readStatistics(t, restarted, rangeName)
					awaitStatisticsIdle(t, restarted)
				}
				prepareErr := errors.New("isolated local channel preparation failure")
				restarted.channels = unavailableStatisticsChannels{prepareErr}
				store.mu.Lock()
				beforeReads, beforeSaves, beforeLoads := len(store.displayReads), store.saves, store.loads
				store.mu.Unlock()
				f.mu.Lock()
				beforeCalls := f.calls
				f.mu.Unlock()
				view, err := restarted.Snapshot(context.Background(), rangeName)
				if err != nil {
					t.Fatalf("local preparation error hid validated historical amounts: %v", err)
				}
				current, err := restarted.prepareStatistics(context.Background(), rangeName)
				if !errors.Is(err, prepareErr) {
					t.Fatalf("fixture did not fail current preparation: %v", err)
				}
				assertPreviousStatisticsCapture(t, view, captured, current)
				if view.Refreshing {
					t.Fatal("preparation failure queued an unscoped collection")
				}
				f.mu.Lock()
				afterCalls := f.calls
				f.mu.Unlock()
				store.mu.Lock()
				afterReads, afterSaves, afterLoads := len(store.displayReads), store.saves, store.loads
				store.mu.Unlock()
				wantReads := beforeReads
				if source == "cold database" {
					wantReads++
				}
				if afterCalls != beforeCalls || afterSaves != beforeSaves || afterLoads != beforeLoads || afterReads != wantReads {
					t.Fatalf("preparation fallback used strict scope, collected, persisted, or reread memory: calls=%d->%d saves=%d->%d strictLoads=%d->%d displayReads=%d->%d", beforeCalls, afterCalls, beforeSaves, afterSaves, beforeLoads, afterLoads, beforeReads, afterReads)
				}
			})
		}
	}
}

func TestStatisticsDisplayHistoryPreparationFailureWithoutCaptureKeepsOriginalError(t *testing.T) {
	f := newDisplayStatisticsFixture()
	store := &displayStatisticsStore{memoryStatisticsStore: &memoryStatisticsStore{}}
	svc := f.service(store)
	defer svc.StopStatisticsBackgroundWork()
	prepareErr := errors.New("isolated empty local configuration failure")
	svc.channels = unavailableStatisticsChannels{prepareErr}
	view, err := svc.Snapshot(context.Background(), "30d")
	if !errors.Is(err, prepareErr) || view.Complete || view.DisplayComplete || view.UpdatedAt != nil {
		t.Fatalf("empty preparation fallback hid its real error or invented data: %+v %v", view, err)
	}
}

func TestStatisticsDisplayHistoryNewerGenerationWinsOverStrictRestoredCandidate(t *testing.T) {
	f := newDisplayStatisticsFixture()
	store := &displayStatisticsStore{memoryStatisticsStore: &memoryStatisticsStore{}}
	svc := f.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	inputs, err := svc.prepareStatistics(context.Background(), "today")
	if err != nil {
		t.Fatal(err)
	}
	older, err := svc.collectStatistics(context.Background(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(context.Background(), displayStatisticsRow(t, older, inputs)); err != nil {
		t.Fatal(err)
	}
	f.advance(time.Minute)
	f.mu.Lock()
	f.scope, f.usage.TotalUserCharge = "newer-generation", 35
	f.mu.Unlock()
	newInputs, err := svc.prepareStatistics(context.Background(), "today")
	if err != nil {
		t.Fatal(err)
	}
	newer, err := svc.collectStatistics(context.Background(), newInputs)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(context.Background(), displayStatisticsRow(t, newer, newInputs)); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.scope = "source-a"
	f.gate = make(chan struct{})
	f.mu.Unlock()
	restarted := f.service(store)
	defer restarted.StopStatisticsBackgroundWork()
	current, err := restarted.prepareStatistics(context.Background(), "today")
	if err != nil {
		t.Fatal(err)
	}
	if current.scope != inputs.scope {
		t.Fatal("fixture did not restore the older exact-scope candidate")
	}
	view := readStatistics(t, restarted, "today")
	assertPreviousStatisticsCapture(t, view, newer, current)
	if view.Summary.UserChargeAmount == older.Summary.UserChargeAmount || !view.Refreshing {
		t.Fatalf("older exact-scope row hid the latest complete local capture: %+v", view)
	}
}

func TestStatisticsDisplayHistorySkipsInvalidNewestAndOtherRange(t *testing.T) {
	f := newDisplayStatisticsFixture()
	store := &displayStatisticsStore{memoryStatisticsStore: &memoryStatisticsStore{}}
	svc := f.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	var newest Snapshot
	for _, rangeName := range []string{"7d", "7d", "today"} {
		f.advance(time.Hour)
		f.mu.Lock()
		f.scope += "-next"
		f.mu.Unlock()
		inputs, err := svc.prepareStatistics(context.Background(), rangeName)
		if err != nil {
			t.Fatal(err)
		}
		view, err := svc.collectStatistics(context.Background(), inputs)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(context.Background(), displayStatisticsRow(t, view, inputs)); err != nil {
			t.Fatal(err)
		}
		if rangeName == "7d" {
			newest = view
		}
	}
	f.advance(time.Hour)
	bad := cloneStatistics(newest)
	bad.Summary.UserChargeAmount++
	inputs, err := svc.prepareStatistics(context.Background(), "7d")
	if err != nil {
		t.Fatal(err)
	}
	invalid := displayStatisticsRow(t, bad, inputs)
	invalid.ScopeHash = strings.Repeat("f", 64)
	bad.ConfigurationKey = statisticsConfigurationKey(invalid.ScopeHash)
	bad.DisplayConfigurationKey = invalid.ConfigurationHash
	invalid.SnapshotAt = f.clock()
	*bad.CollectionStartedAt, *bad.UpdatedAt = invalid.SnapshotAt, invalid.SnapshotAt
	body, err := json.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	invalid.SnapshotJSON = string(body)
	if err := store.Save(context.Background(), invalid); err != nil {
		t.Fatal(err)
	}
	f.advance(40 * 24 * time.Hour)
	mutateDisplayStatisticsConfiguration(f, "combined")
	f.mu.Lock()
	f.collectErr = errors.New("isolated newest-history fixture failure")
	f.mu.Unlock()
	restarted := f.service(store)
	defer restarted.StopStatisticsBackgroundWork()
	current, err := restarted.prepareStatistics(context.Background(), "7d")
	if err != nil {
		t.Fatal(err)
	}
	assertPreviousStatisticsCapture(t, readStatistics(t, restarted, "7d"), newest, current)
	awaitStatisticsIdle(t, restarted)
	unknown := readStatistics(t, restarted, "30d")
	if unknown.Complete || unknown.DisplayComplete || unknown.UpdatedAt != nil || len(unknown.Metrics) != 0 {
		t.Fatalf("another range's history escaped into an empty selected range: %+v", unknown)
	}
}
