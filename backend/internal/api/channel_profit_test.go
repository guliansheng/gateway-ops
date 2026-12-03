package api

import (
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
	"github.com/guliansheng/gateway-ops/internal/channelstats"
)

type profitAPIStats struct {
	checks, reads int
	rangeName     string
	err           error
}

func (s *profitAPIStats) Metrics(_ context.Context, rangeName string) ([]channelstats.Metric, error) {
	s.reads++
	s.rangeName = rangeName
	return []channelstats.Metric{}, s.err
}
func (s *profitAPIStats) CheckProfitAlerts(_ context.Context, rangeName string) (channelstats.ProfitAlertCheck, error) {
	s.checks++
	s.rangeName = rangeName
	return channelstats.ProfitAlertCheck{Range: rangeName, CheckedCount: 3, NegativeCount: 1, SkippedCount: 2, DispatchErrorCount: 1}, s.err
}
func newProfitAPI(t *testing.T) (*gin.Engine, *profitAPIStats, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc, err := auth.New("admin", "correct-horse-battery", "0123456789abcdef0123456789abcdef", time.Hour, auth.NewDefaultGuard())
	if err != nil {
		t.Fatal(err)
	}
	stats := &profitAPIStats{}
	engine := gin.New()
	access := Register(engine, &Deps{Auth: svc, ChannelStats: stats, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	t.Cleanup(func() { _ = access.Close(context.Background()) })
	login := postLogin(engine, `{"username":"admin","password":"correct-horse-battery"}`)
	var out struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &out); err != nil || out.Data.Token == "" {
		t.Fatalf("login: %s %v", login.Body.String(), err)
	}
	return engine, stats, out.Data.Token
}
func profitAPIRequest(engine *gin.Engine, method, path, body, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	return rec
}
func TestChannelProfitCheckPOSTStrictParametersAndExactResponse(t *testing.T) {
	engine, stats, token := newProfitAPI(t)
	for _, body := range []string{"", `{}`, `null`, `[]`, `{"range":""}`, `{"range":"yesterday "}`, `{"range":" today"}`, `{"range":1}`, `{"range":"today","profit":-999}`, `{"range":"today"}{}`, `{"range":"today"} trailing`} {
		rec := profitAPIRequest(engine, http.MethodPost, "/api/channels/profit-alerts/check", body, token)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body=%q status=%d: %s", body, rec.Code, rec.Body.String())
		}
	}
	if stats.checks != 0 {
		t.Fatalf("invalid bodies called checker %d times", stats.checks)
	}
	for _, rangeName := range []string{"today", "yesterday", "24h", "7d", "30d", "all"} {
		rec := profitAPIRequest(engine, http.MethodPost, "/api/channels/profit-alerts/check", `{"range":"`+rangeName+`"}`, token)
		want := `{"data":{"range":"` + rangeName + `","checked_count":3,"negative_count":1,"skipped_count":2,"dispatch_error_count":1}}`
		if rec.Code != http.StatusOK || rec.Body.String() != want || stats.rangeName != rangeName {
			t.Fatalf("status=%d body=%s range=%s", rec.Code, rec.Body.String(), stats.rangeName)
		}
	}
	stats.err = errors.New("fixture metrics unavailable")
	if rec := profitAPIRequest(engine, http.MethodPost, "/api/channels/profit-alerts/check", `{"range":"today"}`, token); rec.Code != 500 {
		t.Fatalf("source failure status=%d body=%s", rec.Code, rec.Body.String())
	}
}
func TestChannelProfitCheckRequiresAuthenticationAndGETDoesNotDispatch(t *testing.T) {
	engine, stats, token := newProfitAPI(t)
	for _, path := range []string{"/api/channels/profit-alerts/check", "/api/channels/profit-alerts/check?token=" + token} {
		for _, badToken := range []string{"", "invalid"} {
			rec := profitAPIRequest(engine, http.MethodPost, path, `{"range":"today"}`, badToken)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated status=%d: %s", rec.Code, rec.Body.String())
			}
		}
	}
	if stats.checks != 0 {
		t.Fatal("unauthenticated request reached checker")
	}
	rec := profitAPIRequest(engine, http.MethodGet, "/api/channels/metrics?range=7d", "", token)
	if rec.Code != 200 || stats.reads != 1 || stats.checks != 0 || stats.rangeName != "7d" {
		t.Fatalf("GET dispatched: status=%d stats=%+v", rec.Code, stats)
	}
	rec = profitAPIRequest(engine, http.MethodGet, "/api/channels/profit-alerts/check", "", token)
	if rec.Code != http.StatusNotFound || stats.checks != 0 {
		t.Fatalf("mutation GET exists: status=%d stats=%+v", rec.Code, stats)
	}
}
