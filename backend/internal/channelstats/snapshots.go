package channelstats

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

const statisticsFreshFor = time.Minute
const statisticsRefreshAhead = 15 * time.Second
const statisticsRetryAfter = 15 * time.Second
const statisticsMaxEntries = 32
const statisticsMaxBytes = 16 << 20

// Complete describes the captured interval; Stale describes its current freshness.
// Neither a read nor a failed refresh changes UpdatedAt or any captured amount.
type Snapshot struct {
	Range               string            `json:"range"`
	ConfigurationKey    string            `json:"configuration_key"`
	RangeStart          *time.Time        `json:"range_start,omitempty"`
	RangeEnd            *time.Time        `json:"range_end,omitempty"`
	UpdatedAt           *time.Time        `json:"updated_at,omitempty"`
	CollectionStartedAt *time.Time        `json:"collection_started_at,omitempty"`
	IntervalKind        string            `json:"interval_kind,omitempty"`
	Complete            bool              `json:"complete"`
	Stale               bool              `json:"stale"`
	Refreshing          bool              `json:"refreshing"`
	CollectionIssue     string            `json:"collection_issue,omitempty"`
	Metrics             []Metric          `json:"metrics"`
	Summary             StatisticsSummary `json:"summary"`
}

type StatisticsSummary struct {
	ConsumptionAmount        float64             `json:"consumption_amount"`
	CumulativeRechargeAmount float64             `json:"cumulative_recharge_amount"`
	UserChargeAmount         float64             `json:"user_charge_amount"`
	ExcludedUserChargeAmount float64             `json:"excluded_user_charge_amount"`
	MatchedAccountCount      int                 `json:"matched_account_count"`
	UserChargeComplete       bool                `json:"user_charge_complete"`
	UserChargeBreakdown      UserChargeBreakdown `json:"user_charge_breakdown"`
}

type UserChargeBreakdown struct {
	ChannelAmount   float64  `json:"channel_amount"`
	ChannelComplete bool     `json:"channel_complete"`
	UnlinkedAmount  *float64 `json:"unlinked_amount"`
}

type SnapshotStore interface {
	Load(context.Context, string, string, time.Time) (*storage.ChannelStatisticsSnapshot, error)
	Save(context.Context, storage.ChannelStatisticsSnapshot) error
	Prune(context.Context, time.Time) error
}

type statisticsUsageSource interface {
	PrepareChannelStatistics(context.Context, []storage.Channel) (relay.ChannelStatisticsInputs, error)
	CollectChannelStatistics(context.Context, relay.ChannelStatisticsInputs, time.Time, time.Time) (relay.ChannelStatisticsUsage, error)
}

type statisticsInputs struct {
	channels     []storage.Channel
	usage        relay.ChannelStatisticsInputs
	rangeName    string
	since, until time.Time
	scope, key   string
}

type statisticsEntry struct {
	view        Snapshot
	expiresAt   time.Time
	nextAttempt time.Time
	lastUsed    time.Time
	issue       string
	bytes       int
}

type statisticsLoad struct {
	done         chan struct{}
	checkedUntil time.Time
}

type statisticsState struct {
	mu         sync.Mutex
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	stopped    bool
	store      SnapshotStore
	entries    map[string]*statisticsEntry
	loads      map[string]*statisticsLoad
	running    map[string]bool
	active     map[string]time.Time
	warmCursor int
	nextPrune  time.Time
}

// EnableSnapshots is called during application wiring, before any requests or
// scheduler work. Notification checks deliberately keep their fresh-read path.
func (s *Service) EnableSnapshots(store SnapshotStore) {
	ctx, cancel := context.WithCancel(context.Background())
	s.snapshots = &statisticsState{ctx: ctx, cancel: cancel, store: store,
		entries: make(map[string]*statisticsEntry), loads: make(map[string]*statisticsLoad),
		running: make(map[string]bool), active: make(map[string]time.Time)}
}

