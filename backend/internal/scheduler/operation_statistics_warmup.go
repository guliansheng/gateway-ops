package scheduler

import (
	"context"
	"time"
)

const operationStatisticsWarmInterval = "@every 15s"
const operationStatisticsWarmTimeout = 5 * time.Second

// SetOperationStatisticsWarmer is application wiring, called before Start.
// Keep the existing constructor usable by deployments without cost snapshots.
func (s *Scheduler) SetOperationStatisticsWarmer(warmer operationStatisticsWarmer) {
	s.operationStatistics = warmer
}

func (s *Scheduler) startOperationStatisticsWarmup() error {
	if s.operationStatistics == nil {
		return nil
	}
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	if s.publicMonitorStopped || s.operationStatisticsID != 0 {
		return nil
	}
	id, err := s.cron.AddFunc(operationStatisticsWarmInterval, s.runOperationStatisticsWarmup)
	if err != nil {
		return err
	}
	s.operationStatisticsID = id
	s.publicMonitorStartupWG.Add(1)
	go func() {
		defer s.publicMonitorStartupWG.Done()
		s.runOperationStatisticsWarmup()
	}()
	return nil
}

func (s *Scheduler) runOperationStatisticsWarmup() {
	if s.operationStatistics == nil || !s.operationStatisticsRunning.CompareAndSwap(false, true) {
		return
	}
	defer s.operationStatisticsRunning.Store(false)
	s.publicMonitorMu.Lock()
	if s.publicMonitorStopped {
		s.publicMonitorMu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), operationStatisticsWarmTimeout)
	s.operationStatisticsCancel = cancel
	s.publicMonitorMu.Unlock()
	defer func() {
		cancel()
		s.publicMonitorMu.Lock()
		s.operationStatisticsCancel = nil
		s.publicMonitorMu.Unlock()
	}()

	// No relay sync mutex, HTTP scans, account mutations or alert checks.
	queued, err := s.operationStatistics.WarmOperationStatistics(ctx)
	if s.log != nil {
		if err != nil {
			s.log.Warn("operation statistics warmup failed", "queued", queued)
		} else if queued > 0 {
			s.log.Debug("operation statistics warmup queued", "queued", queued)
		}
	}
}
