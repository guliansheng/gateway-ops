package api

import (
	"bytes"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func previewSecurityFixture(t *testing.T, steps []degradationAPISQLStep) *gin.Engine {
	t.Helper()
	state := &degradationAPISQL{t: t, steps: steps}
	dbSQL := sql.OpenDB(degradationAPIConnector{state: state})
	t.Cleanup(func() {
		_ = dbSQL.Close()
		if len(state.steps) != 0 {
			t.Errorf("unconsumed SQL steps: %d", len(state.steps))
		}
	})
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: dbSQL}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	repo := storage.NewRelayStations(db)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	deps := &Deps{Relay: relay.NewService(repo, nil), RelayStations: repo}
	r.GET("/api/relay-stations/:id/user-risk-auto-disable-associations/preview", func(c *gin.Context) { relayStationUserRiskAutoDisableAssociationsPreview(c, deps) })
	r.GET("/api/relay-stations/:id/user-risk-auto-disable-logs", func(c *gin.Context) { relayStationUserRiskAutoDisableLogs(c, deps) })
	return r
}

func TestRelayUserRiskPreviewErrorsDoNotExposeInternalDetails(t *testing.T) {
	const injected = "fixture-secret-injected-db-error"
	station := degradationAPIStationStep()
	count := degradationAPISQLStep{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}}
	bad := func(table string) degradationAPISQLStep {
		return degradationAPISQLStep{contains: table, err: errors.New(injected)}
	}
	for _, tc := range []struct {
		name, suffix, code string
		status             int
		steps              []degradationAPISQLStep
	}{
		{"invalid id", "x/user-risk-auto-disable-associations/preview", "INVALID_STATION_ID", 400, nil},
		{"invalid limit", "1/user-risk-auto-disable-associations/preview?limit=999", "INVALID_LIMIT", 400, nil},
		{"missing station", "1/user-risk-auto-disable-associations/preview", "STATION_NOT_FOUND", 404, []degradationAPISQLStep{{contains: `FROM "relay_stations"`, columns: []string{"id"}}}},
		{"station db failure", "1/user-risk-auto-disable-associations/preview", "PREVIEW_READ_FAILED", 500, []degradationAPISQLStep{bad(`FROM "relay_stations"`)}},
		{"invalid cursor", "1/user-risk-auto-disable-associations/preview?cursor=invalid!", "INVALID_HISTORY_CURSOR", 400, []degradationAPISQLStep{station}},
		{"count db failure", "1/user-risk-auto-disable-associations/preview", "PREVIEW_READ_FAILED", 500, []degradationAPISQLStep{station, bad(`SELECT count(*) FROM "relay_user_auto_disable_logs"`)}},
		{"page db failure", "1/user-risk-auto-disable-associations/preview", "PREVIEW_READ_FAILED", 500, []degradationAPISQLStep{station, count, bad(`FROM "relay_user_auto_disable_logs"`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := previewSecurityFixture(t, tc.steps)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/"+tc.suffix, nil))
			var body struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != tc.status || body.Code != tc.code || strings.Contains(w.Body.String(), injected) {
				t.Fatalf("response %d %s, want %d %s without internal details", w.Code, w.Body.String(), tc.status, tc.code)
			}
		})
	}
}

