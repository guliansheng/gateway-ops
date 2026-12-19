package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// Keep these fixtures local to this regression file: the pre-existing complete
// snapshot fixtures deliberately exercise records written before summary history.
func summarySnapshotInputs(t *testing.T, count int) publicMonitorInputs {
	t.Helper()
	_, inputs := snapshotFixtureInputs(t, 1)
	for len(inputs.groups) < count {
		group := inputs.groups[0]
		group.ExternalID = 42 + int64(len(inputs.groups))
		group.Name = fmt.Sprintf("Summary fixture %d", group.ExternalID)
		inputs.groups = append(inputs.groups, group)
	}
	inputs.scope = publicMonitorScope(inputs.station, inputs.groups)
	return inputs
}

func summarySnapshotCompleteView(inputs publicMonitorInputs, at time.Time) PublicGroupMonitor {
	view := persistenceCompleteView(inputs, at)
	for i := range view.Groups {
		group := &view.Groups[i]
		total, success, prompt, read := 100, 90, int64(400), int64(300)
		if i == 1 {
			total, success, prompt, read = 200, 100, 600, 150
		}
		if i >= 2 {
			total, success, prompt, read = 0, 0, 1_000_000_000, 1_000_000_000
			group.CacheSampleStatus = "insufficient"
		}
		rate := float64(read) / float64(prompt)
		group.CacheRate = &rate
		group.CachePromptTokens, group.CacheReadTokens = prompt, read
		group.CacheRatePromptTokens, group.CacheRateReadTokens = prompt, read
		// Availability uses all requests in the selected window, not the
		// recent calls represented by the separate success/failure counts.
		group.Buckets[0].Total, group.Buckets[0].SuccessCount, group.Buckets[0].FailureCount = total, success, total-success
		group.SuccessCount, group.FailureCount = 1, 0
	}
	return view
}

func summarySnapshotAttempt(inputs publicMonitorInputs, at time.Time, completed ...int) PublicGroupMonitor {
	view := summarySnapshotCompleteView(inputs, at)
	keep := make(map[int]bool, len(completed))
	for _, index := range completed {
		keep[index] = true
	}
	for i := range view.Groups {
		if keep[i] {
			continue
		}
		group := &view.Groups[i]
		group.DataComplete, group.Status, group.CollectionIssue = false, "unknown", "upstream_error"
		group.CacheSampleStatus = "incomplete"
		group.Buckets[0].DataComplete = false
	}
	setPublicMonitorSummary(&view, false)
	return view
}

func summarySnapshotWant(at time.Time, count int) *PublicGroupMonitorLastCompleteSummary {
	availability, cacheRate := 190.0/300.0, 450.0/1000.0
	return &PublicGroupMonitorLastCompleteSummary{
		UpdatedAt: at, GroupCount: count, Summary: PublicGroupMonitorSummary{Total: count, Available: count},
		Availability: &availability, CacheRate: &cacheRate, CacheGroupCount: 2,
	}
}

func summarySnapshotAssert(t *testing.T, got, want *PublicGroupMonitorLastCompleteSummary) {
	t.Helper()
	if got == nil || want == nil {
		if got != want {
			t.Fatalf("last complete summary=%+v, want %+v", got, want)
		}
		return
	}
	if !got.UpdatedAt.Equal(want.UpdatedAt) || got.GroupCount != want.GroupCount || got.Summary != want.Summary || got.CacheGroupCount != want.CacheGroupCount {
		t.Fatalf("last complete summary changed frame identity/counts: got=%+v want=%+v", got, want)
	}
	for _, metric := range []struct {
		name      string
		got, want *float64
	}{{"availability", got.Availability, want.Availability}, {"cache rate", got.CacheRate, want.CacheRate}} {
		if metric.got == nil || metric.want == nil {
			if metric.got != metric.want {
				t.Fatalf("%s=%v, want %v", metric.name, metric.got, metric.want)
			}
			continue
		}
		if math.IsNaN(*metric.got) || math.IsInf(*metric.got, 0) || math.Abs(*metric.got-*metric.want) > 1e-12 {
			t.Fatalf("%s=%v, want %v", metric.name, *metric.got, *metric.want)
		}
	}
}

func summarySnapshotAssertUnknown(t *testing.T, view PublicGroupMonitor) {
	t.Helper()
	want := PublicGroupMonitorSummary{Total: len(view.Groups), Unknown: len(view.Groups)}
	if view.SummaryComplete || view.Summary != want || publicMonitorHasCompleteData(view) {
		t.Fatalf("mixed group captures fabricated a current summary: %+v", view)
	}
	if summary := publicMonitorCompleteSummary(view); summary != nil {
		t.Fatalf("mixed projection was accepted as a completed station frame: %+v", summary)
	}
}

