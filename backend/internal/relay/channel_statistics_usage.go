package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// ChannelStatisticsInputs is an in-memory, fixed-scope input snapshot for a
// financial collection. Its non-exported fields intentionally cannot be
// marshaled into an HTTP JSON response. ScopeHash is the only persisted/public
// part of the input contract.
type ChannelStatisticsInputs struct {
	ScopeHash       string `json:"scope_hash"`
	LegacyScopeHash string `json:"-"`

	channels []storage.Channel
	stations []channelStatisticsStation
	rates    map[uint][]storage.RateSnapshot
}

// StationCount exposes only the number of captured sources, not their private inputs.
func (inputs ChannelStatisticsInputs) StationCount() int { return len(inputs.stations) }

type channelStatisticsStation struct {
	id                uint
	baseURL           string
	apiKey            string
	accounts          []storage.RelayAccount
	overrides         []storage.RelayAccountCostOverride
	financialBindings []storage.RelayAccountFinancialBinding
}

// ChannelStatisticsUsage is a complete financial projection. Closed 24-hour
// windows have exact date-query bounds; calendar ranges contain the upstream's
// current calendar-day data as observed during collection.
type ChannelStatisticsUsage struct {
	Channels           map[uint]ChannelUsageTotal `json:"channels"`
	TotalUserCharge    float64                    `json:"total_user_charge"`
	ExcludedUserCharge float64                    `json:"excluded_user_charge"`
}

var (
	errChannelStatisticsPrepare = errors.New("准备渠道统计输入失败")
	errChannelStatisticsCollect = errors.New("渠道统计采集失败")
)

