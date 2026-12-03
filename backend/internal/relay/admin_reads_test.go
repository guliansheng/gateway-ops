package relay

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestAdminReadGetRetryDoesNotAmplifyQuotaAndSharesCooldown(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("x-api-key") == "limited-key" {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"ok":true}}`))
	}))
	defer server.Close()

	svc := &Service{client: server.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var result map[string]bool
	err := svc.getRetry(ctx, server.URL+"/api/v1/admin/accounts/1", "limited-key", &result)
	var limited *UpstreamRateLimitError
	if !errors.As(err, &limited) || limited.RetryAfterSeconds() < 119 || requests.Load() != 1 {
		t.Fatalf("429 handling: error=%v requests=%d; want typed rate-limit error after one request", err, requests.Load())
	}
	// Monitor reads use the same origin+credential cooldown, even at another path.
	var page monitorRemotePage[monitorRemoteUsage]
	monitorErr := svc.getMonitorPageData(context.Background(), server.URL+"/api/v1/admin/usage", "limited-key", &page)
	if !errors.As(monitorErr, &limited) || requests.Load() != 1 {
		t.Fatalf("monitor bypassed shared cooldown: error=%v requests=%d", monitorErr, requests.Load())
	}
	// A different credential is isolated and can still use the origin.
	if err := svc.get(context.Background(), server.URL+"/api/v1/admin/accounts/1", "other-key", &result); err != nil || !result["ok"] || requests.Load() != 2 {
		t.Fatalf("unrelated credential blocked: result=%v requests=%d error=%v", result, requests.Load(), err)
	}
}

func TestAdminReadGetRetryRetriesOnlyTransientServerErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantCalls  int32
		wantStatus int
	}{
		{name: "authentication", status: http.StatusUnauthorized, body: `{}`, wantCalls: 1, wantStatus: http.StatusUnauthorized},
		{name: "bad gateway retries once", status: http.StatusBadGateway, body: `{}`, wantCalls: 2, wantStatus: http.StatusBadGateway},
		{name: "malformed json", status: http.StatusOK, body: `not-json`, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			svc := &Service{client: server.Client()}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var out map[string]any
			err := svc.getRetry(ctx, server.URL, "fixture-key", &out)
			if err == nil || calls.Load() != tc.wantCalls {
				t.Fatalf("error=%v calls=%d, want error and %d calls", err, calls.Load(), tc.wantCalls)
			}
			if tc.wantStatus != 0 {
				var status remoteHTTPStatusError
				if !errors.As(err, &status) || int(status) != tc.wantStatus {
					t.Fatalf("status error=%v, want HTTP %d", err, tc.wantStatus)
				}
			}
		})
	}
}

func TestAdminReadSlotsBoundConcurrencyAndQueuedCancellation(t *testing.T) {
	var active, peak, requests atomic.Int32
	entered := make(chan struct{}, monitorPageConcurrency+1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		current := active.Add(1)
		for previous := peak.Load(); current > previous && !peak.CompareAndSwap(previous, current); previous = peak.Load() {
		}
		entered <- struct{}{}
		select {
		case <-release:
			active.Add(-1)
			_, _ = w.Write([]byte(`{"code":0,"data":{"ok":true}}`))
		case <-r.Context().Done():
			active.Add(-1)
		}
	}))
	defer server.Close()
	svc := &Service{client: server.Client()}
	var workers atomic.Int32
	for i := 0; i < monitorPageConcurrency; i++ {
		workers.Add(1)
		go func(index int) {
			defer workers.Add(-1)
			var out map[string]bool
			if err := svc.get(context.Background(), fmt.Sprintf("%s/request/%d", server.URL, index), "same-key", &out); err != nil {
				t.Errorf("request %d failed: %v", index, err)
			}
		}(i)
	}
	for i := 0; i < monitorPageConcurrency; i++ {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			close(release)
			t.Fatal("did not fill shared admin-read slots")
		}
	}
	if got := len(svc.monitorPageSlots); got != monitorPageConcurrency {
		t.Fatalf("occupied slots=%d, want %d", got, monitorPageConcurrency)
	}
	queuedCtx, cancelQueued := context.WithCancel(context.Background())
	queuedDone := make(chan error, 1)
	go func() {
		var out map[string]bool
		queuedDone <- svc.get(queuedCtx, server.URL+"/queued", "same-key", &out)
	}()
	cancelQueued()
	select {
	case err := <-queuedDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("queued request error=%v, want cancellation", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queued canceled request did not return")
	}
	if got := requests.Load(); got != monitorPageConcurrency {
		t.Fatalf("canceled queued work reached upstream: requests=%d", got)
	}
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for workers.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if workers.Load() != 0 || peak.Load() != monitorPageConcurrency {
		t.Fatalf("workers=%d peak=%d want zero workers and peak %d", workers.Load(), peak.Load(), monitorPageConcurrency)
	}
}

func TestFetchAccountUsesOnlyNativeIDRouteAndVerifiesIdentity(t *testing.T) {
	var accountReads, listingReads atomic.Int32
	var mismatched atomic.Bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/admin/accounts/47":
			accountReads.Add(1)
			if mismatched.Load() {
				_, _ = w.Write([]byte(`{"code":0,"data":{"id":48,"name":"mismatch"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":47,"name":"fixture"}}`))
		case "/api/v1/admin/accounts":
			listingReads.Add(1)
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	server := httptest.NewServer(handler)
	defer server.Close()
	svc := &Service{client: server.Client()}
	account, err := svc.fetchAccount(context.Background(), server.URL, "fixture-key", 47)
	if err != nil || account.ID != 47 || accountReads.Load() != 1 || listingReads.Load() != 0 {
		t.Fatalf("account=%+v account_reads=%d listing_reads=%d err=%v", account, accountReads.Load(), listingReads.Load(), err)
	}
	// Mutate the fixture flag only after the synchronous first request returns.
	mismatched.Store(true)
	if _, err := svc.fetchAccount(context.Background(), server.URL, "fixture-key", 47); err == nil || !strings.Contains(err.Error(), "请求不匹配") {
		t.Fatalf("mismatched account accepted: %v", err)
	}
}

// This small concurrent-safe SQL fixture gives AccountModels real station
// lookups without a database server or shared mutable result slices.
type adminReadStationConnector struct {
	baseURL string
	cipher  string
	queries chan struct{}
}
type adminReadStationDriver struct{}

func (adminReadStationDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("use connector")
}

func newAdminReadModelFixture(t *testing.T, baseURL, adminKey string) (*Service, chan struct{}) {
	t.Helper()
	cipher, err := crypto.NewCipher("admin-read-test-cipher")
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := cipher.Encrypt(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	queries := make(chan struct{}, 32)
	fixture := &adminReadStationConnector{baseURL: baseURL, cipher: ciphertext, queries: queries}
	sqlDB := sql.OpenDB(adminReadStationDBConnector{fixture: fixture})
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	return NewService(storage.NewRelayStations(db), cipher), queries
}

type adminReadStationDBConnector struct{ fixture *adminReadStationConnector }
type adminReadStationDBConn struct{ fixture *adminReadStationConnector }
type adminReadStationDBRows struct {
	fixture *adminReadStationConnector
	sent    bool
}

func (c adminReadStationDBConnector) Connect(context.Context) (driver.Conn, error) {
	return &adminReadStationDBConn{fixture: c.fixture}, nil
}
func (c adminReadStationDBConnector) Driver() driver.Driver { return adminReadStationDriver{} }
func (c *adminReadStationDBConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (adminReadStationDBConn) Close() error { return nil }
func (adminReadStationDBConn) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected transaction")
}
func (c *adminReadStationDBConn) QueryContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case c.fixture.queries <- struct{}{}:
	default:
	}
	return &adminReadStationDBRows{fixture: c.fixture}, nil
}
func (*adminReadStationDBRows) Columns() []string {
	return []string{"id", "name", "base_url", "api_key_cipher"}
}
func (*adminReadStationDBRows) Close() error { return nil }
func (r *adminReadStationDBRows) Next(dest []driver.Value) error {
	if r.sent {
		return io.EOF
	}
	r.sent = true
	copy(dest, []driver.Value{int64(1), "admin-read fixture", r.fixture.baseURL, r.fixture.cipher})
	return nil
}

