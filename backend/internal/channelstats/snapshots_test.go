package channelstats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

type statisticsFixture struct {
	mu                              sync.Mutex
	now                             time.Time
	channels                        []storage.Channel
	scope                           string
	consumption                     map[uint]float64
	recharge                        map[uint]float64
	usage                           relay.ChannelStatisticsUsage
	collectErr                      error
	gate                            <-chan struct{}
	calls, legacyCalls              int
	intervals                       [][2]time.Time
	consumptionUntil, rechargeUntil time.Time
}

func newStatisticsFixture() *statisticsFixture {
	return &statisticsFixture{
		now: time.Date(2026, 12, 2, 12, 0, 0, 123000000, time.FixedZone("UTC+8", 8*3600)), scope: "source-a",
		channels:    []storage.Channel{{ID: 1, Name: "渠道 A", BalanceMode: storage.BalanceModeAuto, RechargeMultiplier: 0.5, MonitorEnabled: true}},
		consumption: map[uint]float64{1: 10}, recharge: map[uint]float64{1: 30},
		usage: relay.ChannelStatisticsUsage{Channels: map[uint]relay.ChannelUsageTotal{1: {Cost: 999, UserCharge: 12, MatchedAccountCount: 2, Complete: true}}, TotalUserCharge: 20, ExcludedUserCharge: 3},
	}
}
func (f *statisticsFixture) clock() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.now }
func (f *statisticsFixture) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}
func (f *statisticsFixture) List() ([]storage.Channel, error) {
	return f.ListForStatistics(context.Background())
}
func (f *statisticsFixture) ListForStatistics(context.Context) ([]storage.Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]storage.Channel(nil), f.channels...), nil
}
func (f *statisticsFixture) ChannelConsumptionTotals(time.Time) (map[uint]float64, error) {
	f.mu.Lock()
	f.legacyCalls++
	f.mu.Unlock()
	return nil, errors.New("legacy consumption must not be used")
}
func (f *statisticsFixture) ChannelRechargeTotals() (map[uint]float64, error) {
	f.mu.Lock()
	f.legacyCalls++
	f.mu.Unlock()
	return nil, errors.New("legacy recharge must not be used")
}
func (f *statisticsFixture) ChannelUsageTotals(context.Context, []storage.Channel, string, time.Time) (map[uint]relay.ChannelUsageTotal, error) {
	f.mu.Lock()
	f.legacyCalls++
	f.mu.Unlock()
	return nil, errors.New("legacy usage must not be used")
}
func (f *statisticsFixture) MonitoredChannelUsageTotals(context.Context, []storage.Channel, string, time.Time) (map[uint]relay.ChannelUsageTotal, error) {
	f.mu.Lock()
	f.legacyCalls++
	f.mu.Unlock()
	return nil, errors.New("notification source must not be used")
}
func (f *statisticsFixture) ChannelConsumptionTotalsAt(_ context.Context, since, until time.Time) (map[uint]float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.consumptionUntil = until
	return cloneStatisticsAmounts(f.consumption), nil
}
func (f *statisticsFixture) ChannelRechargeTotalsAt(_ context.Context, until time.Time) (map[uint]float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rechargeUntil = until
	return cloneStatisticsAmounts(f.recharge), nil
}
func cloneStatisticsAmounts(src map[uint]float64) map[uint]float64 {
	dst := make(map[uint]float64, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
func (f *statisticsFixture) PrepareChannelStatistics(context.Context, []storage.Channel) (relay.ChannelStatisticsInputs, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return relay.ChannelStatisticsInputs{ScopeHash: f.scope}, nil
}
func (f *statisticsFixture) CollectChannelStatistics(ctx context.Context, _ relay.ChannelStatisticsInputs, since, until time.Time) (relay.ChannelStatisticsUsage, error) {
	f.mu.Lock()
	f.calls++
	f.intervals = append(f.intervals, [2]time.Time{since, until})
	gate, err := f.gate, f.collectErr
	value := f.usage
	value.Channels = make(map[uint]relay.ChannelUsageTotal, len(f.usage.Channels))
	for k, v := range f.usage.Channels {
		value.Channels[k] = v
	}
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return relay.ChannelStatisticsUsage{}, ctx.Err()
		}
	}
	return value, err
}
func (f *statisticsFixture) service(store SnapshotStore) *Service {
	svc := New(f, f, f, f, nil, nil)
	svc.now = f.clock
	svc.EnableSnapshots(store)
	return svc
}

