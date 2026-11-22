package api

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func newAccountStatusAPIStep(t *testing.T, table string, stationID int64, rows [][]driver.Value) degradationAPISQLStep {
	t.Helper()
	columns := []string{"account_external_id", "id", "status", "model", "updated_at", "finished_at"}
	if table == "account_degradation_tasks" {
		columns = append(columns, "result_id")
	}
	projection := `SELECT "` + strings.Join(columns, `","`) + `" FROM "` + table + `" WHERE station_id = $1`
	return degradationAPISQLStep{
		contains: `FROM "` + table + `"`, columns: columns, rows: rows,
		check: func(query string, args []driver.NamedValue) {
			if query != projection || len(args) != 1 || args[0].Value != stationID {
				t.Fatalf("status API must only read scoped task metadata: %s args=%v", query, args)
			}
		},
	}
}

func TestNewAccountTestsStatusReadOnlyContractAndAllStates(t *testing.T) {
	now := time.Date(2026, 11, 14, 8, 0, 0, 0, time.UTC)
	stale := now.Add(-24 * time.Hour)
	states := []string{"pending", "running", "completed", "failed", "skipped", "cancelled"}
	var qualityRows [][]driver.Value
	for i, state := range states {
		var finished driver.Value
		updated := now
		resultID := int64(0)
		if state == "running" {
			updated = stale
		}
		if i >= 2 {
			finished = now
		}
		if state == "completed" {
			resultID = 91
		}
		qualityRows = append(qualityRows, []driver.Value{int64(11 + i), int64(9 + i), state, "quality-model", updated, finished, resultID})
	}
	r, sql := newAccountTestsAPI(t,
		newAccountStatusAPIStep(t, "account_degradation_tasks", 42, qualityRows),
		newAccountStatusAPIStep(t, "account_cache_tasks", 42, [][]driver.Value{{int64(11), int64(19), "running", "cache-model", now, nil}, {int64(9007199254740993), int64(20), "skipped", "", now, now}}),
	)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/42/new-account-tests/status", nil))
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	var out struct {
		Data map[string]map[string]map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Data) != 7 {
		t.Fatalf("invalid summary: %s err=%v", w.Body.String(), err)
	}
	for _, entry := range out.Data {
		for taskType, task := range entry {
			if taskType != "degradation" && taskType != "cache" {
				t.Fatalf("unexpected task type: %q", taskType)
			}
			for field := range task {
				switch field {
				case "id", "status", "model", "updated_at", "finished_at", "result_id":
				default:
					t.Fatalf("non-summary field leaked: %q", field)
				}
			}
			for _, field := range []string{"id", "status", "model", "updated_at"} {
				if _, exists := task[field]; !exists {
					t.Fatalf("missing required %s in %+v", field, task)
				}
			}
			var status string
			_ = json.Unmarshal(task["status"], &status)
			_, hasFinished := task["finished_at"]
			if hasFinished == (status == "pending" || status == "running") {
				t.Fatalf("nullable finish metadata was not omitted for active task: %+v", task)
			}
			_, hasResultID := task["result_id"]
			if hasResultID != (taskType == "degradation" && status == "completed") {
				t.Fatalf("result reference must be optional and quality-only: %+v", task)
			}
		}
	}
	if len(out.Data["11"]) != 2 || len(out.Data["12"]) != 1 || len(out.Data["9007199254740993"]) != 1 || string(out.Data["13"]["degradation"]["result_id"]) != "91" {
		t.Fatal("incorrect merging, nonexistent task or result reference", w.Body.String())
	}
	if string(out.Data["12"]["degradation"]["status"]) != `"running"` || string(out.Data["12"]["degradation"]["updated_at"]) != `"`+stale.Format(time.RFC3339)+`"` {
		t.Fatal("read-only summary expired or changed a stale task", w.Body.String())
	}
	if sql.commits != 0 || sql.rollbacks != 0 {
		t.Fatal("summary poll opened a write transaction")
	}
}

func TestNewAccountTestsStatusEmptyInvalidAndSanitizedErrors(t *testing.T) {
	t.Run("no tasks returns object not null", func(t *testing.T) {
		r, _ := newAccountTestsAPI(t,
			newAccountStatusAPIStep(t, "account_degradation_tasks", 999, nil),
			newAccountStatusAPIStep(t, "account_cache_tasks", 999, nil),
		)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/999/new-account-tests/status", nil))
		if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"data":{}}` || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	})
	for _, id := range []string{"0", "-1", "invalid", "18446744073709551616"} {
		t.Run("invalid station "+id, func(t *testing.T) {
			r, _ := newAccountTestsAPI(t)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/"+id+"/new-account-tests/status", nil))
			if w.Code != http.StatusBadRequest || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
		})
	}
	for _, table := range []string{"account_degradation_tasks", "account_cache_tasks"} {
		t.Run(table+" failure", func(t *testing.T) {
			failed := newAccountStatusAPIStep(t, table, 42, nil)
			failed.err = errors.New("private-fixture-db-detail result_json raw credentials")
			steps := []degradationAPISQLStep{failed}
			if table == "account_cache_tasks" {
				steps = append([]degradationAPISQLStep{newAccountStatusAPIStep(t, "account_degradation_tasks", 42, [][]driver.Value{{int64(11), int64(9), "completed", "quality-model", time.Now(), time.Now(), int64(91)}})}, steps...)
			}
			r, _ := newAccountTestsAPI(t, steps...)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/42/new-account-tests/status", nil))
			if w.Code != http.StatusInternalServerError || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "private-fixture-db-detail") || strings.Contains(w.Body.String(), `"data"`) {
				t.Fatalf("unsafe partial/error response: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestNewAccountTestsCacheLatestExposesPendingAndRunning(t *testing.T) {
	for _, status := range []string{"pending", "running"} {
		t.Run(status, func(t *testing.T) {
			task := degradationAPISQLStep{
				contains: `FROM "account_cache_tasks"`, columns: []string{"id", "account_external_id", "status", "model", "result_json", "finished_at"},
				rows: [][]driver.Value{{int64(4), int64(11), status, "cache-model", "", nil}},
				check: func(query string, _ []driver.NamedValue) {
					if strings.Contains(query, "finished_at IS NOT NULL") {
						t.Fatal("active task filtered from latest")
					}
				},
			}
			r, _ := newAccountTestsAPI(t, degradationAPIStationStep(), task)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/accounts/11/cache-test/latest", nil))
			var out struct {
				Data *struct {
					Status string          `json:"status"`
					Result json.RawMessage `json:"result"`
				} `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || out.Data == nil || out.Data.Status != status || string(out.Data.Result) != "null" {
				t.Fatalf("active task incorrectly returned null: %d %s err=%v", w.Code, w.Body.String(), err)
			}
		})
	}
}

func TestNewAccountTestsStatusRouteIsManagementOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	access := Register(r, &Deps{})
	defer access.Close(context.Background())
	found := false
	for _, route := range r.Routes() {
		if route.Method == http.MethodGet && route.Path == "/api/relay-stations/:id/new-account-tests/status" {
			found = true
		}
		if strings.HasPrefix(route.Path, "/api/public/") && strings.Contains(route.Path, "new-account-tests/status") {
			t.Fatal("task summary must not be public")
		}
	}
	if !found {
		t.Fatal("management summary route not registered")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/new-account-tests/status", nil))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unavailable service: %d %s", w.Code, w.Body.String())
	}
}
