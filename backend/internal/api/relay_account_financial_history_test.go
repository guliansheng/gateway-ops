package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/auth"
	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const accountUsageArchivesFixturePath = "/api/relay-stations/42/accounts/91/usage-archives"

// The existing scripted driver rejects every SQL query not explicitly listed.
// This exercises the real Service and storage read without a database, upstream
// requests, credentials, migrations or account-mirror reads.
func accountUsageArchivesAPIFixture(t *testing.T, steps ...degradationAPISQLStep) (*gin.Engine, *degradationAPISQL) {
	t.Helper()
	state := &degradationAPISQL{t: t, steps: steps}
	sqlDB := sql.OpenDB(degradationAPIConnector{state: state})
	t.Cleanup(func() {
		_ = sqlDB.Close()
		if len(state.steps) != 0 {
			t.Errorf("%d SQL steps not consumed", len(state.steps))
		}
		if state.commits != 0 || state.rollbacks != 0 {
			t.Error("archive GET opened a write transaction")
		}
	})
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := relay.NewService(storage.NewRelayStations(db), nil)
	svc.EnableAccountFinancialHistory()
	return accountUsageArchivesRouter(&Deps{Relay: svc}), state
}

func accountUsageArchivesRouter(deps *Deps) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerRelayStations(r.Group("/api"), deps)
	return r
}

func accountUsageArchiveStationStep(t *testing.T) degradationAPISQLStep {
	t.Helper()
	return degradationAPISQLStep{
		contains: `FROM "relay_stations"`, columns: []string{"id", "base_url", "api_key_cipher"},
		rows: [][]driver.Value{{int64(42), "https://archive.test", "fixture-private-station-cipher"}},
		check: func(query string, args []driver.NamedValue) {
			if len(args) == 0 || args[0].Value != int64(42) || !strings.Contains(query, `"relay_stations"."deleted_at" IS NULL`) {
				t.Fatalf("unscoped station lookup: %s args=%v", query, args)
			}
		},
	}
}

func accountUsageArchiveReadStep(t *testing.T, limit int, rows [][]driver.Value) degradationAPISQLStep {
	t.Helper()
	return degradationAPISQLStep{
		contains: `FROM "relay_account_usage_archives"`,
		columns: []string{
			"id", "relay_station_id", "source_key", "account_external_id", "binding_id", "query_key",
			"since", "until", "query_timezone", "query_start_date", "query_end_date", "captured_at",
			"user_charge", "base_cost", "account_cost", "costs_complete", "monitor_channel_id",
			"upstream_group", "cost_multiplier", "user_charge_excluded", "evidence",
		},
		rows: rows,
		check: func(query string, args []driver.NamedValue) {
			sum := sha256.Sum256([]byte("https://archive.test"))
			if len(args) != 4 || args[0].Value != int64(42) || args[1].Value != hex.EncodeToString(sum[:]) || args[2].Value != int64(91) || args[3].Value != int64(limit) {
				t.Fatalf("archive query lost station/source/account isolation: %s args=%v", query, args)
			}
			if !strings.Contains(query, "relay_stations.deleted_at IS NULL") || !strings.Contains(query, "ORDER BY captured_at DESC, id DESC") || !strings.Contains(query, "LIMIT $4") {
				t.Fatalf("archive query lost visibility/order/limit: %s", query)
			}
		},
	}
}