type memoryStatisticsStore struct {
	mu                   sync.Mutex
	rows                 map[string]storage.ChannelStatisticsSnapshot
	loads, saves, prunes int
	gate                 <-chan struct{}
	started              chan struct{}
}

func (m *memoryStatisticsStore) Load(ctx context.Context, rangeName, scope string, now time.Time) (*storage.ChannelStatisticsSnapshot, error) {
	m.mu.Lock()
	m.loads++
	gate, started := m.gate, m.started
	m.started = nil
	row, found := m.rows[rangeName+":"+scope]
	m.mu.Unlock()
	if started != nil {
		close(started)
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if !found {
		return nil, nil
	}
	return &row, nil
}
func (m *memoryStatisticsStore) LoadHistory(ctx context.Context, rangeName, configurationHash string, now time.Time, limit int) ([]storage.ChannelStatisticsSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := make([]storage.ChannelStatisticsSnapshot, 0)
	for _, row := range m.rows {
		if row.RangeKey == rangeName && (row.ConfigurationHash == "" || row.ConfigurationHash == configurationHash) && !row.SnapshotAt.After(now) {
			rows = append(rows, row)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].SnapshotAt.After(rows[j].SnapshotAt) })
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}
func (m *memoryStatisticsStore) Save(_ context.Context, row storage.ChannelStatisticsSnapshot) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rows == nil {
		m.rows = make(map[string]storage.ChannelStatisticsSnapshot)
	}
	key := row.RangeKey + ":" + row.ScopeHash
	if prev, ok := m.rows[key]; !ok || prev.SnapshotAt.Before(row.SnapshotAt) {
		m.rows[key] = row
	}
	m.saves++
	return nil
}
func (m *memoryStatisticsStore) Prune(context.Context, time.Time) error {
	m.mu.Lock()
	m.prunes++
	m.mu.Unlock()
	return nil
}

