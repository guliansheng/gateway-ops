// Package scheduler 用 robfig/cron 触发周期性扫描。
package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/guliansheng/gateway-ops/internal/channelstats"
	"github.com/guliansheng/gateway-ops/internal/config"
	"github.com/guliansheng/gateway-ops/internal/monitor"
	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"github.com/robfig/cron/v3"
)

type channelProfitChecker interface {
	CheckProfitAlerts(context.Context, string) (channelstats.ProfitAlertCheck, error)
}

type publicMonitorWarmer interface {
	WarmPublicMonitors(context.Context) (int, error)
	StopMonitorBackgroundWork()
}

type publicPricingWarmer interface {
	WarmPublicPricing(context.Context) (int, error)
}

type channelStatisticsWarmer interface {
	WarmChannelStatistics(context.Context) (int, error)
	StopStatisticsBackgroundWork()
}

type operationStatisticsWarmer interface {
	WarmOperationStatistics(context.Context) (int, error)
	StopOperationStatisticsBackgroundWork()
}

const channelProfitCheckInterval = "@every 5m"
const publicMonitorWarmInterval = "@every 5s"
const publicMonitorWarmTimeout = 5 * time.Second

type Scheduler struct {
	cfg                        config.SchedulerConfig
	log                        *slog.Logger
	cron                       *cron.Cron
	monitor                    *monitor.Service
	monLogs                    *storage.MonitorLogs
	rates                      *storage.Rates
	notifies                   *storage.Notifications
	settings                   *storage.Settings
	relay                      *relay.Service
	channelProfit              channelProfitChecker
	channelProfitRunning       atomic.Bool
	publicMonitor              publicMonitorWarmer
	publicPricing              publicPricingWarmer
	publicMonitorRunning       atomic.Bool
	publicMonitorMu            sync.Mutex
	publicMonitorCancel        context.CancelFunc
	publicPricingCancel        context.CancelFunc
	publicMonitorStopped       bool
	publicMonitorStartupWG     sync.WaitGroup
	publicMonitorID            cron.EntryID
	channelStatistics          channelStatisticsWarmer
	channelStatisticsRunning   atomic.Bool
	channelStatisticsCancel    context.CancelFunc
	channelStatisticsID        cron.EntryID
	operationStatistics        operationStatisticsWarmer
	operationStatisticsRunning atomic.Bool
	operationStatisticsCancel  context.CancelFunc
	operationStatisticsID      cron.EntryID
	legacyBalanceID            cron.EntryID
	legacyRateID               cron.EntryID
	channelSyncID              cron.EntryID
	channelRateSyncID          cron.EntryID
	relayRateSyncID            cron.EntryID
	relaySnapshotSyncID        cron.EntryID
	dynamicMonitorID           cron.EntryID
	groupDegradationID         cron.EntryID
	accountDegradationID       cron.EntryID
	groupDegradationRunning    atomic.Bool
	userRiskID                 cron.EntryID
	dailyBalanceID             cron.EntryID
	jobsMu                     sync.Mutex
	channelSyncMu              sync.Mutex
	channelRateSyncMu          sync.Mutex
	relaySyncMu                sync.Mutex
	relayRateRunning           atomic.Bool
	relaySnapshotRunning       atomic.Bool
	dynamicMonitorRunning      atomic.Bool
	userRiskRunning            atomic.Bool
	accountDegradationRunning  atomic.Bool
}

func New(
	cfg config.SchedulerConfig,
	m *monitor.Service,
	monLogs *storage.MonitorLogs,
	rates *storage.Rates,
	notifies *storage.Notifications,
	settings *storage.Settings,
	relaySvc *relay.Service,
	channelProfit channelProfitChecker,
	log *slog.Logger,
) *Scheduler {
	s := &Scheduler{
		cfg:           cfg,
		log:           log,
		cron:          cron.New(cron.WithSeconds()),
		monitor:       m,
		monLogs:       monLogs,
		rates:         rates,
		notifies:      notifies,
		settings:      settings,
		relay:         relaySvc,
		channelProfit: channelProfit,
	}
	// Avoid a typed nil interface in callers that do not configure relay stations.
	if relaySvc != nil {
		s.publicMonitor = relaySvc
		if warmer, ok := any(relaySvc).(publicPricingWarmer); ok {
			s.publicPricing = warmer
		}
	}
	if warmer, ok := channelProfit.(channelStatisticsWarmer); ok {
		s.channelStatistics = warmer
	}
	return s
}

