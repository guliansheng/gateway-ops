package scheduler

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// This fixture returns no configured stations. It exercises the actual service
// entry points without any database socket, upstream HTTP, or billing probe.
type schedulerRelayFixture struct {
	calls atomic.Int32
	query func(context.Context) error
}

type schedulerRelayConnector struct{ fixture *schedulerRelayFixture }
type schedulerRelayDriver struct{ connector schedulerRelayConnector }
type schedulerRelayConn struct{ fixture *schedulerRelayFixture }
type schedulerRelayRows struct{}

func (c schedulerRelayConnector) Connect(context.Context) (driver.Conn, error) {
	return &schedulerRelayConn{fixture: c.fixture}, nil
}
func (c schedulerRelayConnector) Driver() driver.Driver { return schedulerRelayDriver{connector: c} }
func (d schedulerRelayDriver) Open(string) (driver.Conn, error) {
	return d.connector.Connect(context.Background())
}
func (*schedulerRelayConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("offline scheduler fixture does not prepare SQL")
}
func (*schedulerRelayConn) Begin() (driver.Tx, error) {
	return nil, errors.New("offline scheduler fixture does not mutate SQL")
}
func (*schedulerRelayConn) Close() error { return nil }
func (c *schedulerRelayConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(query, `FROM "relay_stations"`) {
		return nil, errors.New("offline scheduler fixture only reads relay stations")
	}
	c.fixture.calls.Add(1)
	if c.fixture.query != nil {
		if err := c.fixture.query(ctx); err != nil {
			return nil, err
		}
	}
	return schedulerRelayRows{}, nil
}
func (schedulerRelayRows) Columns() []string         { return []string{"id"} }
func (schedulerRelayRows) Close() error              { return nil }
func (schedulerRelayRows) Next([]driver.Value) error { return io.EOF }

func newSchedulerRelayFixture(t *testing.T, f *schedulerRelayFixture) *Scheduler {
	t.Helper()
	sqlDB := sql.OpenDB(schedulerRelayConnector{fixture: f})
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &Scheduler{
		relay: relay.NewService(storage.NewRelayStations(db), nil),
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestRelaySnapshotSyncIndependentOfSharedPolicyLock(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	f := &schedulerRelayFixture{query: func(context.Context) error {
		close(started)
		<-release
		return nil
	}}
	s := newSchedulerRelayFixture(t, f)
	s.relaySyncMu.Lock()
	locked := true
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runRelaySnapshotSync()
	}()
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		if locked {
			s.relaySyncMu.Unlock()
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("snapshot job did not exit after fixture release")
		}
	})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("inventory snapshot waited for the shared billing/policy lock")
	}
	if !s.relaySnapshotRunning.Load() {
		t.Fatal("running snapshot did not reserve its overlap guard")
	}
	// A second tick must return without joining either the fixture query or the
	// shared policy lock, while the first job retains its own running marker.
	s.runRelaySnapshotSync()
	if f.calls.Load() != 1 || !s.relaySnapshotRunning.Load() {
		t.Fatal("overlapping inventory tick ran or cleared the original guard")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("inventory snapshot did not finish")
	}
	if s.relaySnapshotRunning.Load() {
		t.Fatal("finished inventory snapshot retained its running guard")
	}
	s.relaySyncMu.Unlock()
	locked = false
}

func TestRelayPolicyJobsSkipBusySharedLockWithoutQueue(t *testing.T) {
	for _, name := range []string{"rate", "risk", "reopen"} {
		t.Run(name, func(t *testing.T) {
			f := &schedulerRelayFixture{}
			s := newSchedulerRelayFixture(t, f)
			var run func()
			var running *atomic.Bool
			switch name {
			case "rate":
				run, running = s.runRelayRateSync, &s.relayRateRunning
			case "risk":
				run, running = s.runUserRiskEvaluation, &s.userRiskRunning
			default:
				run, running = s.runDynamicMonitorAutoOpen, &s.dynamicMonitorRunning
			}
			s.relaySyncMu.Lock()
			locked := true
			done := make(chan struct{})
			go func() {
				defer close(done)
				run()
			}()
			t.Cleanup(func() {
				if locked {
					s.relaySyncMu.Unlock()
				}
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Error("policy job did not exit after shared lock release")
				}
			})
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("periodic job queued behind the busy shared lock")
			}
			if f.calls.Load() != 0 || running.Load() {
				t.Fatal("skipped policy job queried stations or retained its running guard")
			}
			s.relaySyncMu.Unlock()
			locked = false
			// The skipped tick must not prevent the next scheduled attempt.
			run()
			if f.calls.Load() != 1 || running.Load() {
				t.Fatal("next policy tick failed to run once and release its guard")
			}
		})
	}
}

func TestRelayUserRiskEvaluationPreservesActiveRunningGuard(t *testing.T) {
	f := &schedulerRelayFixture{}
	s := newSchedulerRelayFixture(t, f)
	s.userRiskRunning.Store(true)
	s.runUserRiskEvaluation()
	if f.calls.Load() != 0 || !s.userRiskRunning.Load() {
		t.Fatal("overlapping user-risk tick ran or cleared the active guard")
	}
	s.userRiskRunning.Store(false)
	s.runUserRiskEvaluation()
	if f.calls.Load() != 1 || s.userRiskRunning.Load() {
		t.Fatal("user-risk tick did not run after the previous worker finished")
	}
}
