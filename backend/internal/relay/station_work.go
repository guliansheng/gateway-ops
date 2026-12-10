package relay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// A station's inventory and mutations must stay ordered, but another station's
// network I/O must not hold them up. Tokens make waiting cancelable as well.
type relayStationGate struct {
	token chan struct{}
}

func newRelayStationGate() *relayStationGate {
	return &relayStationGate{token: make(chan struct{}, 1)}
}

func (g *relayStationGate) lock(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case g.token <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-g.token
			return nil, err
		}
		return func() { <-g.token }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) lockStation(ctx context.Context, stationID uint) (func(), error) {
	s.stationWorkMu.Lock()
	if s.stationWork == nil {
		s.stationWork = make(map[uint]*relayStationGate)
	}
	gate := s.stationWork[stationID]
	if gate == nil {
		gate = newRelayStationGate()
		s.stationWork[stationID] = gate
	}
	s.stationWorkMu.Unlock()
	return gate.lock(ctx)
}

// Billing probes can run alongside inventory reads. Destructive operations and
// endpoint edits join this separate gate so a batch cannot keep mutating an old
// source after a deletion or source change has completed. Always acquire this
// gate before the inventory gate.
func (s *Service) lockStationProbe(ctx context.Context, stationID uint) (func(), error) {
	s.stationProbeMu.Lock()
	if s.stationProbes == nil {
		s.stationProbes = make(map[uint]*relayStationGate)
	}
	gate := s.stationProbes[stationID]
	if gate == nil {
		gate = newRelayStationGate()
		s.stationProbes[stationID] = gate
	}
	s.stationProbeMu.Unlock()
	return gate.lock(ctx)
}

func (s *Service) stationSourceRevision(stationID uint) uint64 {
	s.stationWorkMu.Lock()
	defer s.stationWorkMu.Unlock()
	return s.stationSourceRevisions[stationID]
}

func (s *Service) advanceStationSourceRevision(stationID uint) {
	s.stationWorkMu.Lock()
	defer s.stationWorkMu.Unlock()
	if s.stationSourceRevisions == nil {
		s.stationSourceRevisions = make(map[uint]uint64)
	}
	s.stationSourceRevisions[stationID]++
}

var errStationWorkStale = errors.New("中转站来源或账号已变化，旧任务结果已忽略")

// Called with the station gate held. The revision rejects A -> B -> A edits,
// while persisted source and ciphertext checks also protect newly loaded work.
func (s *Service) currentStationWork(ctx context.Context, expected storage.RelayStation, revision uint64) (*storage.RelayStation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	current, err := s.stations.FindByIDContext(ctx, expected.ID)
	if err != nil {
		return nil, err
	}
	if s.stationSourceRevision(expected.ID) != revision ||
		accountFinancialSourceKey(current.BaseURL) != accountFinancialSourceKey(expected.BaseURL) ||
		current.APIKeyCipher != expected.APIKeyCipher {
		return nil, errStationWorkStale
	}
	if err := s.checkAccountFinancialSource(*current); err != nil {
		return nil, err
	}
	return current, nil
}

func sameWorkAccount(expected, current storage.RelayAccount) bool {
	return expected.ID != 0 && expected.ID == current.ID && expected.ExternalID == current.ExternalID &&
		expected.RelayStationID == current.RelayStationID && expected.BaseURL == current.BaseURL &&
		expected.Type == current.Type && expected.Platform == current.Platform
}

func sameRemoteWorkAccount(remote remoteAccount, current storage.RelayAccount) bool {
	return remote.ID == current.ExternalID && remote.Credentials.BaseURL == current.BaseURL &&
		remote.Type == current.Type && remote.Platform == current.Platform
}

const (
	snapshotWorkStationLimit = 128
	snapshotWorkConcurrency  = 2
	snapshotTelemetryBudget  = 2 * time.Minute
	snapshotPolicyBudget     = 30 * time.Second
)

type relaySnapshotInput struct {
	station    storage.RelayStation
	apiKey     string
	accounts   []remoteAccount
	groups     []remoteGroup
	identities []storage.RelayAccount
	revision   uint64
}

type relaySnapshotWork struct {
	pending *relaySnapshotInput
}