func (s *Scheduler) Start() error {
	// Recover today's row before cron starts. ON CONFLICT keeps this harmless
	// when the midnight job already ran.
	if rows, err := s.rates.CaptureDailyBalances(time.Now()); err != nil {
		s.log.Warn("capture startup daily channel balances failed", "err", err)
	} else if rows > 0 {
		s.log.Info("captured startup daily channel balances", "rows", rows)
	}
	entryID, err := s.cron.AddFunc("0 0 0 * * *", s.runDailyBalances)
	if err != nil {
		return err
	}
	s.dailyBalanceID = entryID
	if s.cfg.BalanceCron != "" {
		entryID, err := s.cron.AddFunc(s.cfg.BalanceCron, s.runBalance)
		if err != nil {
			return err
		}
		s.legacyBalanceID = entryID
	}
	if s.cfg.RateCron != "" {
		entryID, err := s.cron.AddFunc(s.cfg.RateCron, s.runRates)
		if err != nil {
			return err
		}
		s.legacyRateID = entryID
	}
	if s.cfg.Retention.Cron != "" && s.hasRetention() {
		if _, err := s.cron.AddFunc(s.cfg.Retention.Cron, s.runRetention); err != nil {
			return err
		}
	}
	if entryID, err := s.cron.AddFunc("@every 1m", s.runUserRiskEvaluation); err != nil {
		return err
	} else {
		s.userRiskID = entryID
	}
	// 账号动态监测的“超时自动开启”走独立短间隔任务：关闭判断仍由快照同步触发，
	// 这里只负责把到达设定时间的账号开回来。
	if entryID, err := s.cron.AddFunc("@every 1m", s.runDynamicMonitorAutoOpen); err != nil {
		return err
	} else {
		s.dynamicMonitorID = entryID
	}
	if entryID, err := s.cron.AddFunc("@every 1m", s.runGroupDegradation); err != nil {
		return err
	} else {
		s.groupDegradationID = entryID
	}
	if entryID, err := s.cron.AddFunc("@every 1m", s.runAccountDegradation); err != nil {
		return err
	} else {
		s.accountDegradationID = entryID
	}
	if _, err := s.cron.AddFunc("@every 1m", s.runNewAccountDegradationTests); err != nil {
		return err
	}
	if _, err := s.cron.AddFunc("@every 1m", s.runNewAccountCacheTests); err != nil {
		return err
	}
	if s.channelProfit != nil {
		if _, err := s.cron.AddFunc(channelProfitCheckInterval, s.runChannelProfitAlerts); err != nil {
			return err
		}
	}
	if err := s.configureSyncJobs(); err != nil {
		return err
	}
	if err := s.startPublicMonitorWarmup(); err != nil {
		return err
	}
	if err := s.startChannelStatisticsWarmup(); err != nil {
		return err
	}
	if err := s.startOperationStatisticsWarmup(); err != nil {
		return err
	}
	// Serialize the final start with Stop so a concurrent shutdown cannot leave
	// cron running after it has already joined the monitor startup worker.
	s.publicMonitorMu.Lock()
	if s.publicMonitorStopped {
		s.publicMonitorMu.Unlock()
		return nil
	}
	s.cron.Start()
	s.publicMonitorMu.Unlock()
	s.log.Info("scheduler started",
		"balanceCron", s.cfg.BalanceCron,
		"rateCron", s.cfg.RateCron,
		"retentionCron", s.cfg.Retention.Cron,
		"dailyBalanceCron", "0 0 0 * * *",
		"concurrency", s.cfg.Concurrency,
	)
	return nil
}

func (s *Scheduler) runDailyBalances() {
	rows, err := s.rates.CaptureDailyBalances(time.Now())
	if err != nil {
		s.log.Warn("capture daily channel balances failed", "err", err)
		return
	}
	s.log.Info("captured daily channel balances", "rows", rows)
}

