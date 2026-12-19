package relay

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"testing"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func recoveryTestGroups(count int) []storage.RelayGroup {
	groups := make([]storage.RelayGroup, count)
	for index := range groups {
		groups[index] = storage.RelayGroup{ExternalID: int64(index + 1), MonitorEnabled: true}
	}
	return groups
}

func runRecoverySelection(t *testing.T, service *Service, plan *monitorRecoveryPlan, candidates []int, kind monitorFetchKind) ([]int, []monitorFetchResult) {
	return runRecoverySelectionLane(t, service, plan, candidates, kind, monitorRecoverySharedFailure)
}

func runRecoverySelectionLane(t *testing.T, service *Service, plan *monitorRecoveryPlan, candidates []int, kind monitorFetchKind, lane monitorRecoveryLane) ([]int, []monitorFetchResult) {
	t.Helper()
	var scheduled []int
	ctx := context.WithValue(context.Background(), monitorGroupScheduleKey{}, monitorGroupScheduleFunc(func(index int, actual monitorFetchKind) {
		if actual != kind {
			t.Errorf("scheduled kind=%d, want %d", actual, kind)
		}
		scheduled = append(scheduled, index)
	}))
	results := service.deferMonitorRecoveryLane(ctx, plan, candidates, kind, lane, monitorRecoveryBatchSize)
	return scheduled, results
}

func TestMonitorRecoveryCursorRotatesFairlyPerKind(t *testing.T) {
	service := NewService(nil, nil)
	groups := recoveryTestGroups(8)
	indexes := allMonitoredIndexes(len(groups))
	plan := service.newMonitorRecoveryPlan(71, 0, "https://monitor-fixture.invalid", "key", groups, indexes, "90m")

	usageFirst, firstResults := runRecoverySelection(t, service, plan, indexes, monitorFetchUsage)
	if want := []int{0, 1}; !reflect.DeepEqual(usageFirst, want) {
		t.Fatalf("first usage batch=%v, want %v", usageFirst, want)
	}
	// Error-log fallback owns a separate cursor and starts at group zero even
	// though the usage cursor has already advanced within this same plan.
	errorsFirst, _ := runRecoverySelection(t, service, plan, indexes, monitorFetchErrors)
	if want := []int{0, 1}; !reflect.DeepEqual(errorsFirst, want) {
		t.Fatalf("first errors batch=%v, want independent start %v", errorsFirst, want)
	}
	// Accounting is deliberately not a coverage signal: a failed worker still
	// produced a real result and must let the cursor pass a hot group. Finish
	// once after both kinds return, as a real station round does.
	service.finishMonitorRecoveryPlan(plan, []monitorFetchResult{
		{index: usageFirst[0], kind: monitorFetchUsage, scoped: true, err: fmt.Errorf("offline 500")},
		{index: usageFirst[1], kind: monitorFetchUsage, scoped: true},
		{index: errorsFirst[0], kind: monitorFetchErrors, scoped: true},
		{index: errorsFirst[1], kind: monitorFetchErrors, scoped: true},
	})
	if got := service.monitorRecoveryCursors[plan.scope].cursor[monitorFetchUsage][monitorRecoverySharedFailure]; got != 2 {
		t.Fatalf("usage cursor after terminal failure/success=%d, want 2", got)
	}
	if got := service.monitorRecoveryCursors[plan.scope].cursor[monitorFetchErrors][monitorRecoverySharedFailure]; got != 2 {
		t.Fatalf("errors cursor after independent scoped results=%d, want 2", got)
	}
	if len(firstResults) != len(indexes) {
		t.Fatalf("first selection accounting returned %d candidates, want %d", len(firstResults), len(indexes))
	}

	usageNextPlan := service.newMonitorRecoveryPlan(71, 0, "https://monitor-fixture.invalid", "key", groups, indexes, "90m")
	usageNext, _ := runRecoverySelection(t, service, usageNextPlan, indexes, monitorFetchUsage)
	if want := []int{2, 3}; !reflect.DeepEqual(usageNext, want) {
		t.Fatalf("second usage batch=%v, want %v", usageNext, want)
	}
	errorsNextPlan := service.newMonitorRecoveryPlan(71, 0, "https://monitor-fixture.invalid", "key", groups, indexes, "90m")
	errorsNext, _ := runRecoverySelection(t, service, errorsNextPlan, indexes, monitorFetchErrors)
	if want := []int{2, 3}; !reflect.DeepEqual(errorsNext, want) {
		t.Fatalf("second errors batch=%v, want %v", errorsNext, want)
	}
}

