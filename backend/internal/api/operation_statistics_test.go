package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/auth"
	"github.com/guliansheng/gateway-ops/internal/operationstats"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

type operationStatisticsAPIStub struct {
	calls, invalidations int
	rangeName            string
	ctx                  context.Context
	view                 operationstats.Snapshot
	err                  error
	read                 func(context.Context, string) (operationstats.Snapshot, error)
}

func (s *operationStatisticsAPIStub) Snapshot(ctx context.Context, rangeName string) (operationstats.Snapshot, error) {
	s.calls++
	s.ctx, s.rangeName = ctx, rangeName
	if s.read != nil {
		return s.read(ctx, rangeName)
	}
	return s.view, s.err
}

func (s *operationStatisticsAPIStub) Invalidate() { s.invalidations++ }

// Only authentication and the snapshot service are configured. A fallback to
// the legacy DB, relay, ledger or financial sources would dereference nil.
func newOperationStatisticsAPI(t *testing.T, stats operationStatistics) (*gin.Engine, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	authService, err := auth.New("admin", "operation-fixture-password", "0123456789abcdef0123456789abcdef", time.Hour, auth.NewDefaultGuard())
	if err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	access := Register(engine, &Deps{Auth: authService, OperationStats: stats, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	t.Cleanup(func() { _ = access.Close(context.Background()) })
	login := postLogin(engine, `{"username":"admin","password":"operation-fixture-password"}`)
	var result struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &result); err != nil || login.Code != http.StatusOK || result.Data.Token == "" {
		t.Fatalf("fixture login failed: status=%d body=%s error=%v", login.Code, login.Body.String(), err)
	}
	return engine, result.Data.Token
}

func operationStatisticsGET(engine *gin.Engine, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	return rec
}

func operationStatisticsAPIFixture() operationstats.Snapshot {
	zone := time.FixedZone("fixture-offset", 5*60*60+45*60)
	start := time.Date(2026, 11, 29, 0, 0, 0, 0, zone)
	end := start.AddDate(0, 0, 7)
	source := end.Add(3*time.Second + 123*time.Millisecond)
	updated := source.Add(2*time.Second + 456*time.Millisecond)
	return operationstats.Snapshot{
		Range: "7d", ConfigurationKey: strings.Repeat("a", 64), DisplayConfigurationKey: strings.Repeat("b", 64),
		RangeStart: &start, RangeEnd: &end, UpdatedAt: &updated, SourceUpdatedAt: &source, IntervalKind: "calendar",
		Complete: true, DisplayComplete: true,
		Ledger:    storage.LedgerSummary{IncomeAmount: 112.75, ExpenseAmount: 90.5, NetAmount: 22.25, AccountPurchaseAmount: 40.25, UpstreamRechargeAmount: 50.25, EntryCount: 8, RelayRevenueAmount: 100.5},
		Breakdown: []storage.LedgerCategorySummary{{Direction: "income", Category: "user_revenue", Amount: 12.25, Count: 2}, {Direction: "expense", Category: "upstream_recharge", Amount: 50.25, Count: 3}},
		LocalPool: storage.LocalAccountSummary{TotalCount: 8, ReadyCount: 2, DeployedCount: 3, DisabledCount: 1, UnlinkedCount: 2, PurchaseCost: 40.25, ActivePurchaseCost: 30.25, ExpectedQuota: 234.5},
	}
}

func TestOperationStatisticsGETAuthenticatesBeforeReading(t *testing.T) {
	stats := &operationStatisticsAPIStub{view: operationStatisticsAPIFixture()}
	engine, token := newOperationStatisticsAPI(t, stats)
	for _, path := range []string{"/api/operations/summary", "/api/operations/summary?range=7d&token=" + token} {
		for _, credential := range []string{"", "invalid"} {
			rec := operationStatisticsGET(engine, path, credential)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("anonymous GET status=%d body=%s", rec.Code, rec.Body.String())
			}
		}
	}
	if stats.calls != 0 || stats.invalidations != 0 {
		t.Fatalf("authentication rejection reached snapshot service: calls=%d invalidations=%d", stats.calls, stats.invalidations)
	}
}

