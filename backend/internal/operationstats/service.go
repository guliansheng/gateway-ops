// Package operationstats retains complete cost-management projections. It reads
// the shared financial snapshot, never the relay usage APIs or notification path.
package operationstats

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/guliansheng/gateway-ops/internal/channelstats"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

const freshFor = time.Minute
const retryAfter = 15 * time.Second
const workerTimeout = 8 * time.Second

var ranges = []string{"today", "yesterday", "24h", "7d", "30d", "all"}

// UpdatedAt is the actual completion of this local projection; SourceUpdatedAt
// is the original complete financial capture. Reads change neither timestamp.
type Snapshot struct {
	Range                   string                          `json:"range"`
	ConfigurationKey        string                          `json:"configuration_key"`
	DisplayConfigurationKey string                          `json:"display_configuration_key"`
	RangeStart              *time.Time                      `json:"range_start,omitempty"`
	RangeEnd                *time.Time                      `json:"range_end,omitempty"`
	UpdatedAt               *time.Time                      `json:"updated_at,omitempty"`
	SourceUpdatedAt         *time.Time                      `json:"source_updated_at,omitempty"`
	IntervalKind            string                          `json:"interval_kind,omitempty"`
	Complete                bool                            `json:"complete"`
	DisplayComplete         bool                            `json:"display_complete"`
	Stale                   bool                            `json:"stale"`
	Refreshing              bool                            `json:"refreshing"`
	Ledger                  storage.LedgerSummary           `json:"ledger"`
	Breakdown               []storage.LedgerCategorySummary `json:"breakdown"`
	LocalPool               storage.LocalAccountSummary     `json:"local_pool"`
}

type LocalSource interface {
	ReadStatisticsLocal(context.Context, time.Time, time.Time) (storage.OperationStatisticsLocal, error)
}

type FinancialSource interface {
	ReadSnapshot(context.Context, string) (channelstats.Snapshot, error)
}

type SnapshotStore interface {
	Load(context.Context, string, time.Time) (*storage.OperationStatisticsSnapshot, error)
	Save(context.Context, storage.OperationStatisticsSnapshot) error
}

// The private validation envelope contains hashes only, never source credentials
// or account lists. API callers receive View, not this envelope.
type persisted struct {
	View                   Snapshot `json:"view"`
	LocalRevision          string   `json:"local_revision"`
	SourceConfigurationKey string   `json:"source_configuration_key"`
	// A cold-only projection may reuse a validated completed financial history.
	// This receipt never qualifies as a newly completed current collection.
	SourceHistorical bool `json:"source_historical,omitempty"`
}

type entry struct {
	capture          persisted
	nextAttempt      time.Time
	invalidated      bool
	needsPersistence bool
}

type load struct {
	done       chan struct{}
	checkAfter time.Time
}

type Service struct {
	local     LocalSource
	financial FinancialSource
	store     SnapshotStore
	log       *slog.Logger
	now       func() time.Time
	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	wg        sync.WaitGroup
	stopped   bool
	entries   map[string]*entry
	loads     map[string]*load
	running   map[string]bool
	revision  uint64
	cursor    int
}

func New(local LocalSource, financial FinancialSource, store SnapshotStore, log *slog.Logger) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{local: local, financial: financial, store: store, log: log, now: time.Now,
		ctx: ctx, cancel: cancel, entries: make(map[string]*entry), loads: make(map[string]*load), running: make(map[string]bool)}
}

func displayKey(rangeName string) string {
	hash := sha256.Sum256([]byte("operation-statistics-display-v1:" + rangeName))
	return hex.EncodeToString(hash[:])
}

func configurationKey(rangeName, revision, sourceKey string, sourceAt time.Time) string {
	raw := "operation-statistics-v1:" + rangeName + ":" + revision + ":" + sourceKey + ":" + sourceAt.UTC().Format(time.RFC3339Nano)
	hash := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(hash[:])
}

func cold(rangeName string) Snapshot {
	key := displayKey(rangeName)
	return Snapshot{Range: rangeName, ConfigurationKey: key, DisplayConfigurationKey: key, Breakdown: []storage.LedgerCategorySummary{}}
}