func TestPublicMonitorSummarySnapshotDerivesWeightedCoherentFrame(t *testing.T) {
	inputs := summarySnapshotInputs(t, 3)
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	view := summarySnapshotCompleteView(inputs, at)
	want := summarySnapshotWant(at, 3)
	summarySnapshotAssert(t, publicMonitorCompleteSummary(view), want)
	summarySnapshotAssert(t, publicMonitorCompleteSummary(stalePublicMonitor(view)), want)
	view.LastCompleteSummary = summarySnapshotWant(at.Add(time.Hour), 99)
	summarySnapshotAssert(t, publicMonitorCompleteSummary(view), want)
	view.LastCompleteSummary = nil

	// The summary must be an owned projection, including its optional scalars.
	derived := publicMonitorCompleteSummary(view)
	*derived.CacheRate = 0
	*derived.Availability = 0
	derived.Summary.Available = 0
	summarySnapshotAssert(t, publicMonitorCompleteSummary(view), want)

	idle := clonePublicGroupMonitor(view)
	for i := range idle.Groups {
		group := &idle.Groups[i]
		group.Status, group.CacheSampleStatus = "idle", "insufficient"
		group.Buckets[0].Total, group.Buckets[0].SuccessCount, group.Buckets[0].FailureCount = 0, 0, 0
	}
	setPublicMonitorSummary(&idle, true)
	summarySnapshotAssert(t, publicMonitorCompleteSummary(idle), &PublicGroupMonitorLastCompleteSummary{
		UpdatedAt: at, GroupCount: 3, Summary: PublicGroupMonitorSummary{Total: 3, Idle: 3},
	})
}

func TestPublicMonitorSummarySnapshotRejectsForgedAndMixedCaptures(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	for _, test := range []struct {
		name   string
		mutate func(*PublicGroupMonitor)
	}{
		{"explicitly mixed", func(view *PublicGroupMonitor) { setPublicMonitorSummary(view, false) }},
		{"incomplete group", func(view *PublicGroupMonitor) { view.Groups[1].DataComplete = false }},
		{"incomplete bucket", func(view *PublicGroupMonitor) { view.Groups[1].Buckets[0].DataComplete = false }},
		{"different cutoff", func(view *PublicGroupMonitor) { view.Groups[1].UpdatedAt = at.Add(-time.Second) }},
		{"same cutoff different capture", func(view *PublicGroupMonitor) { view.Groups[1].collectedAt = at.Add(-time.Second) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			view := summarySnapshotCompleteView(inputs, at)
			test.mutate(&view)
			view.LastCompleteSummary = summarySnapshotWant(at.Add(time.Hour), 2)
			if got := publicMonitorCompleteSummary(view); got != nil {
				t.Fatalf("forged history or mixed captures became current summary: %+v", got)
			}
		})
	}
}

func TestPublicMonitorSummarySnapshotCacheKeepsOriginalFrameAcrossPartialFailures(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	original := summarySnapshotCompleteView(inputs, at)
	want := summarySnapshotWant(at, 2)
	service := &Service{}
	if !service.storePublicMonitorRevision(1, "90m", original, 0, inputs.scope) {
		t.Fatal("store original complete frame")
	}
	first := service.publicMonitorCache["1:90m"]
	partial := summarySnapshotAttempt(inputs, at.Add(time.Minute), 0)
	partial.Groups[0].SuccessCount, partial.Groups[0].Buckets[0].Total = 23, 23
	partial.Groups[0].Buckets[0].SuccessCount, partial.Groups[0].Buckets[0].FailureCount = 23, 0
	if !service.storePublicMonitorRevision(1, "90m", partial, 0, inputs.scope) {
		t.Fatal("store partial frame")
	}
	got, ok := service.cachedPublicMonitorSnapshot("1:90m", inputs.scope, 0, time.Now())
	if !ok || !got.Stale {
		t.Fatalf("mixed projection disappeared: %+v found=%v", got, ok)
	}
	summarySnapshotAssertUnknown(t, got)
	summarySnapshotAssert(t, got.LastCompleteSummary, want)
	if got.Groups[0].SuccessCount != 23 || !got.Groups[0].collectedAt.Equal(partial.UpdatedAt) || got.Groups[1].SuccessCount != original.Groups[1].SuccessCount || !got.Groups[1].collectedAt.Equal(at) {
		t.Fatalf("partial update lost independently completed group metrics/times: %+v", got.Groups)
	}

	for round := 0; round < 3; round++ {
		failed := summarySnapshotAttempt(inputs, at.Add(time.Duration(round+2)*time.Minute))
		if !service.storePublicMonitorRevision(1, "90m", failed, 0, inputs.scope) {
			t.Fatalf("store failed round %d", round)
		}
		got, ok = service.cachedPublicMonitorSnapshot("1:90m", inputs.scope, 0, time.Now())
		if !ok {
			t.Fatalf("failed round %d cleared history", round)
		}
		summarySnapshotAssertUnknown(t, got)
		summarySnapshotAssert(t, got.LastCompleteSummary, want)
		if got.Groups[0].SuccessCount != 23 || !got.Groups[0].collectedAt.Equal(partial.UpdatedAt) || !got.Groups[1].collectedAt.Equal(at) {
			t.Fatalf("failed round %d rewrote original group capture times: %+v", round, got.Groups)
		}
		entry := service.publicMonitorCache["1:90m"]
		if !entry.LastKnownUntil.Equal(first.RetainUntil) || !entry.LastKnownExpiresAt.Equal(first.ExpiresAt) {
			t.Fatalf("failed round %d renewed complete-frame retention/freshness", round)
		}
	}

	// A caller may edit both scalars and the summary struct without poisoning
	// the next reader's retained station frame.
	*got.LastCompleteSummary.Availability = 0
	*got.LastCompleteSummary.CacheRate = 0
	got.LastCompleteSummary.Summary.Available = 0
	got.LastCompleteSummary.UpdatedAt = time.Time{}
	again, ok := service.cachedPublicMonitorSnapshot("1:90m", inputs.scope, 0, time.Now())
	if !ok {
		t.Fatal("cache vanished after caller mutation")
	}
	summarySnapshotAssert(t, again.LastCompleteSummary, want)
}