func (s *Scheduler) SyncSettings() (storage.SyncSettings, error) {
	return s.settings.SyncSettings()
}

func (s *Scheduler) UpdateSyncSettings(settings storage.SyncSettings) error {
	if err := s.settings.SaveSyncSettings(settings); err != nil {
		return err
	}
	return s.configureSyncJobs()
}

func (s *Scheduler) configureSyncJobs() error {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()

	settings, err := s.settings.SyncSettings()
	if err != nil {
		return err
	}
	if settings.ChannelConfigured {
		if s.legacyBalanceID != 0 {
			s.cron.Remove(s.legacyBalanceID)
			s.legacyBalanceID = 0
		}
		if s.legacyRateID != 0 {
			s.cron.Remove(s.legacyRateID)
			s.legacyRateID = 0
		}
		if s.channelSyncID != 0 {
			s.cron.Remove(s.channelSyncID)
			s.channelSyncID = 0
		}
		if s.channelRateSyncID != 0 {
			s.cron.Remove(s.channelRateSyncID)
			s.channelRateSyncID = 0
		}
		// 余额与倍率是两个独立 job：余额按分钟级间隔刷，倍率探测可以压到
		// 秒级（默认 60s，与中转站倍率探测同一套节奏），互不拖慢。
		if settings.ChannelEnabled {
			s.channelSyncID, err = s.cron.AddFunc(fmt.Sprintf("@every %dm", settings.ChannelIntervalMinutes), s.runChannelSync)
			if err != nil {
				return err
			}
		}
		if settings.ChannelRateEnabled {
			s.channelRateSyncID, err = s.cron.AddFunc(fmt.Sprintf("@every %ds", settings.ChannelRateIntervalSeconds), s.runChannelRateSync)
			if err != nil {
				return err
			}
		}
	}
	if s.relayRateSyncID != 0 {
		s.cron.Remove(s.relayRateSyncID)
		s.relayRateSyncID = 0
	}
	if s.relaySnapshotSyncID != 0 {
		s.cron.Remove(s.relaySnapshotSyncID)
		s.relaySnapshotSyncID = 0
	}
	if settings.RelaySnapshotConfigured && settings.RelaySnapshotEnabled {
		// Inventory snapshots run independently of billing probes and policy jobs.
		// The relay service orders each station's publication and mutations.
		s.relaySnapshotSyncID, err = s.cron.AddFunc(fmt.Sprintf("@every %ds", settings.RelaySnapshotIntervalSeconds), s.runRelaySnapshotSync)
		if err != nil {
			return err
		}
	}
	if settings.RelayRateConfigured && settings.RelayRateEnabled {
		s.relayRateSyncID, err = s.cron.AddFunc(fmt.Sprintf("@every %ds", settings.RelayRateIntervalSeconds), s.runRelayRateSync)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Scheduler) Stop() {
	// Block new startup workers and cancel local SQL before joining anything.
	// Add and Wait are separated by the stopped flag under this same mutex.
	s.publicMonitorMu.Lock()
	s.publicMonitorStopped = true
	if s.publicMonitorCancel != nil {
		s.publicMonitorCancel()
	}
	if s.publicPricingCancel != nil {
		s.publicPricingCancel()
	}
	if s.channelStatisticsCancel != nil {
		s.channelStatisticsCancel()
	}
	if s.operationStatisticsCancel != nil {
		s.operationStatisticsCancel()
	}
	var stopped context.Context
	if s.cron != nil {
		stopped = s.cron.Stop()
	}
	s.publicMonitorMu.Unlock()
	if stopped != nil {
		<-stopped.Done()
	}
	// The startup candidate scan is launched outside cron, so join it explicitly
	// after cancellation and before stopping relay-owned detached workers.
	s.publicMonitorStartupWG.Wait()
	if s.operationStatistics != nil {
		s.operationStatistics.StopOperationStatisticsBackgroundWork()
	}
	if s.channelStatistics != nil {
		s.channelStatistics.StopStatisticsBackgroundWork()
	}
	if s.publicMonitor != nil {
		s.publicMonitor.StopMonitorBackgroundWork()
	}
}

func (s *Scheduler) startPublicMonitorWarmup() error {
	if s.publicMonitor == nil {
		return nil
	}
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	if s.publicMonitorStopped || s.publicMonitorID != 0 {
		return nil
	}
	entryID, err := s.cron.AddFunc(publicMonitorWarmInterval, s.runPublicMonitorWarmup)
	if err != nil {
		return err
	}
	s.publicMonitorID = entryID
	// Startup must not block on local SQL either. Register this worker while
	// holding the stopped-state mutex so Stop cancels and joins it safely.
	s.publicMonitorStartupWG.Add(1)
	go func() {
		defer s.publicMonitorStartupWG.Done()
		s.runPublicMonitorWarmup()
	}()
	return nil
}

func (s *Scheduler) runPublicMonitorWarmup() {
	if s.publicMonitor == nil || !s.publicMonitorRunning.CompareAndSwap(false, true) {
		return
	}
	defer s.publicMonitorRunning.Store(false)
	s.publicMonitorMu.Lock()
	if s.publicMonitorStopped {
		s.publicMonitorMu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), publicMonitorWarmTimeout)
	s.publicMonitorCancel = cancel
	s.publicMonitorMu.Unlock()
	defer func() {
		cancel()
		s.publicMonitorMu.Lock()
		s.publicMonitorCancel = nil
		s.publicMonitorMu.Unlock()
	}()

	// Keep independent of relaySyncMu: monitoring only reads existing logs.
	queued, err := s.publicMonitor.WarmPublicMonitors(ctx)
	if s.log != nil {
		if err != nil {
			s.log.Warn("public group monitor warmup failed", "queued", queued)
		} else if queued > 0 {
			s.log.Debug("public group monitor warmup queued", "queued", queued)
		}
	}
	if s.publicPricing == nil {
		return
	}
	s.publicMonitorMu.Lock()
	if s.publicMonitorStopped {
		s.publicMonitorMu.Unlock()
		return
	}
	pricingCtx, pricingCancel := context.WithTimeout(context.Background(), publicMonitorWarmTimeout)
	s.publicPricingCancel = pricingCancel
	s.publicMonitorMu.Unlock()
	pricingQueued, pricingErr := s.publicPricing.WarmPublicPricing(pricingCtx)
	pricingCancel()
	s.publicMonitorMu.Lock()
	s.publicPricingCancel = nil
	s.publicMonitorMu.Unlock()
	if s.log != nil {
		if pricingErr != nil {
			s.log.Warn("public model pricing warmup failed", "queued", pricingQueued)
		} else if pricingQueued > 0 {
			s.log.Debug("public model pricing warmup queued", "queued", pricingQueued)
		}
	}
}