func TestOperationStatisticsGETStrictRanges(t *testing.T) {
	stats := &operationStatisticsAPIStub{view: operationStatisticsAPIFixture()}
	engine, token := newOperationStatisticsAPI(t, stats)
	for _, tc := range []struct{ query, want string }{
		{"", "today"}, {"?range=today", "today"}, {"?range=yesterday", "yesterday"}, {"?range=24h", "24h"},
		{"?range=7d", "7d"}, {"?range=30d", "30d"}, {"?range=all", "all"},
	} {
		t.Run("valid_"+tc.want+tc.query, func(t *testing.T) {
			before := stats.calls
			rec := operationStatisticsGET(engine, "/api/operations/summary"+tc.query, token)
			if rec.Code != http.StatusOK || stats.calls != before+1 || stats.rangeName != tc.want {
				t.Fatalf("query=%q status=%d calls=%d range=%q body=%s", tc.query, rec.Code, stats.calls, stats.rangeName, rec.Body.String())
			}
		})
	}
	for _, query := range []string{
		"?range=unknown", "?range=", "?range", "?range=TODAY", "?range=%20today", "?range=today+",
		"?range=today&range=today", "?range=today&range=7d", "?range=7d&extra=1", "?extra=1",
		"?range=%ZZ", "?range=7d;extra=1", "?range=today&range=%",
	} {
		t.Run("invalid_"+query, func(t *testing.T) {
			before := stats.calls
			rec := operationStatisticsGET(engine, "/api/operations/summary"+query, token)
			if rec.Code != http.StatusBadRequest || stats.calls != before {
				t.Fatalf("invalid query reached service: query=%q status=%d calls=%d body=%s", query, rec.Code, stats.calls, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "\"data\"") {
				t.Fatalf("invalid range returned snapshot data: %s", rec.Body.String())
			}
		})
	}
	if stats.invalidations != 0 {
		t.Fatal("GET range validation invalidated snapshots")
	}
}

func TestOperationStatisticsGETPreservesCaptureAndNoStore(t *testing.T) {
	stats := &operationStatisticsAPIStub{}
	engine, token := newOperationStatisticsAPI(t, stats)
	for _, state := range []string{"fresh", "historical_refreshing", "source_failed_history", "cold"} {
		t.Run(state, func(t *testing.T) {
			view := operationStatisticsAPIFixture()
			switch state {
			case "historical_refreshing":
				view.Complete, view.Stale, view.Refreshing = false, true, true
			case "source_failed_history":
				view.Complete, view.Stale = false, true
			case "cold":
				view = operationstats.Snapshot{Range: "7d", ConfigurationKey: strings.Repeat("c", 64), DisplayConfigurationKey: strings.Repeat("b", 64), Refreshing: true, Breakdown: []storage.LedgerCategorySummary{}}
			}
			stats.view = view
			before := stats.calls
			rec := operationStatisticsGET(engine, "/api/operations/summary?range=7d", token)
			if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || stats.calls != before+1 {
				t.Fatalf("snapshot status=%d cache=%q calls=%d body=%s", rec.Code, rec.Header().Get("Cache-Control"), stats.calls, rec.Body.String())
			}
			var envelope map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || len(envelope) != 1 {
				t.Fatalf("unexpected snapshot envelope: %s error=%v", rec.Body.String(), err)
			}
			want, err := json.Marshal(view)
			if err != nil || !bytes.Equal(envelope["data"], want) {
				t.Fatalf("GET rewrote snapshot amounts, original keys, actual bounds or either completion time: got=%s want=%s error=%v", envelope["data"], want, err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(envelope["data"], &fields); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"range", "configuration_key", "display_configuration_key", "complete", "display_complete", "stale", "refreshing", "ledger", "breakdown", "local_pool"} {
				if _, present := fields[name]; !present {
					t.Fatalf("snapshot omitted required metadata %q", name)
				}
			}
			if state == "cold" {
				for _, name := range []string{"updated_at", "source_updated_at", "range_start", "range_end"} {
					if _, present := fields[name]; present {
						t.Fatalf("cold snapshot invented %s: %s", name, envelope["data"])
					}
				}
				if string(fields["breakdown"]) != "[]" || string(fields["complete"]) != "false" || string(fields["display_complete"]) != "false" {
					t.Fatalf("cold snapshot lost empty array or completeness contract: %s", envelope["data"])
				}
			}
		})
	}
	if stats.invalidations != 0 {
		t.Fatal("read-only snapshot GET invalidated or triggered a business mutation")
	}
}

func TestOperationStatisticsGETPassesRequestContextAndCancellation(t *testing.T) {
	type requestKey struct{}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), requestKey{}, "operation-request-fixture"), time.Minute)
	defer cancel()
	stats := &operationStatisticsAPIStub{view: operationStatisticsAPIFixture()}
	stats.read = func(received context.Context, rangeName string) (operationstats.Snapshot, error) {
		deadline, bounded := received.Deadline()
		wantDeadline, _ := ctx.Deadline()
		if received.Value(requestKey{}) != "operation-request-fixture" || received.Done() != ctx.Done() || !bounded || !deadline.Equal(wantDeadline) || rangeName != "24h" {
			t.Fatal("handler replaced the request context, deadline, cancellation or selected range")
		}
		return stats.view, nil
	}
	engine, token := newOperationStatisticsAPI(t, stats)
	req := httptest.NewRequest(http.MethodGet, "/api/operations/summary?range=24h", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || stats.calls != 1 || stats.invalidations != 0 {
		t.Fatalf("context-carrying GET status=%d calls=%d invalidations=%d body=%s", rec.Code, stats.calls, stats.invalidations, rec.Body.String())
	}
	cancel()
	if !errors.Is(stats.ctx.Err(), context.Canceled) {
		t.Fatal("snapshot reader did not retain request cancellation")
	}
}

