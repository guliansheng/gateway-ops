package channelstats

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

const statisticsFreshFor = time.Minute
const statisticsRefreshAhead = 15 * time.Second
const statisticsRetryAfter = 15 * time.Second
const statisticsActiveFor = 2 * time.Minute
const statisticsIdleRefreshInterval = 5 * time.Minute
const statisticsMaxEntries = 32
const statisticsMaxBytes = 16 << 20

// Version 1 deducts CNY income explicitly linked to each channel. Earlier
// captures remain display-only history and cannot satisfy this generation.
const statisticsAccountingVersion = 1

// Complete describes the captured interval; Stale describes its current freshness.
// Neither a read nor a failed refresh changes UpdatedAt or any captured amount.
type Snapshot struct {
	Range                   string            `json:"range"`
	AccountingVersion       int               `json:"accounting_version,omitempty"`
	ConfigurationKey        string            `json:"configuration_key"`
	DisplayConfigurationKey string            `json:"display_configuration_key"`
	RangeStart              *time.Time        `json:"range_start,omitempty"`
	RangeEnd                *time.Time        `json:"range_end,omitempty"`
	UpdatedAt               *time.Time        `json:"updated_at,omitempty"`
	CollectionStartedAt     *time.Time        `json:"collection_started_at,omitempty"`
	IntervalKind            string            `json:"interval_kind,omitempty"`
	Complete                bool              `json:"complete"`
	DisplayComplete         bool              `json:"display_complete"`
	Stale                   bool              `json:"stale"`
	Refreshing              bool              `json:"refreshing"`
	CollectionIssue         string            `json:"collection_issue,omitempty"`
	Metrics                 []Metric          `json:"metrics"`
	Summary                 StatisticsSummary `json:"summary"`
}

