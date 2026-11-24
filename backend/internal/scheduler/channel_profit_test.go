package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/channelstats"
)

type profitCheckFixture struct {
	calls     int
	rangeName string
	deadline  time.Time
	err       error
	run       func()
}

func (f *profitCheckFixture) CheckProfitAlerts(ctx context.Context, rangeName string) (channelstats.ProfitAlertCheck, error) {
	f.calls++
	f.rangeName = rangeName
	f.deadline, _ = ctx.Deadline()
	if f.run != nil {
		f.run()
	}
	return channelstats.ProfitAlertCheck{Range: rangeName}, f.err
}
func TestChannelProfitSchedulerChecksTodayWithoutPageVisitAndGuardsOverlap(t *testing.T) {
	if channelProfitCheckInterval != "@every 5m" {
		t.Fatalf("unexpected automatic interval %q", channelProfitCheckInterval)
	}
	f := &profitCheckFixture{}
	s := &Scheduler{channelProfit: f}
	f.run = func() { s.runChannelProfitAlerts() }
	before := time.Now()
	s.runChannelProfitAlerts()
	if f.calls != 1 || f.rangeName != "today" || f.deadline.Before(before.Add(3*time.Minute)) || f.deadline.After(time.Now().Add(4*time.Minute)) {
		t.Fatalf("calls=%d range=%s deadline=%v", f.calls, f.rangeName, f.deadline)
	}
	if s.channelProfitRunning.Load() {
		t.Fatal("running guard not released")
	}
	f.err = errors.New("offline stats error")
	s.runChannelProfitAlerts()
	if f.calls != 2 || s.channelProfitRunning.Load() {
		t.Fatal("error kept running guard")
	}
	(&Scheduler{}).runChannelProfitAlerts()
}