func (s *Scheduler) runBalance() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	s.monitor.ScanAllBalances(ctx)
}

func (s *Scheduler) runRates() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	s.monitor.ScanAllRates(ctx)
}

func (s *Scheduler) runChannelSync() {
	if !s.channelSyncMu.TryLock() {
		s.log.Warn("skip overlapping channel balance sync")
		return
	}
	defer s.channelSyncMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	s.monitor.SyncBalances(ctx, false)
}

func (s *Scheduler) runChannelRateSync() {
	if !s.channelRateSyncMu.TryLock() {
		s.log.Warn("skip overlapping channel rate sync")
		return
	}
	defer s.channelRateSyncMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	s.monitor.SyncRates(ctx, false)
}

func (s *Scheduler) runRelayRateSync() {
	if !s.relayRateRunning.CompareAndSwap(false, true) {
		s.log.Warn("skip overlapping relay rate sync")
		return
	}
	defer s.relayRateRunning.Store(false)
	if !s.relaySyncMu.TryLock() {
		s.log.Warn("skip relay rate sync while another policy job is running")
		return
	}
	defer s.relaySyncMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if _, _, err := s.relay.SyncAllRates(ctx); err != nil {
		s.log.Warn("sync relay station rates failed", "err", err)
	}
}

func (s *Scheduler) runRelaySnapshotSync() {
	if !s.relaySnapshotRunning.CompareAndSwap(false, true) {
		s.log.Warn("skip overlapping relay snapshot sync")
		return
	}
	defer s.relaySnapshotRunning.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if _, _, err := s.relay.SyncAllSnapshots(ctx); err != nil {
		s.log.Warn("sync relay station snapshots failed", "err", err)
	}
}