func clone(view Snapshot) Snapshot {
	view.Breakdown = append([]storage.LedgerCategorySummary{}, view.Breakdown...)
	copyTime := func(at *time.Time) *time.Time {
		if at == nil {
			return nil
		}
		copy := *at
		return &copy
	}
	view.RangeStart, view.RangeEnd = copyTime(view.RangeStart), copyTime(view.RangeEnd)
	view.UpdatedAt, view.SourceUpdatedAt = copyTime(view.UpdatedAt), copyTime(view.SourceUpdatedAt)
	return view
}

// Snapshot reads RAM or one bounded, service-owned database restore, then queues
// local work. The request never waits for a financial collection or an upstream.
func (s *Service) Snapshot(ctx context.Context, rawRange string) (Snapshot, error) {
	if !channelstats.ValidRange(rawRange) {
		return Snapshot{}, channelstats.ErrInvalidRange
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	s.mu.Lock()
	hasView := s.entries[rawRange] != nil && s.entries[rawRange].capture.View.UpdatedAt != nil
	stopped := s.stopped
	s.mu.Unlock()
	if !hasView && !stopped {
		s.restore(ctx, rawRange)
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	s.queue(rawRange)
	s.mu.Lock()
	defer s.mu.Unlock()
	view := cold(rawRange)
	if current := s.entries[rawRange]; current != nil && current.capture.View.UpdatedAt != nil {
		view = clone(current.capture.View)
		view.DisplayComplete = true
		view.Stale = current.capture.SourceHistorical || current.invalidated || !s.now().Before(view.SourceUpdatedAt.Add(freshFor))
		view.Complete = !view.Stale
	}
	view.Refreshing = s.running[rawRange] && !s.stopped
	return view, nil
}

func (s *Service) restore(ctx context.Context, rangeName string) {
	s.mu.Lock()
	if s.stopped || s.store == nil {
		s.mu.Unlock()
		return
	}
	pending := s.loads[rangeName]
	if pending != nil && !pending.checkAfter.IsZero() && s.now().Before(pending.checkAfter) {
		s.mu.Unlock()
		return
	}
	if pending == nil || !pending.checkAfter.IsZero() {
		pending = &load{done: make(chan struct{})}
		s.loads[rangeName] = pending
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			readCtx, cancel := context.WithTimeout(s.ctx, time.Second)
			row, err := s.store.Load(readCtx, rangeName, s.now())
			cancel()
			capture, valid := decode(row, rangeName, s.now())
			s.mu.Lock()
			defer s.mu.Unlock()
			current := s.entries[rangeName]
			if err == nil && valid && !s.stopped && (current == nil || current.capture.View.UpdatedAt == nil || current.capture.View.UpdatedAt.Before(*capture.View.UpdatedAt)) {
				next := &entry{capture: capture, invalidated: true}
				if current != nil {
					next.nextAttempt = current.nextAttempt
				}
				s.entries[rangeName] = next
			}
			pending.checkAfter = s.now().Add(retryAfter)
			close(pending.done)
		}()
	}
	s.mu.Unlock()
	select {
	case <-pending.done:
	case <-ctx.Done():
	}
}

func (s *Service) queue(rangeName string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.running[rangeName] || len(s.running) >= 2 || s.local == nil || s.financial == nil {
		return false
	}
	if current := s.entries[rangeName]; current != nil && s.now().Before(current.nextAttempt) {
		return false
	}
	if s.entries[rangeName] == nil {
		s.entries[rangeName] = &entry{}
	}
	s.running[rangeName] = true
	revision := s.revision
	s.wg.Add(1)
	go s.refresh(rangeName, revision)
	return true
}

func (s *Service) refresh(rangeName string, revision uint64) {
	defer s.wg.Done()
	ctx, cancel := context.WithTimeout(s.ctx, workerTimeout)
	defer cancel()
	defer func() {
		s.mu.Lock()
		delete(s.running, rangeName)
		if current := s.entries[rangeName]; current != nil {
			current.nextAttempt = s.now().Add(retryAfter)
		}
		s.mu.Unlock()
	}()
	// Retry a failed durable write with its original capture time, even when the
	// financial source has since become stale. It was already accepted complete.
	s.mu.Lock()
	current := s.entries[rangeName]
	var pending *persisted
	if current != nil && current.needsPersistence {
		copy := current.capture
		copy.View = clone(copy.View)
		pending = &copy
	}
	s.mu.Unlock()
	if pending != nil {
		s.persist(ctx, rangeName, *pending)
	}
	// This method is explicitly a local-only source read. The existing channel
	// statistics prewarmer is the sole owner of financial HTTP collection.
	source, err := s.financial.ReadSnapshot(ctx, rangeName)
	if err != nil {
		return
	}
	historical := !validSource(source, rangeName, s.now())
	if historical {
		// Bootstrap only an empty cost range from the financial service's own
		// validated completed display receipt. Failed/partial work is not a
		// receipt, and existing cost history must never be recomputed this way.
		s.mu.Lock()
		hasCapture := s.entries[rangeName] != nil && s.entries[rangeName].capture.View.UpdatedAt != nil
		s.mu.Unlock()
		if hasCapture || !validHistoricalSource(source, rangeName, s.now()) {
			return
		}
	}
	since := time.Time{}
	if source.RangeStart != nil {
		since = *source.RangeStart
	}
	local, err := s.local.ReadStatisticsLocal(ctx, since, *source.RangeEnd)
	if err != nil {
		return
	}
	// Both source/configuration and local financial facts must remain the same
	// throughout the projection. A racing edit cannot publish mixed amounts.
	currentSource, err := s.financial.ReadSnapshot(ctx, rangeName)
	if err != nil || (!historical && !validSource(currentSource, rangeName, s.now())) || (historical && !validHistoricalSource(currentSource, rangeName, s.now())) || !sameSource(source, currentSource) {
		return
	}
	currentLocal, err := s.local.ReadStatisticsLocal(ctx, since, *source.RangeEnd)
	if err != nil || currentLocal.Revision != local.Revision {
		return
	}
	capture := build(source, local, s.now())
	if historical {
		capture.SourceHistorical = true
		capture.View.Complete, capture.View.Stale = false, true
	}
	if !validCapture(capture, rangeName, s.now()) {
		return
	}
	s.mu.Lock()
	if s.stopped || ctx.Err() != nil || revision != s.revision {
		s.mu.Unlock()
		return
	}
	current = s.entries[rangeName]
	// An asynchronous database restore may have supplied cost history while we
	// synthesized the fallback. Historical finance cannot replace that result.
	if historical && current != nil && current.capture.View.UpdatedAt != nil {
		s.mu.Unlock()
		return
	}
	// Re-reading exactly the same source and ledger must not renew the original
	// capture time or provenance. A historical receipt waits for a new source
	// capture; otherwise RAM and strict-newer durable storage would disagree.
	if current != nil && current.capture.View.UpdatedAt != nil && current.capture.View.ConfigurationKey == capture.View.ConfigurationKey {
		current.invalidated = false
		s.mu.Unlock()
		return
	}
	if current != nil && current.capture.View.SourceUpdatedAt != nil && current.capture.View.SourceUpdatedAt.After(*capture.View.SourceUpdatedAt) {
		s.mu.Unlock()
		return
	}
	if current != nil && current.capture.View.UpdatedAt != nil && !current.capture.View.UpdatedAt.Before(*capture.View.UpdatedAt) {
		s.mu.Unlock()
		return
	}
	capture.View = clone(capture.View)
	s.entries[rangeName] = &entry{capture: capture, needsPersistence: s.store != nil}
	s.mu.Unlock()
	s.persist(ctx, rangeName, capture)
}

func (s *Service) persist(ctx context.Context, rangeName string, capture persisted) {
	if s.store == nil || ctx.Err() != nil || !validCapture(capture, rangeName, s.now()) {
		return
	}
	body, err := json.Marshal(capture)
	if err != nil || len(body) > storage.MaxOperationStatisticsSnapshotBytes {
		return
	}
	writeCtx, writeCancel := context.WithTimeout(ctx, 2*time.Second)
	err = s.store.Save(writeCtx, storage.OperationStatisticsSnapshot{RangeKey: rangeName, SnapshotVersion: 1, SnapshotJSON: string(body), SnapshotAt: *capture.View.UpdatedAt})
	writeCancel()
	if err != nil {
		if s.log != nil {
			s.log.Warn("operation statistics persistence failed", "range", rangeName)
		}
		return
	}
	s.mu.Lock()
	if current := s.entries[rangeName]; current != nil && current.capture.View.ConfigurationKey == capture.View.ConfigurationKey && sameTime(current.capture.View.UpdatedAt, capture.View.UpdatedAt) {
		current.needsPersistence = false
	}
	s.mu.Unlock()
}

func build(source channelstats.Snapshot, local storage.OperationStatisticsLocal, at time.Time) persisted {
	view := Snapshot{Range: source.Range, DisplayConfigurationKey: displayKey(source.Range), RangeStart: source.RangeStart, RangeEnd: source.RangeEnd,
		SourceUpdatedAt: source.UpdatedAt, UpdatedAt: &at, IntervalKind: source.IntervalKind,
		Complete: true, DisplayComplete: true, Ledger: local.Ledger, Breakdown: append([]storage.LedgerCategorySummary{}, local.Breakdown...), LocalPool: local.LocalPool}
	view.ConfigurationKey = configurationKey(source.Range, local.Revision, source.ConfigurationKey, *source.UpdatedAt)
	view.Ledger.RelayRevenueAmount = source.Summary.UserChargeAmount
	view.Ledger.IncomeAmount += view.Ledger.RelayRevenueAmount
	view.Ledger.NetAmount += view.Ledger.RelayRevenueAmount
	if view.Ledger.RelayRevenueAmount > 0 {
		view.Breakdown = append(view.Breakdown, storage.LedgerCategorySummary{Direction: "income", Category: "relay_usage_revenue", Amount: view.Ledger.RelayRevenueAmount, Count: int64(source.Summary.RelayStationCount)})
	}
	return persisted{View: clone(view), LocalRevision: local.Revision, SourceConfigurationKey: source.ConfigurationKey}
}

// Invalidate preserves display history while preventing an in-flight pre-edit
// projection from being published. CRUD handlers invoke it only after success.
func (s *Service) Invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revision++
	for _, current := range s.entries {
		current.invalidated = true
		current.nextAttempt = time.Time{}
	}
}