func TestPublicMonitorSummarySnapshotNewCompleteReplacesHistoryAndOlderCannotRollBack(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	original := summarySnapshotCompleteView(inputs, at)
	service := &Service{}
	service.storePublicMonitorRevision(1, "90m", original, 0, inputs.scope)
	service.storePublicMonitorRevision(1, "90m", summarySnapshotAttempt(inputs, at.Add(time.Minute), 0), 0, inputs.scope)
	newer := summarySnapshotCompleteView(inputs, at.Add(3*time.Minute))
	for i := range newer.Groups {
		newer.Groups[i].Buckets[0].SuccessCount = newer.Groups[i].Buckets[0].Total
		newer.Groups[i].Buckets[0].FailureCount = 0
		newer.Groups[i].CacheRateReadTokens = newer.Groups[i].CacheRatePromptTokens
	}
	if !service.storePublicMonitorRevision(1, "90m", newer, 0, inputs.scope) {
		t.Fatal("store replacement complete frame")
	}
	got, ok := service.cachedPublicMonitorSnapshot("1:90m", inputs.scope, 0, time.Now())
	if !ok || !got.SummaryComplete || !publicMonitorHasCompleteData(got) || !got.UpdatedAt.Equal(newer.UpdatedAt) {
		t.Fatalf("new complete frame failed to replace mixed history: %+v found=%v", got, ok)
	}
	one := 1.0
	want := summarySnapshotWant(newer.UpdatedAt, 2)
	want.Availability, want.CacheRate = &one, &one
	summarySnapshotAssert(t, publicMonitorCompleteSummary(got), want)
	if got.LastCompleteSummary != nil {
		summarySnapshotAssert(t, got.LastCompleteSummary, want)
	}
	if service.storePublicMonitorRevision(1, "90m", original, 0, inputs.scope) {
		t.Fatal("older complete result was allowed to roll back the cache")
	}
	if !service.storePublicMonitorRevision(1, "90m", summarySnapshotAttempt(inputs, at.Add(4*time.Minute), 0), 0, inputs.scope) {
		t.Fatal("store subsequent partial frame")
	}
	after, ok := service.cachedPublicMonitorSnapshot("1:90m", inputs.scope, 0, time.Now())
	if !ok {
		t.Fatal("replacement frame disappeared")
	}
	summarySnapshotAssertUnknown(t, after)
	summarySnapshotAssert(t, after.LastCompleteSummary, want)

	// The retention helper has its own timestamp gate, independently from the
	// cache's publish ordering gate.
	retained := retainPublicMonitorSummary(summarySnapshotAttempt(inputs, at.Add(5*time.Minute)), got)
	retained = retainPublicMonitorSummary(retained, original)
	summarySnapshotAssert(t, retained.LastCompleteSummary, want)
}