func TestOperationStatisticsGETUnavailableAndFailureStaySafeWithoutFallback(t *testing.T) {
	t.Run("missing snapshot service", func(t *testing.T) {
		engine, token := newOperationStatisticsAPI(t, nil)
		rec := operationStatisticsGET(engine, "/api/operations/summary", token)
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != `{"error":"成本统计快照暂不可用"}` {
			t.Fatalf("unavailable snapshot fell back or leaked internals: %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("source failure", func(t *testing.T) {
		stats := &operationStatisticsAPIStub{view: operationStatisticsAPIFixture(), err: errors.New("https://private.fixture/api?key=secret-fixture-key password=fixture-password")}
		engine, token := newOperationStatisticsAPI(t, stats)
		rec := operationStatisticsGET(engine, "/api/operations/summary?range=7d", token)
		if rec.Code != http.StatusInternalServerError || rec.Body.String() != `{"error":"成本统计快照读取失败"}` || stats.calls != 1 || stats.invalidations != 0 {
			t.Fatalf("failed snapshot fell back, exposed data/error details, or mutated state: %d %s calls=%d invalidations=%d", rec.Code, rec.Body.String(), stats.calls, stats.invalidations)
		}
	})
}

func TestOperationStatisticsInvalidationIsOptionalAndExplicit(t *testing.T) {
	invalidateOperationStatistics(&Deps{})
	stats := &operationStatisticsAPIStub{}
	invalidateOperationStatistics(&Deps{OperationStats: stats})
	if stats.calls != 0 || stats.invalidations != 1 {
		t.Fatalf("explicit invalidation performed a read or lost the mutation: reads=%d invalidations=%d", stats.calls, stats.invalidations)
	}
}