func TestMonitorRecoveryCursorRequiresScopedWorkerResult(t *testing.T) {
	service := NewService(nil, nil)
	groups := recoveryTestGroups(5)
	indexes := allMonitoredIndexes(len(groups))
	plan := service.newMonitorRecoveryPlan(71, 3, "https://monitor-fixture.invalid", "key", groups, indexes, "90m")
	selected, _ := runRecoverySelection(t, service, plan, indexes, monitorFetchUsage)
	if want := []int{0, 1}; !reflect.DeepEqual(selected, want) {
		t.Fatalf("selected=%v, want %v", selected, want)
	}

	// Shared accounting, queued/deferred markers, cancellation, and a result
	// from another kind must not move this usage cursor.
	service.finishMonitorRecoveryPlan(plan, []monitorFetchResult{
		{index: 0, kind: monitorFetchUsage, err: fmt.Errorf("shared failure")},
		{index: 1, kind: monitorFetchUsage, deferred: true, err: errMonitorCollecting},
		{index: 0, kind: monitorFetchUsage, scoped: true, err: context.Canceled},
		{index: 1, kind: monitorFetchUsage, scoped: true, err: errMonitorConfigurationChanged},
		{index: 0, kind: monitorFetchErrors, scoped: true},
	})
	if got := service.monitorRecoveryCursors[plan.scope].cursor[monitorFetchUsage][monitorRecoverySharedFailure]; got != 0 {
		t.Fatalf("cursor advanced without usable scoped worker results: %d", got)
	}

	// Finishing is idempotent and a real non-cancellation error is terminal for
	// fairness, even though it is not a successful data-completeness result.
	service.finishMonitorRecoveryPlan(plan, []monitorFetchResult{
		{index: 0, kind: monitorFetchUsage, scoped: true, err: fmt.Errorf("offline 500")},
		{index: 1, kind: monitorFetchUsage, scoped: true},
	})
	if got := service.monitorRecoveryCursors[plan.scope].cursor[monitorFetchUsage][monitorRecoverySharedFailure]; got != 0 {
		t.Fatalf("second finish call mutated cursor after once guard: %d", got)
	}

	// A fresh plan is advanced only when every selected pair has an actual
	// scoped worker result; failed data may be retried next round, but cannot
	// monopolize the scheduler's starting position.
	fresh := service.newMonitorRecoveryPlan(71, 3, "https://monitor-fixture.invalid", "key", groups, indexes, "90m")
	selected, _ = runRecoverySelection(t, service, fresh, indexes, monitorFetchUsage)
	if want := []int{0, 1}; !reflect.DeepEqual(selected, want) {
		t.Fatalf("nonterminal results moved cursor: selected=%v want %v", selected, want)
	}
	service.finishMonitorRecoveryPlan(fresh, []monitorFetchResult{
		{index: selected[0], kind: monitorFetchUsage, scoped: true, err: fmt.Errorf("offline 500")},
		{index: selected[1], kind: monitorFetchUsage, scoped: true},
	})
	if got := service.monitorRecoveryCursors[fresh.scope].cursor[monitorFetchUsage][monitorRecoverySharedFailure]; got != 2 {
		t.Fatalf("cursor after real worker results=%d, want 2", got)
	}
}