type StatisticsSummary struct {
	RelayStationCount        int                 `json:"relay_station_count,omitempty"`
	ConsumptionAmount        float64             `json:"consumption_amount"`
	GrossConsumptionAmount   float64             `json:"gross_consumption_amount"`
	LinkedIncomeAmount       float64             `json:"linked_income_amount"`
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

type statisticsHistoryStore interface {
	LoadHistory(context.Context, string, string, time.Time, int) ([]storage.ChannelStatisticsSnapshot, error)
}

type statisticsDisplayHistoryStore interface {
	LoadDisplayHistory(context.Context, string, time.Time, int) ([]storage.ChannelStatisticsSnapshot, error)
}

// Display identity belongs to this instance and selected range, rather than the
// mutable account/rate generation used to validate new collections and alerts.
func statisticsDisplayKey(inputs statisticsInputs) string {
	hash := sha256.Sum256([]byte("channel-statistics-display-v1:" + inputs.rangeName + ":" + inputs.until.Location().String()))
	return hex.EncodeToString(hash[:])
}

func statisticsDisplayable(view Snapshot) bool {
	return (view.Complete || view.DisplayComplete) && view.UpdatedAt != nil
}

func statisticsForDisplay(view Snapshot, inputs statisticsInputs) Snapshot {
	view = cloneStatistics(view)
	view.DisplayComplete = true
	view.DisplayConfigurationKey = statisticsDisplayKey(inputs)
	if view.ConfigurationKey != statisticsConfigurationKey(inputs.scope) {
		view.Stale = true
	}
	return view
}

type statisticsUsageSource interface {
	PrepareChannelStatistics(context.Context, []storage.Channel) (relay.ChannelStatisticsInputs, error)
	CollectChannelStatistics(context.Context, relay.ChannelStatisticsInputs, time.Time, time.Time) (relay.ChannelStatisticsUsage, error)
}

// Snapshot refreshes and fresh notification checks enter the same whole-round
// admission before starting their collection deadline. Legacy/isolated sources
// without this capability still receive the same bounded collection context.
type statisticsCollectionAdmitter interface {
	AcquireChannelStatisticsCollection(context.Context, string) (context.Context, func(), error)
}

type statisticsInputs struct {
	channels          []storage.Channel
	usage             relay.ChannelStatisticsInputs
	rangeName         string
	since, until      time.Time
	scope, key        string
	configurationHash string
	linkedIncome      map[uint]float64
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
	mu            sync.Mutex
	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup
	stopped       bool
	store         SnapshotStore
	entries       map[string]*statisticsEntry
	loads         map[string]*statisticsLoad
	running       map[string]bool
	active        map[string]time.Time
	rangeRunning  map[string]bool
	rangeNextWarm map[string]time.Time
	warmCursor    int
	nextPrune     time.Time
}

// EnableSnapshots is called during application wiring, before any requests or
// scheduler work. Notification checks deliberately keep their fresh-read path.
func (s *Service) EnableSnapshots(store SnapshotStore) {
	ctx, cancel := context.WithCancel(context.Background())
	s.snapshots = &statisticsState{ctx: ctx, cancel: cancel, store: store,
		entries: make(map[string]*statisticsEntry), loads: make(map[string]*statisticsLoad),
		running: make(map[string]bool), active: make(map[string]time.Time),
		rangeRunning: make(map[string]bool), rangeNextWarm: make(map[string]time.Time)}
}

func (s *Service) SnapshotsEnabled() bool { return s.snapshots != nil }

func (s *Service) prepareStatistics(ctx context.Context, rawRange string) (statisticsInputs, error) {
	var inputs statisticsInputs
	now := s.now()
	inputs.since, inputs.until, inputs.rangeName = BoundsAt(now, rawRange)
	if inputs.until.IsZero() {
		inputs.until = now
	}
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
	inputs.linkedIncome, err = s.incomeTotals(ctx, inputs.channels, inputs.since, localStatisticsCutoff(inputs.since, inputs.until, inputs.rangeName))
	if err != nil {
		return inputs, err
	}
	// Calendar scopes turn over at midnight. The closed 24h scope turns over
	// at the UTC hour: a prior hour's amounts must never masquerade as this
	// hour's window. Version 2 invalidates the earlier date/cutoff semantics.
	zone := inputs.until.Location().String()
	stableRaw, err := json.Marshal(struct {
		Version             int
		Range, Zone, Source string
		Channels            []channelConfiguration
		LinkedIncome        map[uint]float64
	}{2, inputs.rangeName, zone, inputs.usage.ScopeHash, config, inputs.linkedIncome})
	if err != nil {
		return inputs, errors.New("invalid channel statistics configuration")
	}
	stableHash := sha256.Sum256(stableRaw)
	inputs.configurationHash = hex.EncodeToString(stableHash[:])
	intervalStart, intervalEnd := "", ""
	if !inputs.since.IsZero() {
		intervalStart = inputs.since.Format(time.RFC3339Nano)
	}
	intervalEnd = inputs.until.Format("2006-01-02")
	if inputs.rangeName == "24h" || inputs.rangeName == "yesterday" {
		intervalEnd = inputs.until.Format(time.RFC3339Nano)
	}
	raw, err := json.Marshal(struct {
		Version                         int
		Range, Start, End, Zone, Source string
		Channels                        []channelConfiguration
		LinkedIncome                    map[uint]float64
	}{3, inputs.rangeName, intervalStart, intervalEnd, zone, inputs.usage.ScopeHash, config, inputs.linkedIncome})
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

func statisticsScopeForInterval(inputs statisticsInputs, since, until time.Time, usageScope string, version int) (string, error) {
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
	start, end := "", ""
	if !since.IsZero() {
		start = since.Format(time.RFC3339Nano)
	}
	end = until.Format("2006-01-02")
	if inputs.rangeName == "24h" || inputs.rangeName == "yesterday" {
		end = until.Format(time.RFC3339Nano)
	}
	var raw []byte
	var err error
	if version >= 3 {
		raw, err = json.Marshal(struct {
			Version                         int
			Range, Start, End, Zone, Source string
			Channels                        []channelConfiguration
			LinkedIncome                    map[uint]float64
		}{version, inputs.rangeName, start, end, until.Location().String(), usageScope, config, inputs.linkedIncome})
	} else {
		raw, err = json.Marshal(struct {
			Version                         int
			Range, Start, End, Zone, Source string
			Channels                        []channelConfiguration
		}{version, inputs.rangeName, start, end, until.Location().String(), usageScope, config})
	}
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:]), nil
}