func (s *Service) SnapshotsEnabled() bool { return s.snapshots != nil }

func (s *Service) prepareStatistics(ctx context.Context, rawRange string) (statisticsInputs, error) {
	var inputs statisticsInputs
	inputs.until = s.now()
	inputs.since, inputs.rangeName = SinceAt(inputs.until, rawRange)
	if inputs.rangeName == "24h" {
		// The upstream accepts calendar dates, not arbitrary timestamp filters.
		// A fixed IANA offset can represent this closed, whole-hour 24h window
		// exactly as one calendar day without scanning raw usage logs.
		inputs.until = inputs.until.UTC().Truncate(time.Hour)
		inputs.since = inputs.until.Add(-24 * time.Hour)
	}
	var err error
	if source, ok := s.channels.(interface {
		ListForStatistics(context.Context) ([]storage.Channel, error)
	}); ok {
		inputs.channels, err = source.ListForStatistics(ctx)
	} else {
		inputs.channels, err = s.channels.List()
	}
	if err != nil {
		return inputs, err
	}
	source, ok := s.usage.(statisticsUsageSource)
	if !ok {
		return inputs, errors.New("channel statistics source is unavailable")
	}
	inputs.usage, err = source.PrepareChannelStatistics(ctx, inputs.channels)
	if err != nil {
		return inputs, err
	}
	type channelConfiguration struct {
		ID                               uint
		Name, Type, SiteURL, BalanceMode string
		Multiplier                       float64
		Enabled                          bool
	}
	config := make([]channelConfiguration, 0, len(inputs.channels))
	for _, ch := range inputs.channels {
		config = append(config, channelConfiguration{ch.ID, ch.Name, string(ch.Type), ch.SiteURL, string(ch.BalanceMode), ch.RechargeMultiplier, ch.MonitorEnabled})
	}
	// Calendar scopes turn over at midnight. The closed 24h scope turns over
	// at the UTC hour: a prior hour's amounts must never masquerade as this
	// hour's window. Version 2 invalidates the earlier date/cutoff semantics.
	intervalStart, intervalEnd := "", ""
	if !inputs.since.IsZero() {
		intervalStart = inputs.since.Format(time.RFC3339Nano)
	}
	intervalEnd = inputs.until.Format("2006-01-02")
	if inputs.rangeName == "24h" {
		intervalEnd = inputs.until.Format(time.RFC3339Nano)
	}
	raw, err := json.Marshal(struct {
		Version                         int
		Range, Start, End, Zone, Source string
		Channels                        []channelConfiguration
	}{2, inputs.rangeName, intervalStart, intervalEnd, inputs.until.Location().String(), inputs.usage.ScopeHash, config})
	if err != nil {
		return inputs, errors.New("invalid channel statistics configuration")
	}
	hash := sha256.Sum256(raw)
	inputs.scope = hex.EncodeToString(hash[:])
	inputs.key = inputs.rangeName + ":" + inputs.scope
	return inputs, nil
}

func statisticsConfigurationKey(scope string) string {
	hash := sha256.Sum256([]byte("channel-statistics-configuration-v1:" + scope))
	return hex.EncodeToString(hash[:])
}

func statisticsIntervalKind(rangeName string) string {
	if rangeName == "24h" {
		return "closed_24h"
	}
	return "calendar"
}

func coldStatistics(inputs statisticsInputs) Snapshot {
	view := Snapshot{Range: inputs.rangeName, ConfigurationKey: statisticsConfigurationKey(inputs.scope),
		RangeEnd: &inputs.until, IntervalKind: statisticsIntervalKind(inputs.rangeName),
		CollectionIssue: "collecting", Metrics: []Metric{}}
	if !inputs.since.IsZero() {
		view.RangeStart = &inputs.since
	}
	return view
}

