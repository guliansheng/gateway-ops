package api

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestRelayUserRiskHistoryCacheKeepsPartialEvidenceIncomplete(t *testing.T) {
	for _, status := range []string{"partial", "complete", "unavailable"} {
		t.Run(status, func(t *testing.T) {
			at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
			station, cipher := associationFixtureStation(t)
			raw := fmt.Sprintf(`{"version":1,"status":%q,"sources":[{"kind":"registration_audit","status":"partial"},{"kind":"same_ip_concurrent","status":"partial"}]}`, status)
			steps := []degradationAPISQLStep{
				associationFixtureStationStep(station),
				{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
				{contains: `FROM "relay_user_auto_disable_logs"`, columns: []string{"id", "user_id", "email", "risk_score", "threshold", "reasons_json", "triggered_at", "association_evidence_json"}, rows: [][]driver.Value{{int64(10), int64(7), "person@example.com", int64(60), int64(50), `[]`, at, raw}}},
			}
			state := &degradationAPISQL{t: t, steps: steps}
			sqlDB := sql.OpenDB(degradationAPIConnector{state: state})
			defer sqlDB.Close()
			db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent)})
			if err != nil {
				t.Fatal(err)
			}
			repo := storage.NewRelayStations(db)
			gin.SetMode(gin.TestMode)
			r := gin.New()
			registerRelayStations(r.Group("/api"), &Deps{Relay: relay.NewService(repo, cipher), RelayStations: repo})
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/user-risk-auto-disable-logs", nil))
			var out struct {
				Data struct {
					Complete bool                          `json:"association_data_complete"`
					Logs     []relayUserAutoDisableLogView `json:"logs"`
				} `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if w.Code != 200 || out.Data.Complete || len(out.Data.Logs) != 1 || out.Data.Logs[0].AssociationEvidence.Status == "complete" || len(out.Data.Logs[0].AssociationEvidence.Sources) < 2 || out.Data.Logs[0].AssociationEvidence.Sources[1].Status != "partial" || out.Data.Logs[0].RegistrationIP != "" || len(state.steps) != 0 {
				t.Fatalf("partial source was masked: %s; SQL steps remaining=%d", w.Body.String(), len(state.steps))
			}
		})
	}
}

func TestRelayUserRiskHistoryRejectsCacheWithoutTrustedDetail(t *testing.T) {
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	logs, cache := associationPreviewFixtureRows(at)
	cache[0][11] = nil       // No detail-fetch provenance.
	cache[1][5] = int64(400) // Not a successful registration.
	station, cipher := associationFixtureStation(t)
	r := userRiskAssociationLogsAPIWithCache(t, logs, cache, station, cipher)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/user-risk-auto-disable-logs", nil))
	var out struct {
		Data struct {
			Complete bool                          `json:"association_data_complete"`
			Logs     []relayUserAutoDisableLogView `json:"logs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || out.Data.Complete || len(out.Data.Logs) != 2 {
		t.Fatalf("unsafe cache reported complete: %s", w.Body.String())
	}
	for _, item := range out.Data.Logs {
		if item.RegistrationIP != "" || item.AssociationEvidence.Registration != nil {
			t.Fatalf("untrusted cache became registration evidence: %+v", item.AssociationEvidence)
		}
	}
}

// The SQL driver rejects every mutation. The local mock must receive no HTTP
// calls, and the returned JSON is checked for PII.
func TestRelayUserRiskPreviewUncachedReadOnlyRedacted(t *testing.T) {
	var userCalls, detailCalls, totalCalls atomic.Int32
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalCalls.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("unexpected fixture method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/admin/users":
			userCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"id":7,"email":"person@example.com"},{"id":8,"email":"related@example.com"}],"page":1,"pages":1,"total":2}}`))
		case "/api/v1/admin/audit-logs":
			if r.URL.Query().Get("action") != "auth.register" {
				t.Error("wrong audit filter")
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"id":11,"action":"auth.register","status_code":201},{"id":12,"action":"auth.register","status_code":201}],"page":1,"pages":1,"total":2}}`))
		case "/api/v1/admin/audit-logs/11", "/api/v1/admin/audit-logs/12":
			detailCalls.Add(1)
			id, email := 11, "person@example.com"
			if strings.HasSuffix(r.URL.Path, "/12") {
				id, email = 12, "related@example.com"
			}
			_, _ = fmt.Fprintf(w, `{"code":0,"data":{"id":%d,"action":"auth.register","status_code":201,"client_ip":"203.0.113.20","request_body":{"email":%q}}}`, id, email)
		default:
			t.Errorf("unexpected fixture path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fixture.Close()
	cipher, err := crypto.NewCipher("offline-preview-test-cipher")
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := cipher.Encrypt(fixture.URL)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	logs, _ := associationPreviewFixtureRows(at)
	r := userRiskAssociationLogsAPIWithCache(t, logs, nil, &storage.RelayStation{ID: 1, BaseURL: fixture.URL, APIKeyCipher: encrypted}, cipher)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/user-risk-auto-disable-associations/preview", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("preview status %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, forbidden := range []string{"person@example.com", "related@example.com", "203.0.113.20", fixture.URL, "registration_ip", "risk_score"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("preview leaked %q", forbidden)
		}
	}
	var out struct {
		Data struct {
			Writes       int `json:"writes"`
			Scanned      int `json:"scanned_logs"`
			GroupsBefore struct {
				Count int `json:"count"`
			} `json:"groups_before"`
			GroupsAfter struct {
				Count int `json:"count"`
			} `json:"groups_after"`
			Records []struct {
				Outcome             string  `json:"outcome"`
				RegistrationOutcome string  `json:"registration_outcome"`
				RegistrationReason  string  `json:"registration_reason"`
				WouldWrite          bool    `json:"would_write"`
				References          []int64 `json:"source_reference_ids"`
			} `json:"records"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Data.Writes != 0 || out.Data.Scanned != 2 || out.Data.GroupsBefore.Count != 2 || out.Data.GroupsAfter.Count != 2 || len(out.Data.Records) != 2 || userCalls.Load() != 0 || detailCalls.Load() != 0 || totalCalls.Load() != 0 {
		t.Fatalf("unexpected redacted preview: %s, users=%d details=%d total=%d", body, userCalls.Load(), detailCalls.Load(), totalCalls.Load())
	}
	for _, item := range out.Data.Records {
		if item.Outcome != "not_checked" || item.RegistrationOutcome != "not_checked" || item.RegistrationReason != "identity_unproven" || item.WouldWrite || len(item.References) != 0 {
			t.Fatalf("unexpected preview record: %+v", item)
		}
	}
}

func TestRelayUserRiskPreviewReadsBeyondOrdinaryPage(t *testing.T) {
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	row := func(id int64) []driver.Value {
		return []driver.Value{id, id, "local@example.com", int64(60), int64(50), `[{"key":"registration_ip","score":25,"registration_ip":"203.0.113.20"}]`, at}
	}
	columns := []string{"id", "user_id", "email", "risk_score", "threshold", "reasons_json", "triggered_at"}
	steps := []degradationAPISQLStep{
		degradationAPIStationStep(),
		{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, columns: []string{"count"}, rows: [][]driver.Value{{int64(3)}}},
		{contains: `FROM "relay_user_auto_disable_logs"`, columns: columns, rows: [][]driver.Value{row(3), row(2), row(1)}, check: func(_ string, args []driver.NamedValue) {
			if len(args) != 2 || args[0].Value != int64(1) || args[1].Value != int64(41) {
				t.Fatalf("expected one station-scoped preview query bounded at 40 records plus lookahead: %v", args)
			}
		}},
	}
	state := &degradationAPISQL{t: t, steps: steps}
	sqlDB := sql.OpenDB(degradationAPIConnector{state: state})
	defer sqlDB.Close()
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	repo := storage.NewRelayStations(db)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerRelayStations(r.Group("/api"), &Deps{Relay: relay.NewService(repo, nil), RelayStations: repo})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/user-risk-auto-disable-associations/preview?limit=2", nil))
	if w.Code != 200 {
		t.Fatalf("preview status %d: %s", w.Code, w.Body.String())
	}
	var out struct {
		Data struct {
			Scanned             int  `json:"scanned_logs"`
			Incomplete          bool `json:"history_incomplete"`
			HasMore             bool `json:"has_more"`
			Writes              int  `json:"writes"`
			CountMatches        bool `json:"history_count_matches_total"`
			ConsistencyVerified bool `json:"history_consistency_verified"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Data.Scanned != 3 || out.Data.Incomplete || out.Data.HasMore || out.Data.Writes != 0 || !out.Data.CountMatches || !out.Data.ConsistencyVerified || len(state.steps) != 0 || state.commits != 1 {
		t.Fatalf("preview did not return the bounded transaction snapshot: %+v; SQL steps remaining=%d", out.Data, len(state.steps))
	}
}