func statisticsIntervalKind(rangeName string) string {
	if rangeName == "24h" {
		return "closed_24h"
	}
	return "calendar"
}

func coldStatistics(inputs statisticsInputs) Snapshot {
	view := Snapshot{Range: inputs.rangeName, ConfigurationKey: statisticsConfigurationKey(inputs.scope), DisplayConfigurationKey: statisticsDisplayKey(inputs),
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

// ReadSnapshot reuses the local complete financial projection without starting
// another collector. Cost summaries share the existing scheduled financial read.
func (s *Service) ReadSnapshot(ctx context.Context, rawRange string) (Snapshot, error) {
	return s.readStatisticsSnapshot(ctx, rawRange, false, false)
}

func (s *Service) statisticsSnapshot(ctx context.Context, rawRange string, requested bool) (Snapshot, error) {
	return s.readStatisticsSnapshot(ctx, rawRange, requested, true)
}

func (s *Service) readStatisticsSnapshot(ctx context.Context, rawRange string, requested, refresh bool) (Snapshot, error) {
	if s.snapshots == nil {
		return Snapshot{}, errors.New("channel statistics snapshots are unavailable")
	}
	localCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	inputs, err := s.prepareStatistics(localCtx, rawRange)
	cancel()
	if err != nil {
		// Failed local preparation must not hide a capture that was already
		// completed. This key is display-only and never queues collection.
		inputs.scope, inputs.configurationHash = "", ""
		inputs.key = "display:" + statisticsDisplayKey(inputs)
		if view, found := s.previousStatisticsDisplay(ctx, inputs); found {
			return view, nil
		}
		return Snapshot{}, err
	}
	state := s.snapshots
	now := s.now()
	state.mu.Lock()
	if requested {
		state.active[inputs.rangeName] = now
	}
	entry := state.entries[inputs.key]
	{
		// Account/rate synchronization may invalidate the current collection, but
		// it must not erase the last real capture for this selected range. Always
		// consider newer captures from another completed generation as well.
		for _, previous := range state.entries {
			if statisticsDisplayable(previous.view) && previous.view.Range == inputs.rangeName && (entry == nil || entry.view.UpdatedAt == nil || entry.view.UpdatedAt.Before(*previous.view.UpdatedAt)) {
				next := *previous
				next.view = statisticsForDisplay(previous.view, inputs)
				next.expiresAt = *previous.view.UpdatedAt
				// A changed ledger/configuration must not inherit another
				// generation's successful-refresh delay or failed retry timer.
				next.nextAttempt, next.issue = time.Time{}, ""
				next.lastUsed = now
				if entry != nil {
					next.nextAttempt, next.issue = entry.nextAttempt, entry.issue
				}
				entry = &next
			}
		}
		if entry != nil && statisticsDisplayable(entry.view) {
			state.entries[inputs.key] = entry
		}
	}
	hasView := entry != nil && statisticsDisplayable(entry.view)
	s.pruneStatisticsMemoryLocked()
	state.mu.Unlock()
	if !hasView {
		s.restoreStatistics(ctx, inputs)
	}
	if refresh {
		s.queueStatistics(inputs)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	entry = state.entries[inputs.key]
	view := coldStatistics(inputs)
	if entry != nil {
		entry.lastUsed = now
		if statisticsDisplayable(entry.view) {
			view = statisticsForDisplay(entry.view, inputs)
			view.Stale = view.Stale || !now.Before(entry.expiresAt)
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
			var row *storage.ChannelStatisticsSnapshot
			var err error
			if inputs.scope != "" {
				row, err = state.store.Load(readCtx, inputs.rangeName, inputs.scope, s.now())
			}
			view, valid := decodeStatisticsDisplaySnapshot(row, inputs, s.now())
			if inputs.scope != "" && err == nil && !valid {
				if historyStore, ok := state.store.(statisticsHistoryStore); ok {
					var rows []storage.ChannelStatisticsSnapshot
					rows, err = historyStore.LoadHistory(readCtx, inputs.rangeName, inputs.configurationHash, s.now(), 64)
					if err == nil {
						row = newestValidStatisticsHistory(rows, inputs, s.now())
						view, valid = decodeStatisticsDisplaySnapshot(row, inputs, s.now())
					}
				}
			}
			if err == nil {
				if historyStore, ok := state.store.(statisticsDisplayHistoryStore); ok {
					rows, displayErr := historyStore.LoadDisplayHistory(readCtx, inputs.rangeName, s.now(), 64)
					if displayErr != nil && !valid {
						err = displayErr
					}
					if displayErr == nil {
						for index := range rows {
							candidate, accepted := decodeStatisticsPreviousCapture(&rows[index], inputs, s.now())
							if accepted && (!valid || view.UpdatedAt.Before(*candidate.UpdatedAt)) {
								view, valid, row = candidate, true, &rows[index]
							}
						}
					}
				}
			}
			cancel()
			state.mu.Lock()
			defer state.mu.Unlock()
			if err == nil && valid && !state.stopped {
				current := state.entries[inputs.key]
				if current == nil || !statisticsDisplayable(current.view) || current.view.UpdatedAt.Before(*view.UpdatedAt) {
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

func newestValidStatisticsHistory(rows []storage.ChannelStatisticsSnapshot, inputs statisticsInputs, now time.Time) *storage.ChannelStatisticsSnapshot {
	var latest *storage.ChannelStatisticsSnapshot
	for index := range rows {
		row := &rows[index]
		if _, valid := decodeStatisticsDisplaySnapshot(row, inputs, now); valid && (latest == nil || latest.SnapshotAt.Before(row.SnapshotAt)) {
			latest = row
		}
	}
	return latest
}

// historyStatisticsInputs derives the old logical window in the current zone.
// The source hash is recomputed from today's actual sources/credentials/bindings;
// matching channel IDs or a claimed stable identity alone never validates a row.
func historyStatisticsInputs(view Snapshot, row *storage.ChannelStatisticsSnapshot, inputs statisticsInputs) (statisticsInputs, bool) {
	if view.RangeEnd == nil || view.CollectionStartedAt == nil || view.RangeEnd.After(inputs.until) || view.UpdatedAt == nil || view.UpdatedAt.Before(*view.RangeEnd) {
		return statisticsInputs{}, false
	}
	historical := inputs
	cutoff := view.RangeEnd.In(inputs.until.Location())
	if inputs.rangeName == "24h" {
		cutoff = view.RangeEnd.UTC()
		historical.since, historical.until = cutoff.Add(-24*time.Hour), cutoff
	} else {
		// Every calendar range records an end within its collection day; that
		// day (not today's date) reconstructs the old logical range boundary.
		anchor := cutoff
		historical.since, historical.until, _ = BoundsAt(anchor, inputs.rangeName)
		if historical.until.IsZero() {
			historical.until = cutoff
		}
	}
	for _, source := range []string{inputs.usage.ScopeHash, inputs.usage.LegacyScopeHash} {
		if source == "" {
			continue
		}
		for _, version := range []int{3, 2} {
			scope, err := statisticsScopeForInterval(historical, historical.since, historical.until, source, version)
			if err == nil && row.ScopeHash == scope && view.ConfigurationKey == statisticsConfigurationKey(scope) {
				historical.scope, historical.key = scope, historical.rangeName+":"+scope
				return historical, true
			}
		}
	}
	return statisticsInputs{}, false
}

// decodeStatisticsSnapshot remains strict about the requested interval. Display
// history has a separate entrypoint so it cannot be mistaken for current coverage.
func decodeStatisticsSnapshot(row *storage.ChannelStatisticsSnapshot, inputs statisticsInputs, now time.Time) (Snapshot, bool) {
	if row == nil || row.ScopeHash != inputs.scope {
		return Snapshot{}, false
	}
	return decodeStatisticsDisplaySnapshot(row, inputs, now)
}

func decodeStatisticsDisplaySnapshot(row *storage.ChannelStatisticsSnapshot, inputs statisticsInputs, now time.Time) (Snapshot, bool) {
	var view Snapshot
	if row == nil || row.SnapshotVersion != 1 || row.RangeKey != inputs.rangeName || row.SnapshotAt.IsZero() || row.SnapshotAt.After(now) || len(row.SnapshotJSON) == 0 || len(row.SnapshotJSON) > storage.MaxChannelStatisticsSnapshotBytes || (row.ConfigurationHash != "" && row.ConfigurationHash != inputs.configurationHash) {
		return view, false
	}
	if json.Unmarshal([]byte(row.SnapshotJSON), &view) != nil {
		return Snapshot{}, false
	}
	validationInputs := inputs
	if row.ScopeHash != inputs.scope {
		var valid bool
		validationInputs, valid = historyStatisticsInputs(view, row, inputs)
		if !valid {
			return Snapshot{}, false
		}
	}
	if !validStatisticsSnapshot(view, validationInputs, now) {
		return Snapshot{}, false
	}
	if delta := view.UpdatedAt.Sub(row.SnapshotAt); delta > time.Millisecond || delta < -time.Millisecond {
		return Snapshot{}, false
	}
	view.DisplayConfigurationKey = inputs.configurationHash
	return view, true
}

func validStatisticsSnapshot(view Snapshot, inputs statisticsInputs, now time.Time) bool {
	if !validIncomeAccounting(view) || !view.Complete || view.Stale || view.Refreshing || view.CollectionIssue != "" || view.Range != inputs.rangeName || view.ConfigurationKey != statisticsConfigurationKey(inputs.scope) || view.UpdatedAt == nil || view.UpdatedAt.IsZero() || view.UpdatedAt.After(now) || (view.DisplayConfigurationKey != "" && view.DisplayConfigurationKey != inputs.configurationHash) || view.RangeEnd == nil || view.RangeEnd.IsZero() || view.CollectionStartedAt == nil || view.CollectionStartedAt.IsZero() || view.CollectionStartedAt.After(*view.UpdatedAt) || view.RangeEnd.After(*view.CollectionStartedAt) || view.IntervalKind != statisticsIntervalKind(inputs.rangeName) || len(view.Metrics) != len(inputs.channels) || !view.Summary.UserChargeComplete || !view.Summary.UserChargeBreakdown.ChannelComplete {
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
	} else if inputs.rangeName == "yesterday" {
		if !view.RangeEnd.Equal(inputs.until) {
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
	return s.queueStatisticsRefresh(inputs, false)
}

// Unattended ranges share the same workers but do not compete at the active
// refresh cadence. Explicit page reads bypass only the idle interval, never the
// running, freshness, failure-retry or shared upstream rate-limit checks.
func (s *Service) queueStatisticsRefresh(inputs statisticsInputs, background bool) bool {
	state := s.snapshots
	state.mu.Lock()
	defer state.mu.Unlock()
	now := s.now()
	if state.stopped || state.running[inputs.key] || state.rangeRunning[inputs.rangeName] || len(state.running) >= 2 {
		return false
	}
	active := inputs.rangeName == "today" || now.Before(state.active[inputs.rangeName].Add(statisticsActiveFor))
	if background && !active && now.Before(state.rangeNextWarm[inputs.rangeName]) {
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
	state.rangeRunning[inputs.rangeName] = true
	state.rangeNextWarm[inputs.rangeName] = now.Add(statisticsIdleRefreshInterval)
	state.wg.Add(1)
	go s.refreshStatistics(inputs)
	s.pruneStatisticsMemoryLocked()
	return true
}

func statisticsIssue(err error) string {
	var failure *relay.ChannelStatisticsError
	if errors.As(err, &failure) {
		details := failure.SafeDetails()
		if details.Category == relay.ChannelStatisticsCanceled {
			// Preserve the public timeout vocabulary for canceled collections.
			return "timeout"
		}
		return string(details.Category)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout"
	}
	return "upstream_error"
}

func statisticsSafeError(category relay.ChannelStatisticsErrorCategory, stage relay.ChannelStatisticsErrorStage, cause error) error {
	return relay.NewChannelStatisticsError(relay.ChannelStatisticsErrorDetails{Category: category, Stage: stage}, cause)
}

// Called only outside snapshots.mu. Never pass an error object, raw cause,
// configuration digest, URL, upstream text, payload or database query to slog.
func (s *Service) logStatisticsFailure(message, rangeName string, err error, elapsed time.Duration) {
	if s.log == nil {
		return
	}
	failure := relay.NewChannelStatisticsError(relay.ChannelStatisticsErrorDetails{Stage: relay.ChannelStatisticsStageValidate}, err)
	var typed *relay.ChannelStatisticsError
	if errors.As(err, &typed) {
		failure = typed
	}
	details := failure.SafeDetails()
	switch rangeName {
	case "today", "yesterday", "24h", "7d", "30d", "all":
	default:
		rangeName = "unknown"
	}
	fields := []any{"range", rangeName, "category", string(details.Category), "stage", string(details.Stage),
		"station_id", details.StationID, "request_kind", string(details.RequestKind), "http_status", details.HTTPStatus,
		"task_count", details.TaskCount, "started_task_count", details.StartedTaskCount,
		"completed_task_count", details.CompletedTaskCount, "successful_task_count", details.SuccessfulTaskCount,
		"elapsed_ms", max(0, elapsed.Milliseconds()), "task_elapsed_ms", details.Elapsed.Milliseconds(),
		"retry_after_ms", details.RetryAfter.Milliseconds(), "field", string(details.Field)}
	if details.AccountID != nil {
		fields = append(fields, "account_id", *details.AccountID)
	}
	s.log.Warn(message, fields...)
}

func (s *Service) refreshStatistics(inputs statisticsInputs) {
	state := s.snapshots
	defer state.wg.Done()
	// Queueing for shared whole-round admission must not spend the collection's
	// 90-second deadline. collectStatistics starts that deadline after admission;
	// state.ctx still cancels both queued and active work during shutdown.
	ctx := state.ctx
	startedAt := time.Now()
	var refreshErr error
	defer func() {
		state.mu.Lock()
		delete(state.running, inputs.key)
		delete(state.rangeRunning, inputs.rangeName)
		if entry := state.entries[inputs.key]; entry != nil && refreshErr != nil {
			retryAfter := statisticsRetryAfter
			var failure *relay.ChannelStatisticsError
			if errors.As(refreshErr, &failure) {
				// SafeDetails clamps upstream cooldowns to [0, 5 minutes].
				// Explicit reads must not restart collection before they expire.
				retryAfter = max(retryAfter, failure.SafeDetails().RetryAfter)
			}
			entry.nextAttempt = s.now().Add(retryAfter)
			entry.issue = statisticsIssue(refreshErr)
		}
		state.mu.Unlock()
		if refreshErr != nil {
			s.logStatisticsFailure("channel statistics refresh failed", inputs.rangeName, refreshErr, time.Since(startedAt))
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
	if err != nil {
		var typed *relay.ChannelStatisticsError
		if errors.As(err, &typed) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			refreshErr = err
		} else {
			refreshErr = statisticsSafeError(relay.ChannelStatisticsLocalStorage, relay.ChannelStatisticsStageRevalidate, err)
		}
		return
	}
	if current.key != inputs.key {
		refreshErr = statisticsSafeError(relay.ChannelStatisticsConfigurationChanged, relay.ChannelStatisticsStageRevalidate, nil)
		return
	}
	body, err := json.Marshal(view)
	if err != nil || len(body) > storage.MaxChannelStatisticsSnapshotBytes {
		refreshErr = statisticsSafeError(relay.ChannelStatisticsInvalidResponse, relay.ChannelStatisticsStageSnapshotSave, err)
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
	err = state.store.Save(writeCtx, storage.ChannelStatisticsSnapshot{RangeKey: inputs.rangeName, ScopeHash: inputs.scope, ConfigurationHash: inputs.configurationHash, SnapshotVersion: 1, SnapshotJSON: string(body), SnapshotAt: *view.UpdatedAt})
	writeCancel()
	if err != nil {
		s.logStatisticsFailure("channel statistics persistence failed", inputs.rangeName,
			statisticsSafeError(relay.ChannelStatisticsLocalStorage, relay.ChannelStatisticsStageSnapshotSave, err), time.Since(startedAt))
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
	admitter, admitted := s.usage.(statisticsCollectionAdmitter)
	if admitted {
		admittedCtx, release, err := admitter.AcquireChannelStatisticsCollection(ctx, inputs.rangeName)
		if err != nil {
			return Snapshot{}, statisticsSafeError("", relay.ChannelStatisticsStageGate, err)
		}
		defer release()
		ctx = admittedCtx
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	startedAt := s.now()
	if admitted {
		// Waiting may cross a calendar/hour boundary or a configuration edit.
		// Never collect under new inputs and publish them with the queued key;
		// reject that generation before any upstream read and let it be requeued.
		checkCtx, checkCancel := context.WithTimeout(ctx, 2*time.Second)
		current, err := s.prepareStatistics(checkCtx, inputs.rangeName)
		checkCancel()
		if err != nil {
			var typed *relay.ChannelStatisticsError
			if errors.As(err, &typed) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return Snapshot{}, err
			}
			return Snapshot{}, statisticsSafeError(relay.ChannelStatisticsLocalStorage, relay.ChannelStatisticsStageRevalidate, err)
		}
		if current.key != inputs.key {
			return Snapshot{}, statisticsSafeError(relay.ChannelStatisticsConfigurationChanged, relay.ChannelStatisticsStageRevalidate, nil)
		}
	}
	consumptionSource, ok := s.consumption.(interface {
		ChannelConsumptionTotalsAt(context.Context, time.Time, time.Time) (map[uint]float64, error)
	})
	if !ok {
		return Snapshot{}, statisticsSafeError(relay.ChannelStatisticsLocalStorage, relay.ChannelStatisticsStageLocalRead, nil)
	}
	localCutoff := inputs.until
	if inputs.rangeName == "yesterday" {
		// Existing local balance/recharge repositories use inclusive cutoffs.
		// Keep midnight itself out of the previous calendar day.
		localCutoff = localCutoff.Add(-time.Nanosecond)
	}
	consumption, err := consumptionSource.ChannelConsumptionTotalsAt(ctx, inputs.since, localCutoff)
	if err != nil {
		return Snapshot{}, statisticsSafeError(relay.ChannelStatisticsLocalStorage, relay.ChannelStatisticsStageLocalRead, err)
	}
	rechargeSource, ok := s.recharges.(interface {
		ChannelRechargeTotalsAt(context.Context, time.Time) (map[uint]float64, error)
	})
	if !ok {
		return Snapshot{}, statisticsSafeError(relay.ChannelStatisticsLocalStorage, relay.ChannelStatisticsStageLocalRead, nil)
	}
	recharges, err := rechargeSource.ChannelRechargeTotalsAt(ctx, localCutoff)
	if err != nil {
		return Snapshot{}, statisticsSafeError(relay.ChannelStatisticsLocalStorage, relay.ChannelStatisticsStageLocalRead, err)
	}
	usage, err := s.usage.(statisticsUsageSource).CollectChannelStatistics(ctx, inputs.usage, inputs.since, inputs.until)
	if err != nil {
		return Snapshot{}, statisticsSafeError("", "", err)
	}
	view := Snapshot{Range: inputs.rangeName, AccountingVersion: statisticsAccountingVersion, ConfigurationKey: statisticsConfigurationKey(inputs.scope), DisplayConfigurationKey: inputs.configurationHash,
		RangeEnd: &inputs.until, CollectionStartedAt: &startedAt, IntervalKind: statisticsIntervalKind(inputs.rangeName),
		Complete: true, Metrics: make([]Metric, 0, len(inputs.channels))}
	if !inputs.since.IsZero() {
		view.RangeStart = &inputs.since
	}
	view.Summary.RelayStationCount = inputs.usage.StationCount()
	var channelCharges float64
	for _, ch := range inputs.channels {
		interval, present := usage.Channels[ch.ID]
		if !present || !interval.Complete {
			return Snapshot{}, statisticsSafeError(relay.ChannelStatisticsInvalidResponse, relay.ChannelStatisticsStageValidate, nil)
		}
		for _, amount := range []struct {
			value float64
			field relay.ChannelStatisticsAmountField
		}{
			{ch.RechargeMultiplier, relay.ChannelStatisticsFieldMultiplier},
			{interval.Cost, relay.ChannelStatisticsFieldChannelCost},
			{interval.UserCharge, relay.ChannelStatisticsFieldChannelCharge},
			{consumption[ch.ID], relay.ChannelStatisticsFieldConsumption},
			{recharges[ch.ID], relay.ChannelStatisticsFieldRecharge},
		} {
			if !validAmount(amount.value) {
				return Snapshot{}, relay.NewChannelStatisticsError(relay.ChannelStatisticsErrorDetails{
					Category: relay.ChannelStatisticsInvalidAmount, Stage: relay.ChannelStatisticsStageValidate, Field: amount.field,
				}, nil)
			}
		}
		metric := AmountsWithIncome(ch, interval, consumption[ch.ID], recharges[ch.ID], inputs.linkedIncome[ch.ID])
		view.Metrics = append(view.Metrics, metric)
		view.Summary.ConsumptionAmount += metric.ConsumptionAmount
		view.Summary.GrossConsumptionAmount += metric.GrossConsumptionAmount
		view.Summary.LinkedIncomeAmount += metric.LinkedIncomeAmount
		view.Summary.CumulativeRechargeAmount += metric.CumulativeRechargeAmount
		view.Summary.MatchedAccountCount += metric.MatchedAccountCount
		channelCharges += metric.UserChargeAmount
	}
	if !validAmount(usage.TotalUserCharge) || !validAmount(usage.ExcludedUserCharge) {
		field := relay.ChannelStatisticsFieldTotalCharge
		if !validAmount(usage.ExcludedUserCharge) {
			field = relay.ChannelStatisticsFieldExcludedCharge
		}
		return Snapshot{}, relay.NewChannelStatisticsError(relay.ChannelStatisticsErrorDetails{
			Category: relay.ChannelStatisticsInvalidAmount, Stage: relay.ChannelStatisticsStageValidate, Field: field,
		}, nil)
	}
	net := usage.TotalUserCharge - usage.ExcludedUserCharge
	unlinked := net - channelCharges
	tolerance := ProfitEpsilon * math.Max(1, math.Max(usage.TotalUserCharge, math.Max(usage.ExcludedUserCharge, channelCharges)))
	if net < -tolerance || unlinked < -tolerance {
		return Snapshot{}, statisticsSafeError(relay.ChannelStatisticsInvalidAmount, relay.ChannelStatisticsStageValidate, nil)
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
		return Snapshot{}, statisticsSafeError(relay.ChannelStatisticsInvalidResponse, relay.ChannelStatisticsStageValidate, nil)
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
	ranges := []string{"today", "yesterday", "24h", "7d", "30d", "all"}
	// Today is its own first tier, not another member of the rotating active
	// class. Recently viewed and idle ranges retain their rotating order so
	// available non-today workers do not repeatedly favor one historical range.
	start := state.warmCursor % len(ranges)
	state.warmCursor = (start + 1) % len(ranges)
	now := s.now()
	ordered := make([]string, 0, len(ranges))
	ordered = append(ordered, "today")
	for _, active := range []bool{true, false} {
		for i := range ranges {
			key := ranges[(start+i)%len(ranges)]
			if key == "today" {
				continue
			}
			isActive := now.Before(state.active[key].Add(statisticsActiveFor))
			if isActive == active {
				ordered = append(ordered, key)
			}
		}
	}
	state.mu.Unlock()
	queued := 0
	for _, key := range ordered {
		if err := ctx.Err(); err != nil {
			return queued, err
		}
		state.mu.Lock()
		busy := state.stopped || len(state.running) >= 2
		eligible := !state.rangeRunning[key] && (key == "today" || now.Before(state.active[key].Add(statisticsActiveFor)) || !now.Before(state.rangeNextWarm[key]))
		state.mu.Unlock()
		if busy || queued >= 2 {
			break
		}
		if !eligible {
			continue
		}
		localCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		inputs, err := s.prepareStatistics(localCtx, key)
		cancel()
		if err != nil {
			return queued, err
		}
		state.mu.Lock()
		entry := state.entries[inputs.key]
		hasView := entry != nil && statisticsDisplayable(entry.view)
		state.mu.Unlock()
		if !hasView {
			s.restoreStatistics(ctx, inputs)
		}
		if s.queueStatisticsRefresh(inputs, true) {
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
