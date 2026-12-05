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
	"reflect"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/auth"
	"github.com/guliansheng/gateway-ops/internal/channelstats"
)

type statisticsAPIStats struct {
	enabled                        bool
	snapshotCalls, metrics, checks int
	warmups                        int
	rangeName                      string
	ctx                            context.Context
	view                           channelstats.Snapshot
	metricView                     []channelstats.Metric
	err                            error
	read                           func(context.Context, string) (channelstats.Snapshot, error)
}

func (s *statisticsAPIStats) SnapshotsEnabled() bool { return s.enabled }

func (s *statisticsAPIStats) Snapshot(ctx context.Context, rangeName string) (channelstats.Snapshot, error) {
	s.snapshotCalls++
	s.rangeName, s.ctx = rangeName, ctx
	if s.read != nil {
		return s.read(ctx, rangeName)
	}
	return s.view, s.err
}

func (s *statisticsAPIStats) Metrics(context.Context, string) ([]channelstats.Metric, error) {
	s.metrics++
	return s.metricView, nil
}

func (s *statisticsAPIStats) CheckProfitAlerts(context.Context, string) (channelstats.ProfitAlertCheck, error) {
	s.checks++
	return channelstats.ProfitAlertCheck{}, nil
}

func (s *statisticsAPIStats) WarmChannelStatistics(context.Context) (int, error) {
	s.warmups++
	return 0, nil
}

func (s *statisticsAPIStats) StopStatisticsBackgroundWork() {}

// Real authentication/router middleware surrounds a fully mocked statistics
// service. No channel, relay, rate, operations, or notification service is wired.
func newStatisticsAPI(t *testing.T, stats channelStatistics) (*gin.Engine, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc, err := auth.New("admin", "correct-horse-battery", "0123456789abcdef0123456789abcdef", time.Hour, auth.NewDefaultGuard())
	if err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	access := Register(engine, &Deps{Auth: svc, ChannelStats: stats, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	t.Cleanup(func() { _ = access.Close(context.Background()) })
	login := postLogin(engine, `{"username":"admin","password":"correct-horse-battery"}`)
	var out struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &out); err != nil || login.Code != http.StatusOK || out.Data.Token == "" {
		t.Fatalf("mock statistics login: %s, %v", login.Body.String(), err)
	}
	return engine, out.Data.Token
}

func statisticsAPIFixture() channelstats.Snapshot {
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(7 * 24 * time.Hour)
	updated := end.Add(2 * time.Second)
	unlinked := 1.5
	return channelstats.Snapshot{
		Range: "7d", AccountingVersion: 1, ConfigurationKey: "fixture-configuration-key",
		RangeStart: &start, RangeEnd: &end, UpdatedAt: &updated,
		Complete: true, Stale: false, Refreshing: false,
		Metrics: []channelstats.Metric{{ChannelID: 41, ConsumptionAmount: 12.5, GrossConsumptionAmount: 100, LinkedIncomeAmount: 87.5, CumulativeRechargeAmount: 23.5, UserChargeAmount: 18.5, MatchedAccountCount: 2, UserChargeComplete: true, CurrentBalance: 11}},
		Summary: channelstats.StatisticsSummary{
			ConsumptionAmount: 12.5, GrossConsumptionAmount: 100, LinkedIncomeAmount: 87.5, CumulativeRechargeAmount: 23.5, UserChargeAmount: 20,
			ExcludedUserChargeAmount: 2, MatchedAccountCount: 2, UserChargeComplete: true,
			UserChargeBreakdown: channelstats.UserChargeBreakdown{ChannelAmount: 18.5, ChannelComplete: true, UnlinkedAmount: &unlinked},
		},
	}
}

func TestChannelStatisticsGETRequiresAuthenticationBeforeReading(t *testing.T) {
	stats := &statisticsAPIStats{enabled: true, view: statisticsAPIFixture()}
	engine, token := newStatisticsAPI(t, stats)
	for _, path := range []string{"/api/channels/statistics", "/api/channels/statistics?range=7d&token=" + token} {
		for _, badToken := range []string{"", "invalid"} {
			rec := profitAPIRequest(engine, http.MethodGet, path, "", badToken)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated statistics status=%d: %s", rec.Code, rec.Body.String())
			}
		}
	}
	if stats.snapshotCalls != 0 || stats.metrics != 0 || stats.checks != 0 || stats.warmups != 0 {
		t.Fatal("unauthenticated GET reached a business service")
	}
}