func awaitStatistics(t *testing.T, svc *Service, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("statistics background work did not reach expected state")
}
func awaitStatisticsIdle(t *testing.T, svc *Service) {
	t.Helper()
	awaitStatistics(t, svc, func() bool {
		svc.snapshots.mu.Lock()
		defer svc.snapshots.mu.Unlock()
		return len(svc.snapshots.running) == 0
	})
}
func readStatistics(t *testing.T, svc *Service, rangeName string) Snapshot {
	t.Helper()
	v, err := svc.Snapshot(context.Background(), rangeName)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
func seedStatistics(t *testing.T, f *statisticsFixture, store *memoryStatisticsStore, rangeName string) (*Service, Snapshot) {
	t.Helper()
	svc := f.service(store)
	t.Cleanup(svc.StopStatisticsBackgroundWork)
	readStatistics(t, svc, rangeName)
	awaitStatisticsIdle(t, svc)
	v := readStatistics(t, svc, rangeName)
	if !v.Complete {
		t.Fatalf("seed=%+v", v)
	}
	return svc, v
}

func TestStatisticsSnapshotColdSingleflightFixedCutoffAndClone(t *testing.T) {
	f := newStatisticsFixture()
	gate := make(chan struct{})
	f.gate = gate
	store := &memoryStatisticsStore{}
	svc := f.service(store)
	defer svc.StopStatisticsBackgroundWork()
	started := time.Now()
	v := readStatistics(t, svc, "today")
	if time.Since(started) > time.Second || v.Complete || !v.Refreshing || len(v.Metrics) != 0 || v.UpdatedAt != nil {
		t.Fatalf("cold=%+v", v)
	}
	awaitStatistics(t, svc, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.calls == 1 })
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = svc.Snapshot(context.Background(), "today") }()
	}
	wg.Wait()
	f.mu.Lock()
	calls := f.calls
	f.mu.Unlock()
	if calls != 1 {
		t.Fatalf("concurrent collects=%d", calls)
	}
	// The range cutoff and collection start must not masquerade as the later
	// completion time when an upstream request takes several seconds.
	f.advance(9 * time.Second)
	close(gate)
	awaitStatisticsIdle(t, svc)
	v = readStatistics(t, svc, "today")
	if !v.Complete || v.Stale || v.Refreshing || v.Summary.ConsumptionAmount != 5 || v.Summary.CumulativeRechargeAmount != 30 || v.Summary.UserChargeAmount != 17 || v.Summary.UserChargeBreakdown.ChannelAmount != 12 || *v.Summary.UserChargeBreakdown.UnlinkedAmount != 5 {
		t.Fatalf("complete=%+v", v)
	}
	f.mu.Lock()
	interval := f.intervals[0]
	consumptionEnd, rechargeEnd, legacy := f.consumptionUntil, f.rechargeUntil, f.legacyCalls
	f.mu.Unlock()
	if v.RangeEnd == nil || v.CollectionStartedAt == nil || v.IntervalKind != "calendar" || !interval[1].Equal(*v.RangeEnd) || !interval[1].Equal(consumptionEnd) || !interval[1].Equal(rechargeEnd) || !interval[0].Equal(*v.RangeStart) || !v.CollectionStartedAt.Equal(interval[1]) || v.UpdatedAt.Sub(*v.CollectionStartedAt) != 9*time.Second || legacy != 0 {
		t.Fatalf("inconsistent interval %v %v %v started=%v completed=%v legacy=%d", interval, consumptionEnd, rechargeEnd, v.CollectionStartedAt, v.UpdatedAt, legacy)
	}
	v.Metrics[0].UserChargeAmount = 999
	*v.Summary.UserChargeBreakdown.UnlinkedAmount = 999
	*v.UpdatedAt = time.Time{}
	*v.RangeStart = time.Time{}
	*v.RangeEnd = time.Time{}
	*v.CollectionStartedAt = time.Time{}
	next := readStatistics(t, svc, "today")
	if next.Metrics[0].UserChargeAmount != 12 || *next.Summary.UserChargeBreakdown.UnlinkedAmount != 5 || next.UpdatedAt.IsZero() || next.RangeStart.IsZero() || next.RangeEnd.IsZero() || next.CollectionStartedAt.IsZero() {
		t.Fatal("caller mutated cached snapshot")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.saves != 1 || len(store.rows) != 1 || store.prunes != 1 {
		t.Fatalf("persistence calls=%d/%d rows=%d", store.saves, store.prunes, len(store.rows))
	}
	for _, row := range store.rows {
		if strings.Contains(row.SnapshotJSON, "source-a") || strings.Contains(row.SnapshotJSON, "api_key") {
			t.Fatal("private inputs persisted")
		}
	}
}