// AccountModels checks the caller Done channel only after registering its
// singleflight waiter. Observing that check makes request coalescing tests
// independent of scheduling delays between a SQL result and DoChan.
type adminReadSelectingContext struct {
	context.Context
	selecting chan struct{}
}

func (c adminReadSelectingContext) Done() <-chan struct{} {
	select {
	case c.selecting <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

func TestAccountModelsSingleflightCallerCancellationAndServiceStop(t *testing.T) {
	var requests atomic.Int32
	entered := make(chan struct{}, 2)
	requestFinished := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/admin/accounts/12/models" || r.Header.Get("x-api-key") != "model-admin-key" {
			t.Errorf("unexpected model request %s %s", r.Method, r.URL.String())
		}
		requests.Add(1)
		entered <- struct{}{}
		select {
		case <-release:
			_, _ = w.Write([]byte(`{"code":0,"data":[{"id":"model-a"},{"id":"model-b"}]}`))
			requestFinished <- struct{}{}
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	svc, queries := newAdminReadModelFixture(t, server.URL, "model-admin-key")
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() {
		_, err := svc.AccountModels(firstCtx, 1, 12)
		firstDone <- err
	}()
	select {
	case <-queries:
	case <-time.After(3 * time.Second):
		t.Fatal("first station lookup did not run")
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first model request did not start")
	}
	// A second live caller joins the same service-owned flight. Wait until its
	// station read completed before releasing the upstream response.
	sharedDone := make(chan []string, 1)
	sharedErr := make(chan error, 1)
	selecting := make(chan struct{}, 1)
	sharedCtx, cancelShared := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShared()
	go func() {
		models, err := svc.AccountModels(adminReadSelectingContext{Context: sharedCtx, selecting: selecting}, 1, 12)
		sharedDone <- models
		sharedErr <- err
	}()
	select {
	case <-selecting:
	case <-time.After(3 * time.Second):
		t.Fatal("second caller did not join the shared flight")
	}
	cancelFirst()
	select {
	case err := <-firstDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("original caller error=%v, want its own cancellation", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled original caller did not return")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("parallel callers amplified requests: %d", got)
	}
	close(release)
	select {
	case <-requestFinished:
	case <-time.After(3 * time.Second):
		t.Fatal("service-owned upstream work did not finish")
	}
	select {
	case models := <-sharedDone:
		if err := <-sharedErr; err != nil || fmt.Sprint(models) != "[model-a model-b]" {
			t.Fatalf("shared model result=%v err=%v", models, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("service-owned request did not finish")
	}
	if requests.Load() != 1 {
		t.Fatalf("coalesced request count=%d, want one", requests.Load())
	}

	// Stop cancels monitor-owned metadata work and waits for the request to exit.
	stopEntered := make(chan struct{}, 1)
	stopRelease := make(chan struct{})
	stopServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		stopEntered <- struct{}{}
		select {
		case <-stopRelease:
			_, _ = w.Write([]byte(`{"code":0,"data":["model-c"]}`))
		case <-r.Context().Done():
		}
	}))
	defer stopServer.Close()
	stopSvc, stopQueries := newAdminReadModelFixture(t, stopServer.URL, "model-admin-key")
	stopDone := make(chan error, 1)
	go func() {
		_, err := stopSvc.AccountModels(context.Background(), 1, 12)
		stopDone <- err
	}()
	select {
	case <-stopQueries:
	case <-time.After(3 * time.Second):
		t.Fatal("stop fixture station lookup did not run")
	}
	select {
	case <-stopEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("stop fixture request did not start")
	}
	stopped := make(chan struct{})
	go func() { stopSvc.StopMonitorBackgroundWork(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("service stop did not cancel and join its request")
	}
	select {
	case err := <-stopDone:
		if err == nil {
			t.Fatal("stopped metadata read unexpectedly succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stopped metadata caller did not return")
	}
}

func TestAccountTrafficReadThrottleIncludesFailuresAndCredentialScope(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	svc := &Service{client: server.Client()}
	account := []remoteAccount{{ID: 12, Type: "apikey", Status: "active", Schedulable: true}}
	if got := svc.fetchAccountTrafficMetrics(context.Background(), server.URL, "first-key", account); len(got) != 0 || requests.Load() != 1 {
		t.Fatalf("first failed optional read rows=%d requests=%d", len(got), requests.Load())
	}
	if got := svc.fetchAccountTrafficMetrics(context.Background(), server.URL, "first-key", account); len(got) != 0 || requests.Load() != 1 {
		t.Fatalf("failed read was not throttled rows=%d requests=%d", len(got), requests.Load())
	}
	if got := svc.fetchAccountTrafficMetrics(context.Background(), server.URL, "second-key", account); len(got) != 0 || requests.Load() != 2 {
		t.Fatalf("credential cooldown was not isolated rows=%d requests=%d", len(got), requests.Load())
	}
	key := monitorSourceKey(server.URL, "first-key")
	svc.accountTrafficMu.Lock()
	svc.accountTrafficNextRead[key] = time.Now().Add(-time.Second)
	svc.accountTrafficMu.Unlock()
	_ = svc.fetchAccountTrafficMetrics(context.Background(), server.URL, "first-key", account)
	if requests.Load() != 3 {
		t.Fatalf("expired telemetry throttle did not retry: requests=%d", requests.Load())
	}
}
