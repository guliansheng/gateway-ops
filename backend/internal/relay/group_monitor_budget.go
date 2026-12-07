package relay

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

const (
	monitorBackgroundActiveBudget     = 5 * time.Minute
	monitorBackgroundAdmissionTimeout = time.Minute
)

var (
	errMonitorActiveBudget     = errors.New("monitor active collection budget exhausted")
	errMonitorAdmissionTimeout = errors.New("monitor admission made no progress before deadline")
)

type monitorScanBudgetKey struct{}
type monitorScanLimitsKey struct{}

// Internal limits are copied into each scan, never shared between log types or
// exposed as public request parameters. Foreground callers keep their old wall limit.
type monitorScanLimits struct {
	active    time.Duration
	admission time.Duration
}

type monitorScanBudget struct {
	limits   monitorScanLimits
	activeNS atomic.Int64
	gateNS   atomic.Int64
	httpNS   atomic.Int64
}

func newMonitorScanBudget(ctx context.Context) (context.Context, *monitorScanBudget) {
	limits := monitorScanLimits{}
	if monitorIsBackgroundCollection(ctx) {
		limits = monitorScanLimits{active: monitorBackgroundActiveBudget, admission: monitorBackgroundAdmissionTimeout}
		if override, ok := ctx.Value(monitorScanLimitsKey{}).(monitorScanLimits); ok {
			limits = override
		}
	}
	budget := &monitorScanBudget{limits: limits}
	return context.WithValue(ctx, monitorScanBudgetKey{}, budget), budget
}

func monitorBudgetFor(ctx context.Context) *monitorScanBudget {
	budget, _ := ctx.Value(monitorScanBudgetKey{}).(*monitorScanBudget)
	return budget
}

func (b *monitorScanBudget) remaining() time.Duration {
	if b == nil || b.limits.active <= 0 {
		return monitorPageTimeout
	}
	return b.limits.active - time.Duration(b.activeNS.Load())
}

func (b *monitorScanBudget) check() error {
	if b != nil && b.limits.active > 0 && b.remaining() <= 0 {
		return errMonitorActiveBudget
	}
	return nil
}

func (b *monitorScanBudget) addActive(start time.Time) {
	if b != nil {
		b.activeNS.Add(int64(time.Since(start)))
	}
}

// Only actual admission waiting is excluded from active collection cost. It is
// still bounded by both a per-admission no-progress limit and the scan wall limit.
func (s *Service) acquireMonitorPage(ctx context.Context, endpoint, key string) (func(), error) {
	budget := monitorBudgetFor(ctx)
	if err := budget.check(); err != nil {
		return nil, err
	}
	gateCtx := ctx
	cancel := func() {}
	if budget != nil && budget.limits.admission > 0 {
		gateCtx, cancel = context.WithTimeout(ctx, budget.limits.admission)
	}
	defer cancel()
	started := time.Now()
	release, err := s.acquireAdminRead(gateCtx, endpoint, key)
	if budget != nil {
		budget.gateNS.Add(int64(time.Since(started)))
	}
	if err != nil && ctx.Err() == nil && errors.Is(gateCtx.Err(), context.DeadlineExceeded) {
		return nil, errMonitorAdmissionTimeout
	}
	return release, err
}