func TestStatisticsSnapshotRefreshFailurePreservesAmountsTimeAndFreshDeadline(t *testing.T) {
	f := newStatisticsFixture()
	svc, old := seedStatistics(t, f, &memoryStatisticsStore{}, "today")
	f.advance(46 * time.Second)
	f.mu.Lock()
	f.collectErr = errors.New("fixture upstream unavailable")
	f.mu.Unlock()
	v := readStatistics(t, svc, "today")
	if !v.Complete || v.Stale || !v.UpdatedAt.Equal(*old.UpdatedAt) {
		t.Fatalf("ahead=%+v", v)
	}
	awaitStatisticsIdle(t, svc)
	v = readStatistics(t, svc, "today")
	if v.Stale || v.Refreshing || !v.UpdatedAt.Equal(*old.UpdatedAt) {
		t.Fatalf("failed ahead changed freshness=%+v", v)
	}
	f.advance(16 * time.Second)
	readStatistics(t, svc, "today")
	awaitStatisticsIdle(t, svc)
	v = readStatistics(t, svc, "today")
	if !v.Complete || !v.Stale || v.Refreshing || v.CollectionIssue != "upstream_error" || !v.UpdatedAt.Equal(*old.UpdatedAt) || v.Summary.UserChargeAmount != old.Summary.UserChargeAmount {
		t.Fatalf("failed stale=%+v", v)
	}
	f.mu.Lock()
	f.collectErr = nil
	f.usage.TotalUserCharge = 25
	f.mu.Unlock()
	f.advance(16 * time.Second)
	readStatistics(t, svc, "today")
	awaitStatisticsIdle(t, svc)
	v = readStatistics(t, svc, "today")
	if !v.Complete || v.Stale || !v.UpdatedAt.After(*old.UpdatedAt) || v.Summary.UserChargeAmount != 22 || v.CollectionIssue != "" {
		t.Fatalf("recovered=%+v", v)
	}
}

func TestStatisticsSnapshotRestartRestoresOriginalTimeAndOnlyCompletedView(t *testing.T) {
	f := newStatisticsFixture()
	store := &memoryStatisticsStore{}
	first, old := seedStatistics(t, f, store, "today")
	first.StopStatisticsBackgroundWork()
	f.advance(2 * time.Minute)
	gate := make(chan struct{})
	f.mu.Lock()
	f.gate = gate
	f.mu.Unlock()
	restarted := f.service(store)
	defer restarted.StopStatisticsBackgroundWork()
	v := readStatistics(t, restarted, "today")
	if !v.Complete || !v.Stale || !v.Refreshing || !v.UpdatedAt.Equal(*old.UpdatedAt) || v.Summary.UserChargeAmount != old.Summary.UserChargeAmount {
		t.Fatalf("restored=%+v old=%+v", v, old)
	}
	if *v.Summary.UserChargeBreakdown.UnlinkedAmount != *old.Summary.UserChargeBreakdown.UnlinkedAmount {
		t.Fatal("restored breakdown changed")
	}
	close(gate)
	awaitStatisticsIdle(t, restarted)
	v = readStatistics(t, restarted, "today")
	if !v.Complete || v.Stale || !v.UpdatedAt.After(*old.UpdatedAt) {
		t.Fatalf("new complete=%+v", v)
	}
}

