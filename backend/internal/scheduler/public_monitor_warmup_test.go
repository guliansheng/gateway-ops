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

	"github.com/guliansheng/gateway-ops/internal/config"
	"github.com/robfig/cron/v3"
)

type publicMonitorWarmFixture struct {
	calls atomic.Int32
	stops atomic.Int32
	warm  func(context.Context) (int, error)
	stop  func()
}

func (f *publicMonitorWarmFixture) WarmPublicMonitors(ctx context.Context) (int, error) {
	f.calls.Add(1)
	if f.warm != nil {
		return f.warm(ctx)
	}
	return 1, nil
}

func (f *publicMonitorWarmFixture) WarmPublicPricing(context.Context) (int, error) { return 0, nil }

func (f *publicMonitorWarmFixture) StopMonitorBackgroundWork() {
	f.stops.Add(1)
	if f.stop != nil {
		f.stop()
	}
}

func TestPublicMonitorWarmupNilRelayCompatible(t *testing.T) {
	s := New(config.SchedulerConfig{}, nil, nil, nil, nil, nil, nil, nil, nil)
	if s.publicMonitor != nil {
		t.Fatal("nil relay became a nonnil warmer")
	}
	if err := s.startPublicMonitorWarmup(); err != nil {
		t.Fatal(err)
	}
	s.runPublicMonitorWarmup()
	s.Stop()
	if len(s.cron.Entries()) != 0 || s.publicMonitorRunning.Load() {
		t.Fatal("nil relay registered work or kept the running guard")
	}
}