func TestMonitorRecoveryCursorScopeIsolatesInputs(t *testing.T) {
	service := NewService(nil, nil)
	groups := recoveryTestGroups(4)
	indexes := allMonitoredIndexes(len(groups))
	first := service.newMonitorRecoveryPlan(71, 1, "https://one.invalid", "key-one", groups, indexes, "90m")
	selected, _ := runRecoverySelection(t, service, first, indexes, monitorFetchUsage)
	service.finishMonitorRecoveryPlan(first, []monitorFetchResult{
		{index: selected[0], kind: monitorFetchUsage, scoped: true},
		{index: selected[1], kind: monitorFetchUsage, scoped: true},
	})

	for _, test := range []struct {
		name     string
		station  uint
		revision uint64
		endpoint string
		key      string
		rangeKey string
	}{
		{name: "station", station: 72, revision: 1, endpoint: "https://one.invalid", key: "key-one", rangeKey: "90m"},
		{name: "revision", station: 71, revision: 2, endpoint: "https://one.invalid", key: "key-one", rangeKey: "90m"},
		{name: "source", station: 71, revision: 1, endpoint: "https://two.invalid", key: "key-one", rangeKey: "90m"},
		{name: "credential", station: 71, revision: 1, endpoint: "https://one.invalid", key: "key-two", rangeKey: "90m"},
		{name: "range", station: 71, revision: 1, endpoint: "https://one.invalid", key: "key-one", rangeKey: "24h"},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := service.newMonitorRecoveryPlan(test.station, test.revision, test.endpoint, test.key, groups, indexes, test.rangeKey)
			got, _ := runRecoverySelection(t, service, plan, indexes, monitorFetchUsage)
			if want := []int{0, 1}; !reflect.DeepEqual(got, want) {
				t.Fatalf("foreign cursor leaked into scope: selected=%v want %v", got, want)
			}
		})
	}
}

func TestMonitorRecoveryColdAndWarmCandidatesShareOneBatch(t *testing.T) {
	service := NewService(nil, nil)
	groups := recoveryTestGroups(8)
	plan := service.newMonitorRecoveryPlan(71, 0, "https://monitor-fixture.invalid", "key", groups, allMonitoredIndexes(8), "90m")
	warm := []int{0, 2, 4, 6}
	cold := []int{1, 3, 5, 7}
	// The caller passes the deduplicated warm shared-failure union cold-missing
	// set, so no batch may take more than two candidates in one round.
	union := append(append([]int(nil), warm...), cold...)
	selected, results := runRecoverySelection(t, service, plan, union, monitorFetchUsage)
	if want := []int{0, 1}; !reflect.DeepEqual(selected, want) {
		t.Fatalf("mixed warm/cold batch=%v, want %v", selected, want)
	}
	if len(results) != len(union) {
		t.Fatalf("candidate accounting=%d, want %d", len(results), len(union))
	}
	deferred := make([]int, 0, len(union)-monitorRecoveryBatchSize)
	for _, result := range results {
		if result.deferred {
			deferred = append(deferred, result.index)
		}
	}
	sort.Ints(deferred)
	if want := []int{2, 3, 4, 5, 6, 7}; !reflect.DeepEqual(deferred, want) {
		t.Fatalf("deferred mixed candidates=%v, want %v", deferred, want)
	}
}