func TestPublicMonitorSummarySnapshotColdRestoreWholeAndNewGroupKeepsWholeFrame(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	config, _ := monitorWindowConfigFor("90m")
	at := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Millisecond)
	original := summarySnapshotCompleteView(inputs, at)
	whole := persistenceSnapshot(t, inputs, original)
	store := &monitorGroupHistoryStore{rows: map[string]storage.RelayPublicMonitorSnapshot{inputs.scope: whole}}
	writer := &Service{publicMonitorSnapshotStore: store, publicMonitorScopes: map[uint]string{1: inputs.scope}}
	partial := summarySnapshotAttempt(inputs, at.Add(time.Hour), 0)
	partial.Groups[0].SuccessCount, partial.Groups[0].Buckets[0].Total = 29, 29
	partial.Groups[0].Buckets[0].SuccessCount, partial.Groups[0].Buckets[0].FailureCount = 29, 0
	writer.persistPublicMonitorGroups(context.Background(), inputs, config, 0, partial)
	if len(store.rows) != 2 {
		t.Fatalf("durable fixture should contain whole plus one completed group, got %d", len(store.rows))
	}

	for restart := 0; restart < 2; restart++ {
		t.Run(fmt.Sprintf("restart=%d", restart), func(t *testing.T) {
			service := &Service{publicMonitorSnapshotStore: store, publicMonitorScopes: map[uint]string{1: inputs.scope}}
			t.Cleanup(service.StopMonitorBackgroundWork)
			got, ok := service.restorePublicMonitorSnapshot(context.Background(), inputs, config, 0)
			if !ok || !got.Stale || got.Refreshing {
				t.Fatalf("cold mixed restoration failed: %+v found=%v", got, ok)
			}
			summarySnapshotAssertUnknown(t, got)
			summarySnapshotAssert(t, got.LastCompleteSummary, summarySnapshotWant(at, 2))
			if got.Groups[0].SuccessCount != 29 || !got.Groups[0].collectedAt.Equal(partial.UpdatedAt) || !got.Groups[1].collectedAt.Equal(at) {
				t.Fatalf("cold merge failed to retain actual per-group frames: %+v", got.Groups)
			}
			if !got.LastCompleteSummary.UpdatedAt.Equal(whole.SnapshotAt) {
				t.Fatal("newer independent group changed original whole-station summary time")
			}
			if len(service.monitorWindows) != 0 || len(service.usageCache) != 0 {
				t.Fatal("display-only summary restore manufactured private collection coverage")
			}
		})
	}
	if row := store.rows[inputs.scope]; row.SnapshotJSON != whole.SnapshotJSON || !row.SnapshotAt.Equal(whole.SnapshotAt) {
		t.Fatal("cold restoration rewrote the coherent durable frame")
	}
}

func TestPublicMonitorSummarySnapshotCloneOwnsOptionalMetricPointers(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	original := summarySnapshotAttempt(inputs, at.Add(time.Minute))
	original.LastCompleteSummary = summarySnapshotWant(at, 2)
	cloned := clonePublicGroupMonitor(original)
	if cloned.LastCompleteSummary == original.LastCompleteSummary || cloned.LastCompleteSummary.Availability == original.LastCompleteSummary.Availability || cloned.LastCompleteSummary.CacheRate == original.LastCompleteSummary.CacheRate {
		t.Fatal("cloned summary shares mutable pointers with original")
	}
	*cloned.LastCompleteSummary.Availability, *cloned.LastCompleteSummary.CacheRate = 0, 0
	cloned.LastCompleteSummary.GroupCount = 0
	cloned.LastCompleteSummary.Summary.Available = 0
	cloned.LastCompleteSummary.UpdatedAt = time.Time{}
	summarySnapshotAssert(t, original.LastCompleteSummary, summarySnapshotWant(at, 2))

	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var public map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &public); err != nil {
		t.Fatal(err)
	}
	if len(public["last_complete_summary"]) == 0 {
		t.Fatal("retained frame is missing from public JSON")
	}
	original.LastCompleteSummary = nil
	encoded, err = json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	public = nil
	if err := json.Unmarshal(encoded, &public); err != nil {
		t.Fatal(err)
	}
	if _, present := public["last_complete_summary"]; present {
		t.Fatal("absent history should remain omitted for cold/legacy responses")
	}
}

func TestPublicMonitorSummarySnapshotDerivesIdentityAndClonesGroupIDs(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	complete := summarySnapshotCompleteView(inputs, at)
	summary := publicMonitorCompleteSummary(complete)
	if summary == nil {
		t.Fatal("complete frame did not derive summary identity")
	}
	if summary.StationID != complete.StationID || summary.Range != complete.Range || summary.ConfigurationKey != complete.ConfigurationKey || !reflect.DeepEqual(summary.GroupIDs, []int64{42, 43}) {
		t.Fatalf("derived summary lost exact monitoring identity: %+v", summary)
	}
	attempt := summarySnapshotAttempt(inputs, at.Add(time.Minute))
	if !validPublicMonitorSummary(attempt, summary) {
		t.Fatal("derived summary identity was not accepted in matching scope")
	}
	attempt.LastCompleteSummary = summary
	cloned := clonePublicGroupMonitor(attempt)
	if cloned.LastCompleteSummary == nil || !reflect.DeepEqual(cloned.LastCompleteSummary.GroupIDs, summary.GroupIDs) {
		t.Fatal("cloned history lost original monitored group IDs")
	}
	if &cloned.LastCompleteSummary.GroupIDs[0] == &summary.GroupIDs[0] {
		t.Fatal("cloned history aliases monitored group ID backing array")
	}
	cloned.LastCompleteSummary.GroupIDs[0]++
	if !reflect.DeepEqual(summary.GroupIDs, []int64{42, 43}) || !validPublicMonitorSummary(attempt, summary) {
		t.Fatal("editing cloned group IDs poisoned the original retained summary")
	}
	fresh := publicMonitorCompleteSummary(complete)
	fresh.GroupIDs[1]++
	again := publicMonitorCompleteSummary(complete)
	if !reflect.DeepEqual(again.GroupIDs, []int64{42, 43}) || complete.Groups[1].ExternalID != 43 {
		t.Fatal("derived group ID backing storage leaked into source frame or later derivations")
	}
}