func cloneStatistics(view Snapshot) Snapshot {
	view.Metrics = append([]Metric{}, view.Metrics...)
	copyTime := func(value *time.Time) *time.Time {
		if value == nil {
			return nil
		}
		v := *value
		return &v
	}
	view.UpdatedAt = copyTime(view.UpdatedAt)
	view.RangeStart = copyTime(view.RangeStart)
	view.RangeEnd = copyTime(view.RangeEnd)
	view.CollectionStartedAt = copyTime(view.CollectionStartedAt)
	if view.Summary.UserChargeBreakdown.UnlinkedAmount != nil {
		value := *view.Summary.UserChargeBreakdown.UnlinkedAmount
		view.Summary.UserChargeBreakdown.UnlinkedAmount = &value
	}
	return view
}

// Snapshot performs local reads only. One owned worker refreshes all amounts;
// simultaneous widgets and visitors never start independent upstream scans.
func (s *Service) Snapshot(ctx context.Context, rawRange string) (Snapshot, error) {
	return s.statisticsSnapshot(ctx, rawRange, true)
}

func (s *Service) statisticsSnapshot(ctx context.Context, rawRange string, requested bool) (Snapshot, error) {
	if s.snapshots == nil {
		return Snapshot{}, errors.New("channel statistics snapshots are unavailable")
	}
	localCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	inputs, err := s.prepareStatistics(localCtx, rawRange)
	cancel()
	if err != nil {
		return Snapshot{}, err
	}
	state := s.snapshots
	now := s.now()
	state.mu.Lock()
	if requested {
		state.active[inputs.rangeName] = now
	}
	entry := state.entries[inputs.key]
	hasView := entry != nil && entry.view.Complete && entry.view.UpdatedAt != nil && now.Sub(*entry.view.UpdatedAt) < storage.ChannelStatisticsSnapshotMaxAge
	state.mu.Unlock()
	if !hasView {
		s.restoreStatistics(ctx, inputs)
	}
	s.queueStatistics(inputs)
	state.mu.Lock()
	defer state.mu.Unlock()
	entry = state.entries[inputs.key]
	view := coldStatistics(inputs)
	if entry != nil {
		entry.lastUsed = now
		if entry.view.Complete && entry.view.UpdatedAt != nil && now.Sub(*entry.view.UpdatedAt) < storage.ChannelStatisticsSnapshotMaxAge {
			view = cloneStatistics(entry.view)
			view.Stale = !now.Before(entry.expiresAt)
		}
		if entry.issue != "" && (!view.Complete || view.Stale) {
			view.CollectionIssue = entry.issue
		}
	}
	view.Refreshing = state.running[inputs.key] && !state.stopped
	return view, nil
}

func (s *Service) restoreStatistics(ctx context.Context, inputs statisticsInputs) {
	state := s.snapshots
	state.mu.Lock()
	if state.stopped || state.store == nil {
		state.mu.Unlock()
		return
	}
	load := state.loads[inputs.key]
	if load != nil && !load.checkedUntil.IsZero() && s.now().Before(load.checkedUntil) {
		state.mu.Unlock()
		return
	}
	if load == nil || !load.checkedUntil.IsZero() {
		// Completed miss markers are bounded independently from complete views.
		if len(state.loads) >= 64 {
			for key, item := range state.loads {
				if !item.checkedUntil.IsZero() {
					delete(state.loads, key)
					break
				}
			}
		}
		if len(state.loads) >= 64 {
			state.mu.Unlock()
			return
		}
		load = &statisticsLoad{done: make(chan struct{})}
		state.loads[inputs.key] = load
		state.wg.Add(1)
		go func() {
			defer state.wg.Done()
			readCtx, cancel := context.WithTimeout(state.ctx, time.Second)
			row, err := state.store.Load(readCtx, inputs.rangeName, inputs.scope, s.now())
			cancel()
			view, valid := decodeStatisticsSnapshot(row, inputs, s.now())
			state.mu.Lock()
			defer state.mu.Unlock()
			if err == nil && valid && !state.stopped {
				current := state.entries[inputs.key]
				if current == nil || !current.view.Complete || current.view.UpdatedAt == nil || current.view.UpdatedAt.Before(*view.UpdatedAt) {
					next := &statisticsEntry{view: view, expiresAt: *view.UpdatedAt, lastUsed: s.now(), bytes: len(row.SnapshotJSON)}
					if current != nil {
						next.nextAttempt = current.nextAttempt
						next.issue = current.issue
					}
					state.entries[inputs.key] = next
				}
			}
			load.checkedUntil = s.now().Add(statisticsRetryAfter)
			close(load.done)
			s.pruneStatisticsMemoryLocked()
		}()
	}
	state.mu.Unlock()
	select {
	case <-load.done:
	case <-ctx.Done():
	}
}