// PrepareChannelStatistics reads only local projections. It never contacts a
// relay station. The hash covers every stable source, credential, binding and
// rate field used by the collector while excluding runtime/sync/metric fields.
func (s *Service) PrepareChannelStatistics(ctx context.Context, channels []storage.Channel) (ChannelStatisticsInputs, error) {
	prepareError := func(category ChannelStatisticsErrorCategory, stationID uint, cause error) error {
		return NewChannelStatisticsError(ChannelStatisticsErrorDetails{Category: category, Stage: ChannelStatisticsStagePrepare, StationID: stationID}, cause)
	}
	// All local source/mirror projections must describe the same generation.
	// Snapshot and endpoint commits use this short lock; upstream I/O never does.
	if s != nil {
		s.accountFinancialMu.Lock()
		defer s.accountFinancialMu.Unlock()
	}
	result := ChannelStatisticsInputs{channels: make([]storage.Channel, 0, len(channels)), rates: make(map[uint][]storage.RateSnapshot)}
	for _, channel := range channels {
		result.channels = append(result.channels, storage.Channel{ID: channel.ID, SiteURL: channel.SiteURL, SiteAliases: append([]string(nil), channel.SiteAliases...), BalanceMode: channel.BalanceMode, MonitorEnabled: channel.MonitorEnabled})
	}
	if err := ctx.Err(); err != nil {
		return result, prepareError("", 0, err)
	}
	if s == nil || s.stations == nil {
		return result, prepareError(ChannelStatisticsInvalidInput, 0, errChannelStatisticsPrepare)
	}
	stations, err := s.stations.ListChannelStatisticsStations(ctx)
	if err != nil {
		return result, prepareError(ChannelStatisticsLocalStorage, 0, err)
	}
	stationIDs := make([]uint, 0, len(stations))
	for _, station := range stations {
		stationIDs = append(stationIDs, station.ID)
	}
	accountsByStation, err := s.stations.ListChannelStatisticsAccounts(ctx, stationIDs)
	if err != nil {
		return result, prepareError(ChannelStatisticsLocalStorage, 0, err)
	}
	overridesByStation, err := s.stations.ListChannelStatisticsOverrides(ctx, stationIDs)
	if err != nil {
		return result, prepareError(ChannelStatisticsLocalStorage, 0, err)
	}
	financialByStation := make(map[uint][]storage.RelayAccountFinancialBinding)
	if s.accountFinancialStore != nil {
		financialByStation, err = s.accountFinancialStore.ListAccountFinancialBindings(ctx, stationIDs)
		if err != nil {
			return result, prepareError(ChannelStatisticsLocalStorage, 0, err)
		}
	}
	if s.rates != nil {
		ids := make([]uint, 0, len(channels))
		for _, channel := range channels {
			ids = append(ids, channel.ID)
		}
		result.rates, err = s.rates.ListByChannelsContext(ctx, ids)
		if err != nil {
			return result, prepareError(ChannelStatisticsLocalStorage, 0, err)
		}
	}
	result.stations = make([]channelStatisticsStation, 0, len(stations))
	for _, station := range stations {
		if err := ctx.Err(); err != nil {
			return ChannelStatisticsInputs{}, prepareError("", station.ID, err)
		}
		if s.accountFinancialStore != nil && station.FinancialSourceKey != "" && station.FinancialSourceKey != accountFinancialSourceKey(station.BaseURL) {
			return ChannelStatisticsInputs{}, prepareError(ChannelStatisticsInvalidInput, station.ID, errChannelStatisticsPrepare)
		}
		apiKey := station.APIKeyCipher
		if s.cipher == nil && apiKey != "" {
			return ChannelStatisticsInputs{}, prepareError(ChannelStatisticsInvalidInput, station.ID, errChannelStatisticsPrepare)
		}
		if s.cipher != nil {
			apiKey, err = s.cipher.Decrypt(apiKey)
			if err != nil {
				return ChannelStatisticsInputs{}, prepareError(ChannelStatisticsInvalidInput, station.ID, err)
			}
		}
		result.stations = append(result.stations, channelStatisticsStation{
			id: station.ID, baseURL: station.BaseURL, apiKey: apiKey,
			accounts:          relayAccountsFromStatistics(accountsByStation[station.ID]),
			overrides:         relayOverridesFromStatistics(overridesByStation[station.ID]),
			financialBindings: financialByStation[station.ID],
		})
	}
	result.ScopeHash, err = channelStatisticsScopeHash(result.channels, result.stations, result.rates)
	if err != nil {
		return ChannelStatisticsInputs{}, prepareError(ChannelStatisticsInvalidInput, 0, err)
	}
	// Version-3 snapshots predate explicit site aliases. Keep a narrowly
	// validated compatibility identity only when aliases are empty; alias
	// changes must never reuse projections captured under another attribution.
	aliasFree := true
	for _, channel := range result.channels {
		if len(channel.SiteAliases) != 0 {
			aliasFree = false
			break
		}
	}
	if aliasFree {
		result.LegacyScopeHash, err = channelStatisticsScopeHashVersion(result.channels, result.stations, result.rates, 3, true)
		if err != nil {
			return ChannelStatisticsInputs{}, prepareError(ChannelStatisticsInvalidInput, 0, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return ChannelStatisticsInputs{}, err
	}
	return result, nil
}

func relayAccountsFromStatistics(rows []storage.ChannelStatisticsAccountInput) []storage.RelayAccount {
	result := make([]storage.RelayAccount, 0, len(rows))
	for _, row := range rows {
		multiplier := row.RateMultiplier
		result = append(result, storage.RelayAccount{
			RelayStationID: row.RelayStationID, ExternalID: row.ExternalID, BaseURL: row.BaseURL,
			UserChargeExcluded: row.UserChargeExcluded, RateMultiplier: multiplier, RateSource: row.RateSource,
		})
	}
	return result
}

func relayOverridesFromStatistics(rows []storage.ChannelStatisticsOverrideInput) []storage.RelayAccountCostOverride {
	result := make([]storage.RelayAccountCostOverride, 0, len(rows))
	for _, row := range rows {
		result = append(result, storage.RelayAccountCostOverride{
			RelayStationID: row.RelayStationID, RelayAccountExternalID: row.RelayAccountExternalID,
			Mode: row.Mode, MonitorChannelID: row.MonitorChannelID, UpstreamGroup: row.UpstreamGroup,
			ManualMultiplier: row.ManualMultiplier,
		})
	}
	return result
}

// CollectChannelStatistics performs one aggregate request per station and one
// account request for the union of bound and excluded accounts. Closed 24-hour
// windows use an IANA fixed-offset date query for the exact [since, until) span.
// Other inputs must start at a calendar midnight (or zero for all time); their
// last calendar day is read as of collection, without claiming an atomic cutoff
// across stations. All requests share the global gate and source cooldown.
func (s *Service) CollectChannelStatistics(ctx context.Context, inputs ChannelStatisticsInputs, since, until time.Time) (ChannelStatisticsUsage, error) {
	result := ChannelStatisticsUsage{Channels: make(map[uint]ChannelUsageTotal, len(inputs.channels))}
	for _, channel := range inputs.channels {
		result.Channels[channel.ID] = ChannelUsageTotal{Complete: false}
	}
	collectError := func(category ChannelStatisticsErrorCategory, stage ChannelStatisticsErrorStage, cause error) error {
		return NewChannelStatisticsError(ChannelStatisticsErrorDetails{Category: category, Stage: stage}, cause)
	}
	if err := ctx.Err(); err != nil {
		return result, collectError("", ChannelStatisticsStageGate, err)
	}
	query, err := channelStatisticsDateQuery(since, until)
	if err != nil {
		return result, collectError(ChannelStatisticsInvalidInput, ChannelStatisticsStageQuery, err)
	}
	location, err := time.LoadLocation(query.Get("timezone"))
	if err != nil {
		return result, collectError(ChannelStatisticsInvalidInput, ChannelStatisticsStageQuery, err)
	}
	archiveSince, err := time.ParseInLocation(time.DateOnly, query.Get("start_date"), location)
	if err != nil {
		return result, collectError(ChannelStatisticsInvalidInput, ChannelStatisticsStageQuery, err)
	}
	if s == nil || s.client == nil {
		return result, collectError(ChannelStatisticsInvalidInput, ChannelStatisticsStageRequest, nil)
	}
	admitted, releaseCollection, err := s.AcquireChannelStatisticsCollection(ctx, "")
	if err != nil {
		return result, collectError("", ChannelStatisticsStageGate, err)
	}
	defer releaseCollection()
	// Admission is shared with snapshot/notification checks. Only the admitted
	// batch starts its collection deadline; a caller's earlier deadline wins.
	ctx, cancelCollection := context.WithTimeout(admitted, 90*time.Second)
	defer cancelCollection()

	type requestTask struct {
		stationID    uint
		baseURL      string
		apiKey       string
		accountID    *int64
		requireCosts bool
	}
	var accountTasks, aggregateTasks []requestTask
	type stationPlan struct {
		station  channelStatisticsStation
		bindings map[int64]channelUsageCostBinding
		excluded map[int64]struct{}
	}
	plans := make([]stationPlan, 0, len(inputs.stations))
	for _, station := range inputs.stations {
		bindings := channelStatisticsStationBindings(inputs.channels, station, inputs.rates)
		excluded := stationFinancialExclusions(station)
		plans = append(plans, stationPlan{station: station, bindings: bindings, excluded: excluded})
		aggregateTasks = append(aggregateTasks, requestTask{stationID: station.id, baseURL: station.baseURL, apiKey: station.apiKey})
		ids := make(map[int64]struct{}, len(bindings)+len(excluded))
		for id := range bindings {
			ids[id] = struct{}{}
		}
		for id := range excluded {
			ids[id] = struct{}{}
		}
		ordered := make([]int64, 0, len(ids))
		for id := range ids {
			ordered = append(ordered, id)
		}
		sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
		for _, id := range ordered {
			idCopy := id
			_, bound := bindings[id]
			accountTasks = append(accountTasks, requestTask{stationID: station.id, baseURL: station.baseURL, apiKey: station.apiKey, accountID: &idCopy, requireCosts: bound})
		}
	}

	// Interleave sources before dispatching to the fixed worker pool. Otherwise
	// all workers could wait on the first station's pacing budget while another
	// station is idle, unnecessarily extending a complete financial collection.
	bySource := make(map[string]int)
	var sourceTasks [][]requestTask
	for _, task := range accountTasks {
		source := monitorSourceKey(task.baseURL, task.apiKey)
		index, found := bySource[source]
		if !found {
			index = len(sourceTasks)
			bySource[source] = index
			sourceTasks = append(sourceTasks, nil)
		}
		sourceTasks[index] = append(sourceTasks[index], task)
	}
	orderedTasks := make([]requestTask, 0, len(accountTasks))
	for offset := 0; len(orderedTasks) < len(accountTasks); offset++ {
		for _, tasks := range sourceTasks {
			if offset < len(tasks) {
				orderedTasks = append(orderedTasks, tasks[offset])
			}
		}
	}
	accountTasks = orderedTasks

	type response struct {
		task       requestTask
		stats      channelStatisticsRemote
		err        error
		capturedAt time.Time
	}
	var archives []storage.RelayAccountUsageArchive
	runTasks := func(tasks []requestTask) ([]response, error) {
		if len(tasks) == 0 {
			if err := ctx.Err(); err != nil {
				return nil, NewChannelStatisticsError(ChannelStatisticsErrorDetails{Stage: ChannelStatisticsStageGate}, err)
			}
			return nil, nil
		}
		startedAt := time.Now()
		workCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		jobs := make(chan requestTask)
		results := make(chan response, len(tasks))
		workers := 6
		if len(tasks) < workers {
			workers = len(tasks)
		}
		var wg sync.WaitGroup
		var failureOnce sync.Once
		var firstFailure *ChannelStatisticsError
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for task := range jobs {
					stats := channelStatisticsRemote{requireCosts: task.requireCosts}
					endpoint := channelStatisticsUsageStatsURL(task.baseURL, task.accountID, query)
					err := s.getChannelStatisticsPageData(workCtx, endpoint, task.apiKey, &stats)
					if err != nil {
						// Record the triggering error before canceling any sibling.
						// Receiving results later must never replace it with cancellation.
						failureOnce.Do(func() {
							kind := ChannelStatisticsRequestAggregate
							if task.accountID != nil {
								kind = ChannelStatisticsRequestAccount
							}
							firstFailure = NewChannelStatisticsError(ChannelStatisticsErrorDetails{
								StationID: task.stationID, AccountID: task.accountID, RequestKind: kind,
							}, err)
							cancel()
						})
					}
					results <- response{task: task, stats: stats, err: err, capturedAt: time.Now().UTC()}
				}
			}()
		}
		for _, task := range tasks {
			select {
			case jobs <- task:
			case <-workCtx.Done():
				break
			}
			if workCtx.Err() != nil {
				break
			}
		}
		close(jobs)
		wg.Wait()
		close(results)

		collected := make([]response, 0, len(tasks))
		completed := 0
		for item := range results {
			completed++
			if item.err == nil {
				collected = append(collected, item)
			}
		}
		details := ChannelStatisticsErrorDetails{Stage: ChannelStatisticsStageGate, TaskCount: len(tasks),
			StartedTaskCount: completed, CompletedTaskCount: completed, SuccessfulTaskCount: len(collected), Elapsed: time.Since(startedAt)}
		if firstFailure != nil {
			firstFailure.TaskCount, firstFailure.StartedTaskCount = details.TaskCount, details.StartedTaskCount
			firstFailure.CompletedTaskCount, firstFailure.SuccessfulTaskCount = details.CompletedTaskCount, details.SuccessfulTaskCount
			firstFailure.Elapsed = details.Elapsed
			return nil, firstFailure
		}
		if err := ctx.Err(); err != nil {
			return nil, NewChannelStatisticsError(details, err)
		}
		if len(collected) != len(tasks) {
			details.Category = ChannelStatisticsInvalidResponse
			return nil, NewChannelStatisticsError(details, errChannelStatisticsCollect)
		}
		return collected, nil
	}
	if len(aggregateTasks) > 0 {
		// Read the accounts before the station totals. An earlier aggregate can
		// otherwise be smaller than later account samples on a busy calendar
		// day, even when every upstream response is valid. This still is not an
		// atomic database snapshot: the remaining difference includes usage
		// arriving between account samples and the final aggregate sample.
		accountResults, err := runTasks(accountTasks)
		if err != nil {
			return result, err
		}
		aggregateResults, err := runTasks(aggregateTasks)
		if err != nil {
			return result, err
		}
		aggregates := make(map[uint]channelStatisticsRemote, len(plans))
		accountStats := make(map[uint]map[int64]channelStatisticsRemote, len(plans))
		for _, item := range accountResults {
			if accountStats[item.task.stationID] == nil {
				accountStats[item.task.stationID] = make(map[int64]channelStatisticsRemote)
			}
			accountStats[item.task.stationID][*item.task.accountID] = item.stats
		}
		for _, item := range aggregateResults {
			aggregates[item.task.stationID] = item.stats
		}
		if len(aggregates) != len(plans) {
			return result, collectError(ChannelStatisticsInvalidResponse, ChannelStatisticsStageValidate, nil)
		}
		basisEntries := make(map[uint][]channelUsageCostBasisEntry)
		for _, plan := range plans {
			aggregate := aggregates[plan.station.id]
			result.TotalUserCharge += aggregate.totalActualCost
			for accountID := range plan.excluded {
				stats, ok := accountStats[plan.station.id][accountID]
				if !ok {
					return result, NewChannelStatisticsError(ChannelStatisticsErrorDetails{Category: ChannelStatisticsInvalidResponse,
						Stage: ChannelStatisticsStageValidate, StationID: plan.station.id, AccountID: &accountID, RequestKind: ChannelStatisticsRequestAccount}, nil)
				}
				result.ExcludedUserCharge += stats.totalActualCost
			}
			for accountID, binding := range plan.bindings {
				stats, ok := accountStats[plan.station.id][accountID]
				if !ok {
					return result, NewChannelStatisticsError(ChannelStatisticsErrorDetails{Category: ChannelStatisticsInvalidResponse,
						Stage: ChannelStatisticsStageValidate, StationID: plan.station.id, AccountID: &accountID, RequestKind: ChannelStatisticsRequestAccount}, nil)
				}
				channelTotal := result.Channels[binding.ChannelID]
				channelTotal.MatchedAccountCount++
				cost, multiplierBits, usesAccountCost := channelBoundAccountCostCalculation(AccountUsageStats{
					UserCharge: stats.totalActualCost, BaseCost: stats.totalCost, AccountCost: stats.totalAccountCost,
				}, binding)
				if !validChannelUsageAmount(cost) {
					return result, NewChannelStatisticsError(ChannelStatisticsErrorDetails{Category: ChannelStatisticsInvalidAmount,
						Stage: ChannelStatisticsStageValidate, StationID: plan.station.id, AccountID: &accountID,
						RequestKind: ChannelStatisticsRequestAccount, Field: ChannelStatisticsFieldChannelCost}, nil)
				}
				channelTotal.Cost += cost
				if _, excluded := plan.excluded[accountID]; !excluded {
					channelTotal.UserCharge += stats.totalActualCost
				}
				basisEntries[binding.ChannelID] = append(basisEntries[binding.ChannelID], channelUsageCostBasisEntry{RelayStationID: plan.station.id, RelayAccountExternalID: accountID, MultiplierBits: multiplierBits, UsesAccountCost: usesAccountCost})
				result.Channels[binding.ChannelID] = channelTotal
			}
		}
		for channelID, total := range result.Channels {
			total.CostBasis = channelUsageCostBasis(basisEntries[channelID])
			result.Channels[channelID] = total
		}
		if s.accountFinancialStore != nil {
			queryKey, keyErr := storage.AccountUsageArchiveQueryKey(query.Get("timezone"), query.Get("start_date"), query.Get("end_date"))
			if keyErr != nil {
				return result, collectError(ChannelStatisticsInvalidInput, ChannelStatisticsStageArchiveSave, keyErr)
			}
			plansByStation := make(map[uint]stationPlan, len(plans))
			for _, plan := range plans {
				plansByStation[plan.station.id] = plan
			}
			for _, sample := range accountResults {
				plan := plansByStation[sample.task.stationID]
				accountID := *sample.task.accountID
				binding, bound := plan.bindings[accountID]
				_, excluded := plan.excluded[accountID]
				record := financialBindingRecord(plan.station, accountID, binding, bound, excluded)
				record.QueryKey = queryKey
				record.Since, record.Until = archiveSince, until
				record.QueryTimezone, record.QueryStartDate, record.QueryEndDate = query.Get("timezone"), query.Get("start_date"), query.Get("end_date")
				record.CapturedAt = sample.capturedAt
				record.UserCharge, record.BaseCost, record.AccountCost = sample.stats.totalActualCost, sample.stats.totalCost, sample.stats.totalAccountCost
				record.CostsComplete = sample.stats.costsComplete
				archives = append(archives, record)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return result, collectError("", ChannelStatisticsStageValidate, err)
	}
	if !validChannelUsageAmount(result.TotalUserCharge) {
		return result, NewChannelStatisticsError(ChannelStatisticsErrorDetails{Category: ChannelStatisticsInvalidAmount,
			Stage: ChannelStatisticsStageValidate, RequestKind: ChannelStatisticsRequestAggregate, Field: ChannelStatisticsFieldTotalCharge}, nil)
	}
	if !validChannelUsageAmount(result.ExcludedUserCharge) {
		return result, NewChannelStatisticsError(ChannelStatisticsErrorDetails{Category: ChannelStatisticsInvalidAmount,
			Stage: ChannelStatisticsStageValidate, RequestKind: ChannelStatisticsRequestAccount, Field: ChannelStatisticsFieldExcludedCharge}, nil)
	}
	for _, total := range result.Channels {
		if !validChannelUsageAmount(total.Cost) || !validChannelUsageAmount(total.UserCharge) {
			field := ChannelStatisticsFieldChannelCost
			if !validChannelUsageAmount(total.UserCharge) {
				field = ChannelStatisticsFieldChannelCharge
			}
			return result, NewChannelStatisticsError(ChannelStatisticsErrorDetails{Category: ChannelStatisticsInvalidAmount,
				Stage: ChannelStatisticsStageValidate, RequestKind: ChannelStatisticsRequestAccount, Field: field}, nil)
		}
	}
	if s.accountFinancialStore != nil && len(archives) > 0 {
		if err := s.accountFinancialStore.SaveAccountUsageArchives(ctx, archives); err != nil {
			return result, collectError(ChannelStatisticsLocalStorage, ChannelStatisticsStageArchiveSave, err)
		}
	}
	for channelID, total := range result.Channels {
		total.Complete = true
		result.Channels[channelID] = total
	}
	return result, nil
}

// A source cooldown must not discard the accounts already completed by this
// collection. Retry only the current task once, within its original deadline;
// neither the HTTP slot nor a new collection deadline is held while waiting.
func (s *Service) getChannelStatisticsPageData(ctx context.Context, endpoint, key string, out any) error {
	err := s.getChannelStatisticsPageDataOnce(ctx, endpoint, key, out)
	var limited *UpstreamRateLimitError
	if !errors.As(err, &limited) || !s.waitMonitorSourceCooldown(ctx, endpoint, key) {
		return err
	}
	deadline, bounded := ctx.Deadline()
	if ctx.Err() != nil || !bounded || time.Until(deadline) < monitorStationFullFallback {
		// Preserve quota exhaustion when waiting cannot leave a useful attempt.
		// Reporting it as a timeout would hide the cause and invite full restarts.
		return err
	}
	return s.getChannelStatisticsPageDataOnce(ctx, endpoint, key, out)
}

// The one-attempt boundary adds safe stages/status to the shared admin-read gate.
// Upstream message/body text is never converted into an error string.
func (s *Service) getChannelStatisticsPageDataOnce(ctx context.Context, endpoint, key string, out any) error {
	ctx = withFinancialAdminRead(ctx)
	failure := func(category ChannelStatisticsErrorCategory, stage ChannelStatisticsErrorStage, status int, cause error) error {
		return NewChannelStatisticsError(ChannelStatisticsErrorDetails{Category: category, Stage: stage, HTTPStatus: status}, cause)
	}
	release, err := s.acquireAdminRead(ctx, endpoint, key)
	if err != nil {
		return failure("", ChannelStatisticsStageGate, 0, err)
	}
	defer release()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return failure(ChannelStatisticsInvalidInput, ChannelStatisticsStageRequest, 0, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-api-key", key)
	response, err := s.client.Do(req)
	if err != nil {
		return failure("", ChannelStatisticsStageRequest, 0, err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests {
		s.recordAdminReadRateLimit(endpoint, key, response.Header.Get("Retry-After"), "financial")
		return failure(ChannelStatisticsRateLimited, ChannelStatisticsStageRequest, response.StatusCode,
			&UpstreamRateLimitError{RetryAfter: max(time.Second, s.monitorSourceCooldownRemaining(endpoint, key))})
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return failure(ChannelStatisticsUpstreamError, ChannelStatisticsStageRequest, response.StatusCode, remoteHTTPStatusError(response.StatusCode))
	}
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxRemoteJSONResponseBytes+1))
	if err != nil {
		return failure("", ChannelStatisticsStageDecode, response.StatusCode, err)
	}
	if len(payload) > maxRemoteJSONResponseBytes {
		return failure(ChannelStatisticsInvalidResponse, ChannelStatisticsStageDecode, response.StatusCode, errRemoteJSONResponseTooLarge)
	}
	envelope := struct {
		Code int `json:"code"`
		Data any `json:"data"`
	}{Data: out}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return failure("", ChannelStatisticsStageDecode, response.StatusCode, err)
	}
	if envelope.Code != 0 {
		return failure(ChannelStatisticsUpstreamError, ChannelStatisticsStageDecode, response.StatusCode, nil)
	}
	page, ok := out.(monitorPageResponse)
	if envelope.Data == nil || !ok || !page.monitorPageValid() {
		return failure(ChannelStatisticsInvalidResponse, ChannelStatisticsStageDecode, response.StatusCode, errMonitorInvalidResponse)
	}
	return nil
}

// channelStatisticsDateQuery uses the date/timezone contract actually accepted
// by Sub2API's usage/stats handler. That handler ignores start_time/end_time.
// For a closed 24-hour window, both bounds are made midnights in a fixed IANA
// zone, and inclusive end_date names only the preceding date.
func channelStatisticsDateQuery(since, until time.Time) (url.Values, error) {
	if until.IsZero() || (!since.IsZero() && !until.After(since)) {
		return nil, errChannelStatisticsCollect
	}
	query := url.Values{"nocache": {"true"}}
	if setClosedCalendarDates(query, since, until) {
		return query, nil
	}
	if !since.IsZero() && until.Sub(since) == 24*time.Hour {
		if !until.Equal(until.UTC().Truncate(time.Hour)) {
			return nil, errChannelStatisticsCollect
		}
		offset := -until.UTC().Hour()
		if offset < -12 {
			offset += 24
		}
		zone := "Etc/GMT"
		if offset != 0 {
			zone = fmt.Sprintf("Etc/GMT%+d", -offset)
		}
		location, err := time.LoadLocation(zone)
		if err != nil {
			return nil, errChannelStatisticsCollect
		}
		start, end := since.In(location), until.In(location)
		if !channelStatisticsIsMidnight(start) || !channelStatisticsIsMidnight(end) || !start.AddDate(0, 0, 1).Equal(end) {
			return nil, errChannelStatisticsCollect
		}
		query.Set("timezone", zone)
		query.Set("start_date", start.Format(time.DateOnly))
		query.Set("end_date", end.AddDate(0, 0, -1).Format(time.DateOnly))
		return query, nil
	}

	location := since.Location()
	if since.IsZero() {
		location = until.Location()
	}
	zone, err := channelStatisticsCalendarZone(location, since, until)
	if err != nil {
		return nil, err
	}
	if !since.IsZero() && !channelStatisticsIsMidnight(since.In(location)) {
		return nil, errChannelStatisticsCollect
	}
	start := since
	if start.IsZero() {
		// Localize the date rather than the epoch instant so an east-of-UTC
		// calendar cannot omit the first hours of its first represented day.
		start = time.Date(1970, time.January, 1, 0, 0, 0, 0, location)
	}
	query.Set("timezone", zone)
	query.Set("start_date", start.In(location).Format(time.DateOnly))
	query.Set("end_date", until.In(location).Format(time.DateOnly))
	return query, nil
}

func channelStatisticsIsMidnight(value time.Time) bool {
	return value.Hour() == 0 && value.Minute() == 0 && value.Second() == 0 && value.Nanosecond() == 0
}

// A real IANA name preserves calendar DST rules. Go's process-local location
// may be named Local, which would mean the upstream's own local zone instead;
// represent that only when its observed offsets are a stable whole hour.
func channelStatisticsCalendarZone(location *time.Location, since, until time.Time) (string, error) {
	if location == nil {
		return "", errChannelStatisticsCollect
	}
	if name := location.String(); name != "" && name != "Local" {
		if loaded, err := time.LoadLocation(name); err == nil {
			for _, at := range []time.Time{since, until} {
				if at.IsZero() {
					continue
				}
				_, actual := at.In(location).Zone()
				_, expected := at.In(loaded).Zone()
				if actual != expected {
					return "", errChannelStatisticsCollect
				}
			}
			return name, nil
		}
	}
	_, offset := until.In(location).Zone()
	if offset%3600 != 0 || offset < -12*3600 || offset > 14*3600 {
		return "", errChannelStatisticsCollect
	}
	start := since
	if start.IsZero() {
		start = time.Date(1970, time.January, 1, 0, 0, 0, 0, location)
	}
	for at := start; at.Before(until); at = at.AddDate(0, 1, 0) {
		_, startOffset := at.In(location).Zone()
		_, nextOffset := at.AddDate(0, 0, 15).In(location).Zone()
		if startOffset != offset || nextOffset != offset {
			return "", errChannelStatisticsCollect
		}
	}
	zone := "Etc/GMT"
	if offset != 0 {
		zone = fmt.Sprintf("Etc/GMT%+d", -offset/3600)
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return "", errChannelStatisticsCollect
	}
	return zone, nil
}

func channelStatisticsUsageStatsURL(baseURL string, accountID *int64, query url.Values) string {
	values := make(url.Values, len(query)+1)
	for key, list := range query {
		values[key] = append([]string(nil), list...)
	}
	if accountID != nil {
		values.Set("account_id", strconv.FormatInt(*accountID, 10))
	}
	return strings.TrimRight(baseURL, "/") + "/api/v1/admin/usage/stats?" + values.Encode()
}

// Automatic relay-account rates carry station-local IDs. Scope that fallback
// before reusing the existing binding helper; an explicit channel/group binding
// still uses the operator-selected channel rate regardless of its source.
func channelStatisticsStationBindings(channels []storage.Channel, station channelStatisticsStation, rates map[uint][]storage.RateSnapshot) map[int64]channelUsageCostBinding {
	explicit := resolveChannelUsageCostBindings(channels, nil, station.overrides, rates)
	stationRates := make(map[uint][]storage.RateSnapshot, len(rates))
	for channelID, list := range rates {
		for _, rate := range list {
			if rate.Source == storage.RateSnapshotSourceRelayAccount && (rate.RelayStationID == nil || *rate.RelayStationID != station.id) {
				continue
			}
			stationRates[channelID] = append(stationRates[channelID], rate)
		}
	}
	bindings := resolveChannelUsageCostBindings(channels, financialLiveAccounts(station), station.overrides, stationRates)
	for accountID, binding := range explicit {
		bindings[accountID] = binding
	}
	return withHistoricalFinancialBindings(channels, station, bindings)
}

// channelStatisticsRemote requires user charge for every request, and both
// cost fields for bound accounts. Any present monetary field must be non-null,
// finite and non-negative. A real zero therefore differs from an omitted field.
type channelStatisticsRemote struct {
	totalActualCost  float64
	totalCost        float64
	totalAccountCost float64
	valid            bool
	requireCosts     bool
	costsComplete    bool
}

func (r *channelStatisticsRemote) UnmarshalJSON(data []byte) error {
	r.valid = false
	r.costsComplete = false
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	read := func(name string) (float64, error) {
		value, ok := raw[name]
		if !ok || strings.TrimSpace(string(value)) == "" || strings.TrimSpace(string(value)) == "null" {
			return 0, NewChannelStatisticsError(ChannelStatisticsErrorDetails{
				Category: ChannelStatisticsMissingAmount, Stage: ChannelStatisticsStageDecode, Field: ChannelStatisticsAmountField(name),
			}, nil)
		}
		var number float64
		if err := json.Unmarshal(value, &number); err != nil || math.IsNaN(number) || math.IsInf(number, 0) || number < 0 {
			return 0, NewChannelStatisticsError(ChannelStatisticsErrorDetails{
				Category: ChannelStatisticsInvalidAmount, Stage: ChannelStatisticsStageDecode, Field: ChannelStatisticsAmountField(name),
			}, err)
		}
		return number, nil
	}
	var err error
	if r.totalActualCost, err = read("total_actual_cost"); err != nil {
		return err
	}
	if _, present := raw["total_cost"]; r.requireCosts || present {
		if r.totalCost, err = read("total_cost"); err != nil {
			return err
		}
	}
	if _, present := raw["total_account_cost"]; r.requireCosts || present {
		if r.totalAccountCost, err = read("total_account_cost"); err != nil {
			return err
		}
	}
	_, hasBase := raw["total_cost"]
	_, hasAccount := raw["total_account_cost"]
	r.costsComplete = hasBase && hasAccount
	r.valid = true
	return nil
}

func (r *channelStatisticsRemote) monitorPageValid() bool { return r != nil && r.valid }

// channelStatisticsScopeHash hashes canonical stable projections. Credential
// values are reduced to SHA-256 digests before JSON encoding and never leave
// this process as JSON or logs.
func channelStatisticsScopeHash(channels []storage.Channel, stations []channelStatisticsStation, rates map[uint][]storage.RateSnapshot) (string, error) {
	return channelStatisticsScopeHashVersion(channels, stations, rates, 5, false)
}

func channelStatisticsScopeHashVersion(channels []storage.Channel, stations []channelStatisticsStation, rates map[uint][]storage.RateSnapshot, version int, omitAliases bool) (string, error) {
	type channelPart struct {
		ID             uint
		SiteURL        string
		SiteAliases    []string
		BalanceMode    storage.BalanceMode
		MonitorEnabled bool
	}
	type stationPart struct {
		ID                        uint
		BaseURL, CredentialDigest string
		Accounts                  []any
		Overrides                 []any
		FinancialBindings         []any `json:",omitempty"`
	}
	type ratePart struct {
		ChannelID              uint
		ModelName, Source      string
		Ratio                  float64
		RelayStationID         *uint
		RelayAccountExternalID *int64
	}
	cp := make([]channelPart, 0, len(channels))
	for _, c := range channels {
		aliases, err := storage.NormalizeChannelSiteAliases(c.SiteURL, c.SiteAliases)
		if err != nil {
			return "", err
		}
		cp = append(cp, channelPart{c.ID, c.SiteURL, aliases, c.BalanceMode, c.MonitorEnabled})
	}
	sort.Slice(cp, func(i, j int) bool { return cp[i].ID < cp[j].ID })
	sp := make([]stationPart, 0, len(stations))
	for _, station := range stations {
		sum := sha256.Sum256([]byte(station.apiKey))
		accountInputs := station.accounts
		if version >= 5 {
			accountInputs = financialLiveAccounts(station)
		}
		orderedAccounts := append([]storage.RelayAccount(nil), accountInputs...)
		sort.Slice(orderedAccounts, func(i, j int) bool { return orderedAccounts[i].ExternalID < orderedAccounts[j].ExternalID })
		accounts := make([]any, 0, len(orderedAccounts))
		for _, a := range orderedAccounts {
			accounts = append(accounts, struct {
				ID         int64
				BaseURL    string
				Excluded   bool
				Multiplier *float64
				RateSource string
			}{a.ExternalID, a.BaseURL, a.UserChargeExcluded, a.RateMultiplier, a.RateSource})
		}
		orderedOverrides := append([]storage.RelayAccountCostOverride(nil), station.overrides...)
		sort.Slice(orderedOverrides, func(i, j int) bool {
			return orderedOverrides[i].RelayAccountExternalID < orderedOverrides[j].RelayAccountExternalID
		})
		overrides := make([]any, 0, len(orderedOverrides))
		for _, o := range orderedOverrides {
			overrides = append(overrides, struct {
				ID      int64
				Mode    string
				Channel *uint
				Group   string
				Manual  *float64
			}{o.RelayAccountExternalID, o.Mode, o.MonitorChannelID, o.UpstreamGroup, o.ManualMultiplier})
		}
		var financial []any
		if version >= 5 {
			live := make(map[int64]bool, len(station.accounts))
			for _, account := range financialLiveAccounts(station) {
				live[account.ExternalID] = true
			}
			for _, record := range financialBindingsForStation(station) {
				if live[record.AccountExternalID] {
					continue
				}
				financial = append(financial, struct {
					AccountID  int64
					ChannelID  *uint
					Group      string
					Multiplier *float64
					Excluded   bool
					Evidence   string
				}{record.AccountExternalID, record.MonitorChannelID, record.UpstreamGroup, record.CostMultiplier, record.UserChargeExcluded, record.Evidence})
			}
		}
		sp = append(sp, stationPart{station.id, station.baseURL, hex.EncodeToString(sum[:]), accounts, overrides, financial})
	}
	sort.Slice(sp, func(i, j int) bool { return sp[i].ID < sp[j].ID })
	rp := make([]ratePart, 0)
	for channelID, list := range rates {
		for _, rate := range list {
			rp = append(rp, ratePart{channelID, rate.ModelName, rate.Source, rate.Ratio, rate.RelayStationID, rate.RelayAccountExternalID})
		}
	}
	sort.Slice(rp, func(i, j int) bool {
		if rp[i].ChannelID != rp[j].ChannelID {
			return rp[i].ChannelID < rp[j].ChannelID
		}
		return rp[i].ModelName < rp[j].ModelName
	})
	var channelParts any = cp
	if omitAliases {
		type legacyChannelPart struct {
			ID             uint
			SiteURL        string
			BalanceMode    storage.BalanceMode
			MonitorEnabled bool
		}
		legacy := make([]legacyChannelPart, 0, len(cp))
		for _, channel := range cp {
			legacy = append(legacy, legacyChannelPart{channel.ID, channel.SiteURL, channel.BalanceMode, channel.MonitorEnabled})
		}
		channelParts = legacy
	}
	payload, err := json.Marshal(struct {
		Version  int
		Channels any
		Stations []stationPart
		Rates    []ratePart
	}{version, channelParts, sp, rp})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}