// WarmOperationStatistics offers a fixed pair per tick, even while busy. It reads
// only local saved projections and cannot add usage scans to a busy relay source.
func (s *Service) WarmOperationStatistics(ctx context.Context) (int, error) {
	s.mu.Lock()
	start := s.cursor % len(ranges)
	s.cursor = (start + 1) % len(ranges)
	s.mu.Unlock()
	queued := 0
	for i := 0; i < 2; i++ {
		if err := ctx.Err(); err != nil {
			return queued, err
		}
		rangeName := ranges[(start+i)%len(ranges)]
		s.mu.Lock()
		hasView := s.entries[rangeName] != nil && s.entries[rangeName].capture.View.UpdatedAt != nil
		s.mu.Unlock()
		if !hasView {
			s.restore(ctx, rangeName)
		}
		if ctx.Err() != nil {
			return queued, ctx.Err()
		}
		if s.queue(rangeName) {
			queued++
		}
	}
	return queued, nil
}

func (s *Service) StopOperationStatisticsBackgroundWork() {
	s.mu.Lock()
	s.stopped = true
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
}

func validSource(source channelstats.Snapshot, rangeName string, now time.Time) bool {
	if source.Range != rangeName || !source.Complete || source.Stale || !source.Summary.UserChargeComplete || source.UpdatedAt == nil || source.UpdatedAt.IsZero() || source.UpdatedAt.After(now) || !now.Before(source.UpdatedAt.Add(freshFor)) || source.RangeEnd == nil || source.RangeEnd.IsZero() || source.RangeEnd.After(*source.UpdatedAt) || !validHash(source.ConfigurationKey) || !nonnegative(source.Summary.UserChargeAmount) || source.Summary.RelayStationCount < 0 {
		return false
	}
	return validInterval(source.Range, source.IntervalKind, source.RangeStart, source.RangeEnd)
}