func TestChannelStatisticsGETReturnsSnapshotMetadataWithoutBusinessMutations(t *testing.T) {
	stats := &statisticsAPIStats{enabled: true}
	engine, token := newStatisticsAPI(t, stats)
	for _, state := range []string{"fresh", "stale", "collecting", "failed"} {
		t.Run(state, func(t *testing.T) {
			view := statisticsAPIFixture()
			switch state {
			case "stale":
				view.Stale, view.Refreshing = true, true
			case "collecting":
				view = channelstats.Snapshot{Range: "7d", ConfigurationKey: "cold-fixture-scope", Complete: false, Stale: true, Refreshing: true, CollectionIssue: "collecting", Metrics: []channelstats.Metric{}}
			case "failed":
				view.Stale, view.Refreshing, view.CollectionIssue = true, false, "upstream_error"
			}
			stats.view = view
			previousCalls := stats.snapshotCalls
			rec := profitAPIRequest(engine, http.MethodGet, "/api/channels/statistics?range=7d", "", token)
			if rec.Code != http.StatusOK || stats.snapshotCalls != previousCalls+1 || stats.rangeName != "7d" {
				t.Fatalf("snapshot GET status=%d calls=%d range=%s: %s", rec.Code, stats.snapshotCalls, stats.rangeName, rec.Body.String())
			}
			var envelope map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || len(envelope) != 1 {
				t.Fatalf("unexpected snapshot envelope: %s, %v", rec.Body.String(), err)
			}
			want, err := json.Marshal(view)
			if err != nil || !bytes.Equal(envelope["data"], want) {
				t.Fatalf("GET rewrote captured amounts, interval, timestamps, or metadata: got=%s want=%s, %v", envelope["data"], want, err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(envelope["data"], &fields); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"range", "configuration_key", "complete", "stale", "refreshing", "metrics", "summary"} {
				if _, ok := fields[name]; !ok {
					t.Fatalf("snapshot omitted required metadata %q", name)
				}
			}
			if state == "fresh" && string(fields["refreshing"]) != "false" {
				t.Fatal("inactive refresh must be an explicit false")
			}
			if state == "collecting" {
				if _, present := fields["updated_at"]; present || string(fields["metrics"]) != "[]" {
					t.Fatal("cold snapshot invented a completion timestamp or lost its empty array")
				}
			}
			if stats.metrics != 0 || stats.checks != 0 || stats.warmups != 0 {
				t.Fatal("statistics GET called legacy metrics, profit checking, or the warmup scan")
			}
		})
	}
}

func TestChannelStatisticsGETPassesRangeAndRequestContext(t *testing.T) {
	type contextKey struct{}
	stats := &statisticsAPIStats{enabled: true, view: statisticsAPIFixture()}
	engine, token := newStatisticsAPI(t, stats)
	for _, tc := range []struct{ query, want string }{{"", "today"}, {"?range=yesterday", "yesterday"}, {"?range=24h", "24h"}, {"?range=7d", "7d"}, {"?range=30d", "30d"}, {"?range=all", "all"}} {
		rec := profitAPIRequest(engine, http.MethodGet, "/api/channels/statistics"+tc.query, "", token)
		if rec.Code != http.StatusOK || stats.rangeName != tc.want {
			t.Fatalf("query=%q status=%d range=%q", tc.query, rec.Code, stats.rangeName)
		}
	}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), contextKey{}, "statistics-request-fixture"), time.Minute)
	defer cancel()
	stats.read = func(received context.Context, _ string) (channelstats.Snapshot, error) {
		deadline, bounded := received.Deadline()
		wantDeadline, _ := ctx.Deadline()
		if received.Value(contextKey{}) != "statistics-request-fixture" || received.Done() != ctx.Done() || !bounded || !deadline.Equal(wantDeadline) {
			t.Fatal("statistics route lost the request context or deadline")
		}
		return stats.view, nil
	}
	req := httptest.NewRequest(http.MethodGet, "/api/channels/statistics?range=today", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("context-carrying statistics GET: %d %s", rec.Code, rec.Body.String())
	}
	cancel()
	if !errors.Is(stats.ctx.Err(), context.Canceled) || stats.metrics != 0 || stats.checks != 0 || stats.warmups != 0 {
		t.Fatal("request cancellation or GET read-only boundary was lost")
	}
}