func TestPublicMonitorSummarySnapshotRejectsInjectedHistoryIdentity(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	complete := summarySnapshotCompleteView(inputs, at)
	for _, test := range []struct {
		name   string
		mutate func(*PublicGroupMonitorLastCompleteSummary)
	}{
		{"station", func(summary *PublicGroupMonitorLastCompleteSummary) { summary.StationID++ }},
		{"range", func(summary *PublicGroupMonitorLastCompleteSummary) { summary.Range = "24h" }},
		{"private configuration", func(summary *PublicGroupMonitorLastCompleteSummary) {
			summary.ConfigurationKey = publicMonitorConfigurationKey("injected-private-scope")
		}},
		{"missing configuration", func(summary *PublicGroupMonitorLastCompleteSummary) { summary.ConfigurationKey = "" }},
		{"different group IDs", func(summary *PublicGroupMonitorLastCompleteSummary) { summary.GroupIDs[1]++ }},
		{"duplicate group IDs", func(summary *PublicGroupMonitorLastCompleteSummary) { summary.GroupIDs[1] = summary.GroupIDs[0] }},
		{"missing group IDs", func(summary *PublicGroupMonitorLastCompleteSummary) { summary.GroupIDs = nil }},
		{"incomplete group IDs", func(summary *PublicGroupMonitorLastCompleteSummary) { summary.GroupIDs = summary.GroupIDs[:1] }},
	} {
		t.Run(test.name, func(t *testing.T) {
			injected := publicMonitorCompleteSummary(complete)
			if injected == nil {
				t.Fatal("complete frame did not derive injection fixture")
			}
			test.mutate(injected)
			attempt := summarySnapshotAttempt(inputs, at.Add(time.Minute))
			if validPublicMonitorSummary(attempt, injected) {
				t.Fatalf("history with mismatched %s passed identity validation: %+v", test.name, injected)
			}
			// Validate both positions: history provided by the new projection and
			// history borrowed from a previous incomplete projection.
			attempt.LastCompleteSummary = injected
			if got := retainPublicMonitorSummary(attempt, PublicGroupMonitor{}); got.LastCompleteSummary != nil {
				t.Fatalf("new projection displayed injected %s history: %+v", test.name, got.LastCompleteSummary)
			}
			previous := summarySnapshotAttempt(inputs, at.Add(time.Minute))
			previous.LastCompleteSummary = injected
			attempt = summarySnapshotAttempt(inputs, at.Add(2*time.Minute))
			if got := retainPublicMonitorSummary(attempt, previous); got.LastCompleteSummary != nil {
				t.Fatalf("previous incomplete projection supplied injected %s history: %+v", test.name, got.LastCompleteSummary)
			}
		})
	}

	// A monitored set is an identity set; presentation order is irrelevant.
	history := publicMonitorCompleteSummary(complete)
	history.GroupIDs[0], history.GroupIDs[1] = history.GroupIDs[1], history.GroupIDs[0]
	attempt := summarySnapshotAttempt(inputs, at.Add(time.Minute))
	attempt.Groups[0], attempt.Groups[1] = attempt.Groups[1], attempt.Groups[0]
	if !validPublicMonitorSummary(attempt, history) {
		t.Fatal("same monitored ID set was rejected after presentation reorder")
	}
	attempt.LastCompleteSummary = history
	summarySnapshotAssert(t, retainPublicMonitorSummary(attempt, PublicGroupMonitor{}).LastCompleteSummary, summarySnapshotWant(at, 2))
}

func TestPublicMonitorSummarySnapshotColdFrameAcceptsMatchingHistoricalIdentity(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	complete := summarySnapshotCompleteView(inputs, at)
	history := publicMonitorCompleteSummary(complete)
	config, _ := monitorWindowConfigFor("90m")
	cold := coldPublicMonitor(inputs, config)
	if !cold.UpdatedAt.IsZero() {
		t.Fatal("cold fixture unexpectedly has a completed frame time")
	}
	if !validPublicMonitorSummary(cold, history) {
		t.Fatal("matching historical identity was rejected merely because the current frame has no timestamp")
	}
	cold.LastCompleteSummary = history
	retained := retainPublicMonitorSummary(cold, PublicGroupMonitor{})
	summarySnapshotAssert(t, retained.LastCompleteSummary, summarySnapshotWant(at, 2))
	summarySnapshotAssertUnknown(t, retained)
	if !retained.UpdatedAt.IsZero() {
		t.Fatal("historical summary manufactured a completed cold current frame time")
	}
	cold.LastCompleteSummary = nil
	borrowed := retainPublicMonitorSummary(cold, complete)
	summarySnapshotAssert(t, borrowed.LastCompleteSummary, summarySnapshotWant(at, 2))
	summarySnapshotAssertUnknown(t, borrowed)
	if !borrowed.UpdatedAt.IsZero() || borrowed.LastCompleteSummary == history {
		t.Fatal("cold history either rewrote current time or borrowed mutable summary ownership")
	}
}

