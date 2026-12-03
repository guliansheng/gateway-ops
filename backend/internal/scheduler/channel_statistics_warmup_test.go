package scheduler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/channelstats"
	"github.com/guliansheng/gateway-ops/internal/config"
	"github.com/robfig/cron/v3"
)

type channelStatisticsWarmFixture struct {
	calls  atomic.Int32
	stops  atomic.Int32
	checks atomic.Int32
	warm   func(context.Context) (int, error)
	stop   func()
}

func (f *channelStatisticsWarmFixture) WarmChannelStatistics(ctx context.Context) (int, error) {
	f.calls.Add(1)
	if f.warm != nil {
		return f.warm(ctx)
	}
	return 1, nil
}

func (f *channelStatisticsWarmFixture) StopStatisticsBackgroundWork() {
	f.stops.Add(1)
	if f.stop != nil {
		f.stop()
	}
}

func (f *channelStatisticsWarmFixture) CheckProfitAlerts(context.Context, string) (channelstats.ProfitAlertCheck, error) {
	f.checks.Add(1)
	return channelstats.ProfitAlertCheck{}, nil
}

func TestChannelStatisticsWarmupOptionalAndConstructorWiring(t *testing.T) {
	for _, checker := range []channelProfitChecker{nil, &profitCheckFixture{}} {
		s := New(config.SchedulerConfig{}, nil, nil, nil, nil, nil, nil, checker, nil)
		if s.channelStatistics != nil {
			t.Fatal("a checker without snapshot support became a statistics warmer")
		}
		if err := s.startChannelStatisticsWarmup(); err != nil {
			t.Fatal(err)
		}
		s.runChannelStatisticsWarmup()
		s.Stop()
		if len(s.cron.Entries()) != 0 || s.channelStatisticsRunning.Load() {
			t.Fatal("unconfigured statistics warmer registered work")
		}
	}
	f := &channelStatisticsWarmFixture{}
	s := New(config.SchedulerConfig{}, nil, nil, nil, nil, nil, nil, f, nil)
	if s.channelStatistics != f || s.channelProfit != f {
		t.Fatal("constructor did not share the configured service with statistics warming")
	}
	s.Stop()
	if f.stops.Load() != 1 || f.calls.Load() != 0 || f.checks.Load() != 0 {
		t.Fatal("stopping an unstarted warmer performed business work")
	}
}

