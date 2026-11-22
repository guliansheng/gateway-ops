package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func newAccountTestsAPI(t *testing.T, steps ...degradationAPISQLStep) (*gin.Engine, *degradationAPISQL) {
	t.Helper()
	state := &degradationAPISQL{t: t, steps: steps}
	sqlDB := sql.OpenDB(degradationAPIConnector{state: state})
	t.Cleanup(func() {
		_ = sqlDB.Close()
		if len(state.steps) != 0 {
			t.Errorf("%d unconsumed SQL steps", len(state.steps))
		}
	})
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerRelayStations(r.Group("/api"), &Deps{Relay: relay.NewService(storage.NewRelayStations(db), nil)})
	return r, state
}
func newAccountTestsJSON(degradation, cache bool) string {
	return fmt.Sprintf(`{"degradation_enabled":%t,"cache_enabled":%t,"degradation":{"method":"both","model":"candidate","judge_model":"judge","effort":"low","protocol":"chat","pelican_interval_minutes":60,"candy_interval_minutes":10,"history_limit":20,"disable_on_degraded":false},"cache":{"model":"cache-model","protocol":"auto"}}`, degradation, cache)
}
func TestNewAccountTestsStrictAndIndependentSwitches(t *testing.T) {
	for _, degradation := range []bool{false, true} {
		for _, cache := range []bool{false, true} {
			c, err := decodeNewAccountTests(strings.NewReader(newAccountTestsJSON(degradation, cache)))
			if err != nil || c.DegradationEnabled != degradation || c.Degradation.Enabled != degradation || c.CacheEnabled != cache || c.Degradation.Model != "candidate" || c.Cache.Model != "cache-model" {
				t.Fatalf("%+v %v", c, err)
			}
		}
	}
	base := newAccountTestsJSON(true, true)
	invalid := []string{"null", "[]", base + " {}", strings.Replace(base, `"cache_enabled":true`, `"cache_enabled":null`, 1), strings.Replace(base, `"model":"cache-model"`, `"model":null`, 1), strings.Replace(base, `"model":"cache-model"`, `"model":""`, 1), strings.Replace(base, `"model":"candidate"`, `"model":""`, 1), strings.Replace(base, `"effort":"low"`, `"effort":"other"`, 1), strings.Replace(base, `"protocol":"auto"`, `"protocol":"invalid"`, 1), strings.Replace(base, `"method":"both"`, `"method":"invalid"`, 1), strings.Replace(base, `"history_limit":20`, `"history_limit":0`, 1), strings.Replace(base, `"pelican_interval_minutes":60`, `"pelican_interval_minutes":0`, 1), strings.Replace(base, `"candy_interval_minutes":10`, `"candy_interval_minutes":1441`, 1), strings.Replace(base, `"effort":"low"`, `"effort":"low","effort":"high"`, 1), strings.Replace(base, `"model":"cache-model"`, `"unknown":true,"model":"cache-model"`, 1), strings.Replace(base, `"cache_enabled":true,`, "", 1), strings.Replace(base, `"model":"cache-model"`, `"model":"bad\nmodel"`, 1)}
	for _, body := range invalid {
		if _, err := decodeNewAccountTests(strings.NewReader(body)); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
	if _, err := decodeNewAccountTests(strings.NewReader(strings.Repeat(" ", 16385))); err == nil {
		t.Fatal("accepted oversized body")
	}
}
func TestNewAccountTestsSettingsGetPutNoStoreAndNoPaidCalls(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		station := degradationAPIStationStep()
		station.columns = []string{"id", "last_synced_at"}
		station.rows = [][]driver.Value{{int64(1), time.Now()}}
		steps := []degradationAPISQLStep{station}
		if method == http.MethodGet {
			steps = append(steps, degradationAPISQLStep{contains: `FROM "new_account_tests_settings"`, columns: []string{"station_id"}})
		} else {
			steps = append(steps,
				degradationAPISQLStep{contains: `INSERT INTO "new_account_tests_settings"`, check: func(q string, _ []driver.NamedValue) {
					if !strings.Contains(q, "ON CONFLICT DO NOTHING") {
						t.Fatal(q)
					}
				}},
				degradationAPISQLStep{contains: `FROM "new_account_tests_settings"`, columns: []string{"station_id", "baseline_initialized"}, rows: [][]driver.Value{{int64(1), false}}},
				degradationAPISQLStep{contains: "INSERT INTO seen_relay_accounts"},
				degradationAPISQLStep{contains: `UPDATE "new_account_tests_settings"`, check: func(q string, args []driver.NamedValue) {
					if strings.Contains(q, "relay_stations") {
						t.Fatal(q)
					}
				}},
				degradationAPISQLStep{contains: `UPDATE "account_degradation_tasks"`},
				degradationAPISQLStep{contains: `UPDATE "account_cache_tasks"`},
			)
		}
		r, state := newAccountTestsAPI(t, steps...)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/api/relay-stations/1/new-account-tests", strings.NewReader(newAccountTestsJSON(true, true))))
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body.String())
		}
		if method == http.MethodPut && state.commits != 1 {
			t.Fatal("PUT was not atomic")
		}
		// A nil cipher cannot issue paid traffic; only the scripted settings SQL is allowed.
		var out struct {
			Data storage.NewAccountTestsConfig `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if method == http.MethodGet && (out.Data.CacheEnabled || out.Data.DegradationEnabled) {
			t.Fatal("defaults enabled")
		}
	}
}
func TestNewAccountTestsLatestDurableResultOrNull(t *testing.T) {
	for _, found := range []bool{false, true} {
		step := degradationAPISQLStep{contains: `FROM "account_cache_tasks"`, columns: []string{"id", "account_external_id", "status", "result_json", "finished_at"}}
		if found {
			step.rows = [][]driver.Value{{int64(4), int64(11), "completed", `{"verdict":"hit","account_id":11,"protocol":"chat","requested_model":"candidate","calls":[]}`, time.Now()}}
		}
		r, _ := newAccountTestsAPI(t, degradationAPIStationStep(), step)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/accounts/11/cache-test/latest", nil))
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		if found {
			if !strings.Contains(w.Body.String(), `"result":{"verdict":"hit"`) {
				t.Fatal(w.Body.String())
			}
		} else if strings.TrimSpace(w.Body.String()) != `{"data":null}` {
			t.Fatal(w.Body.String())
		}
	}
}
func TestNewAccountTestsRoutesRequireManagementAuthentication(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, err := auth.New("fixture-admin", "new-account-auth-value", "new-account-signing-secret", time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	_ = r.SetTrustedProxies(nil)
	access := Register(r, &Deps{Auth: svc})
	defer access.Close(context.Background())
	for _, tc := range []struct{ method, path string }{{http.MethodGet, "/api/relay-stations/1/new-account-tests"}, {http.MethodGet, "/api/relay-stations/1/new-account-tests/status"}, {http.MethodPut, "/api/relay-stations/1/new-account-tests"}, {http.MethodGet, "/api/relay-stations/1/accounts/11/cache-test/latest"}, {http.MethodGet, "/api/relay-stations/1/accounts/11/degradation-test/latest"}} {
		for _, authorization := range []string{"", "Bearer invalid-new-account-token"} {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(newAccountTestsJSON(true, true)))
			req.Header.Set("Authorization", authorization)
			r.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("%s: %d", tc.path, w.Code)
			}
		}
	}
}