func TestMonitorRecoveryColdLaneCannotStarveWarmLane(t *testing.T) {
	service := NewService(nil, nil)
	groups := recoveryTestGroups(8)
	all := allMonitoredIndexes(len(groups))
	warm, cold := all[:7], all[7:]
	plan := service.newMonitorRecoveryPlan(71, 0, "https://monitor-fixture.invalid", "key", groups, all, "90m")
	var warmSeen []int
	for round := 0; round < 4; round++ {
		var coldSelected, warmSelected []int
		ctx := context.WithValue(context.Background(), monitorGroupScheduleKey{}, monitorGroupScheduleFunc(func(index int, kind monitorFetchKind) {
			if kind != monitorFetchUsage {
				t.Errorf("scheduled unexpected kind %d", kind)
			}
		}))
		coldMarkers := service.deferMonitorColdRecovery(ctx, plan, cold, monitorFetchUsage, monitorRecoveryBatchSize)
		warmMarkers := service.deferMonitorRecovery(ctx, plan, warm, monitorFetchUsage)
		for _, result := range append(coldMarkers, warmMarkers...) {
			if result.scheduled {
				if result.index == 7 {
					coldSelected = append(coldSelected, result.index)
				} else {
					warmSelected = append(warmSelected, result.index)
				}
			}
		}
		if len(coldSelected) != 1 || len(warmSelected) != 1 {
			t.Fatalf("round %d did not reserve separate cold/warm progress: cold=%v warm=%v", round, coldSelected, warmSelected)
		}
		warmSeen = append(warmSeen, warmSelected[0])
		service.finishMonitorRecoveryPlan(plan, []monitorFetchResult{
			{index: coldSelected[0], kind: monitorFetchUsage, scoped: true},
			{index: warmSelected[0], kind: monitorFetchUsage, scoped: true},
		})
		plan = service.newMonitorRecoveryPlan(71, 0, "https://monitor-fixture.invalid", "key", groups, all, "90m")
	}
	if want := []int{0, 1, 2, 3}; !reflect.DeepEqual(warmSeen, want) {
		t.Fatalf("persistent cold lane starved warm candidates: saw=%v want=%v", warmSeen, want)
	}
}

func TestMonitorRecoveryCooldownDefersFailedPairAcrossLanes(t *testing.T) {
	service := NewService(nil, nil)
	groups := recoveryTestGroups(8)
	all := allMonitoredIndexes(len(groups))
	plan := service.newMonitorRecoveryPlan(71, 0, "https://monitor-fixture.invalid", "key", groups, all, "90m")
	selected, _ := runRecoverySelection(t, service, plan, all, monitorFetchUsage)
	if want := []int{0, 1}; !reflect.DeepEqual(selected, want) {
		t.Fatalf("initial batch=%v, want %v", selected, want)
	}
	service.finishMonitorRecoveryPlan(plan, []monitorFetchResult{
		{index: 0, kind: monitorFetchUsage, scoped: true, err: fmt.Errorf("offline 500")},
		{index: 1, kind: monitorFetchUsage, scoped: true},
	})
	state := service.monitorRecoveryCursors[plan.scope]
	if got := state.retryAfter[monitorRecoveryIdentity{externalID: 1, kind: monitorFetchUsage}]; got.IsZero() {
		t.Fatal("failed scoped pair did not receive retry backoff")
	}
	plan = service.newMonitorRecoveryPlan(71, 0, "https://monitor-fixture.invalid", "key", groups, all, "90m")
	coldSelected, coldMarkers := runRecoverySelectionLane(t, service, plan, []int{0}, monitorFetchUsage, monitorRecoveryCold)
	if len(coldSelected) != 0 || !coldMarkers[0].deferred {
		t.Fatalf("failed pair was retried via cold lane during cooldown: selected=%v markers=%+v", coldSelected, coldMarkers)
	}
	sharedSelected, sharedMarkers := runRecoverySelectionLane(t, service, plan, all, monitorFetchUsage, monitorRecoverySharedFailure)
	if len(sharedSelected) != 2 || sharedSelected[0] == 0 || sharedSelected[1] == 0 || !sharedMarkers[0].deferred {
		t.Fatalf("cooldown did not defer hot pair across lanes: selected=%v marker=%+v", sharedSelected, sharedMarkers[0])
	}
	service.finishMonitorRecoveryPlan(plan, []monitorFetchResult{
		{index: sharedSelected[0], kind: monitorFetchUsage, scoped: true},
		{index: sharedSelected[1], kind: monitorFetchUsage, scoped: true},
	})
	state = service.monitorRecoveryCursors[plan.scope]
	if _, stillCooling := state.retryAfter[monitorRecoveryIdentity{externalID: 1, kind: monitorFetchUsage}]; !stillCooling {
		t.Fatal("cooldown was cleared by unrelated successful pairs")
	}
}
