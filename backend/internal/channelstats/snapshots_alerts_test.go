package channelstats

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/notify"
	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

type snapshotAlertUsage struct {
	*statisticsFixture
	events         *[]string
	collectStarted chan struct{}
}

func (u *snapshotAlertUsage) PrepareChannelStatistics(ctx context.Context, channels []storage.Channel) (relay.ChannelStatisticsInputs, error) {
	*u.events = append(*u.events, "prepare")
	return u.statisticsFixture.PrepareChannelStatistics(ctx, channels)
}

func (u *snapshotAlertUsage) CollectChannelStatistics(ctx context.Context, inputs relay.ChannelStatisticsInputs, since, until time.Time) (relay.ChannelStatisticsUsage, error) {
	*u.events = append(*u.events, "collect")
	if u.collectStarted != nil {
		close(u.collectStarted)
		u.collectStarted = nil
	}
	return u.statisticsFixture.CollectChannelStatistics(ctx, inputs, since, until)
}

type snapshotAlertDispatcher struct {
	events   *[]string
	messages []notify.Message
	err      error
}

func (d *snapshotAlertDispatcher) Dispatch(_ context.Context, message notify.Message) error {
	*d.events = append(*d.events, "dispatch")
	d.messages = append(d.messages, message)
	return d.err
}

func newSnapshotAlertService(f *statisticsFixture, store SnapshotStore, events *[]string, dispatcher Dispatcher) *Service {
	usage := &snapshotAlertUsage{statisticsFixture: f, events: events}
	svc := New(f, f, f, usage, dispatcher, nil)
	svc.now = f.clock
	svc.EnableSnapshots(store)
	return svc
}

func TestCheckProfitAlertsWithSnapshotsUsesFreshCollectionAndCurrentAmounts(t *testing.T) {
	f := newStatisticsFixture()
	store := &memoryStatisticsStore{}
	oldService, oldSnapshot := seedStatistics(t, f, store, "today")
	oldLoads := store.loads
	if oldSnapshot.Metrics[0].ConsumptionAmount >= oldSnapshot.Metrics[0].UserChargeAmount {
		t.Fatalf("fixture history should be positive: %+v", oldSnapshot.Metrics[0])
	}
	oldService.StopStatisticsBackgroundWork()

	// Change only the collected amounts after a positive snapshot is persisted.
	// The notification check must not reuse either that persisted row or a RAM view.
	f.mu.Lock()
	f.consumption = map[uint]float64{1: 40}
	f.usage = relay.ChannelStatisticsUsage{
		Channels:           map[uint]relay.ChannelUsageTotal{1: {UserCharge: 12, MatchedAccountCount: 2, Complete: true}},
		TotalUserCharge:    20,
		ExcludedUserCharge: 3,
	}
	f.mu.Unlock()
	events := []string{}
	dispatcher := &snapshotAlertDispatcher{events: &events}
	svc := newSnapshotAlertService(f, store, &events, dispatcher)
	defer svc.StopStatisticsBackgroundWork()

	got, err := svc.CheckProfitAlerts(context.Background(), "today")
	if err != nil {
		t.Fatalf("CheckProfitAlerts() error = %v", err)
	}
	if got.CheckedCount != 1 || got.NegativeCount != 1 || got.SkippedCount != 0 || got.DispatchErrorCount != 0 {
		t.Fatalf("result = %+v", got)
	}
	if want := []string{"prepare", "collect", "prepare", "dispatch"}; !equalStrings(events, want) {
		t.Fatalf("event order = %v, want %v", events, want)
	}
	if len(dispatcher.messages) != 1 {
		t.Fatalf("messages = %d, want one", len(dispatcher.messages))
	}
	message := dispatcher.messages[0]
	if message.Extra["user_charge_amount"] != float64(12) || message.Extra["consumption_amount"] != float64(20) || message.Extra["profit_amount"] != float64(-8) {
		t.Fatalf("fresh message extras = %#v", message.Extra)
	}
	if store.loads != oldLoads {
		t.Fatalf("notification check loaded historical snapshot: loads %d -> %d", oldLoads, store.loads)
	}
}

