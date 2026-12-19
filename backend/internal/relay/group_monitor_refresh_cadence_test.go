package relay

import (
	"testing"
	"time"
)

func TestPublicMonitorRefreshDelayAvoidsImmediateLongWindowRescans(t *testing.T) {
	cases := []struct {
		name     string
		rangeKey string
		elapsed  time.Duration
		want     time.Duration
	}{
		{name: "90m stays responsive", rangeKey: "90m", elapsed: 20 * time.Minute, want: publicMonitorRefreshAhead},
		{name: "yesterday gets late-arrival interval", rangeKey: "yesterday", elapsed: time.Minute, want: publicMonitorYesterdayRefresh},
		{name: "yesterday slow scan uses longer interval", rangeKey: "yesterday", elapsed: 45 * time.Minute, want: 45 * time.Minute},
		{name: "short 24h scan keeps retry floor", rangeKey: "24h", elapsed: time.Second, want: publicMonitorRefreshRetry},
		{name: "long 24h scan avoids restart", rangeKey: "24h", elapsed: 12 * time.Minute, want: 12 * time.Minute},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := publicMonitorRefreshDelay(test.rangeKey, test.elapsed); got != test.want {
				t.Fatalf("refresh delay=%v, want %v", got, test.want)
			}
		})
	}
}

func TestPublicMonitorYesterdayRefreshCrossesMidnightWithoutLongCooldown(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	previousLocal := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = previousLocal })

	oldDayNow := time.Date(2026, 12, 15, 23, 55, 0, 0, loc)
	oldConfig := monitorWindowConfigAt(oldDayNow, monitorWindowConfig{key: "yesterday"})
	newDayNow := oldDayNow.Add(10 * time.Minute)
	if current := monitorWindowConfigAt(newDayNow, monitorWindowConfig{key: "yesterday"}); current.calendarStart.Equal(oldConfig.calendarStart) {
		t.Fatal("new local day unexpectedly has the same calendar start")
	}
	got := publicMonitorRefreshDelayForWindow("yesterday", 45*time.Minute, oldConfig, newDayNow, false)
	if got != publicMonitorRefreshRetry {
		t.Fatalf("refresh delay after midnight=%v, want %v", got, publicMonitorRefreshRetry)
	}
}

func TestPublicMonitorIncompleteYesterdayUsesRecoveryCadence(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, loc)
	scanned := monitorWindowConfigAt(now, monitorWindowConfig{key: "yesterday"})
	for _, elapsed := range []time.Duration{time.Minute, 20 * time.Minute} {
		got := publicMonitorRefreshDelayForWindow("yesterday", elapsed, scanned, now, false)
		want := max(publicMonitorRefreshRetry, elapsed)
		if got != want {
			t.Fatalf("incomplete refresh delay for elapsed %v=%v, want %v", elapsed, got, want)
		}
	}
	got := publicMonitorRefreshDelayForWindow("yesterday", time.Minute, scanned, now, true)
	if got != publicMonitorYesterdayRefresh {
		t.Fatalf("complete refresh delay=%v, want late-arrival interval %v", got, publicMonitorYesterdayRefresh)
	}
}