func TestRelayAccountUsageArchivesStrictParametersBeforeService(t *testing.T) {
	for _, value := range []string{"0", "-1", "+1", "x", "1.5", "1e2", " 1", "18446744073709551616"} {
		for _, field := range []string{"station", "account"} {
			t.Run(field+" "+value, func(t *testing.T) {
				station, account := "42", "91"
				if field == "station" {
					station = value
				} else {
					account = value
				}
				path := "/api/relay-stations/" + url.PathEscape(station) + "/accounts/" + url.PathEscape(account) + "/usage-archives"
				w := httptest.NewRecorder()
				accountUsageArchivesRouter(nil).ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
				if w.Code != http.StatusBadRequest || w.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("invalid ID status=%d body=%s", w.Code, w.Body.String())
				}
			})
		}
	}
	for _, query := range []string{
		"limit=", "limit", "limit=0", "limit=-1", "limit=201", "limit=1.5", "limit=1e2", "limit=%2B1", "limit=+1", "limit=1+", "limit=9223372036854775808",
		"limit=50&limit=50", "limit=1&limit=200", "limit=50&private-fixture-query=secret", "private-fixture-query=secret", "limit=1;private-fixture-query=secret", "limit=%ZZ",
	} {
		t.Run(query, func(t *testing.T) {
			w := httptest.NewRecorder()
			accountUsageArchivesRouter(&Deps{Relay: &relay.Service{}}).ServeHTTP(w, httptest.NewRequest(http.MethodGet, accountUsageArchivesFixturePath+"?"+query, nil))
			if w.Code != http.StatusBadRequest || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "private-fixture-query") || strings.Contains(w.Body.String(), "secret") {
				t.Fatalf("unsafe/accepted query status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}

func TestRelayAccountUsageArchivesUnavailableNotFoundAndSafeErrors(t *testing.T) {
	const marker = "private-fixture-db-query-source-key-credentials"
	for _, tc := range []struct {
		name    string
		router  func(*testing.T) *gin.Engine
		status  int
		message string
	}{
		{"nil deps", func(*testing.T) *gin.Engine { return accountUsageArchivesRouter(nil) }, http.StatusServiceUnavailable, "账号财务归档服务不可用"},
		{"nil service", func(*testing.T) *gin.Engine { return accountUsageArchivesRouter(&Deps{}) }, http.StatusServiceUnavailable, "账号财务归档服务不可用"},
		{"history not enabled", func(*testing.T) *gin.Engine { return accountUsageArchivesRouter(&Deps{Relay: &relay.Service{}}) }, http.StatusServiceUnavailable, "读取账号财务归档失败"},
		{"station not found", func(t *testing.T) *gin.Engine {
			r, _ := accountUsageArchivesAPIFixture(t, degradationAPISQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}})
			return r
		}, http.StatusNotFound, "中转站不存在"},
		{"station read failed", func(t *testing.T) *gin.Engine {
			r, _ := accountUsageArchivesAPIFixture(t, degradationAPISQLStep{contains: `FROM "relay_stations"`, err: errors.New(marker)})
			return r
		}, http.StatusServiceUnavailable, "读取账号财务归档失败"},
		{"archive read failed", func(t *testing.T) *gin.Engine {
			read := accountUsageArchiveReadStep(t, 50, nil)
			read.err = errors.New(marker)
			r, _ := accountUsageArchivesAPIFixture(t, accountUsageArchiveStationStep(t), read)
			return r
		}, http.StatusServiceUnavailable, "读取账号财务归档失败"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			tc.router(t).ServeHTTP(w, httptest.NewRequest(http.MethodGet, accountUsageArchivesFixturePath, nil))
			var body struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" || body.Error != tc.message || strings.Contains(w.Body.String(), marker) || strings.Contains(w.Body.String(), `"data"`) {
				t.Fatalf("unsafe error status=%d body=%s err=%v", w.Code, w.Body.String(), err)
			}
		})
	}
}