func TestCheckProfitAlertsWithSnapshotsSkipsCollectionWhenAllChannelsPaused(t *testing.T) {
	f := newStatisticsFixture()
	f.channels = []storage.Channel{{ID: 1, Name: "暂停渠道", MonitorEnabled: false, RechargeMultiplier: 0.5}}
	events := []string{}
	dispatcher := &snapshotAlertDispatcher{events: &events}
	svc := newSnapshotAlertService(f, &memoryStatisticsStore{}, &events, dispatcher)
	defer svc.StopStatisticsBackgroundWork()

	got, err := svc.CheckProfitAlerts(context.Background(), "today")
	if err != nil {
		t.Fatalf("CheckProfitAlerts() error = %v", err)
	}
	if got.CheckedCount != 0 || got.NegativeCount != 0 || got.SkippedCount != 0 || len(dispatcher.messages) != 0 {
		t.Fatalf("result = %+v messages=%d", got, len(dispatcher.messages))
	}
	if f.calls != 0 {
		t.Fatalf("paused-only check collected usage %d times", f.calls)
	}
	if want := []string{"prepare"}; !equalStrings(events, want) {
		t.Fatalf("event order = %v, want %v", events, want)
	}
}

func TestCheckProfitAlertsWithSnapshotsFreshNegativeDispatchesAndSkipsPaused(t *testing.T) {
	f := newStatisticsFixture()
	f.channels = []storage.Channel{
		{ID: 1, Name: "启用渠道", MonitorEnabled: true, RechargeMultiplier: 0.5},
		{ID: 2, Name: "暂停渠道", MonitorEnabled: false, RechargeMultiplier: 0.5},
	}
	f.consumption = map[uint]float64{1: 40, 2: 40}
	f.usage = relay.ChannelStatisticsUsage{
		Channels: map[uint]relay.ChannelUsageTotal{
			1: {UserCharge: 12, MatchedAccountCount: 2, Complete: true},
			2: {UserCharge: 5, MatchedAccountCount: 1, Complete: true},
		},
		TotalUserCharge:    20,
		ExcludedUserCharge: 3,
	}
	events := []string{}
	dispatcher := &snapshotAlertDispatcher{events: &events}
	svc := newSnapshotAlertService(f, &memoryStatisticsStore{}, &events, dispatcher)
	defer svc.StopStatisticsBackgroundWork()

	got, err := svc.CheckProfitAlerts(context.Background(), "today")
	if err != nil {
		t.Fatalf("CheckProfitAlerts() error = %v", err)
	}
	if got.CheckedCount != 1 || got.NegativeCount != 1 || got.SkippedCount != 0 || len(dispatcher.messages) != 1 {
		t.Fatalf("result = %+v messages=%d", got, len(dispatcher.messages))
	}
	if dispatcher.messages[0].ChannelID != 1 || dispatcher.messages[0].Extra["profit_amount"] != float64(-8) {
		t.Fatalf("message = %+v", dispatcher.messages[0])
	}
}

func TestCheckProfitAlertsWithSnapshotsCollectionFailureDoesNotDispatch(t *testing.T) {
	f := newStatisticsFixture()
	f.collectErr = errors.New("isolated collection failure")
	events := []string{}
	dispatcher := &snapshotAlertDispatcher{events: &events}
	svc := newSnapshotAlertService(f, &memoryStatisticsStore{}, &events, dispatcher)
	defer svc.StopStatisticsBackgroundWork()

	got, err := svc.CheckProfitAlerts(context.Background(), "today")
	if !errors.Is(err, f.collectErr) {
		t.Fatalf("error = %v, want preserved collection failure", err)
	}
	if strings.Contains(err.Error(), f.collectErr.Error()) {
		t.Fatalf("collection error exposed private cause: %v", err)
	}
	if got.NegativeCount != 0 || len(dispatcher.messages) != 0 {
		t.Fatalf("result = %+v messages=%d", got, len(dispatcher.messages))
	}
	if want := []string{"prepare", "collect"}; !equalStrings(events, want) {
		t.Fatalf("event order = %v, want %v", events, want)
	}
}