func TestPublicMonitorSummarySnapshotRetentionRequiresSameStationRangeAndMonitorScope(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	previous := summarySnapshotCompleteView(inputs, at)
	for _, test := range []struct {
		name   string
		mutate func(*PublicGroupMonitor)
	}{
		{"station", func(view *PublicGroupMonitor) { view.StationID++ }},
		{"range", func(view *PublicGroupMonitor) { view.Range = "24h" }},
		{"source scope", func(view *PublicGroupMonitor) {
			view.ConfigurationKey = publicMonitorConfigurationKey("other source or credential")
		}},
		{"missing configuration identity", func(view *PublicGroupMonitor) { view.ConfigurationKey = "" }},
		{"different monitored set", func(view *PublicGroupMonitor) { view.Groups[1].ExternalID++ }},
		{"removed monitored group", func(view *PublicGroupMonitor) { view.Groups = view.Groups[:1] }},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := summarySnapshotAttempt(inputs, at.Add(time.Minute))
			test.mutate(&candidate)
			got := retainPublicMonitorSummary(candidate, previous)
			if got.LastCompleteSummary != nil {
				t.Fatalf("history crossed %s: %+v", test.name, got.LastCompleteSummary)
			}
		})
	}

	// Presentation and ordering do not change the private monitoring scope.
	candidate := summarySnapshotAttempt(inputs, at.Add(time.Minute))
	candidate.StationName = "Renamed station"
	candidate.Groups[0].Name, candidate.Groups[0].RateMultiplier = "Renamed group", 2
	candidate.Groups[0], candidate.Groups[1] = candidate.Groups[1], candidate.Groups[0]
	got := retainPublicMonitorSummary(candidate, previous)
	summarySnapshotAssert(t, got.LastCompleteSummary, summarySnapshotWant(at, 2))

	// Cache writes must also isolate history, rather than inheriting an old
	// summary simply because station/range map keys are the same.
	service := &Service{}
	service.storePublicMonitorRevision(1, "90m", previous, 0, inputs.scope)
	otherScope := "different-source-private-scope"
	service.storePublicMonitorRevision(1, "90m", summarySnapshotAttempt(inputs, at.Add(time.Minute)), 0, otherScope)
	isolated, ok := service.cachedPublicMonitorSnapshot("1:90m", otherScope, 0, time.Now())
	if !ok || isolated.LastCompleteSummary != nil {
		t.Fatalf("cache retained a prior source summary: %+v found=%v", isolated, ok)
	}
}

func TestPublicMonitorSummarySnapshotDoesNotManufactureHistoryFromIndependentGroups(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	for _, forgedComplete := range []bool{false, true} {
		t.Run(fmt.Sprintf("claimed_complete=%v", forgedComplete), func(t *testing.T) {
			mixed := summarySnapshotCompleteView(inputs, at)
			mixed.SummaryComplete = forgedComplete
			mixed.Groups[1].collectedAt = at.Add(-time.Minute)
			mixed.LastCompleteSummary = nil
			failed := summarySnapshotAttempt(inputs, at.Add(time.Minute))
			got := retainPublicMonitorSummary(failed, mixed)
			if got.LastCompleteSummary != nil {
				t.Fatalf("independent group captures manufactured historical summary: %+v", got.LastCompleteSummary)
			}
		})
	}
}

func TestPublicMonitorSummarySnapshotDurableRestoreIsolatesSourceRangeAndMonitoredSet(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	whole := persistenceSnapshot(t, inputs, summarySnapshotCompleteView(inputs, at))
	store := &monitorGroupHistoryStore{rows: map[string]storage.RelayPublicMonitorSnapshot{inputs.scope: whole}}
	for _, kind := range []string{"station", "range", "source", "credential", "monitor set"} {
		t.Run(kind, func(t *testing.T) {
			changed := inputs
			changed.groups = append([]storage.RelayGroup(nil), inputs.groups...)
			config, _ := monitorWindowConfigFor("90m")
			switch kind {
			case "station":
				changed.station.ID++
			case "range":
				config, _ = monitorWindowConfigFor("24h")
			case "source":
				changed.station.BaseURL = "https://different-offline.invalid"
			case "credential":
				changed.station.APIKeyCipher = "different-encrypted-fixture"
			case "monitor set":
				changed.groups = changed.groups[:1]
			}
			changed.scope = publicMonitorScope(changed.station, changed.groups)
			service := &Service{publicMonitorSnapshotStore: store, publicMonitorScopes: map[uint]string{changed.station.ID: changed.scope}}
			t.Cleanup(service.StopMonitorBackgroundWork)
			if got, ok := service.restorePublicMonitorSnapshot(context.Background(), changed, config, 0); ok || got.LastCompleteSummary != nil {
				t.Fatalf("durable summary crossed %s: %+v found=%v", kind, got, ok)
			}
		})
	}
}