func decodeStatisticsSnapshot(row *storage.ChannelStatisticsSnapshot, inputs statisticsInputs, now time.Time) (Snapshot, bool) {
	var view Snapshot
	if row == nil || row.SnapshotVersion != 1 || row.RangeKey != inputs.rangeName || row.ScopeHash != inputs.scope || row.SnapshotAt.IsZero() || row.SnapshotAt.After(now) || now.Sub(row.SnapshotAt) >= storage.ChannelStatisticsSnapshotMaxAge || len(row.SnapshotJSON) == 0 || len(row.SnapshotJSON) > storage.MaxChannelStatisticsSnapshotBytes {
		return view, false
	}
	if json.Unmarshal([]byte(row.SnapshotJSON), &view) != nil || !validStatisticsSnapshot(view, inputs, now) {
		return Snapshot{}, false
	}
	if delta := view.UpdatedAt.Sub(row.SnapshotAt); delta > time.Millisecond || delta < -time.Millisecond {
		return Snapshot{}, false
	}
	return view, true
}

func validStatisticsSnapshot(view Snapshot, inputs statisticsInputs, now time.Time) bool {
	if !view.Complete || view.Stale || view.Refreshing || view.CollectionIssue != "" || view.Range != inputs.rangeName || view.ConfigurationKey != statisticsConfigurationKey(inputs.scope) || view.UpdatedAt == nil || view.UpdatedAt.IsZero() || view.UpdatedAt.After(now) || now.Sub(*view.UpdatedAt) >= storage.ChannelStatisticsSnapshotMaxAge || view.RangeEnd == nil || view.RangeEnd.IsZero() || view.CollectionStartedAt == nil || view.CollectionStartedAt.IsZero() || view.CollectionStartedAt.After(*view.UpdatedAt) || view.RangeEnd.After(*view.CollectionStartedAt) || view.IntervalKind != statisticsIntervalKind(inputs.rangeName) || len(view.Metrics) != len(inputs.channels) || !view.Summary.UserChargeComplete || !view.Summary.UserChargeBreakdown.ChannelComplete {
		return false
	}
	if inputs.rangeName == "all" {
		if view.RangeStart != nil {
			return false
		}
	} else if view.RangeStart == nil || !view.RangeStart.Equal(inputs.since) {
		return false
	}
	if inputs.rangeName == "24h" {
		if !view.RangeEnd.Equal(inputs.until) || !view.RangeEnd.Equal(view.RangeEnd.UTC().Truncate(time.Hour)) || view.RangeEnd.Sub(*view.RangeStart) != 24*time.Hour {
			return false
		}
	} else if view.RangeEnd.In(inputs.until.Location()).Format(time.DateOnly) != inputs.until.Format(time.DateOnly) || view.RangeEnd.After(inputs.until) {
		// Calendar collection is sampled across stations, not an atomic remote
		// cutoff. Its original local cutoff must still belong to this logical day.
		return false
	}
	var consumption, recharges, charges float64
	matched := 0
	for i, metric := range view.Metrics {
		if metric.ChannelID != inputs.channels[i].ID || !metric.UserChargeComplete || metric.MatchedAccountCount < 0 || !validAmount(metric.ConsumptionAmount) || !validAmount(metric.CumulativeRechargeAmount) || !validAmount(metric.UserChargeAmount) || math.IsNaN(metric.CurrentBalance) || math.IsInf(metric.CurrentBalance, 0) {
			return false
		}
		consumption += metric.ConsumptionAmount
		recharges += metric.CumulativeRechargeAmount
		charges += metric.UserChargeAmount
		matched += metric.MatchedAccountCount
	}
	sum := view.Summary
	if !validAmount(consumption) || !validAmount(recharges) || !validAmount(charges) || !validAmount(sum.ConsumptionAmount) || !validAmount(sum.CumulativeRechargeAmount) || !validAmount(sum.UserChargeAmount) || !validAmount(sum.ExcludedUserChargeAmount) || !validAmount(sum.UserChargeBreakdown.ChannelAmount) || sum.MatchedAccountCount != matched || sum.UserChargeBreakdown.UnlinkedAmount == nil || !validAmount(*sum.UserChargeBreakdown.UnlinkedAmount) {
		return false
	}
	closeAmount := func(a, b float64) bool {
		return validAmount(a) && validAmount(b) && math.Abs(a-b) <= ProfitEpsilon*math.Max(1, math.Max(math.Abs(a), math.Abs(b)))
	}
	return closeAmount(consumption, sum.ConsumptionAmount) && closeAmount(recharges, sum.CumulativeRechargeAmount) && closeAmount(charges, sum.UserChargeBreakdown.ChannelAmount) && closeAmount(charges+*sum.UserChargeBreakdown.UnlinkedAmount, sum.UserChargeAmount)
}