func TestStatisticsSnapshotConfigurationRangeAndCalendarIsolation(t *testing.T) {
	f := newStatisticsFixture()
	svc, old := seedStatistics(t, f, &memoryStatisticsStore{}, "today")
	gate := make(chan struct{})
	f.mu.Lock()
	f.gate = gate
	f.scope = "source-b"
	f.now = f.now.Add(time.Second)
	f.mu.Unlock()
	changed := readStatistics(t, svc, "today")
	if !changed.DisplayComplete || !changed.Stale || changed.ConfigurationKey != old.ConfigurationKey || changed.UpdatedAt == nil || !changed.UpdatedAt.Equal(*old.UpdatedAt) || changed.Summary.UserChargeAmount != old.Summary.UserChargeAmount {
		t.Fatalf("configuration change erased or relabelled the prior capture=%+v", changed)
	}
	currentInputs, err := svc.prepareStatistics(context.Background(), "today")
	if err != nil || validStatisticsSnapshot(changed, currentInputs, f.clock()) {
		t.Fatalf("retained history became current collection coverage: %v", err)
	}
	other := readStatistics(t, svc, "7d")
	if other.Complete || other.Range != "7d" || other.ConfigurationKey == changed.ConfigurationKey {
		t.Fatalf("range isolation=%+v", other)
	}
	close(gate)
	awaitStatisticsIdle(t, svc)
	previous := readStatistics(t, svc, "today")
	// Finish the configuration-generation check before exercising a separate
	// day rollover. A running old generation deliberately owns this range's
	// single worker until it exits.
	awaitStatisticsIdle(t, svc)
	previous = readStatistics(t, svc, "today")
	f.mu.Lock()
	f.now = f.now.AddDate(0, 0, 1)
	newGate := make(chan struct{})
	f.gate = newGate
	f.mu.Unlock()
	today := readStatistics(t, svc, "today")
	if !today.Complete || !today.Stale || !today.Refreshing || today.ConfigurationKey != previous.ConfigurationKey || today.DisplayConfigurationKey != previous.DisplayConfigurationKey || !today.UpdatedAt.Equal(*previous.UpdatedAt) || !today.RangeStart.Equal(*previous.RangeStart) || !today.RangeEnd.Equal(*previous.RangeEnd) {
		t.Fatalf("midnight did not retain the original complete display=%+v", today)
	}
	close(newGate)
	awaitStatisticsIdle(t, svc)
	f.mu.Lock()
	f.gate = nil
	f.mu.Unlock()
	_, err = svc.Snapshot(context.Background(), "24h")
	if err != nil {
		t.Fatal(err)
	}
	awaitStatisticsIdle(t, svc)
	rolling := readStatistics(t, svc, "24h")
	f.advance(time.Minute)
	next := readStatistics(t, svc, "24h")
	if rolling.ConfigurationKey != next.ConfigurationKey {
		t.Fatal("rolling interval created a new identity every request")
	}
}