func TestPublicMonitorSummarySnapshotColdRestoreGroupsOnlyHasNoInventedStationHistory(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	config, _ := monitorWindowConfigFor("90m")
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	store := &monitorGroupHistoryStore{}
	writer := &Service{publicMonitorSnapshotStore: store, publicMonitorScopes: map[uint]string{1: inputs.scope}}
	// Independent group rows may have the same window cutoff (notably for
	// yesterday) while their actual collection times remain different.
	partial := summarySnapshotCompleteView(inputs, at)
	partial.SummaryComplete = false
	partial.Groups[1].collectedAt = at.Add(time.Minute)
	writer.persistPublicMonitorGroups(context.Background(), inputs, config, 0, partial)
	service := &Service{publicMonitorSnapshotStore: store, publicMonitorScopes: map[uint]string{1: inputs.scope}}
	t.Cleanup(service.StopMonitorBackgroundWork)
	got, ok := service.restorePublicMonitorSnapshot(context.Background(), inputs, config, 0)
	if !ok || !got.Stale {
		t.Fatalf("group-only restore failed: %+v found=%v", got, ok)
	}
	summarySnapshotAssertUnknown(t, got)
	if got.LastCompleteSummary != nil {
		t.Fatalf("independent durable groups manufactured a historical station summary: %+v", got.LastCompleteSummary)
	}
}

func TestPublicMonitorSummarySnapshotRestoreRejectsExplicitMixedWholeButAcceptsLegacyFlagOmission(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	config, _ := monitorWindowConfigFor("90m")
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	view := summarySnapshotCompleteView(inputs, at)
	view.LastCompleteSummary = summarySnapshotWant(at.Add(time.Minute), 2)
	view.SummaryComplete = false
	row := persistenceSnapshot(t, inputs, view)
	if got, ok := decodePersistedPublicMonitorSnapshot(row, inputs, config, time.Now().UTC()); ok {
		t.Fatalf("explicitly mixed durable frame was promoted by its forged history: %+v", got)
	}

	view.SummaryComplete, view.LastCompleteSummary = true, nil
	row = persistenceSnapshot(t, inputs, view)
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(row.SnapshotJSON), &payload); err != nil {
		t.Fatal(err)
	}
	delete(payload, "summary_complete")
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	row.SnapshotJSON = string(encoded)
	got, ok := decodePersistedPublicMonitorSnapshot(row, inputs, config, time.Now().UTC())
	if !ok || !got.SummaryComplete {
		t.Fatalf("legacy complete v1 record without the flag stopped restoring: %+v found=%v", got, ok)
	}
	summarySnapshotAssert(t, publicMonitorCompleteSummary(got), summarySnapshotWant(at, 2))
}

// Embed the existing in-memory store so the legacy candidate path can be
// exercised without changing existing fixtures or touching a real database.
type summarySnapshotLegacyStore struct {
	monitorGroupHistoryStore
	candidates     []storage.RelayPublicMonitorSnapshot
	candidateReads int
}

func (store *summarySnapshotLegacyStore) PublicMonitorSnapshotCandidates(_ context.Context, stationID uint, rangeKey string, _ time.Time) ([]storage.RelayPublicMonitorSnapshot, error) {
	store.candidateReads++
	var rows []storage.RelayPublicMonitorSnapshot
	for _, row := range store.candidates {
		if row.RelayStationID == stationID && row.RangeKey == rangeKey {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func TestPublicMonitorSummarySnapshotLegacyCandidateDistinguishesMissingAndFalseCompleteFlag(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	config, _ := monitorWindowConfigFor("90m")
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	legacyScope := legacyPublicMonitorScope(inputs.station, inputs.groups)
	view := summarySnapshotCompleteView(inputs, at)
	view.ConfigurationKey = publicMonitorConfigurationKey(legacyScope)
	for _, explicitFalse := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit_false=%v", explicitFalse), func(t *testing.T) {
			row := persistenceSnapshot(t, inputs, view)
			row.ScopeHash = legacyScope
			var payload map[string]json.RawMessage
			if err := json.Unmarshal([]byte(row.SnapshotJSON), &payload); err != nil {
				t.Fatal(err)
			}
			if explicitFalse {
				payload["summary_complete"] = json.RawMessage("false")
			} else {
				delete(payload, "summary_complete")
			}
			encoded, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			row.SnapshotJSON = string(encoded)
			store := &summarySnapshotLegacyStore{candidates: []storage.RelayPublicMonitorSnapshot{row}}
			service := &Service{publicMonitorSnapshotStore: store}
			got, ok := service.restoreLegacyPublicMonitorSnapshot(context.Background(), inputs, config)
			if explicitFalse {
				if ok || got.LastCompleteSummary != nil {
					t.Fatalf("explicitly mixed legacy candidate was restored: %+v found=%v", got, ok)
				}
				return
			}
			if !ok || !got.SummaryComplete || got.ConfigurationKey != publicMonitorConfigurationKey(inputs.scope) {
				t.Fatalf("legacy candidate without explicit completeness flag failed recovery: %+v found=%v", got, ok)
			}
			summarySnapshotAssert(t, publicMonitorCompleteSummary(got), summarySnapshotWant(at, 2))
		})
	}
}