func (s *Service) queueStatistics(inputs statisticsInputs) bool {
	state := s.snapshots
	state.mu.Lock()
	defer state.mu.Unlock()
	now := s.now()
	if state.stopped || state.running[inputs.key] || len(state.running) >= 2 {
		return false
	}
	entry := state.entries[inputs.key]
	if entry != nil && (now.Before(entry.nextAttempt) || (entry.view.Complete && entry.expiresAt.Sub(now) > statisticsRefreshAhead)) {
		return false
	}
	if entry == nil {
		entry = &statisticsEntry{lastUsed: now}
		state.entries[inputs.key] = entry
	}
	state.running[inputs.key] = true
	state.wg.Add(1)
	go s.refreshStatistics(inputs)
	s.pruneStatisticsMemoryLocked()
	return true
}

func statisticsIssue(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout"
	}
	return "upstream_error"
}

func (s *Service) refreshStatistics(inputs statisticsInputs) {
	state := s.snapshots
	defer state.wg.Done()
	ctx, cancel := context.WithTimeout(state.ctx, 90*time.Second)
	defer cancel()
	var refreshErr error
	defer func() {
		state.mu.Lock()
		defer state.mu.Unlock()
		delete(state.running, inputs.key)
		if entry := state.entries[inputs.key]; entry != nil && refreshErr != nil {
			entry.nextAttempt = s.now().Add(statisticsRetryAfter)
			entry.issue = statisticsIssue(refreshErr)
		}
	}()
	view, err := s.collectStatistics(ctx, inputs)
	if err != nil {
		refreshErr = err
		return
	}
	// A configuration edit during HTTP collection cannot publish for the new
	// generation. Old scopes remain isolated in storage and in memory.
	checkCtx, checkCancel := context.WithTimeout(ctx, 2*time.Second)
	current, err := s.prepareStatistics(checkCtx, inputs.rangeName)
	checkCancel()
	if err != nil || current.key != inputs.key {
		refreshErr = errors.New("channel statistics configuration changed")
		return
	}
	body, err := json.Marshal(view)
	if err != nil || len(body) > storage.MaxChannelStatisticsSnapshotBytes {
		refreshErr = errors.New("channel statistics snapshot is too large")
		return
	}
	state.mu.Lock()
	if state.stopped || ctx.Err() != nil {
		state.mu.Unlock()
		return
	}
	entry := state.entries[inputs.key]
	accepted := entry == nil || !entry.view.Complete || entry.view.UpdatedAt == nil || entry.view.UpdatedAt.Before(*view.UpdatedAt)
	if accepted {
		lastUsed := s.now()
		if entry != nil {
			lastUsed = entry.lastUsed
		}
		state.entries[inputs.key] = &statisticsEntry{view: cloneStatistics(view), expiresAt: s.now().Add(statisticsFreshFor), nextAttempt: s.now().Add(statisticsFreshFor - statisticsRefreshAhead), lastUsed: lastUsed, bytes: len(body)}
		s.pruneStatisticsMemoryLocked()
	}
	state.mu.Unlock()
	if !accepted || state.store == nil {
		return
	}
	writeCtx, writeCancel := context.WithTimeout(ctx, 2*time.Second)
	err = state.store.Save(writeCtx, storage.ChannelStatisticsSnapshot{RangeKey: inputs.rangeName, ScopeHash: inputs.scope, SnapshotVersion: 1, SnapshotJSON: string(body), SnapshotAt: *view.UpdatedAt})
	writeCancel()
	if err != nil {
		if s.log != nil {
			s.log.Warn("channel statistics persistence failed", "range", inputs.rangeName)
		}
		return
	}
	state.mu.Lock()
	prune := !s.now().Before(state.nextPrune)
	if prune {
		state.nextPrune = s.now().Add(time.Hour)
	}
	state.mu.Unlock()
	if prune {
		pruneCtx, pruneCancel := context.WithTimeout(ctx, 2*time.Second)
		_ = state.store.Prune(pruneCtx, s.now())
		pruneCancel()
	}
}