func TestStatisticsInputsKeepClosedHoursAndCalendarDaysIsolated(t *testing.T) {
	f := newStatisticsFixture()
	f.now = f.now.Add(37 * time.Minute)
	svc := f.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	ctx := context.Background()
	hour, err := svc.prepareStatistics(ctx, "24h")
	if err != nil {
		t.Fatal(err)
	}
	cutoff := f.clock().UTC().Truncate(time.Hour)
	if !hour.until.Equal(cutoff) || !hour.since.Equal(cutoff.Add(-24*time.Hour)) {
		t.Fatalf("closed 24h interval=%v..%v", hour.since, hour.until)
	}
	view, err := svc.collectStatistics(ctx, hour)
	if err != nil {
		t.Fatal(err)
	}
	if view.IntervalKind != "closed_24h" || !view.RangeEnd.Equal(cutoff) || !view.CollectionStartedAt.Equal(f.clock()) || !view.UpdatedAt.Equal(f.clock()) {
		t.Fatalf("closed interval metadata=%+v", view)
	}
	f.advance(time.Minute)
	same, err := svc.prepareStatistics(ctx, "24h")
	if err != nil || same.key != hour.key {
		t.Fatalf("same hour changed identity: %v", err)
	}
	f.advance(time.Hour)
	next, err := svc.prepareStatistics(ctx, "24h")
	if err != nil || next.key == hour.key || next.since.Equal(hour.since) {
		t.Fatalf("next hour reused old interval: %v", err)
	}
	if validStatisticsSnapshot(view, next, f.clock()) {
		t.Fatal("previous closed hour accepted in a new interval")
	}
	for _, key := range []string{"today", "7d", "30d", "all"} {
		before, err := svc.prepareStatistics(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		f.advance(time.Minute)
		sameDay, err := svc.prepareStatistics(ctx, key)
		if err != nil || sameDay.key != before.key {
			t.Fatalf("%s moving cutoff changed logical-day identity: %v", key, err)
		}
		f.advance(24 * time.Hour)
		after, err := svc.prepareStatistics(ctx, key)
		if err != nil || after.key == before.key {
			t.Fatalf("%s reused a previous logical day: %v", key, err)
		}
	}
}

func TestStatisticsWarmupRotatesRangesDuringSaturation(t *testing.T) {
	f := newStatisticsFixture()
	gate := make(chan struct{})
	f.gate = gate
	svc := f.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	svc.snapshots.mu.Lock()
	for _, key := range []string{"yesterday", "24h", "7d", "30d", "all"} {
		svc.snapshots.active[key] = f.clock()
	}
	svc.snapshots.mu.Unlock()
	if queued, err := svc.WarmChannelStatistics(context.Background()); err != nil || queued != 2 {
		t.Fatalf("initial warmup: queued=%d err=%v", queued, err)
	}
	awaitStatistics(t, svc, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.calls == 2 })
	svc.snapshots.mu.Lock()
	initialToday, initialOther := svc.snapshots.rangeRunning["today"], svc.snapshots.rangeRunning["yesterday"]
	svc.snapshots.mu.Unlock()
	if !initialToday || !initialOther {
		t.Fatal("initial warmup did not reserve today before the rotating historical range")
	}
	// Two more scheduler ticks occur while both real workers are blocked. They
	// advance the historical cursor without adding work or losing today's tier.
	for i := 0; i < 2; i++ {
		if queued, err := svc.WarmChannelStatistics(context.Background()); err != nil || queued != 0 {
			t.Fatalf("saturated warmup added work: queued=%d err=%v", queued, err)
		}
	}
	close(gate)
	awaitStatisticsIdle(t, svc)
	var intervals [][2]time.Time
	// Today now owns one of the two seats on every eligible tick. Four total
	// completed rounds (not three) must still reach both 30d and all; the other
	// seat follows the cursor even after saturated ticks and interest expiry.
	for round, other := range []string{"7d", "30d", "all"} {
		f.advance(61 * time.Second)
		nextGate := make(chan struct{})
		f.mu.Lock()
		f.gate = nextGate
		f.mu.Unlock()
		queued, err := svc.WarmChannelStatistics(context.Background())
		svc.snapshots.mu.Lock()
		todayRunning, otherRunning, running := svc.snapshots.rangeRunning["today"], svc.snapshots.rangeRunning[other], len(svc.snapshots.running)
		svc.snapshots.mu.Unlock()
		if err != nil || queued != 2 || !todayRunning || !otherRunning || running != 2 {
			close(nextGate)
			t.Fatalf("round %d lost today priority or historical rotation: other=%s queued=%d today=%v other_running=%v running=%d err=%v", round+2, other, queued, todayRunning, otherRunning, running, err)
		}
		wantCalls := 4 + 2*round
		awaitStatistics(t, svc, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.calls == wantCalls })
		f.mu.Lock()
		intervals = append(intervals, f.intervals[wantCalls-2:wantCalls]...)
		f.mu.Unlock()
		close(nextGate)
		awaitStatisticsIdle(t, svc)
	}
	seenAll, seenMonth := false, false
	for _, interval := range intervals {
		seenAll = seenAll || interval[0].IsZero()
		seenMonth = seenMonth || (!interval[0].IsZero() && interval[1].Sub(interval[0]) > 29*24*time.Hour)
	}
	if !seenAll || !seenMonth {
		t.Fatalf("later ranges starved after four bounded rounds: %v", intervals)
	}
}