func TestPublicMonitorDurableStatisticsDoNotRestoreLegacyAggregateSummary(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	config, _ := monitorWindowConfigFor("90m")
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	legacyScope := legacyPublicMonitorScope(inputs.station, inputs.groups)
	view := summarySnapshotCompleteView(inputs, at)
	view.ConfigurationKey = publicMonitorConfigurationKey(legacyScope)
	row := persistenceSnapshot(t, inputs, view)
	row.ScopeHash = legacyScope
	store := &summarySnapshotLegacyStore{candidates: []storage.RelayPublicMonitorSnapshot{row}}
	service := &Service{
		publicMonitorSnapshotStore: store,
		monitorStatisticsStore:     &monitorStatisticsMemoryStore{},
		publicMonitorScopes:        map[uint]string{inputs.station.ID: inputs.scope},
	}
	got, found := service.restorePublicMonitorSnapshot(context.Background(), inputs, config, 0)
	if found || got.SummaryComplete || got.Summary.Total != 0 {
		t.Fatalf("legacy aggregate from pre-filter semantics was restored as current: found=%v summary=%+v", found, got.Summary)
	}
	if store.candidateReads != 0 {
		t.Fatalf("statistics-mode restore inspected %d legacy aggregate candidate batches", store.candidateReads)
	}
}

func TestPublicMonitorSummarySnapshotPersistsOnlyRealCompleteFrames(t *testing.T) {
	inputs := summarySnapshotInputs(t, 2)
	config, _ := monitorWindowConfigFor("90m")
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	original := summarySnapshotCompleteView(inputs, at)
	store := &monitorGroupHistoryStore{}
	service := &Service{publicMonitorSnapshotStore: store, publicMonitorScopes: map[uint]string{1: inputs.scope}}
	if !service.storePublicMonitorRevision(1, "90m", original, 0, inputs.scope) {
		t.Fatal("publish original frame")
	}
	service.persistPublicMonitorSnapshot(context.Background(), inputs, config, 0, original)
	whole, ok := store.rows[inputs.scope]
	if !ok {
		t.Fatal("complete frame was not persisted")
	}
	partial := summarySnapshotAttempt(inputs, at.Add(time.Minute), 0)
	service.storePublicMonitorRevision(1, "90m", partial, 0, inputs.scope)
	mixed, ok := service.cachedPublicMonitorSnapshot("1:90m", inputs.scope, 0, time.Now())
	if !ok {
		t.Fatal("missing mixed projection")
	}
	summarySnapshotAssertUnknown(t, mixed)
	summarySnapshotAssert(t, mixed.LastCompleteSummary, summarySnapshotWant(at, 2))
	service.persistPublicMonitorSnapshot(context.Background(), inputs, config, 0, mixed)
	service.persistPublicMonitorSnapshot(context.Background(), inputs, config, 0, partial)
	service.persistPublicMonitorGroups(context.Background(), inputs, config, 0, partial)
	if row := store.rows[inputs.scope]; !reflect.DeepEqual(row, whole) {
		t.Fatal("retained history promoted an incomplete frame to the durable whole-station row")
	}
	if len(store.rows) != 2 {
		t.Fatalf("only whole frame and genuinely completed new group may persist, got %d rows", len(store.rows))
	}

	// Even a caller claiming summary_complete=true cannot persist a frame whose
	// groups were collected independently; history is display-only authority.
	forged := summarySnapshotCompleteView(inputs, at.Add(2*time.Minute))
	forged.Groups[1].collectedAt = at
	forged.LastCompleteSummary = summarySnapshotWant(at, 2)
	service.storePublicMonitorRevision(1, "90m", forged, 0, inputs.scope)
	service.persistPublicMonitorSnapshot(context.Background(), inputs, config, 0, forged)
	if row := store.rows[inputs.scope]; !reflect.DeepEqual(row, whole) {
		t.Fatal("forged mixed summary replaced durable coherent station frame")
	}
}