func (s *Service) collectStatistics(ctx context.Context, inputs statisticsInputs) (Snapshot, error) {
	startedAt := s.now()
	consumptionSource, ok := s.consumption.(interface {
		ChannelConsumptionTotalsAt(context.Context, time.Time, time.Time) (map[uint]float64, error)
	})
	if !ok {
		return Snapshot{}, errors.New("fixed interval consumption is unavailable")
	}
	consumption, err := consumptionSource.ChannelConsumptionTotalsAt(ctx, inputs.since, inputs.until)
	if err != nil {
		return Snapshot{}, err
	}
	rechargeSource, ok := s.recharges.(interface {
		ChannelRechargeTotalsAt(context.Context, time.Time) (map[uint]float64, error)
	})
	if !ok {
		return Snapshot{}, errors.New("fixed interval recharge totals are unavailable")
	}
	recharges, err := rechargeSource.ChannelRechargeTotalsAt(ctx, inputs.until)
	if err != nil {
		return Snapshot{}, err
	}
	usage, err := s.usage.(statisticsUsageSource).CollectChannelStatistics(ctx, inputs.usage, inputs.since, inputs.until)
	if err != nil {
		return Snapshot{}, err
	}
	view := Snapshot{Range: inputs.rangeName, ConfigurationKey: statisticsConfigurationKey(inputs.scope),
		RangeEnd: &inputs.until, CollectionStartedAt: &startedAt, IntervalKind: statisticsIntervalKind(inputs.rangeName),
		Complete: true, Metrics: make([]Metric, 0, len(inputs.channels))}
	if !inputs.since.IsZero() {
		view.RangeStart = &inputs.since
	}
	var channelCharges float64
	for _, ch := range inputs.channels {
		interval, present := usage.Channels[ch.ID]
		if !present || !interval.Complete {
			return Snapshot{}, errors.New("incomplete channel usage")
		}
		if !validAmount(ch.RechargeMultiplier) || !validAmount(interval.Cost) || !validAmount(interval.UserCharge) || !validAmount(consumption[ch.ID]) || !validAmount(recharges[ch.ID]) {
			return Snapshot{}, errors.New("invalid channel amounts")
		}
		metric := Amounts(ch, interval, consumption[ch.ID], recharges[ch.ID])
		view.Metrics = append(view.Metrics, metric)
		view.Summary.ConsumptionAmount += metric.ConsumptionAmount
		view.Summary.CumulativeRechargeAmount += metric.CumulativeRechargeAmount
		view.Summary.MatchedAccountCount += metric.MatchedAccountCount
		channelCharges += metric.UserChargeAmount
	}
	if !validAmount(usage.TotalUserCharge) || !validAmount(usage.ExcludedUserCharge) {
		return Snapshot{}, errors.New("invalid station usage totals")
	}
	net := usage.TotalUserCharge - usage.ExcludedUserCharge
	unlinked := net - channelCharges
	tolerance := ProfitEpsilon * math.Max(1, math.Max(usage.TotalUserCharge, math.Max(usage.ExcludedUserCharge, channelCharges)))
	if net < -tolerance || unlinked < -tolerance {
		return Snapshot{}, errors.New("inconsistent station and account usage totals")
	}
	net = math.Max(0, net)
	unlinked = math.Max(0, unlinked)
	view.Summary.UserChargeAmount = net
	view.Summary.ExcludedUserChargeAmount = usage.ExcludedUserCharge
	view.Summary.UserChargeComplete = true
	view.Summary.UserChargeBreakdown = UserChargeBreakdown{ChannelAmount: channelCharges, ChannelComplete: true, UnlinkedAmount: &unlinked}
	completedAt := s.now()
	view.UpdatedAt = &completedAt
	if !validStatisticsSnapshot(view, inputs, completedAt) {
		return Snapshot{}, fmt.Errorf("invalid complete channel statistics")
	}
	return view, nil
}