// FinancialSource is an internal service boundary: DisplayComplete is granted
// only to its validated completed RAM/DB capture, never to an unfinished scan.
// This predicate is separate from validSource so history cannot become fresh
// merely because its timestamp is recent or the local projection was just read.
func validHistoricalSource(source channelstats.Snapshot, rangeName string, now time.Time) bool {
	if source.Range != rangeName || !source.DisplayComplete || !source.Summary.UserChargeComplete || source.UpdatedAt == nil || source.UpdatedAt.IsZero() || source.UpdatedAt.After(now) || source.RangeEnd == nil || source.RangeEnd.IsZero() || source.RangeEnd.After(*source.UpdatedAt) || !validHash(source.ConfigurationKey) || !nonnegative(source.Summary.UserChargeAmount) || source.Summary.RelayStationCount < 0 {
		return false
	}
	return validInterval(source.Range, source.IntervalKind, source.RangeStart, source.RangeEnd)
}

func sameSource(left, right channelstats.Snapshot) bool {
	return left.ConfigurationKey == right.ConfigurationKey && left.UpdatedAt.Equal(*right.UpdatedAt) && sameTime(left.RangeStart, right.RangeStart) && sameTime(left.RangeEnd, right.RangeEnd) && left.Summary.UserChargeAmount == right.Summary.UserChargeAmount && left.Summary.RelayStationCount == right.Summary.RelayStationCount
}