func TestStatisticsSnapshotRejectsInvalidPartialOrInconsistentAmounts(t *testing.T) {
	for _, name := range []string{"partial", "missing", "negative consumption", "negative recharge", "invalid multiplier", "negative usage cost", "aggregate less than excluded", "aggregate less than channels", "nonfinite", "overflow"} {
		t.Run(name, func(t *testing.T) {
			f := newStatisticsFixture()
			switch name {
			case "partial":
				v := f.usage.Channels[1]
				v.Complete = false
				f.usage.Channels[1] = v
			case "missing":
				delete(f.usage.Channels, 1)
			case "negative consumption":
				f.consumption[1] = -1
			case "negative recharge":
				f.recharge[1] = -1
			case "invalid multiplier":
				f.channels[0].RechargeMultiplier = -1
			case "negative usage cost":
				v := f.usage.Channels[1]
				v.Cost = -1
				f.usage.Channels[1] = v
			case "aggregate less than excluded":
				f.usage.TotalUserCharge = 2
			case "aggregate less than channels":
				f.usage.TotalUserCharge = 10
			case "nonfinite":
				f.usage.TotalUserCharge = math.Inf(1)
			case "overflow":
				f.channels = append(f.channels, storage.Channel{ID: 2, RechargeMultiplier: 1})
				f.recharge[1] = math.MaxFloat64
				f.recharge[2] = math.MaxFloat64
				f.usage.Channels[2] = relay.ChannelUsageTotal{Complete: true}
			}
			svc := f.service(nil)
			defer svc.StopStatisticsBackgroundWork()
			inputs, err := svc.prepareStatistics(context.Background(), "today")
			if err != nil {
				if name == "invalid multiplier" {
					return
				}
				t.Fatal(err)
			}
			if _, err = svc.collectStatistics(context.Background(), inputs); err == nil {
				t.Fatal("invalid result accepted as a complete snapshot")
			}
		})
	}
}

func TestStatisticsSnapshotDecoderRejectsCorruptIdentityAmountsAndExpiredData(t *testing.T) {
	f := newStatisticsFixture()
	svc, view := seedStatistics(t, f, &memoryStatisticsStore{}, "today")
	inputs, err := svc.prepareStatistics(context.Background(), "today")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"version", "scope", "range", "time", "start", "end", "wrong day", "collection start", "collection after completion", "cutoff after collection start", "interval kind", "row time mismatch", "partial", "stale", "refreshing", "collection issue", "channel", "sum", "expired", "future", "oversize", "json"} {
		t.Run(name, func(t *testing.T) {
			v := cloneStatistics(view)
			row := &storage.ChannelStatisticsSnapshot{RangeKey: inputs.rangeName, ScopeHash: inputs.scope, SnapshotVersion: 1, SnapshotAt: *view.UpdatedAt}
			switch name {
			case "version":
				row.SnapshotVersion = 2
			case "scope":
				row.ScopeHash = "wrong"
			case "range":
				v.Range = "all"
			case "time":
				v.UpdatedAt = nil
			case "start":
				v.RangeStart = nil
			case "end":
				v.RangeEnd = nil
			case "wrong day":
				cutoff := v.RangeEnd.AddDate(0, 0, -1)
				v.RangeEnd = &cutoff
			case "collection start":
				v.CollectionStartedAt = nil
			case "collection after completion":
				started := v.UpdatedAt.Add(time.Second)
				v.CollectionStartedAt = &started
			case "cutoff after collection start":
				started := v.RangeEnd.Add(-time.Second)
				v.CollectionStartedAt = &started
			case "interval kind":
				v.IntervalKind = "closed_24h"
			case "row time mismatch":
				row.SnapshotAt = row.SnapshotAt.Add(-time.Second)
			case "refreshing":
				v.Refreshing = true
			case "collection issue":
				v.CollectionIssue = "upstream_error"
			case "partial":
				v.Complete = false
			case "stale":
				v.Stale = true
			case "channel":
				v.Metrics[0].ChannelID = 2
			case "sum":
				v.Summary.UserChargeAmount++
			case "expired":
				row.SnapshotAt = f.clock().Add(-24 * time.Hour)
			case "future":
				row.SnapshotAt = f.clock().Add(time.Second)
			}
			body, e := json.Marshal(v)
			if e != nil {
				t.Fatal(e)
			}
			row.SnapshotJSON = string(body)
			if name == "oversize" {
				row.SnapshotJSON = strings.Repeat("x", storage.MaxChannelStatisticsSnapshotBytes+1)
			}
			if name == "json" {
				row.SnapshotJSON = "{"
			}
			if _, ok := decodeStatisticsSnapshot(row, inputs, f.clock()); ok {
				t.Fatalf("%s decoded invalid persisted snapshot", name)
			}
		})
	}
}