func TestPublicMonitorWarmupStartsOnceAndRegistersInterval(t *testing.T) {
	loaded := make(chan context.Context, 1)
	f := &publicMonitorWarmFixture{warm: func(ctx context.Context) (int, error) {
		loaded <- ctx
		return 2, nil
	}}
	s := &Scheduler{cron: cron.New(cron.WithSeconds()), publicMonitor: f}
	t.Cleanup(s.Stop)
	before := time.Now()
	// Snapshot/rate sync holding its lock must not prevent a monitoring tick.
	s.relaySyncMu.Lock()
	done := make(chan error, 1)
	go func() { done <- s.startPublicMonitorWarmup() }()
	select {
	case err := <-done:
		if err != nil {
			s.relaySyncMu.Unlock()
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		s.relaySyncMu.Unlock()
		t.Fatal("monitor warmup registration waited for relaySyncMu")
	}
	var loadCtx context.Context
	select {
	case loadCtx = <-loaded:
		s.relaySyncMu.Unlock()
	case <-time.After(time.Second):
		s.relaySyncMu.Unlock()
		t.Fatal("monitor warmup waited for relaySyncMu")
	}
	// Wait for the tracked startup worker rather than racing its completion.
	s.publicMonitorStartupWG.Wait()
	if err := s.startPublicMonitorWarmup(); err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != 1 || s.publicMonitorRunning.Load() {
		t.Fatalf("startup calls=%d running=%v", f.calls.Load(), s.publicMonitorRunning.Load())
	}
	deadline, bounded := loadCtx.Deadline()
	if !bounded || deadline.Before(before.Add(publicMonitorWarmTimeout)) || deadline.After(time.Now().Add(publicMonitorWarmTimeout)) {
		t.Fatalf("unexpected candidate-query deadline %v", deadline)
	}
	if publicMonitorWarmTimeout != 5*time.Second || loadCtx.Err() != context.Canceled {
		t.Fatal("warmup must release its five-second context after the query")
	}
	entries := s.cron.Entries()
	if len(entries) != 1 || entries[0].ID != s.publicMonitorID {
		t.Fatalf("unexpected entries %+v", entries)
	}
	schedule, ok := entries[0].Schedule.(cron.ConstantDelaySchedule)
	if !ok || schedule.Delay != 5*time.Second || publicMonitorWarmInterval != "@every 5s" {
		t.Fatalf("unexpected warmup schedule %#v", entries[0].Schedule)
	}
	s.Stop()
	if f.stops.Load() != 1 {
		t.Fatalf("relay shutdown calls=%d", f.stops.Load())
	}
}

func TestPublicMonitorWarmupStartupDoesNotBlockAndStopJoins(t *testing.T) {
	loaded := make(chan context.Context, 1)
	canceled, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	stopErr := make(chan error, 2)
	var releaseOnce sync.Once
	var s *Scheduler
	f := &publicMonitorWarmFixture{warm: func(ctx context.Context) (int, error) {
		loaded <- ctx
		<-ctx.Done()
		close(canceled)
		// Simulate a driver finishing cancellation cleanup. Stop must not tear
		// down relay work while the startup candidate scan is still returning.
		<-release
		close(exited)
		return 0, ctx.Err()
	}, stop: func() {
		select {
		case <-exited:
		default:
			stopErr <- errors.New("relay stopped before the startup query returned")
		}
		if s.publicMonitorRunning.Load() {
			stopErr <- errors.New("relay stopped while startup warmup was still running")
		}
	}}
	s = &Scheduler{cron: cron.New(cron.WithSeconds()), publicMonitor: f}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		s.Stop()
	})
	registered := make(chan error, 1)
	go func() { registered <- s.startPublicMonitorWarmup() }()
	select {
	case err := <-registered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("startup registration waited for a blocking local candidate query")
	}
	var loadCtx context.Context
	select {
	case loadCtx = <-loaded:
	case <-time.After(time.Second):
		t.Fatal("tracked startup warmup did not start")
	}
	if _, ok := loadCtx.Deadline(); !ok {
		t.Fatal("startup query has no deadline")
	}
	s.runPublicMonitorWarmup()
	if f.calls.Load() != 1 {
		t.Fatal("startup and cron warmups overlapped")
	}
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("Stop did not cancel the startup SQL context")
	}
	select {
	case <-stopped:
		t.Fatal("Stop returned without joining the startup query")
	case err := <-stopErr:
		t.Fatal(err)
	case <-time.After(25 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop did not finish after the startup query returned")
	}
	select {
	case err := <-stopErr:
		t.Fatal(err)
	default:
	}
	if f.stops.Load() != 1 || s.publicMonitorRunning.Load() {
		t.Fatalf("shutdown calls=%d running=%v", f.stops.Load(), s.publicMonitorRunning.Load())
	}
	if err := s.startPublicMonitorWarmup(); err != nil {
		t.Fatal(err)
	}
	s.runPublicMonitorWarmup()
	if f.calls.Load() != 1 || len(s.cron.Entries()) != 1 {
		t.Fatal("shutdown accepted a new startup worker or duplicate schedule")
	}
}

func TestPublicMonitorWarmupStopBeforeStartupRejectsWork(t *testing.T) {
	f := &publicMonitorWarmFixture{}
	s := &Scheduler{cron: cron.New(cron.WithSeconds()), publicMonitor: f}
	s.Stop()
	if err := s.startPublicMonitorWarmup(); err != nil {
		t.Fatal(err)
	}
	s.runPublicMonitorWarmup()
	if f.calls.Load() != 0 || len(s.cron.Entries()) != 0 || s.publicMonitorRunning.Load() {
		t.Fatal("stopped scheduler accepted startup work")
	}
}

func TestPublicMonitorWarmupConcurrentStartupAndStop(t *testing.T) {
	for i := 0; i < 32; i++ {
		f := &publicMonitorWarmFixture{warm: func(ctx context.Context) (int, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		}}
		s := &Scheduler{cron: cron.New(cron.WithSeconds()), publicMonitor: f}
		start := make(chan struct{})
		registered, stopped := make(chan error, 1), make(chan struct{})
		go func() { <-start; registered <- s.startPublicMonitorWarmup() }()
		go func() { <-start; s.Stop(); close(stopped) }()
		close(start)
		select {
		case err := <-registered:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("concurrent startup did not return")
		}
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("concurrent shutdown left a candidate scan running")
		}
		if f.calls.Load() > 1 || f.stops.Load() != 1 || s.publicMonitorRunning.Load() {
			t.Fatalf("iteration %d: calls=%d stops=%d running=%v", i, f.calls.Load(), f.stops.Load(), s.publicMonitorRunning.Load())
		}
	}
}

