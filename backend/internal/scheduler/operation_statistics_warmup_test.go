package scheduler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/config"
	"github.com/robfig/cron/v3"
)

type operationStatisticsWarmStub struct {
	calls atomic.Int32
	stops atomic.Int32
	warm  func(context.Context) (int, error)
	stop  func()
}

func (f *operationStatisticsWarmStub) WarmOperationStatistics(ctx context.Context) (int, error) {
	f.calls.Add(1)
	if f.warm != nil {
		return f.warm(ctx)
	}
	return 1, nil
}

func (f *operationStatisticsWarmStub) StopOperationStatisticsBackgroundWork() {
	f.stops.Add(1)
	if f.stop != nil {
		f.stop()
	}
}

// Sibling services expose only their local warm/stop contracts; no relay,
// database, notification checker or upstream client is available to these tests.
type operationStatisticsSiblingStub struct {
	calls atomic.Int32
	stops atomic.Int32
	warm  func(context.Context) (int, error)
	stop  func()
}

func (f *operationStatisticsSiblingStub) WarmChannelStatistics(ctx context.Context) (int, error) {
	f.calls.Add(1)
	return f.warm(ctx)
}

func (f *operationStatisticsSiblingStub) StopStatisticsBackgroundWork() {
	f.stops.Add(1)
	if f.stop != nil {
		f.stop()
	}
}

func (f *operationStatisticsSiblingStub) WarmPublicMonitors(ctx context.Context) (int, error) {
	f.calls.Add(1)
	return f.warm(ctx)
}

func (f *operationStatisticsSiblingStub) StopMonitorBackgroundWork() {
	f.stops.Add(1)
	if f.stop != nil {
		f.stop()
	}
}

func operationStatisticsAwait(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatal(message)
	}
}

func TestOperationStatisticsWarmupOptionalAndSetter(t *testing.T) {
	s := New(config.SchedulerConfig{}, nil, nil, nil, nil, nil, nil, nil, nil)
	if s.operationStatistics != nil {
		t.Fatal("legacy constructor unexpectedly configured a cost snapshot service")
	}
	if err := s.startOperationStatisticsWarmup(); err != nil {
		t.Fatal(err)
	}
	s.runOperationStatisticsWarmup()
	if len(s.cron.Entries()) != 0 || s.operationStatisticsRunning.Load() {
		t.Fatal("optional absent warmer registered a task or retained a running guard")
	}
	s.Stop()

	f := &operationStatisticsWarmStub{}
	s = New(config.SchedulerConfig{}, nil, nil, nil, nil, nil, nil, nil, nil)
	s.SetOperationStatisticsWarmer(f)
	if s.operationStatistics != f {
		t.Fatal("application setter did not retain the configured cost warmer")
	}
	s.Stop()
	if f.stops.Load() != 1 || f.calls.Load() != 0 {
		t.Fatal("stopping an unstarted configured warmer performed a scan")
	}
}

func TestOperationStatisticsWarmupRegistersOnceWithIndependentBoundedAsyncScan(t *testing.T) {
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	f := &operationStatisticsWarmStub{warm: func(ctx context.Context) (int, error) {
		started <- ctx
		<-release
		return 2, nil
	}}
	s := &Scheduler{cron: cron.New(cron.WithSeconds())}
	s.SetOperationStatisticsWarmer(f)
	locked := true
	s.relaySyncMu.Lock()
	t.Cleanup(func() {
		if locked {
			s.relaySyncMu.Unlock()
		}
		releaseOnce.Do(func() { close(release) })
		s.Stop()
	})
	// These independent jobs cannot serialize a local cost candidate scan.
	s.publicMonitorRunning.Store(true)
	s.channelStatisticsRunning.Store(true)
	s.channelProfitRunning.Store(true)
	before := time.Now()
	registered := make(chan error, 1)
	go func() { registered <- s.startOperationStatisticsWarmup() }()
	select {
	case err := <-registered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("registration waited for the blocked startup scan or relay mutex")
	}
	var scanCtx context.Context
	select {
	case scanCtx = <-started:
	case <-time.After(time.Second):
		t.Fatal("startup scan waited for an unrelated relay, channel, monitor or alert job")
	}
	s.relaySyncMu.Unlock()
	locked = false
	if err := s.startOperationStatisticsWarmup(); err != nil {
		t.Fatal(err)
	}
	var joined sync.WaitGroup
	for i := 0; i < 16; i++ {
		joined.Add(1)
		go func() { defer joined.Done(); s.runOperationStatisticsWarmup() }()
	}
	joined.Wait()
	if f.calls.Load() != 1 || !s.operationStatisticsRunning.Load() {
		t.Fatalf("startup/recurring scans overlapped: calls=%d running=%v", f.calls.Load(), s.operationStatisticsRunning.Load())
	}
	deadline, bounded := scanCtx.Deadline()
	if !bounded || deadline.Before(before.Add(5*time.Second)) || deadline.After(time.Now().Add(5*time.Second)) || operationStatisticsWarmTimeout != 5*time.Second {
		t.Fatalf("cost candidate scan did not receive its own five-second deadline: %v", deadline)
	}
	entries := s.cron.Entries()
	if len(entries) != 1 || entries[0].ID != s.operationStatisticsID {
		t.Fatalf("startup did not register exactly one recurring cost job: %+v", entries)
	}
	schedule, ok := entries[0].Schedule.(cron.ConstantDelaySchedule)
	if !ok || schedule.Delay != 15*time.Second || operationStatisticsWarmInterval != "@every 15s" {
		t.Fatalf("unexpected cost warmup cadence: %#v", entries[0].Schedule)
	}
	releaseOnce.Do(func() { close(release) })
	s.publicMonitorStartupWG.Wait()
	if s.operationStatisticsRunning.Load() || !errors.Is(scanCtx.Err(), context.Canceled) {
		t.Fatal("completed startup scan retained its context or overlap guard")
	}
	f.warm = nil
	s.runOperationStatisticsWarmup()
	if f.calls.Load() != 2 || s.operationStatisticsRunning.Load() {
		t.Fatal("a completed cost scan prevented the next independent scan")
	}
}