func TestChannelStatisticsGETUnavailableAndReadErrorsDoNotFallback(t *testing.T) {
	t.Run("no snapshot reader", func(t *testing.T) {
		legacy := &profitAPIStats{}
		engine, token := newStatisticsAPI(t, legacy)
		rec := profitAPIRequest(engine, http.MethodGet, "/api/channels/statistics", "", token)
		if rec.Code != http.StatusServiceUnavailable || legacy.reads != 0 || legacy.checks != 0 {
			t.Fatalf("missing reader status=%d reads=%d checks=%d: %s", rec.Code, legacy.reads, legacy.checks, rec.Body.String())
		}
	})
	t.Run("disabled reader", func(t *testing.T) {
		stats := &statisticsAPIStats{}
		engine, token := newStatisticsAPI(t, stats)
		rec := profitAPIRequest(engine, http.MethodGet, "/api/channels/statistics", "", token)
		if rec.Code != http.StatusServiceUnavailable || stats.snapshotCalls != 0 || stats.metrics != 0 || stats.checks != 0 || stats.warmups != 0 {
			t.Fatalf("disabled reader status=%d: %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("snapshot failure", func(t *testing.T) {
		stats := &statisticsAPIStats{enabled: true, err: errors.New("isolated snapshot read failure")}
		engine, token := newStatisticsAPI(t, stats)
		rec := profitAPIRequest(engine, http.MethodGet, "/api/channels/statistics", "", token)
		if rec.Code != http.StatusInternalServerError || stats.snapshotCalls != 1 || stats.metrics != 0 || stats.checks != 0 || stats.warmups != 0 {
			t.Fatalf("snapshot failure fell back to business collection: %d %s", rec.Code, rec.Body.String())
		}
	})
}

func TestChannelStatisticsLegacyMetricsKeepsArrayContract(t *testing.T) {
	stats := &statisticsAPIStats{enabled: true, view: statisticsAPIFixture(), metricView: statisticsAPIFixture().Metrics}
	engine, token := newStatisticsAPI(t, stats)
	rec := profitAPIRequest(engine, http.MethodGet, "/api/channels/metrics?range=7d", "", token)
	var out struct {
		Data []channelstats.Metric `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || !reflect.DeepEqual(out.Data, stats.metricView) {
		t.Fatalf("legacy metrics no longer returns its array: %d %s, %v", rec.Code, rec.Body.String(), err)
	}
	if stats.metrics != 1 || stats.snapshotCalls != 0 || stats.checks != 0 || stats.warmups != 0 {
		t.Fatal("legacy metrics handler dispatched additional work")
	}
}

func TestChannelStatisticsDashboardUsesOneSnapshotWithoutLegacySources(t *testing.T) {
	for _, readErr := range []error{nil, errors.New("isolated dashboard snapshot read failure")} {
		stats := &statisticsAPIStats{enabled: true, view: statisticsAPIFixture(), err: readErr}
		ctx, cancel := context.WithCancel(context.Background())
		// Nil legacy repositories deliberately make any fallback a test failure.
		d := &Deps{ChannelStats: stats}
		summary, snapshot, err := dashboardStatistics(ctx, d, nil, nil, "7d", time.Time{})
		cancel()
		if !errors.Is(err, readErr) || snapshot == nil || !reflect.DeepEqual(*snapshot, stats.view) || !reflect.DeepEqual(summary, stats.view.Summary) {
			t.Fatalf("dashboard rewrote or combined captured financial results: summary=%+v snapshot=%+v err=%v", summary, snapshot, err)
		}
		if stats.snapshotCalls != 1 || stats.rangeName != "7d" || stats.ctx != ctx || stats.metrics != 0 || stats.checks != 0 || stats.warmups != 0 {
			t.Fatal("dashboard did not use exactly one read-only snapshot")
		}
	}
}
