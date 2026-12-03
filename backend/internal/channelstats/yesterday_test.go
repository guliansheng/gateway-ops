package channelstats

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestYesterdayBoundsUseCalendarDayAndKeepRolling24Hours(t *testing.T) {
	for _, test := range []struct {
		name, zone string
		now string
		hours time.Duration
	}{
		{"month boundary", "Asia/Shanghai", "2026-12-01 15:45", 24},
		{"year boundary", "Asia/Kolkata", "2027-01-01 15:45", 24},
		{"spring DST", "America/New_York", "2026-03-09 15:45", 23},
		{"fall DST", "America/New_York", "2026-11-02 15:45", 25},
	} {
		t.Run(test.name, func(t *testing.T) {
			loc, err := time.LoadLocation(test.zone)
			if err != nil { t.Fatal(err) }
			now, err := time.ParseInLocation("2006-01-02 15:04", test.now, loc)
			if err != nil { t.Fatal(err) }
			since, until, name := BoundsAt(now, "yesterday")
			midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
			if name != "yesterday" || !until.Equal(midnight) || !since.Equal(midnight.AddDate(0, 0, -1)) || until.Sub(since) != test.hours*time.Hour {
				t.Fatalf("yesterday = %v..%v (%v), name=%s", since, until, until.Sub(since), name)
			}
			rolling, end, label := BoundsAt(now, "24h")
			if label != "24h" || !end.IsZero() || now.Sub(rolling) != 24*time.Hour || rolling.Equal(since) {
				t.Fatalf("24h semantics changed: %v..%v name=%s", rolling, end, label)
			}
			if !ValidRange("yesterday") { t.Fatal("yesterday rejected by mutation parser") }
		})
	}
}

func TestYesterdayStatisticsKeepExactScopeAndLocalCutoff(t *testing.T) {
	f := newStatisticsFixture()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil { t.Fatal(err) }
	f.now = time.Date(2026, 3, 9, 12, 30, 0, 0, loc)
	svc := f.service(nil)
	defer svc.StopStatisticsBackgroundWork()
	ctx := context.Background()
	inputs, err := svc.prepareStatistics(ctx, "yesterday")
	if err != nil { t.Fatal(err) }
	if inputs.until.Sub(inputs.since) != 23*time.Hour { t.Fatalf("DST interval=%v", inputs.until.Sub(inputs.since)) }
	view, err := svc.collectStatistics(ctx, inputs)
	if err != nil { t.Fatal(err) }
	if view.Range != "yesterday" || view.RangeEnd == nil || !view.RangeEnd.Equal(inputs.until) || view.RangeStart == nil || !view.RangeStart.Equal(inputs.since) { t.Fatalf("snapshot bounds=%+v", view) }
	f.mu.Lock()
	consumptionEnd, rechargeEnd := f.consumptionUntil, f.rechargeUntil
	usageBounds := f.intervals[0]
	f.mu.Unlock()
	if !consumptionEnd.Equal(inputs.until.Add(-time.Nanosecond)) || !rechargeEnd.Equal(consumptionEnd) || !usageBounds[0].Equal(inputs.since) || !usageBounds[1].Equal(inputs.until) {
		t.Fatalf("cutoffs consumption=%v recharge=%v usage=%v", consumptionEnd, rechargeEnd, usageBounds)
	}
	if !validStatisticsSnapshot(view, inputs, f.clock()) { t.Fatal("valid yesterday snapshot rejected") }
	body, err := json.Marshal(view)
	if err != nil { t.Fatal(err) }
	row := &storage.ChannelStatisticsSnapshot{RangeKey: "yesterday", ScopeHash: inputs.scope, SnapshotVersion: 1, SnapshotAt: *view.UpdatedAt, SnapshotJSON: string(body)}
	if _, ok := decodeStatisticsSnapshot(row, inputs, f.clock()); !ok { t.Fatal("same-day persisted yesterday rejected") }
	for _, name := range []string{"today", "24h", "7d", "all"} {
		other, err := svc.prepareStatistics(ctx, name)
		if err != nil { t.Fatal(err) }
		if other.key == inputs.key || other.scope == inputs.scope { t.Fatalf("scope collision with %s", name) }
		if _, ok := decodeStatisticsSnapshot(row, other, f.clock()); ok { t.Fatalf("yesterday restored as %s", name) }
	}
	f.advance(2*time.Hour)
	sameDay, err := svc.prepareStatistics(ctx, "yesterday")
	if err != nil || sameDay.key != inputs.key { t.Fatalf("same day scope changed: %s != %s err=%v", sameDay.key, inputs.key, err) }
	// Rollover invalidates the day even while stored projections can still be recent.
	f.advance(24*time.Hour)
	nextDay, err := svc.prepareStatistics(ctx, "yesterday")
	if err != nil { t.Fatal(err) }
	if nextDay.key == inputs.key || nextDay.scope == inputs.scope { t.Fatal("yesterday scope survived midnight rollover") }
	if _, ok := decodeStatisticsSnapshot(row, nextDay, f.clock()); ok { t.Fatal("previous calendar day restored into new yesterday") }
	wrongEnd := view
	today := inputs.until.Add(time.Hour)
	wrongEnd.RangeEnd = &today
	if validStatisticsSnapshot(wrongEnd, inputs, *view.UpdatedAt) { t.Fatal("snapshot including today was accepted") }
}