func TestRelayUserRiskHistoryErrorsDoNotExposeInternalDetails(t *testing.T) {
	const injected = "fixture-sensitive-internal-marker"
	station := degradationAPIStationStep()
	count := degradationAPISQLStep{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}}
	bad := func(table string) degradationAPISQLStep {
		return degradationAPISQLStep{contains: table, err: errors.New(injected)}
	}
	for _, tc := range []struct {
		name, suffix, code string
		status             int
		steps              []degradationAPISQLStep
	}{
		{"invalid id", "x/user-risk-auto-disable-logs", "INVALID_STATION_ID", 400, nil},
		{"zero id", "0/user-risk-auto-disable-logs", "INVALID_STATION_ID", 400, nil},
		{"invalid limit", "1/user-risk-auto-disable-logs?limit=201", "INVALID_LIMIT", 400, nil},
		{"missing station", "1/user-risk-auto-disable-logs", "STATION_NOT_FOUND", 404, []degradationAPISQLStep{{contains: `FROM "relay_stations"`, columns: []string{"id"}}}},
		{"station failure", "1/user-risk-auto-disable-logs", "HISTORY_READ_FAILED", 500, []degradationAPISQLStep{bad(`FROM "relay_stations"`)}},
		{"invalid cursor", "1/user-risk-auto-disable-logs?cursor=invalid!", "INVALID_HISTORY_CURSOR", 400, []degradationAPISQLStep{station}},
		{"count failure", "1/user-risk-auto-disable-logs", "HISTORY_READ_FAILED", 500, []degradationAPISQLStep{station, bad(`SELECT count(*) FROM "relay_user_auto_disable_logs"`)}},
		{"page failure", "1/user-risk-auto-disable-logs", "HISTORY_READ_FAILED", 500, []degradationAPISQLStep{station, count, bad(`FROM "relay_user_auto_disable_logs"`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := previewSecurityFixture(t, tc.steps)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/"+tc.suffix, nil))
			var body struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != tc.status || body.Code != tc.code || strings.Contains(w.Body.String(), injected) {
				t.Fatalf("history returned status/code %d/%s, want %d/%s with redaction", w.Code, body.Code, tc.status, tc.code)
			}
		})
	}
}