func TestChannelStatisticsWarmupStartsOnceWithBoundedIndependentScan(t *testing.T) {
	loaded := make(chan context.Context, 1)
	f := &channelStatisticsWarmFixture{warm: func(ctx context.Context) (int, error) {
		loaded <- ctx
		return 2, nil
	}}
	s := &Scheduler{cron: cron.New(cron.WithSeconds()), channelStatistics: f}
	t.Cleanup(s.Stop)
	// Statistics warming must remain independent of other relay and alert jobs.
	s.relaySyncMu.Lock()
	s.publicMonitorRunning.Store(true)
	s.channelProfitRunning.Store(true)
	before := time.Now()
	registered := make(chan error, 1)
	go func() { registered <- s.startChannelStatisticsWarmup() }()
	select {
	case err := <-registered:
		if err != nil {
			s.relaySyncMu.Unlock()
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		s.relaySyncMu.Unlock()
		t.Fatal("statistics registration waited for an unrelated job")
	}
	var scanCtx context.Context
	select {
	case scanCtx = <-loaded:
		s.relaySyncMu.Unlock()
	case <-time.After(time.Second):
		s.relaySyncMu.Unlock()
		t.Fatal("statistics startup scan waited for an unrelated job")
	}
	s.publicMonitorStartupWG.Wait()
	if err := s.startChannelStatisticsWarmup(); err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != 1 || f.checks.Load() != 0 || s.channelStatisticsRunning.Load() {
		t.Fatalf("startup calls=%d notification checks=%d running=%v", f.calls.Load(), f.checks.Load(), s.channelStatisticsRunning.Load())
	}
	deadline, bounded := scanCtx.Deadline()
	if !bounded || deadline.Before(before.Add(5*time.Second)) || deadline.After(time.Now().Add(5*time.Second)) || channelStatisticsWarmTimeout != 5*time.Second {
		t.Fatalf("statistics scan must have a five-second local deadline: %v", deadline)
	}
	if !errors.Is(scanCtx.Err(), context.Canceled) {
		t.Fatal("completed startup scan retained its context")
	}
	entries := s.cron.Entries()
	if len(entries) != 1 || entries[0].ID != s.channelStatisticsID {
		t.Fatalf("startup did not register exactly one recurring tick: %+v", entries)
	}
	schedule, ok := entries[0].Schedule.(cron.ConstantDelaySchedule)
	if !ok || schedule.Delay != 15*time.Second || channelStatisticsWarmInterval != "@every 15s" {
		t.Fatalf("unexpected statistics warmup cadence: %#v", entries[0].Schedule)
	}
}

func TestChannelStatisticsWarmupStartupIsAsyncAndStopJoinsBothScans(t *testing.T) {
	statisticsStarted, monitorStarted := make(chan struct{}), make(chan struct{})
	statisticsCanceled, monitorCanceled := make(chan struct{}), make(chan struct{})
	release, statisticsExited, monitorExited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	violations := make(chan string, 8)
	var statisticsStopped atomic.Bool
	var s *Scheduler
	statistics := &channelStatisticsWarmFixture{warm: func(ctx context.Context) (int, error) {
		close(statisticsStarted)
		<-ctx.Done()
		close(statisticsCanceled)
		<-release
		close(statisticsExited)
		return 0, ctx.Err()
	}, stop: func() {
		for _, exited := range []<-chan struct{}{statisticsExited, monitorExited} {
			select {
			case <-exited:
			default:
				violations <- "statistics service stopped before both startup scans returned"
			}
		}
		if s.channelStatisticsRunning.Load() || s.publicMonitorRunning.Load() {
			violations <- "statistics service stopped before scan guards were released"
		}
		statisticsStopped.Store(true)
	}}
	monitor := &publicMonitorWarmFixture{warm: func(ctx context.Context) (int, error) {
		close(monitorStarted)
		<-ctx.Done()
		close(monitorCanceled)
		<-release
		close(monitorExited)
		return 0, ctx.Err()
	}, stop: func() {
		if !statisticsStopped.Load() {
			violations <- "relay stopped before the statistics service"
		}
	}}
	s = &Scheduler{cron: cron.New(cron.WithSeconds()), channelStatistics: statistics, publicMonitor: monitor}
	var stopped <-chan struct{}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		if stopped != nil {
			<-stopped
		} else {
			s.Stop()
		}
	})
	registered := make(chan error, 1)
	go func() {
		if err := s.startPublicMonitorWarmup(); err != nil {
			registered <- err
			return
		}
		registered <- s.startChannelStatisticsWarmup()
	}()
	select {
	case err := <-registered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("startup registration waited for a blocking candidate scan")
	}
	for _, started := range []<-chan struct{}{statisticsStarted, monitorStarted} {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("startup scan did not begin")
		}
	}
	s.runChannelStatisticsWarmup()
	if statistics.calls.Load() != 1 {
		t.Fatal("startup and recurring statistics scans overlapped")
	}
	done := make(chan struct{})
	stopped = done
	go func() { s.Stop(); close(done) }()
	for _, canceled := range []<-chan struct{}{statisticsCanceled, monitorCanceled} {
		select {
		case <-canceled:
		case <-time.After(time.Second):
			t.Fatal("Stop did not cancel both local candidate scans")
		}
	}
	if statistics.stops.Load() != 0 || monitor.stops.Load() != 0 {
		t.Fatal("service shutdown did not wait for startup scan cleanup")
	}
	select {
	case <-done:
		t.Fatal("Stop returned before startup scan cleanup")
	case <-time.After(20 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Stop failed to join completed startup scans")
	}
	select {
	case issue := <-violations:
		t.Fatal(issue)
	default:
	}
	if statistics.stops.Load() != 1 || monitor.stops.Load() != 1 {
		t.Fatalf("statistics stops=%d relay stops=%d", statistics.stops.Load(), monitor.stops.Load())
	}
	if err := s.startChannelStatisticsWarmup(); err != nil {
		t.Fatal(err)
	}
	s.runChannelStatisticsWarmup()
	if statistics.calls.Load() != 1 || statistics.checks.Load() != 0 || len(s.cron.Entries()) != 2 {
		t.Fatal("stopped scheduler accepted another scan or notification check")
	}
}