func TestRelayAccountUsageArchivesSafeDTOForDeletedAccount(t *testing.T) {
	since := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	until, captured := since.Add(24*time.Hour), since.Add(25*time.Hour)
	read := accountUsageArchiveReadStep(t, 50, [][]driver.Value{
		{int64(8), int64(42), "private-fixture-source-key", int64(91), int64(7), "private-fixture-query-key", since, until, "UTC", "2026-11-20", "2026-11-20", captured, float64(12.5), float64(20), float64(2.5), true, int64(13), "upstream_13", float64(0.125), true, "channel_group"},
		{int64(6), int64(42), "private-fixture-source-key", int64(91), nil, "private-fixture-query-key", since, until, "UTC", "2026-11-20", "2026-11-20", until, float64(0), float64(0), float64(0), false, nil, "", nil, false, "unbound"},
	})
	r, _ := accountUsageArchivesAPIFixture(t, accountUsageArchiveStationStep(t), read)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, accountUsageArchivesFixturePath, nil))
	var body struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || len(body.Data) != 2 {
		t.Fatalf("wrong archive response status=%d body=%s err=%v", w.Code, w.Body.String(), err)
	}
	fields := strings.Fields("id account_external_id channel_id upstream_group cost_multiplier user_charge_excluded since until query_timezone query_start_date query_end_date captured_at user_charge base_cost account_cost costs_complete binding_id evidence")
	for _, row := range body.Data {
		if len(row) != len(fields) {
			t.Fatalf("unexpected DTO fields: %s", w.Body.String())
		}
		for _, field := range fields {
			if _, ok := row[field]; !ok {
				t.Fatalf("missing %s: %s", field, w.Body.String())
			}
		}
	}
	for _, marker := range []string{"private-fixture", "fixture-private-station-cipher", "api_key", "source_key", "query_key", "relay_station_id", "raw_model", "result_json", "base_url"} {
		if strings.Contains(w.Body.String(), marker) {
			t.Fatalf("private field/fixture value leaked: %s", marker)
		}
	}
	first := body.Data[0]
	for field, want := range map[string]string{
		"id": "8", "account_external_id": "91", "channel_id": "13", "binding_id": "7", "user_charge": "12.5", "base_cost": "20", "account_cost": "2.5", "cost_multiplier": "0.125", "user_charge_excluded": "true", "costs_complete": "true",
		"since": `"` + since.Format(time.RFC3339) + `"`, "until": `"` + until.Format(time.RFC3339) + `"`, "captured_at": `"` + captured.Format(time.RFC3339) + `"`, "query_timezone": `"UTC"`, "query_start_date": `"2026-11-20"`, "query_end_date": `"2026-11-20"`, "upstream_group": `"upstream_13"`, "evidence": `"channel_group"`,
	} {
		if string(first[field]) != want {
			t.Errorf("%s=%s want %s", field, first[field], want)
		}
	}
	for _, field := range []string{"channel_id", "binding_id", "cost_multiplier"} {
		if string(body.Data[1][field]) != "null" {
			t.Errorf("unknown %s lost null", field)
		}
	}
	if string(body.Data[1]["costs_complete"]) != "false" || string(body.Data[1]["id"]) != "6" {
		t.Error("archive order/completeness changed")
	}
	// Only the station and archive reads above were allowed. There is no live
	// relay_accounts lookup: an already-removed account retains these captures.
}

func TestRelayAccountUsageArchivesEmptyAndLimitBoundaries(t *testing.T) {
	for _, tc := range []struct {
		query string
		limit int
	}{{"", 50}, {"?limit=1", 1}, {"?limit=50", 50}, {"?limit=200", 200}} {
		t.Run(fmt.Sprintf("limit %d query %s", tc.limit, tc.query), func(t *testing.T) {
			r, _ := accountUsageArchivesAPIFixture(t, accountUsageArchiveStationStep(t), accountUsageArchiveReadStep(t, tc.limit, nil))
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, accountUsageArchivesFixturePath+tc.query, nil))
			if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || strings.TrimSpace(w.Body.String()) != `{"data":[]}` {
				t.Fatalf("empty/bounded query status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
	dto := accountUsageArchiveViews([]storage.RelayAccountUsageArchive{{CostMultiplier: new(float64)}})
	encoded, err := json.Marshal(dto)
	if err != nil || !strings.Contains(string(encoded), `"cost_multiplier":0`) {
		t.Fatalf("known zero multiplier became unknown: %s err=%v", encoded, err)
	}
}

func TestRelayAccountUsageArchivesRequiresManagementAuthentication(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, err := auth.New("fixture-admin", "archive-auth-fixture-value", "archive-auth-fixture-signing-secret", time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	_ = r.SetTrustedProxies(nil)
	access := Register(r, &Deps{Auth: svc})
	defer access.Close(context.Background())
	found := false
	for _, route := range r.Routes() {
		if route.Method == http.MethodGet && route.Path == "/api/relay-stations/:id/accounts/:external_id/usage-archives" {
			found = true
		}
		if strings.HasPrefix(route.Path, "/api/public/") && strings.Contains(route.Path, "usage-archives") {
			t.Fatal("archive route exposed publicly")
		}
	}
	if !found {
		t.Fatal("archive GET route not registered")
	}
	for _, authorization := range []string{"", "Bearer invalid-archive-fixture-token"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, accountUsageArchivesFixturePath, nil)
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("anonymous status=%d body=%s", w.Code, w.Body.String())
		}
	}
	token, _, err := svc.Login("192.0.2.1", "fixture-admin", "archive-auth-fixture-value")
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, accountUsageArchivesFixturePath, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("authenticated route not reached: %d %s", w.Code, w.Body.String())
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/api/public/relay-stations/42/accounts/91/usage-archives", nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("public %s status=%d", method, w.Code)
		}
	}
}