func sameTime(left, right *time.Time) bool {
	return left == nil && right == nil || left != nil && right != nil && left.Equal(*right)
}

func validHash(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32
}

func nonnegative(value float64) bool {
	return value >= 0 && !math.IsNaN(value) && !math.IsInf(value, 0)
}
func closeAmount(left, right float64) bool {
	return !math.IsNaN(left) && !math.IsNaN(right) && !math.IsInf(left, 0) && !math.IsInf(right, 0) && math.Abs(left-right) <= 1e-9*math.Max(1, math.Max(math.Abs(left), math.Abs(right)))
}

func decode(row *storage.OperationStatisticsSnapshot, rangeName string, now time.Time) (persisted, bool) {
	var capture persisted
	if row == nil || row.RangeKey != rangeName || row.SnapshotVersion != 1 || len(row.SnapshotJSON) == 0 || len(row.SnapshotJSON) > storage.MaxOperationStatisticsSnapshotBytes || !completeProjectionJSON([]byte(row.SnapshotJSON)) || json.Unmarshal([]byte(row.SnapshotJSON), &capture) != nil || !validCapture(capture, rangeName, now) || capture.View.UpdatedAt.Sub(row.SnapshotAt) < -time.Microsecond || capture.View.UpdatedAt.Sub(row.SnapshotAt) > time.Microsecond {
		return persisted{}, false
	}
	capture.View = clone(capture.View)
	return capture, true
}

