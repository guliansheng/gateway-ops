package relay

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestStationWorkGatesIsolateStationsAndCancelWaiters(t *testing.T) {
	svc := &Service{}
	unlock, err := svc.lockStation(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	other, err := svc.lockStation(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	other()
	probe, err := svc.lockStationProbe(context.Background(), 1)
	if err != nil {
		t.Fatal("inventory must not own the independent probe gate:", err)
	}
	probe()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if release, err := svc.lockStation(ctx, 1); !errors.Is(err, context.Canceled) || release != nil {
		t.Fatalf("canceled inventory waiter release=%v err=%v", release != nil, err)
	}
	if err := svc.Sync(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled sync must exit before database/network access: %v", err)
	}
	if err := svc.ProbeAccount(ctx, 1, 11); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled probe must exit before database/network access: %v", err)
	}
}

func TestSnapshotWorkCoalescesLatestAndJoinsOnStop(t *testing.T) {
	// Occupy both worker slots before admission, making the pending order
	// deterministic without a real database, upstream, polling or sleeps.
	svc := &Service{snapshotWorkSlots: make(chan struct{}, snapshotWorkConcurrency)}
	for i := 0; i < snapshotWorkConcurrency; i++ {
		svc.snapshotWorkSlots <- struct{}{}
	}
	t.Cleanup(svc.StopMonitorBackgroundWork)
	for id := uint(1); id <= snapshotWorkStationLimit+1; id++ {
		svc.queueSnapshotWork(relaySnapshotInput{station: storage.RelayStation{ID: id}})
	}
	svc.queueSnapshotWork(relaySnapshotInput{station: storage.RelayStation{ID: 1}, revision: 9})
	svc.snapshotWorkMu.Lock()
	count := len(svc.snapshotWork)
	pending := svc.snapshotWork[1].pending
	svc.snapshotWorkMu.Unlock()
	if count != snapshotWorkStationLimit || pending == nil || pending.revision != 9 {
		t.Fatalf("pending work count=%d latest=%+v", count, pending)
	}
	stopped := make(chan struct{})
	go func() { svc.StopMonitorBackgroundWork(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("stop did not cancel and join queued workers")
	}
	svc.snapshotWorkMu.Lock()
	defer svc.snapshotWorkMu.Unlock()
	if len(svc.snapshotWork) != 0 {
		t.Fatalf("stopped workers retained %d pending stations", len(svc.snapshotWork))
	}
}

func TestAccountLatencyReadThrottleScopesAndPreservesSampleTime(t *testing.T) {
	var requests atomic.Int32
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	svc := &Service{adminReadInterval: time.Nanosecond, client: &http.Client{Transport: degradationTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "station-work.fixture.test" || req.Method != http.MethodGet {
			t.Fatalf("unexpected optional read %s %s", req.Method, req.URL.Redacted())
		}
		requests.Add(1)
		switch req.URL.Path {
		case "/api/v1/admin/users":
			return accountCopyEnvelope(t, map[string]any{"items": []any{}, "pages": 1}), nil
		case "/api/v1/admin/usage":
			return accountCopyEnvelope(t, map[string]any{"items": []any{map[string]any{"created_at": at.Format(time.RFC3339Nano), "first_token_ms": 123}}, "pages": 1}), nil
		default:
			t.Fatalf("unmocked optional read %s", req.URL.Path)
			return nil, errors.New("unmocked route")
		}
	})}}
	accounts := []remoteAccount{{ID: 11, Type: "apikey", Status: "active", Schedulable: true}}
	read := func(key, identity string) map[int64]string {
		return svc.fetchAccountLatencies(context.Background(), "http://station-work.fixture.test", key, accounts, nil, identity)
	}
	first := read("first-key", "local-account-1")
	if !latestLatencyTime(first[11]).Equal(at) || requests.Load() != 2 {
		t.Fatalf("original sample time=%v reads=%d", latestLatencyTime(first[11]), requests.Load())
	}
	// Changing incidental upstream probe data must not bypass the five-minute
	// optional-read throttle for the same account identity.
	accounts[0].Extra = map[string]any{"upstream_probe_runtime": "changed"}
	if got := read("first-key", "local-account-1"); len(got) != 0 || requests.Load() != 2 {
		t.Fatalf("skipped attempt fabricated fresh data: rows=%d reads=%d", len(got), requests.Load())
	}
	if got := read("second-key", "local-account-1"); len(got) != 1 || requests.Load() != 4 {
		t.Fatalf("credential isolation rows=%d reads=%d", len(got), requests.Load())
	}
	if got := read("second-key", "local-account-recreated"); len(got) != 1 || requests.Load() != 6 {
		t.Fatalf("recreated account isolation rows=%d reads=%d", len(got), requests.Load())
	}
}

func TestRetainLastProbeCostRejectsOlderAndUndatedResults(t *testing.T) {
	currentTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	oldTime := currentTime.Add(-time.Minute)
	currentCost, oldCost := .42, .99
	previous := storage.RelayAccount{RateMultiplier: &currentCost, RateSource: "upstream_probe", RateObservedAt: &currentTime}
	for _, observed := range []*time.Time{nil, &oldTime} {
		cost, at := retainLastProbeCost(&oldCost, observed, previous)
		if cost == nil || *cost != currentCost || at == nil || !at.Equal(currentTime) {
			t.Fatalf("old result replaced confirmed cost: cost=%v time=%v", cost, at)
		}
	}
}