func TestChannelStatisticsWarmupCronOverlapAndShutdown(t *testing.T) {
	started, exited := make(chan struct{}), make(chan struct{})
	violations := make(chan string, 2)
	var s *Scheduler
	f := &channelStatisticsWarmFixture{warm: func(ctx context.Context) (int, error) {
		close(started)
		<-ctx.Done()
		close(exited)
		return 0, ctx.Err()
	}, stop: func() {
		select {
		case <-exited:
		default:
			violations <- "statistics service stopped before cron scan returned"
		}
		if s.channelStatisticsRunning.Load() {
			violations <- "statistics service stopped with a running scan"
		}
	}}
	s = &Scheduler{cron: cron.New(cron.WithSeconds()), channelStatistics: f}
	var stopped <-chan struct{}
	t.Cleanup(func() {
		if stopped != nil {
			<-stopped
		} else {
			s.Stop()
		}
	})
	s.cron.Start()
	// Reuse the one-shot test schedule to exercise real cron bookkeeping.
	s.cron.Schedule(&singlePublicMonitorSchedule{}, cron.FuncJob(s.runChannelStatisticsWarmup))
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("cron did not run the statistics scan")
	}
	for i := 0; i < 4; i++ {
		s.runChannelStatisticsWarmup()
	}
	if f.calls.Load() != 1 {
		t.Fatal("a running cron scan permitted overlapping warmups")
	}
	done := make(chan struct{})
	stopped = done
	go func() { s.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Stop did not cancel and join the cron scan")
	}
	select {
	case issue := <-violations:
		t.Fatal(issue)
	default:
	}
	if f.stops.Load() != 1 || f.checks.Load() != 0 || s.channelStatisticsRunning.Load() {
		t.Fatal("cron shutdown did not release the scan cleanly")
	}
}

func TestChannelStatisticsWarmupStopBeforeStartupAndConcurrentStop(t *testing.T) {
	f := &channelStatisticsWarmFixture{}
	s := &Scheduler{cron: cron.New(cron.WithSeconds()), channelStatistics: f}
	s.Stop()
	if err := s.startChannelStatisticsWarmup(); err != nil {
		t.Fatal(err)
	}
	s.runChannelStatisticsWarmup()
	if f.calls.Load() != 0 || len(s.cron.Entries()) != 0 || s.channelStatisticsRunning.Load() {
		t.Fatal("stopped scheduler accepted a startup scan")
	}
	for i := 0; i < 32; i++ {
		f := &channelStatisticsWarmFixture{warm: func(ctx context.Context) (int, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		}}
		s := &Scheduler{cron: cron.New(cron.WithSeconds()), channelStatistics: f}
		start := make(chan struct{})
		registered, stopped := make(chan error, 1), make(chan struct{})
		go func() { <-start; registered <- s.startChannelStatisticsWarmup() }()
		go func() { <-start; s.Stop(); close(stopped) }()
		close(start)
		select {
		case err := <-registered:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("concurrent startup failed to return")
		}
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("concurrent Stop left a startup scan running")
		}
		if f.calls.Load() > 1 || f.stops.Load() != 1 || s.channelStatisticsRunning.Load() {
			t.Fatalf("iteration %d: calls=%d stops=%d running=%v", i, f.calls.Load(), f.stops.Load(), s.channelStatisticsRunning.Load())
		}
	}
}

func TestChannelStatisticsWarmupFailureReleasesGuardAndLogsSafeCounts(t *testing.T) {
	var logs bytes.Buffer
	f := &channelStatisticsWarmFixture{warm: func(context.Context) (int, error) {
		return 2, errors.New("https://private.fixture/api?key=secret-fixture-key")
	}}
	s := &Scheduler{channelStatistics: f, log: slog.New(slog.NewTextHandler(&logs, nil))}
	s.runChannelStatisticsWarmup()
	s.runChannelStatisticsWarmup()
	if f.calls.Load() != 2 || f.checks.Load() != 0 || s.channelStatisticsRunning.Load() {
		t.Fatal("failed scan retained its guard or dispatched profit alerts")
	}
	if !strings.Contains(logs.String(), "channel statistics warmup failed") || !strings.Contains(logs.String(), "queued=2") {
		t.Fatalf("missing bounded warmup diagnostics: %s", logs.String())
	}
	if strings.Contains(logs.String(), "private.fixture") || strings.Contains(logs.String(), "secret-fixture-key") {
		t.Fatalf("statistics warmup log exposed service credentials: %s", logs.String())
	}
}