func TestRelayUserRiskDamagedReasonsKeepHistoryAndIndependentEvidence(t *testing.T) {
	const marker = "private-fixture-malformed-reason"
	const ip = "203.0.113.20"
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	makeSteps := func() []degradationAPISQLStep {
		return []degradationAPISQLStep{
			degradationAPIStationStep(),
			{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, columns: []string{"count"}, rows: [][]driver.Value{{int64(3)}}},
			{
				contains: `FROM "relay_user_auto_disable_logs"`,
				columns:  []string{"id", "user_id", "risk_score", "threshold", "reasons_json", "association_evidence_json", "triggered_at"},
				rows: [][]driver.Value{
					{int64(3), int64(3), int64(83), int64(80), marker, `{"version":1,"status":"complete","registration":{"ip":"` + ip + `","match_method":"registration_audit_email_exact","audit_log_ids":[31]},"sources":[{"kind":"registration_audit","status":"confirmed","reference_ids":[31]}]}`, at},
					{int64(2), int64(2), int64(82), int64(80), `[{"key":"other","key":"registration_ip","score":25,"registration_ip":"` + ip + `"}]`, `{}`, at},
					{int64(1), int64(1), int64(81), int64(80), `[{"key":"registration_ip","score":25,"registration_ip":"` + ip + `"}]`, `{}`, at},
				},
			},
		}
	}
	get := func(suffix string) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		previewSecurityFixture(t, makeSteps()).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/"+suffix, nil))
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), marker) {
			t.Fatalf("history projection rejected or exposed malformed details: status=%d", w.Code)
		}
		return w.Body.Bytes()
	}
	var history struct {
		Data struct {
			Logs     []relayUserAutoDisableLogView `json:"logs"`
			Complete bool                          `json:"association_data_complete"`
		} `json:"data"`
	}
	if err := json.Unmarshal(get("user-risk-auto-disable-logs"), &history); err != nil {
		t.Fatal(err)
	}
	if len(history.Data.Logs) != 3 || history.Data.Complete {
		t.Fatalf("damaged reasons hid rows or appeared complete: %+v", history.Data)
	}
	for i, status := range []string{"complete", "unavailable", "legacy"} {
		item := history.Data.Logs[i]
		if item.RiskScore != 83-i || item.Threshold != 80 || !item.TriggeredAt.Equal(at) || item.AssociationEvidence.Status != status || item.ReasonsUnavailable != (i < 2) {
			t.Fatalf("incorrect saved snapshot projection: %+v", item)
		}
		if i < 2 && (item.Reasons == nil || len(item.Reasons) != 0) || i == 2 && len(item.Reasons) != 1 {
			t.Fatalf("incorrect reasons projection for record %d", item.ID)
		}
	}
	body := get("user-risk-auto-disable-associations/preview")
	if bytes.Contains(body, []byte(ip)) {
		t.Fatal("preview exposed the saved IP")
	}
	var preview struct {
		Data struct {
			Scanned int `json:"scanned_logs"`
			Writes  int `json:"writes"`
			Groups  struct {
				Count int `json:"count"`
			} `json:"groups_before"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &preview); err != nil || preview.Data.Scanned != 3 || preview.Data.Groups.Count != 2 || preview.Data.Writes != 0 {
		t.Fatalf("incorrect redacted grouping preview: %+v, err=%v", preview.Data, err)
	}
}

// The production GORM logger prints driver errors at Warn level. A sanitized
// HTTP response is insufficient if the same marker escapes into server logs.
func TestRelayUserRiskHistoryAndPreviewErrorsDoNotLeakToSQLLogger(t *testing.T) {
	const injected = "fixture-sensitive-sql-log-marker"
	station := degradationAPIStationStep()
	count := degradationAPISQLStep{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}}
	bad := func(query string) degradationAPISQLStep {
		return degradationAPISQLStep{contains: query, err: errors.New(injected)}
	}
	for _, path := range []string{"user-risk-auto-disable-logs", "user-risk-auto-disable-associations/preview"} {
		for _, tc := range []struct {
			name  string
			steps []degradationAPISQLStep
		}{
			{"station", []degradationAPISQLStep{bad(`FROM "relay_stations"`)}},
			{"count", []degradationAPISQLStep{station, bad(`SELECT count(*) FROM "relay_user_auto_disable_logs"`)}},
			{"page", []degradationAPISQLStep{station, count, bad(`FROM "relay_user_auto_disable_logs"`)}},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				state := &degradationAPISQL{t: t, steps: tc.steps}
				dbSQL := sql.OpenDB(degradationAPIConnector{state: state})
				defer dbSQL.Close()
				var logged bytes.Buffer
				gormLogger := logger.New(log.New(&logged, "", 0), logger.Config{LogLevel: logger.Warn})
				db, err := gorm.Open(postgres.New(postgres.Config{Conn: dbSQL}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: gormLogger})
				if err != nil {
					t.Fatal(err)
				}
				repo := storage.NewRelayStations(db)
				gin.SetMode(gin.TestMode)
				router := gin.New()
				deps := &Deps{Relay: relay.NewService(repo, nil), RelayStations: repo}
				router.GET("/api/relay-stations/:id/user-risk-auto-disable-logs", func(c *gin.Context) { relayStationUserRiskAutoDisableLogs(c, deps) })
				router.GET("/api/relay-stations/:id/user-risk-auto-disable-associations/preview", func(c *gin.Context) { relayStationUserRiskAutoDisableAssociationsPreview(c, deps) })
				w := httptest.NewRecorder()
				router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/"+path, nil))
				if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), injected) || strings.Contains(logged.String(), injected) {
					t.Fatalf("failure leaked marker or returned wrong status: status=%d, responseMarker=%v, sqlLogMarker=%v", w.Code, strings.Contains(w.Body.String(), injected), strings.Contains(logged.String(), injected))
				}
				if len(state.steps) != 0 {
					t.Fatalf("unconsumed SQL steps: %d", len(state.steps))
				}
			})
		}
	}
}

// The frontend browser test consumes the same fixture; each expected snapshot
// below is first checked against the actual history handler's JSON projection.
func TestRelayUserRiskHistorySnapshotCrossLayerFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/user-auto-disable-snapshot-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name       string         `json:"name"`
			Raw        string         `json:"raw"`
			Projection map[string]any `json:"projection"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			const reasons = `[{"key":"registration_ip","score":25,"registration_ip":"203.0.113.20","calculation":"fixture"}]`
			steps := []degradationAPISQLStep{
				degradationAPIStationStep(),
				{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
				{contains: `FROM "relay_user_auto_disable_logs"`, columns: []string{"id", "user_id", "reasons_json", "association_evidence_json", "triggered_at"}, rows: [][]driver.Value{{int64(1), int64(1), reasons, tc.Raw, time.Now().UTC()}}},
			}
			r := previewSecurityFixture(t, steps)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/user-risk-auto-disable-logs", nil))
			var body struct {
				Data struct {
					Logs []map[string]any `json:"logs"`
				} `json:"data"`
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Data.Logs) != 1 {
				t.Fatalf("fixture handler failed with status %d", w.Code)
			}
			if !reflect.DeepEqual(body.Data.Logs[0]["association_evidence"], tc.Projection) {
				t.Fatalf("API projection differed from shared fixture")
			}
			if tc.Projection["status"] == "unavailable" && body.Data.Logs[0]["registration_ip"] != nil {
				t.Fatal("unavailable snapshot leaked a top-level association edge")
			}
		})
	}
}