// Struct decoding maps absent or null numeric fields to zero. A saved complete
// projection must explicitly contain even its zero values, never manufacture
// money or account counts from a truncated/old JSON envelope.
func completeProjectionJSON(body []byte) bool {
	var envelope struct {
		View struct {
			Complete        *bool                        `json:"complete"`
			DisplayComplete *bool                        `json:"display_complete"`
			Stale           *bool                        `json:"stale"`
			Refreshing      *bool                        `json:"refreshing"`
			Ledger          map[string]json.RawMessage   `json:"ledger"`
			Breakdown       []map[string]json.RawMessage `json:"breakdown"`
			LocalPool       map[string]json.RawMessage   `json:"local_pool"`
		} `json:"view"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.View.Complete == nil || envelope.View.DisplayComplete == nil || envelope.View.Stale == nil || envelope.View.Refreshing == nil || envelope.View.Breakdown == nil {
		return false
	}
	hasFields := func(object map[string]json.RawMessage, names ...string) bool {
		for _, name := range names {
			value, exists := object[name]
			if !exists || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return false
			}
		}
		return true
	}
	if !hasFields(envelope.View.Ledger, "income_amount", "expense_amount", "net_amount", "account_purchase_amount", "upstream_recharge_amount", "entry_count", "relay_revenue_amount") || !hasFields(envelope.View.LocalPool, "total_count", "ready_count", "deployed_count", "disabled_count", "unlinked_count", "purchase_cost", "active_purchase_cost", "expected_quota") {
		return false
	}
	for _, item := range envelope.View.Breakdown {
		if !hasFields(item, "direction", "category", "amount", "count") {
			return false
		}
	}
	return true
}

func validCapture(capture persisted, rangeName string, now time.Time) bool {
	view := capture.View
	flagsValid := view.Complete && !view.Stale
	if capture.SourceHistorical {
		flagsValid = !view.Complete && view.Stale
	}
	if !channelstats.ValidRange(rangeName) || view.Range != rangeName || !flagsValid || !view.DisplayComplete || view.Refreshing || view.UpdatedAt == nil || view.UpdatedAt.IsZero() || view.UpdatedAt.After(now) || view.SourceUpdatedAt == nil || view.SourceUpdatedAt.IsZero() || view.SourceUpdatedAt.After(*view.UpdatedAt) || view.RangeEnd == nil || view.RangeEnd.After(*view.SourceUpdatedAt) || !validHash(capture.LocalRevision) || !validHash(capture.SourceConfigurationKey) || view.DisplayConfigurationKey != displayKey(rangeName) || view.ConfigurationKey != configurationKey(rangeName, capture.LocalRevision, capture.SourceConfigurationKey, *view.SourceUpdatedAt) || !validInterval(rangeName, view.IntervalKind, view.RangeStart, view.RangeEnd) {
		return false
	}
	ledger := view.Ledger
	if !nonnegative(ledger.IncomeAmount) || !nonnegative(ledger.ExpenseAmount) || !nonnegative(ledger.AccountPurchaseAmount) || !nonnegative(ledger.UpstreamRechargeAmount) || !nonnegative(ledger.RelayRevenueAmount) || ledger.EntryCount < 0 || !closeAmount(ledger.NetAmount, ledger.IncomeAmount-ledger.ExpenseAmount) {
		return false
	}
	var income, expense, purchase, recharge, relayRevenue float64
	var entries int64
	seen := make(map[string]bool)
	categories := map[string]string{"user_revenue": "income", "other_income": "income", "relay_usage_revenue": "income", "account_purchase": "expense", "upstream_recharge": "expense", "refund": "expense", "operating_expense": "expense", "other_expense": "expense"}
	for _, item := range view.Breakdown {
		if categories[item.Category] != item.Direction || seen[item.Category] || !nonnegative(item.Amount) || item.Count < 0 {
			return false
		}
		seen[item.Category] = true
		if item.Direction == "income" {
			income += item.Amount
		} else {
			expense += item.Amount
		}
		if item.Category == "relay_usage_revenue" {
			relayRevenue += item.Amount
		} else {
			entries += item.Count
		}
		if item.Category == "account_purchase" {
			purchase += item.Amount
		}
		if item.Category == "upstream_recharge" {
			recharge += item.Amount
		}
	}
	pool := view.LocalPool
	return entries == ledger.EntryCount && closeAmount(income, ledger.IncomeAmount) && closeAmount(expense, ledger.ExpenseAmount) && closeAmount(purchase, ledger.AccountPurchaseAmount) && closeAmount(recharge, ledger.UpstreamRechargeAmount) && closeAmount(relayRevenue, ledger.RelayRevenueAmount) && pool.TotalCount >= 0 && pool.ReadyCount >= 0 && pool.DeployedCount >= 0 && pool.DisabledCount >= 0 && pool.UnlinkedCount >= 0 && pool.ReadyCount+pool.DeployedCount+pool.DisabledCount <= pool.TotalCount && pool.UnlinkedCount <= pool.TotalCount && nonnegative(pool.PurchaseCost) && nonnegative(pool.ActivePurchaseCost) && nonnegative(pool.ExpectedQuota) && pool.ActivePurchaseCost <= pool.PurchaseCost+1e-9*math.Max(1, pool.PurchaseCost)
}

func validInterval(rangeName, kind string, start, end *time.Time) bool {
	if end == nil || end.IsZero() || kind != "calendar" && kind != "closed_24h" {
		return false
	}
	if rangeName == "all" {
		return start == nil && kind == "calendar"
	}
	if start == nil || start.IsZero() || !start.Before(*end) {
		return false
	}
	if rangeName == "24h" {
		return kind == "closed_24h" && end.Sub(*start) == 24*time.Hour && end.Equal(end.UTC().Truncate(time.Hour))
	}
	if kind != "calendar" || start.Hour() != 0 || start.Minute() != 0 || start.Second() != 0 || start.Nanosecond() != 0 {
		return false
	}
	startDay := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	endDay := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
	days, ok := map[string]int{"today": 0, "yesterday": 1, "7d": 6, "30d": 29}[rangeName]
	if !ok || !startDay.AddDate(0, 0, days).Equal(endDay) {
		return false
	}
	if rangeName == "yesterday" {
		return end.Hour() == 0 && end.Minute() == 0 && end.Second() == 0 && end.Nanosecond() == 0 && end.Sub(*start) >= 23*time.Hour && end.Sub(*start) <= 25*time.Hour
	}
	return true
}