func TestCheckProfitAlertsWithSnapshotsCancellationDoesNotDispatch(t *testing.T) {
	f := newStatisticsFixture()
	gate := make(chan struct{})
	f.gate = gate
	events := []string{}
	dispatcher := &snapshotAlertDispatcher{events: &events}
	usage := &snapshotAlertUsage{statisticsFixture: f, events: &events, collectStarted: make(chan struct{})}
	svc := New(f, f, f, usage, dispatcher, nil)
	svc.now = f.clock
	svc.EnableSnapshots(&memoryStatisticsStore{})
	defer svc.StopStatisticsBackgroundWork()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resultCh := make(chan error, 1)
	go func() {
		_, err := svc.CheckProfitAlerts(ctx, "today")
		resultCh <- err
	}()
	select {
	case <-usage.collectStarted:
	case <-time.After(time.Second):
		t.Fatal("collection did not start")
	}
	cancel()
	select {
	case err := <-resultCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled notification check did not return")
	}
	if len(dispatcher.messages) != 0 {
		t.Fatalf("canceled check dispatched %d messages", len(dispatcher.messages))
	}
	if want := []string{"prepare", "collect"}; !equalStrings(events, want) {
		t.Fatalf("event order = %v, want %v", events, want)
	}
}

func TestCheckProfitAlertsWithSnapshotsConfigurationChangeDoesNotDispatch(t *testing.T) {
	f := newStatisticsFixture()
	gate := make(chan struct{})
	f.gate = gate
	events := []string{}
	dispatcher := &snapshotAlertDispatcher{events: &events}
	usage := &snapshotAlertUsage{statisticsFixture: f, events: &events, collectStarted: make(chan struct{})}
	svc := New(f, f, f, usage, dispatcher, nil)
	svc.now = f.clock
	svc.EnableSnapshots(&memoryStatisticsStore{})
	defer svc.StopStatisticsBackgroundWork()

	resultCh := make(chan error, 1)
	go func() {
		_, err := svc.CheckProfitAlerts(context.Background(), "today")
		resultCh <- err
	}()
	select {
	case <-usage.collectStarted:
	case <-time.After(time.Second):
		t.Fatal("collection did not start")
	}
	f.mu.Lock()
	f.scope = "source-b-after-edit"
	f.mu.Unlock()
	close(gate)
	select {
	case err := <-resultCh:
		if err == nil || !strings.Contains(err.Error(), "configuration changed") {
			t.Fatalf("error = %v, want configuration change", err)
		}
	case <-time.After(time.Second):
		t.Fatal("configuration-change check did not return")
	}
	if len(dispatcher.messages) != 0 {
		t.Fatalf("configuration-change check dispatched %d messages", len(dispatcher.messages))
	}
	if want := []string{"prepare", "collect", "prepare"}; !equalStrings(events, want) {
		t.Fatalf("event order = %v, want %v", events, want)
	}
}

func TestCheckProfitAlertsWithSnapshots24hMessageUsesClosedWholeHour(t *testing.T) {
	f := newStatisticsFixture()
	f.now = time.Date(2026, 12, 2, 12, 34, 56, 123000000, time.FixedZone("UTC+8", 8*3600))
	f.consumption = map[uint]float64{1: 40}
	f.usage = relay.ChannelStatisticsUsage{
		Channels:           map[uint]relay.ChannelUsageTotal{1: {UserCharge: 12, MatchedAccountCount: 2, Complete: true}},
		TotalUserCharge:    20,
		ExcludedUserCharge: 3,
	}
	events := []string{}
	dispatcher := &snapshotAlertDispatcher{events: &events}
	svc := newSnapshotAlertService(f, &memoryStatisticsStore{}, &events, dispatcher)
	defer svc.StopStatisticsBackgroundWork()

	got, err := svc.CheckProfitAlerts(context.Background(), "24h")
	if err != nil || got.NegativeCount != 1 || len(dispatcher.messages) != 1 {
		t.Fatalf("result = %+v error=%v messages=%d", got, err, len(dispatcher.messages))
	}
	message := dispatcher.messages[0]
	wantStart := "2026-12-01 04:00:00 +00:00"
	wantEnd := "2026-12-02 04:00:00 +00:00"
	if !strings.Contains(message.Body, "区间："+wantStart+" 至 "+wantEnd) {
		t.Fatalf("24h body = %s", message.Body)
	}
	if strings.Contains(message.Body, "2026-12-02 12:34:56") {
		t.Fatalf("24h message claimed current wall clock: %s", message.Body)
	}
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