// Caller holds state.mu. In-flight generations are never evicted and counts of
// completed projections and their JSON sizes are bounded independently of SQL.
func (s *Service) pruneStatisticsMemoryLocked() {
	state := s.snapshots
	for {
		bytes := 0
		oldestKey := ""
		var oldest time.Time
		for key, entry := range state.entries {
			bytes += entry.bytes
			if !state.running[key] && (oldestKey == "" || entry.lastUsed.Before(oldest)) {
				oldestKey = key
				oldest = entry.lastUsed
			}
		}
		if len(state.entries) <= statisticsMaxEntries && bytes <= statisticsMaxBytes {
			return
		}
		if oldestKey == "" {
			return
		}
		delete(state.entries, oldestKey)
	}
}

func (s *Service) WarmChannelStatistics(ctx context.Context) (int, error) {
	if s.snapshots == nil {
		return 0, nil
	}
	state := s.snapshots
	state.mu.Lock()
	ranges := []string{"today"}
	for _, key := range []string{"24h", "7d", "30d", "all"} {
		if last := state.active[key]; !last.IsZero() && s.now().Sub(last) < 10*time.Minute {
			ranges = append(ranges, key)
		}
	}
	// Advance even while both workers are busy so long-running ranges cannot
	// starve ranges later in the list on every scheduler tick.
	start := state.warmCursor % len(ranges)
	state.warmCursor = (start + 1) % len(ranges)
	state.mu.Unlock()
	queued := 0
	for i := range ranges {
		key := ranges[(start+i)%len(ranges)]
		if err := ctx.Err(); err != nil {
			return queued, err
		}
		view, err := s.statisticsSnapshot(ctx, key, false)
		if err != nil {
			return queued, err
		}
		if view.Refreshing {
			queued++
		}
	}
	return queued, nil
}

func (s *Service) StopStatisticsBackgroundWork() {
	if s.snapshots == nil {
		return
	}
	state := s.snapshots
	state.mu.Lock()
	state.stopped = true
	state.cancel()
	state.mu.Unlock()
	state.wg.Wait()
}