// One service-owned worker per station, at most one latest pending inventory,
// and two running stations globally. No caller context owns this shared work.
func (s *Service) queueSnapshotWork(input relaySnapshotInput) {
	s.snapshotWorkMu.Lock()
	defer s.snapshotWorkMu.Unlock()
	if existing := s.snapshotWork[input.station.ID]; existing != nil {
		existing.pending = &input
		return
	}
	if len(s.snapshotWork) >= snapshotWorkStationLimit {
		return
	}
	ctx, done, ok := s.beginMonitorBackgroundWork()
	if !ok {
		return
	}
	if s.snapshotWork == nil {
		s.snapshotWork = make(map[uint]*relaySnapshotWork)
	}
	if s.snapshotWorkSlots == nil {
		s.snapshotWorkSlots = make(chan struct{}, snapshotWorkConcurrency)
	}
	work := &relaySnapshotWork{pending: &input}
	s.snapshotWork[input.station.ID] = work
	go func() {
		defer done()
		defer func() {
			s.snapshotWorkMu.Lock()
			if s.snapshotWork[input.station.ID] == work {
				delete(s.snapshotWork, input.station.ID)
			}
			s.snapshotWorkMu.Unlock()
		}()
		for {
			select {
			case s.snapshotWorkSlots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			s.snapshotWorkMu.Lock()
			next := work.pending
			work.pending = nil
			s.snapshotWorkMu.Unlock()
			if ctx.Err() == nil && next != nil {
				s.runSnapshotWork(ctx, *next)
			}
			<-s.snapshotWorkSlots
			s.snapshotWorkMu.Lock()
			if ctx.Err() != nil || work.pending == nil {
				// Remove under the same mutex as queue admission, so a sync
				// arriving during worker exit cannot lose its pending input.
				delete(s.snapshotWork, input.station.ID)
				s.snapshotWorkMu.Unlock()
				return
			}
			s.snapshotWorkMu.Unlock()
		}
	}()
}

func (s *Service) runSnapshotWork(parent context.Context, input relaySnapshotInput) {
	// Check before spending upstream budget as well as before committing.
	unlock, err := s.lockStation(parent, input.station.ID)
	if err != nil {
		return
	}
	_, err = s.currentStationWork(parent, input.station, input.revision)
	unlock()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(parent, snapshotTelemetryBudget)
	type accountIdentity struct {
		ID         uint
		ExternalID int64
	}
	identities := make([]accountIdentity, 0, len(input.identities))
	for _, account := range input.identities {
		identities = append(identities, accountIdentity{account.ID, account.ExternalID})
	}
	scope, _ := json.Marshal(struct {
		StationID uint
		Revision  uint64
		Accounts  []accountIdentity
	}{input.station.ID, input.revision, identities})
	latencies := s.fetchAccountLatencies(ctx, input.station.BaseURL, input.apiKey, input.accounts, input.groups, string(scope))
	metrics := s.fetchAccountTrafficMetrics(ctx, input.station.BaseURL, input.apiKey, input.accounts)
	cancel()
	if parent.Err() != nil {
		return
	}
	// Preserve already successful samples even if another optional read ran
	// out of time. Their original event/window times remain unchanged.
	commitCtx, commitCancel := context.WithTimeout(parent, 8*time.Second)
	_ = s.commitSnapshotTelemetry(commitCtx, input, latencies, metrics)
	commitCancel()
	// Policies use fresh local inputs and remain ordered with manual mutations.
	// The budget bounds remote execution; context-free legacy local repository
	// calls may take longer when the database itself is unresponsive.
	policyCtx, policyCancel := context.WithTimeout(parent, snapshotPolicyBudget)
	defer policyCancel()
	unlock, err = s.lockStation(policyCtx, input.station.ID)
	if err != nil {
		return
	}
	defer unlock()
	station, err := s.currentStationWork(policyCtx, input.station, input.revision)
	if err != nil {
		return
	}
	if station.AutoAdjustEnabled || station.AutoAdjustNoProfitEnabled {
		if err := s.applyAutomaticAdjustments(policyCtx, station); err != nil {
			return
		}
	}
	if station.AutoPriorityEnabled {
		if err := s.applyAutomaticPriorities(policyCtx, station); err != nil {
			return
		}
	}
	_ = s.applyDynamicMonitor(policyCtx, station)
}

func latestLatencyTime(raw string) time.Time {
	var samples []storage.RelayLatencySample
	if json.Unmarshal([]byte(raw), &samples) != nil {
		return time.Time{}
	}
	var latest time.Time
	for _, sample := range samples {
		if sample.CreatedAt.After(latest) {
			latest = sample.CreatedAt
		}
	}
	return latest
}

// Billing work captures only local identity under the inventory gate. Its
// network phase holds the independent probe gate, never the inventory gate.
func (s *Service) captureRateWork(ctx context.Context, stationID uint) (relaySnapshotInput, error) {
	unlock, err := s.lockStation(ctx, stationID)
	if err != nil {
		return relaySnapshotInput{}, err
	}
	defer unlock()
	station, err := s.stations.FindByIDContext(ctx, stationID)
	if err != nil {
		return relaySnapshotInput{}, err
	}
	if err := s.checkAccountFinancialSource(*station); err != nil {
		return relaySnapshotInput{}, err
	}
	if err := s.observeStationFinancialBindings(ctx, stationID); err != nil {
		return relaySnapshotInput{}, errors.New("保存账号历史财务关联失败，未更新倍率")
	}
	accounts, err := s.stations.ListAccountsContext(ctx, stationID)
	if err != nil {
		return relaySnapshotInput{}, err
	}
	apiKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil {
		return relaySnapshotInput{}, err
	}
	return relaySnapshotInput{station: *station, apiKey: apiKey, identities: accounts, revision: s.stationSourceRevision(stationID)}, nil
}

func (s *Service) commitRateWork(ctx context.Context, input relaySnapshotInput, remotes []remoteAccount, applyPolicies bool) error {
	unlock, err := s.lockStation(ctx, input.station.ID)
	if err != nil {
		return err
	}
	defer unlock()
	station, err := s.currentStationWork(ctx, input.station, input.revision)
	if err != nil {
		return err
	}
	accounts, err := s.stations.ListAccountsContext(ctx, input.station.ID)
	if err != nil {
		return err
	}
	byID := make(map[int64]storage.RelayAccount, len(accounts))
	for _, account := range accounts {
		byID[account.ExternalID] = account
	}
	expected := make(map[int64]storage.RelayAccount, len(input.identities))
	for _, account := range input.identities {
		expected[account.ExternalID] = account
	}
	updates := make([]storage.RelayAccountRateUpdate, 0, len(remotes))
	for _, remote := range remotes {
		current := byID[remote.ID]
		if !sameWorkAccount(expected[remote.ID], current) || !sameRemoteWorkAccount(remote, current) {
			if !applyPolicies {
				return errStationWorkStale
			}
			continue
		}
		cost, observed := upstreamProbeCost(remote.Extra)
		cost, observed = retainLastProbeCost(cost, observed, current)
		if cost != nil {
			updates = append(updates, storage.RelayAccountRateUpdate{ExternalID: remote.ID, RateMultiplier: cost, RateSource: "upstream_probe", RateObservedAt: observed})
		}
	}
	if len(updates) > 0 {
		s.accountFinancialMu.Lock()
		err = s.stations.UpdateAccountRatesContext(ctx, input.station.ID, updates, time.Now().UTC())
		s.accountFinancialMu.Unlock()
		if err != nil {
			return err
		}
		if err := s.ReconcileManualChannelLinks(); err != nil {
			return err
		}
	}
	if applyPolicies && (station.AutoAdjustEnabled || station.AutoAdjustNoProfitEnabled) {
		policyCtx, cancel := context.WithTimeout(ctx, snapshotPolicyBudget)
		defer cancel()
		return s.applyAutomaticAdjustments(policyCtx, station)
	}
	return nil
}

func (s *Service) commitSnapshotTelemetry(ctx context.Context, input relaySnapshotInput, latencies map[int64]string, metrics []storage.AccountTrafficMetrics) error {
	if len(latencies) == 0 && len(metrics) == 0 {
		return nil
	}
	unlock, err := s.lockStation(ctx, input.station.ID)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := s.currentStationWork(ctx, input.station, input.revision); err != nil {
		return err
	}
	current, err := s.stations.ListAccountsContext(ctx, input.station.ID)
	if err != nil {
		return err
	}
	byID := make(map[int64]storage.RelayAccount, len(current))
	for _, account := range current {
		byID[account.ExternalID] = account
	}
	valid := make(map[int64]bool, len(input.identities))
	for _, account := range input.identities {
		now := byID[account.ExternalID]
		if !sameWorkAccount(account, now) {
			continue
		}
		valid[account.ExternalID] = true
		if raw := latencies[account.ExternalID]; raw != "" && latestLatencyTime(raw).After(latestLatencyTime(now.LatencySamplesJSON)) {
			if err := s.stations.SetAccountLatencySamples(ctx, input.station.ID, account.ExternalID, account.ID, raw); err != nil {
				return err
			}
		}
	}
	accepted := make([]storage.AccountTrafficMetrics, 0, len(metrics))
	for _, metric := range metrics {
		if valid[metric.AccountExternalID] {
			metric.AccountID = byID[metric.AccountExternalID].ID
			accepted = append(accepted, metric)
		}
	}
	return s.stations.SetAccountTrafficMetricsContext(ctx, input.station.ID, time.Time{}, accepted)
}