func (s *Scheduler) runUserRiskEvaluation() {
	if !s.userRiskRunning.CompareAndSwap(false, true) {
		return
	}
	defer s.userRiskRunning.Store(false)
	if !s.relaySyncMu.TryLock() {
		return
	}
	defer s.relaySyncMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if processed, err := s.relay.EvaluateUserRisksAll(ctx); err != nil {
		s.log.Warn("relay user risk evaluation failed", "processed", processed, "err", err)
	}
}

// runDynamicMonitorAutoOpen 每分钟检查一次账号动态监测的关闭记录，
// 只处理“超时自动开启”，与快照同步里的关闭判断互不重叠。
func (s *Scheduler) runDynamicMonitorAutoOpen() {
	if !s.dynamicMonitorRunning.CompareAndSwap(false, true) {
		return
	}
	defer s.dynamicMonitorRunning.Store(false)
	// 倍率探测、用户风险和自动重开继续互斥；库存同步由站点 gate 排序。
	if !s.relaySyncMu.TryLock() {
		return
	}
	defer s.relaySyncMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := s.relay.ReopenTimedDynamicAccounts(ctx); err != nil {
		s.log.Warn("relay dynamic monitor auto open failed", "err", err)
	}
}

func (s *Scheduler) runGroupDegradation() {
	if s.relay == nil || !s.groupDegradationRunning.CompareAndSwap(false, true) {
		return
	}
	defer s.groupDegradationRunning.Store(false)
	// Independent of relaySyncMu: model generation must not delay snapshots. The
	// cap sits just above the relay's fourteen-minute group-check budget so a run
	// is never cut short between generation and its detached review step.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if err := s.relay.RunDueGroupDegradation(ctx); err != nil {
		s.log.Warn("group degradation checks failed", "err", err)
	}
}

func (s *Scheduler) runAccountDegradation() {
	if s.relay == nil || !s.accountDegradationRunning.CompareAndSwap(false, true) {
		return
	}
	defer s.accountDegradationRunning.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 11*time.Minute)
	defer cancel()
	if err := s.relay.RunDueAccountDegradation(ctx); err != nil {
		s.log.Warn("account degradation checks failed", "err", err)
	}
}

func (s *Scheduler) hasRetention() bool {
	r := s.cfg.Retention
	return r.MonitorLogsDays > 0 || r.BalanceSnapshotsDays > 0 || r.NotificationLogsDays > 0
}

// runRetention 按配置删除过期历史。任一表失败不影响其它，全部错误写日志。
func (s *Scheduler) runRetention() {
	r := s.cfg.Retention
	now := time.Now()

	if r.MonitorLogsDays > 0 {
		cutoff := now.AddDate(0, 0, -r.MonitorLogsDays)
		n, err := s.monLogs.DeleteBefore(cutoff)
		if err != nil {
			s.log.Warn("retention monitor_logs failed", "err", err)
		} else if n > 0 {
			s.log.Info("retention monitor_logs deleted", "rows", n, "before", cutoff)
		}
	}

	if r.BalanceSnapshotsDays > 0 {
		cutoff := now.AddDate(0, 0, -r.BalanceSnapshotsDays)
		n, err := s.rates.DeleteBalanceSnapshotsBefore(cutoff)
		if err != nil {
			s.log.Warn("retention balance_snapshots failed", "err", err)
		} else if n > 0 {
			s.log.Info("retention balance_snapshots deleted", "rows", n, "before", cutoff)
		}
	}

	if r.NotificationLogsDays > 0 {
		cutoff := now.AddDate(0, 0, -r.NotificationLogsDays)
		n, err := s.notifies.DeleteLogsBefore(cutoff)
		if err != nil {
			s.log.Warn("retention notification_logs failed", "err", err)
		} else if n > 0 {
			s.log.Info("retention notification_logs deleted", "rows", n, "before", cutoff)
		}
	}
}