func TestRelayUserRiskPreviewTypedSourcesAndSavedGroups(t *testing.T) {
	items := []relayUserAutoDisableLogView{{ID: 1, UserID: 10}, {ID: 2, UserID: 10}, {ID: 3, UserID: 20}, {ID: 4, UserID: 30}, {ID: 5, UserID: 40}}
	// Two already saved groups. User 10 has two records and two sources.
	for i := range items {
		if i == 1 {
			continue
		}
		ip, ref := "203.0.113.20", int64(91)
		if i >= 3 {
			ip, ref = "203.0.113.21", 92
		}
		items[i].AssociationEvidence = relay.UserAssociationEvidence{
			Version: 1, Status: "complete",
			Registration: &relay.RegistrationIPEvidence{IP: ip, AuditLogIDs: []int64{ref}, MatchMethod: "registration_audit_email_exact"},
			Sources:      []relay.AssociationEvidenceSource{{Kind: "registration_audit", Status: "confirmed", ReferenceIDs: []int64{ref}}},
		}
	}
	items[0].AssociationEvidence.ConcurrentUserIDs = []int64{20}
	items[0].AssociationEvidence.Sources = append(items[0].AssociationEvidence.Sources, relay.AssociationEvidenceSource{Kind: "same_ip_concurrent", Status: "confirmed", ReferenceIDs: []int64{20}, WindowSeconds: 60})
	result := redactedAssociationPreview(items, storage.RelayUserAutoDisableLogPage{Total: 9, HasMore: true}, nil)
	if result["expected_group_changes"] != 0 || result["expected_group_changes_unit"] != "pairwise_group_merges" || result["group_statistics_scope"] != "loaded_records_only" {
		t.Fatalf("incorrect merge scope/count: %+v", result)
	}
	groups := result["groups_before"].(gin.H)
	if groups["count"] != 2 || !reflect.DeepEqual(groups, result["groups_after"]) {
		t.Fatalf("wrong saved groups: %v", groups)
	}
	if !reflect.DeepEqual(groups["record_count_histogram"], map[string]int{"3": 1, "2": 1}) || !reflect.DeepEqual(groups["account_count_histogram"], map[string]int{"2": 2}) {
		t.Fatalf("record/account histogram conflated: %v", groups)
	}
	records := result["records"].([]gin.H)
	if !reflect.DeepEqual(records[0]["source_reference_ids"], []int64{91}) {
		t.Fatalf("legacy references mix audit and user IDs: %+v", records[0])
	}
	typed := records[0]["sources"].([]gin.H)
	if len(typed) != 2 || typed[0]["reference_type"] != "audit_log_id" || !reflect.DeepEqual(typed[0]["reference_ids"], []int64{91}) || typed[1]["reference_type"] != "user_id" || !reflect.DeepEqual(typed[1]["reference_ids"], []int64{20}) {
		t.Fatalf("incorrect typed refs: %+v", typed)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "203.0.113.20") || strings.Contains(string(encoded), "203.0.113.21") {
		t.Fatalf("preview leaked registration IP: %s", encoded)
	}
}
