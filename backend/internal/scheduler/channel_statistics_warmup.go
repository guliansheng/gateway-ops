package scheduler

import (
	"context"
	"time"
)

const channelStatisticsWarmInterval = "@every 15s"
const channelStatisticsWarmTimeout = 5 * time.Second

func (s *Scheduler) startChannelStatisticsWarmup() error {
	if s.channelStatistics == nil {
		return nil
	}
	s.publicMonitorMu.Lock()
	defer s.publicMonitorMu.Unlock()
	if s.publicMonitorStopped || s.channelStatisticsID != 0 {
		return nil
	}
	id, err := s.cron.AddFunc(channelStatisticsWarmInterval, s.runChannelStatisticsWarmup)
	if err != nil {
		return err
	}
	s.channelStatisticsID = id
	s.publicMonitorStartupWG.Add(1)
	go func() {
		defer s.publicMonitorStartupWG.Done()
		s.runChannelStatisticsWarmup()
	}()
	return nil
}

func (s *Scheduler) runChannelStatisticsWarmup() {
	if s.channelStatistics == nil || !s.channelStatisticsRunning.CompareAndSwap(false, true) {
		return
	}
	defer s.channelStatisticsRunning.Store(false)
	s.publicMonitorMu.Lock()
	if s.publicMonitorStopped {
		s.publicMonitorMu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), channelStatisticsWarmTimeout)
	s.channelStatisticsCancel = cancel
	s.publicMonitorMu.Unlock()
	defer func() {
		cancel()
		s.publicMonitorMu.Lock()
		s.channelStatisticsCancel = nil
		s.publicMonitorMu.Unlock()
	}()

	queued, err := s.channelStatistics.WarmChannelStatistics(ctx)
	if s.log != nil {
		if err != nil {
			s.log.Warn("channel statistics warmup failed", "queued", queued)
		} else if queued > 0 {
			s.log.Debug("channel statistics warmup queued", "queued", queued)
		}
	}
}