func TestOperationStatisticsWarmupStopCancelsJoinsAllStartupScansBeforeOrderedServiceStop(t *testing.T) {
	started, canceled, exited := [3]chan struct{}{}, [3]chan struct{}{}, [3]chan struct{}{}
	for i := range started {
		started[i], canceled[i], exited[i] = make(chan struct{}), make(chan struct{}), make(chan struct{})
	}
	release := make(chan struct{})
	var releaseOnce sync.Once
	warm := func(index int) func(context.Context) (int, error) {
		return func(ctx context.Context) (int, error) {
			close(started[index])
			<-ctx.Done()
			close(canceled[index])
			<-release
			close(exited[index])
			return 0, ctx.Err()
		}
	}
	violations := make(chan string, 8)
	var orderMu sync.Mutex
	order := []string{}
	var s *Scheduler
	stop := func(name string) func() {
		return func() {
			for _, signal := range exited {
				select {
				case <-signal:
				default:
					violations <- name + " service stopped before all startup scans exited"
				}
			}
			if s.operationStatisticsRunning.Load() || s.channelStatisticsRunning.Load() || s.publicMonitorRunning.Load() {
				violations <- name + " service stopped while a scan guard was still held"
			}
			orderMu.Lock()
			order = append(order, name)
			orderMu.Unlock()
		}
	}
	operation := &operationStatisticsWarmStub{warm: warm(0), stop: stop("operation")}
	channel := &operationStatisticsSiblingStub{warm: warm(1), stop: stop("channel")}
	monitor := &operationStatisticsSiblingStub{warm: warm(2), stop: stop("relay")}
	s = &Scheduler{cron: cron.New(cron.WithSeconds()), channelStatistics: channel, publicMonitor: monitor}
	s.SetOperationStatisticsWarmer(operation)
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
		for _, start := range []func() error{s.startPublicMonitorWarmup, s.startChannelStatisticsWarmup, s.startOperationStatisticsWarmup} {
			if err := start(); err != nil {
				registered <- err
				return
			}
		}
		registered <- nil
	}()
	select {
	case err := <-registered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("startup registration blocked on a candidate scan")
	}
	for _, signal := range started {
		operationStatisticsAwait(t, signal, "a configured local startup scan never began")
	}
	s.runOperationStatisticsWarmup()
	if operation.calls.Load() != 1 {
		t.Fatal("recurring tick overlapped the blocked startup scan")
	}
	done := make(chan struct{})
	stopped = done
	go func() { s.Stop(); close(done) }()
	for _, signal := range canceled {
		operationStatisticsAwait(t, signal, "Stop did not cancel every startup scan")
	}
	if operation.stops.Load() != 0 || channel.stops.Load() != 0 || monitor.stops.Load() != 0 {
		t.Fatal("service Stop ran before startup scan cleanup")
	}
	select {
	case <-done:
		t.Fatal("Stop returned before blocked startup scans completed")
	case <-time.After(20 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	operationStatisticsAwait(t, done, "Stop failed to join completed startup scans")
	select {
	case issue := <-violations:
		t.Fatal(issue)
	default:
	}
	orderMu.Lock()
	gotOrder := append([]string(nil), order...)
	orderMu.Unlock()
	if !reflect.DeepEqual(gotOrder, []string{"operation", "channel", "relay"}) || operation.stops.Load() != 1 || channel.stops.Load() != 1 || monitor.stops.Load() != 1 {
		t.Fatalf("service shutdown did not run exactly once in dependency order: %v", gotOrder)
	}
	if err := s.startOperationStatisticsWarmup(); err != nil {
		t.Fatal(err)
	}
	s.runOperationStatisticsWarmup()
	if operation.calls.Load() != 1 || s.operationStatisticsRunning.Load() || len(s.cron.Entries()) != 3 {
		t.Fatal("stopped scheduler registered or ran more cost work")
	}
}

func TestOperationStatisticsWarmupCronOverlapAndStopJoinsScan(t *testing.T) {
	started, canceled, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	violations := make(chan string, 2)
	var s *Scheduler
	f := &operationStatisticsWarmStub{warm: func(ctx context.Context) (int, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		close(exited)
		return 0, ctx.Err()
	}, stop: func() {
		select {
		case <-exited:
		default:
			violations <- "cost service stopped before the running cron scan exited"
		}
		if s.operationStatisticsRunning.Load() {
			violations <- "cost service stopped before the cron overlap guard was released"
		}
	}}
	s = &Scheduler{cron: cron.New(cron.WithSeconds()), operationStatistics: f}
	var stopped <-chan struct{}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		if stopped != nil {
			<-stopped
		} else {
			s.Stop()
		}
	})
	s.cron.Start()
	// A one-shot schedule exercises real cron running-job joining without a
	// wall-clock 15-second wait or any business request.
	s.cron.Schedule(&singlePublicMonitorSchedule{}, cron.FuncJob(s.runOperationStatisticsWarmup))
	operationStatisticsAwait(t, started, "cron never started the cost candidate scan")
	for i := 0; i < 8; i++ {
		s.runOperationStatisticsWarmup()
	}
	if f.calls.Load() != 1 {
		t.Fatal("a running cron scan allowed overlapping cost warmups")
	}
	done := make(chan struct{})
	stopped = done
	go func() { s.Stop(); close(done) }()
	operationStatisticsAwait(t, canceled, "Stop did not cancel the cron cost scan")
	if f.stops.Load() != 0 {
		t.Fatal("service stopped without joining the cron scan cleanup")
	}
	select {
	case <-done:
		t.Fatal("Stop returned before cron scan cleanup")
	case <-time.After(20 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	operationStatisticsAwait(t, done, "Stop failed to join the canceled cron scan")
	select {
	case issue := <-violations:
		t.Fatal(issue)
	default:
	}
	s.runOperationStatisticsWarmup()
	if f.calls.Load() != 1 || f.stops.Load() != 1 || s.operationStatisticsRunning.Load() {
		t.Fatal("cron shutdown leaked a running guard or allowed later work")
	}
}

func TestOperationStatisticsWarmupStopBeforeStartAndConcurrentRegistration(t *testing.T) {
	f := &operationStatisticsWarmStub{}
	s := &Scheduler{cron: cron.New(cron.WithSeconds()), operationStatistics: f}
	s.Stop()
	if err := s.startOperationStatisticsWarmup(); err != nil {
		t.Fatal(err)
	}
	s.runOperationStatisticsWarmup()
	if f.calls.Load() != 0 || len(s.cron.Entries()) != 0 || s.operationStatisticsRunning.Load() {
		t.Fatal("a scheduler stopped before startup accepted cost work")
	}
	for i := 0; i < 32; i++ {
		f := &operationStatisticsWarmStub{warm: func(ctx context.Context) (int, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		}}
		s := &Scheduler{cron: cron.New(cron.WithSeconds()), operationStatistics: f}
		start := make(chan struct{})
		registered, stopped := make(chan error, 1), make(chan struct{})
		go func() { <-start; registered <- s.startOperationStatisticsWarmup() }()
		go func() { <-start; s.Stop(); close(stopped) }()
		close(start)
		select {
		case err := <-registered:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("concurrent startup registration did not return")
		}
		operationStatisticsAwait(t, stopped, "concurrent Stop left a startup scan running")
		if f.calls.Load() > 1 || f.stops.Load() != 1 || s.operationStatisticsRunning.Load() {
			t.Fatalf("iteration=%d calls=%d stops=%d running=%v", i, f.calls.Load(), f.stops.Load(), s.operationStatisticsRunning.Load())
		}
	}
}

func TestOperationStatisticsWarmupFailureReleasesGuardAndLogsSafeCounts(t *testing.T) {
	var logs bytes.Buffer
	f := &operationStatisticsWarmStub{warm: func(context.Context) (int, error) {
		return 2, errors.New("https://private.fixture/api?key=secret-fixture-key password=fixture-password")
	}}
	s := &Scheduler{operationStatistics: f, log: slog.New(slog.NewTextHandler(&logs, nil))}
	s.runOperationStatisticsWarmup()
	s.runOperationStatisticsWarmup()
	if f.calls.Load() != 2 || s.operationStatisticsRunning.Load() {
		t.Fatal("failed candidate scan prevented a later scan")
	}
	if !strings.Contains(logs.String(), "operation statistics warmup failed") || !strings.Contains(logs.String(), "queued=2") {
		t.Fatalf("missing bounded warmup diagnostics: %s", logs.String())
	}
	for _, secret := range []string{"private.fixture", "secret-fixture-key", "fixture-password"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("warmup log exposed private source details: %s", logs.String())
		}
	}
}