func TestStatisticsSnapshotStopCancelsAndJoinsCollectionAndRestore(t *testing.T) {
	for _, phase := range []string{"collection", "restore"} {
		t.Run(phase, func(t *testing.T) {
			f := newStatisticsFixture()
			gate := make(chan struct{})
			store := &memoryStatisticsStore{}
			if phase == "collection" {
				f.gate = gate
			} else {
				store.gate = gate
				store.started = make(chan struct{})
			}
			svc := f.service(store)
			done := make(chan struct{})
			go func() { defer close(done); _, _ = svc.Snapshot(context.Background(), "today") }()
			if phase == "collection" {
				awaitStatistics(t, svc, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.calls > 0 })
			} else {
				store.mu.Lock()
				started := store.started
				store.mu.Unlock()
				if started != nil {
					select {
					case <-started:
					case <-time.After(3 * time.Second):
						t.Fatal("restore did not start")
					}
				}
			}
			stopped := make(chan struct{})
			go func() { svc.StopStatisticsBackgroundWork(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
				t.Fatal("stop did not cancel and join work")
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("waiting request did not finish")
			}
			v := readStatistics(t, svc, "today")
			if v.Refreshing {
				t.Fatal("stopped service claims active work")
			}
		})
	}
}

func TestStatisticsSnapshotConcurrentWaiterCancellationDoesNotCancelRestore(t *testing.T) {
	f := newStatisticsFixture()
	store := &memoryStatisticsStore{}
	first, old := seedStatistics(t, f, store, "today")
	first.StopStatisticsBackgroundWork()
	f.advance(time.Minute)
	gate := make(chan struct{})
	store.mu.Lock()
	store.gate = gate
	started := make(chan struct{})
	store.started = started
	store.mu.Unlock()
	collectGate := make(chan struct{})
	f.mu.Lock()
	f.gate = collectGate
	f.mu.Unlock()
	svc := f.service(store)
	defer svc.StopStatisticsBackgroundWork()
	ctx, cancel := context.WithCancel(context.Background())
	one := make(chan struct{})
	go func() { _, _ = svc.Snapshot(ctx, "today"); close(one) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("restore not started")
	}
	cancel()
	select {
	case <-one:
	case <-time.After(time.Second):
		t.Fatal("caller did not cancel wait")
	}
	result := make(chan Snapshot, 1)
	go func() { v, _ := svc.Snapshot(context.Background(), "today"); result <- v }()
	close(gate)
	select {
	case v := <-result:
		if !v.Complete || !v.Stale || !v.UpdatedAt.Equal(*old.UpdatedAt) {
			t.Fatalf("waiter result=%+v", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shared restore canceled by first waiter")
	}
	close(collectGate)
	awaitStatisticsIdle(t, svc)
}

func TestStatisticsSnapshotMemoryAndMissMarkersStayBounded(t *testing.T) {
	f := newStatisticsFixture()
	svc := f.service(&memoryStatisticsStore{})
	defer svc.StopStatisticsBackgroundWork()
	for i := 0; i < 80; i++ {
		f.mu.Lock()
		f.scope = fmt.Sprintf("source-%d", i)
		f.mu.Unlock()
		readStatistics(t, svc, "today")
		awaitStatisticsIdle(t, svc)
	}
	svc.snapshots.mu.Lock()
	defer svc.snapshots.mu.Unlock()
	if len(svc.snapshots.entries) > statisticsMaxEntries || len(svc.snapshots.loads) > 64 {
		t.Fatalf("unbounded caches entries=%d loads=%d", len(svc.snapshots.entries), len(svc.snapshots.loads))
	}
}