func TestPublicMonitorWarmupSkipsOverlapAndStopCancels(t *testing.T) {
	started, released := make(chan struct{}), make(chan struct{})
	stopErr := make(chan error, 2)
	f := &publicMonitorWarmFixture{warm: func(ctx context.Context) (int, error) {
		close(started)
		<-ctx.Done()
		close(released)
		return 0, ctx.Err()
	}}
	s := &Scheduler{cron: cron.New(cron.WithSeconds()), publicMonitor: f}
	// Invoke the blocking fixture as a cron job to check Stop waits for the job
	// before asking relay to tear down its detached tasks.
	if _, err := s.cron.AddFunc("@every 1h", s.runPublicMonitorWarmup); err != nil {
		t.Fatal(err)
	}
	s.cron.Start()
	// A single due timestamp drives the real cron runner without sleeping.
	s.cron.Schedule(&singlePublicMonitorSchedule{}, cron.FuncJob(s.runPublicMonitorWarmup))
	defer s.Stop()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("cron warmup did not start")
	}
	s.runPublicMonitorWarmup()
	if f.calls.Load() != 1 {
		t.Fatalf("overlap queued duplicate work: %d calls", f.calls.Load())
	}
	f.stop = func() {
		select {
		case <-released:
		default:
			stopErr <- errors.New("relay stopped before cron warmup returned")
		}
		if s.publicMonitorRunning.Load() {
			stopErr <- errors.New("relay stopped while a cron warmup was still running")
		}
	}
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel the local candidate query")
	}
	select {
	case err := <-stopErr:
		t.Fatal(err)
	default:
	}
	if f.stops.Load() != 1 || s.publicMonitorRunning.Load() {
		t.Fatalf("shutdown calls=%d running=%v", f.stops.Load(), s.publicMonitorRunning.Load())
	}
	s.runPublicMonitorWarmup()
	if f.calls.Load() != 1 {
		t.Fatal("warmup started after shutdown")
	}
}

// A one-shot schedule lets the test exercise cron's running-job bookkeeping.
// Unlike @every, it does not round a short delay up to a full second.
type singlePublicMonitorSchedule struct{ fired bool }

func (s *singlePublicMonitorSchedule) Next(now time.Time) time.Time {
	if !s.fired {
		s.fired = true
		return now.Add(10 * time.Millisecond)
	}
	return time.Time{}
}

func TestPublicMonitorWarmupFailureReleasesGuardAndDoesNotLogSecrets(t *testing.T) {
	var logs bytes.Buffer
	f := &publicMonitorWarmFixture{warm: func(context.Context) (int, error) {
		return 2, errors.New("https://private.fixture/api?key=secret-fixture-key")
	}}
	s := &Scheduler{publicMonitor: f, log: slog.New(slog.NewTextHandler(&logs, nil))}
	s.runPublicMonitorWarmup()
	s.runPublicMonitorWarmup()
	if f.calls.Load() != 2 || s.publicMonitorRunning.Load() {
		t.Fatal("failed query prevented the next warmup")
	}
	if !strings.Contains(logs.String(), "queued=2") || !strings.Contains(logs.String(), "public group monitor warmup failed") {
		t.Fatalf("missing safe warmup diagnostics: %s", logs.String())
	}
	if strings.Contains(logs.String(), "private.fixture") || strings.Contains(logs.String(), "secret-fixture-key") {
		t.Fatalf("warmup log exposed upstream detail: %s", logs.String())
	}
}
