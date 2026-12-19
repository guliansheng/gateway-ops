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
	pages    atomic.Int64
	rows     atomic.Int64
	bytes    atomic.Int64
}

func withMonitorScanBudget(ctx context.Context) (context.Context, *monitorScanBudget) {
	if existing := monitorBudgetFor(ctx); existing != nil {
		return ctx, existing
	}
	budget := &monitorScanBudget{}
	if monitorIsBackgroundCollection(ctx) {
		budget.limits = monitorScanLimits{active: monitorBackgroundActiveBudget, admission: monitorBackgroundAdmissionTimeout}
		if override, ok := ctx.Value(monitorScanLimitsKey{}).(monitorScanLimits); ok {
			budget.limits = override
		}
	}
	return context.WithValue(ctx, monitorScanBudgetKey{}, budget), budget
}

func newMonitorScanBudget(ctx context.Context) (context.Context, *monitorScanBudget) {
	if existing := monitorBudgetFor(ctx); existing != nil {
		return ctx, existing
	}
	return withMonitorScanBudget(ctx)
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

// Check before selecting more work or entering the shared admission queue.
// claimPage still reserves atomically after admission, including prefetch races.
func (b *monitorScanBudget) checkNextPage() error {
	if err := b.check(); err != nil {
		return err
	}
	if b != nil && b.limits.admission > 0 && b.pages.Load() >= monitorBackgroundMaxPages {
		return errMonitorPaginationLimit
	}
	return nil
}

func (b *monitorScanBudget) claimPage() error {
	if b == nil || b.limits.admission <= 0 {
		return nil
	}
	for {
		current := b.pages.Load()
		if current >= monitorBackgroundMaxPages {
			return errMonitorPaginationLimit
		}
		if b.pages.CompareAndSwap(current, current+1) {
			return nil
		}
	}
}

func (b *monitorScanBudget) claimRows(count int) error {
	if b == nil || b.limits.admission <= 0 || count <= 0 {
		return nil
	}
	for {
		current := b.rows.Load()
		if int64(count) > int64(monitorStationShardEvents)-current {
			return errMonitorPaginationLimit
		}
		if b.rows.CompareAndSwap(current, current+int64(count)) {
			return nil
		}
	}
}

func (b *monitorScanBudget) claimBytes(events []monitorEvent) error {
	if b == nil || b.limits.admission <= 0 {
		return nil
	}
	var count int64
	for _, event := range events {
		count += int64(monitorEventBytes(event))
	}
	for {
		current := b.bytes.Load()
		if count > int64(monitorStationShardBytes)-current {
			return errMonitorPaginationLimit
		}
		if b.bytes.CompareAndSwap(current, current+count) {
			return nil
		}
	}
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
	if err := budget.checkNextPage(); err != nil {
		return nil, err
	}
	gateCtx := ctx
	cancel := func() {}
	if budget != nil && budget.limits.admission > 0 {
		gateCtx, cancel = context.WithTimeout(ctx, budget.limits.admission)
	}
	defer cancel()
	started := time.Now()
	release, err := s.acquireAdminRead(withMonitorAdminRead(gateCtx), endpoint, key)
	if budget != nil {
		budget.gateNS.Add(int64(time.Since(started)))
	}
	if err != nil && ctx.Err() == nil && errors.Is(gateCtx.Err(), context.DeadlineExceeded) {
		return nil, errMonitorAdmissionTimeout
	}
	if err == nil {
		if claimErr := budget.claimPage(); claimErr != nil {
			release()
			return nil, claimErr
		}
	}
	return release, err
}
